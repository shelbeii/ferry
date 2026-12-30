;  Ferry 安装程序的钩子（tauri.conf.json → bundle.windows.nsis.installerHooks）。
;
;  Ferry 的数据（设置、项目列表、密钥、主机公钥记录、构建日志、JDK 缓存、界面缓存）默认放在安装目录下的 data 里。
;  升级、卸载只删除安装程序自己装的文件，data 保留；卸载时勾选「删除应用程序数据」并确认后才删除。

;  ferry.exe 可能正被别的程序运行着（编程软件启动的 ferry mcp、终端里的 ferry logs -f），这时无法覆盖。
;  自动更新（/P /UPDATE）时，旧 Ferry 桌面端和它的 ferry serve 正在优雅退出，先短暂等待最多 3 秒让它们退出释放文件，
;  大多数情况下可以直接覆盖，无需改名、也不留 ferry.exe.old-*。
;  等待后若仍被外部进程（如 ferry mcp）占用，Windows 允许给运行中的程序改名：先改名放一边，运行中的进程不受影响；
;  若交互安装或主程序仍在运行，再复制一份放回原处以防安装中途取消后旧版不可用；若更新模式下主程序已退出则跳过复制回原处，
;  避免在写入新版前的空窗期再次被外部进程锁住。
;  每一步记在 %TEMP%\ferry-install.log，出问题时好查。
!macro FERRY_LOG text
  FileOpen $6 "$TEMP\ferry-install.log" a
  FileSeek $6 0 END
  FileWrite $6 "${text}$\r$\n"
  FileClose $6
!macroend

;  NSIS 的安装进度条按 Section 内当前执行的指令位置推进；如果把向后跳的等待循环直接展开在 Section 里，
;  每轮 Goto 都会把进度条往回拉，看起来像前进后退来回跳。
;  把安装前的等待与占用处理放进独立 Function，由 NSIS_HOOK_PREINSTALL 通过 Call 调用，
;  NSIS 执行 Function 期间不会驱动进度条，既消除来回跳动，也能通过 DetailPrint 清楚显示当前阶段。
Var FerryPreVer
Var FerryPreBin
Var FerryPreUpdate
Var FerryPrePassive

Function FerryPreInstall
  Push $R9
  Push $R8
  Push $9
  Push $8
  Push $7
  Push $6
  ${If} ${FileExists} "$INSTDIR\ferry.exe.old-*"
    DetailPrint "正在清理旧版残留文件..."
    Delete "$INSTDIR\ferry.exe.old-*"
  ${EndIf}
  System::Call "kernel32::GetTickCount()i.r9"
  !insertmacro FERRY_LOG "[$9] 安装 $FerryPreVer 到 $INSTDIR（UpdateMode=$FerryPreUpdate PassiveMode=$FerryPrePassive）"

  ; 更新或被动模式下，先最多等 3 秒（15 × 200ms）让旧 Ferry 主程序和 ferry serve 优雅退出，避免一上来就改名或强杀
  ${If} $FerryPreUpdate = 1
  ${OrIf} $FerryPrePassive = 1
    StrCpy $8 0
    ferry_wait_exit:
      StrCpy $R8 0
      ${If} ${FileExists} "$INSTDIR\$FerryPreBin.exe"
        ClearErrors
        FileOpen $R9 "$INSTDIR\$FerryPreBin.exe" a
        ${If} ${Errors}
          StrCpy $R8 1
        ${Else}
          FileClose $R9
        ${EndIf}
      ${EndIf}
      ${If} ${FileExists} "$INSTDIR\ferry.exe"
        ClearErrors
        FileOpen $R9 "$INSTDIR\ferry.exe" a
        ${If} ${Errors}
          StrCpy $R8 1
        ${Else}
          FileClose $R9
        ${EndIf}
      ${EndIf}
      ${If} $R8 == 0
        !insertmacro FERRY_LOG "旧进程已释放文件（等待 $8 轮）"
        Goto ferry_wait_done
      ${EndIf}
      ${If} $8 == 0
        DetailPrint "正在等待旧版 Ferry 退出..."
      ${EndIf}
      IntOp $8 $8 + 1
      ${If} $8 < 15
        Sleep 200
        Goto ferry_wait_exit
      ${EndIf}
      !insertmacro FERRY_LOG "等待 3 秒后仍有文件被占用，转入占用处理"
    ferry_wait_done:
  ${EndIf}

  ; 记录主程序是否仍在运行（$R8 = 1 表示主程序文件仍被锁住）
  StrCpy $R8 0
  ${If} ${FileExists} "$INSTDIR\$FerryPreBin.exe"
    ClearErrors
    FileOpen $R9 "$INSTDIR\$FerryPreBin.exe" a
    ${If} ${Errors}
      StrCpy $R8 1
    ${Else}
      FileClose $R9
    ${EndIf}
  ${EndIf}

  StrCpy $8 0 ; 试了几次
  StrCpy $7 "" ; 改名放一边的文件
  ${If} ${FileExists} "$INSTDIR\ferry.exe"
    ferry_pre_check:
    ${IfNot} ${FileExists} "$INSTDIR\ferry.exe"
      ; 绝不对不存在的 ferry.exe 调用 FileOpen ... a（NSIS 的 append 模式会新建 0 字节空文件）
      !insertmacro FERRY_LOG "ferry.exe 不存在，跳过写入探测（防止创建 0 字节文件）"
      Goto ferry_pre_done
    ${EndIf}
    ClearErrors
    FileOpen $R9 "$INSTDIR\ferry.exe" a
    ${IfNot} ${Errors}
      FileClose $R9
      !insertmacro FERRY_LOG "ferry.exe 可以写（第 $8 次重试）"
      Goto ferry_pre_done
    ${EndIf}
    ${If} $7 == ""
      DetailPrint "检测到 ferry.exe 被外部程序占用，正在切换旧文件..."
      System::Call "kernel32::GetTickCount()i.r9"
      ClearErrors
      Rename "$INSTDIR\ferry.exe" "$INSTDIR\ferry.exe.old-$9"
      ${If} ${Errors}
        !insertmacro FERRY_LOG "ferry.exe 被占用，改名失败"
      ${Else}
        StrCpy $7 "$INSTDIR\ferry.exe.old-$9"
        ${If} $FerryPreUpdate = 1
        ${AndIf} $R8 == 0
          ; 更新模式且主程序已退出：后续不会弹出取消框，直接让安装包写入新版 ferry.exe，避免复制回旧版后又被外部进程锁住
          !insertmacro FERRY_LOG "ferry.exe 被外部进程占用，已改名为 $7（主程序已退出，直接写入新版）"
          Goto ferry_pre_done
        ${Else}
          ClearErrors
          CopyFiles /SILENT "$7" "$INSTDIR\ferry.exe"
          ${If} ${Errors}
          ${OrIfNot} ${FileExists} "$INSTDIR\ferry.exe"
            ; 复制失败绝不回跳 ferry_pre_check（避免 FileOpen ... a 误造 0 字节 ferry.exe 并在取消安装后损坏原 CLI）：
            ; 清理残缺副本并尽力将 $7 改回原名后中止安装。
            Delete "$INSTDIR\ferry.exe"
            ClearErrors
            Rename "$7" "$INSTDIR\ferry.exe"
            ${IfNot} ${Errors}
              !insertmacro FERRY_LOG "ferry.exe 被占用，已改名为 $7 但复制回原处失败，已自动恢复原文件并中止安装"
              StrCpy $7 ""
            ${Else}
              !insertmacro FERRY_LOG "ferry.exe 被占用，已改名为 $7 但复制回原处失败，且无法自动改回（保留 $7，未创建 0 字节文件）"
            ${EndIf}
            MessageBox MB_OK|MB_ICONSTOP "无法为更新准备 $INSTDIR\ferry.exe 的临时副本，安装已中止（原有程序未破坏）。$\r$\n$\r$\n请检查磁盘空间或杀毒软件拦截后重试。$\r$\n（安装过程记在 $TEMP\ferry-install.log）" /SD IDOK
            Pop $6
            Pop $7
            Pop $8
            Pop $9
            Pop $R8
            Pop $R9
            Abort "无法更新 $INSTDIR\ferry.exe"
          ${Else}
            !insertmacro FERRY_LOG "ferry.exe 被占用，已改名为 $7 并复制回原处"
            Goto ferry_pre_check ; 复制回来的通常马上能写
          ${EndIf}
        ${EndIf}
      ${EndIf}
    ${Else}
      !insertmacro FERRY_LOG "复制回来的 ferry.exe 还不能写"
    ${EndIf}
    IntOp $8 $8 + 1
    ${If} $8 < 20
      Sleep 500
      Goto ferry_pre_check
    ${EndIf}
    !insertmacro FERRY_LOG "等了 10 秒还被占用"
    MessageBox MB_OK|MB_ICONEXCLAMATION "$INSTDIR\ferry.exe 正被别的程序占用，无法更新。$\r$\n$\r$\n可能是：编程软件（Claude Code、Cursor、VS Code 等）启动的 ferry mcp，或终端里正在运行的 ferry 命令。关掉它们后点「确定」继续。$\r$\n$\r$\n（安装过程记在 $TEMP\ferry-install.log）" /SD IDOK
    ferry_pre_done:
  ${EndIf}
  Pop $6
  Pop $7
  Pop $8
  Pop $9
  Pop $R8
  Pop $R9
FunctionEnd

!macro NSIS_HOOK_PREINSTALL
  StrCpy $FerryPreVer "${VERSION}"
  StrCpy $FerryPreBin "${MAINBINARYNAME}"
  StrCpy $FerryPreUpdate "$UpdateMode"
  StrCpy $FerryPrePassive "$PassiveMode"
  Call FerryPreInstall
!macroend

;  ferry 命令加入 PATH：第一次安装时问一次，回答记在 HKCU\Software\Ferry 的 PathChoice（yes / no）。
;  升级、重装时卸载旧版本会把它从 PATH 去掉，装好后按记下的回答再加回来，不再问。设置里也可以随时加入、移除。
;  被动（/P）或更新（/UPDATE）模式不弹出模态框，以免卡住安装完成后的自动重启（/R）。
!macro NSIS_HOOK_POSTINSTALL
  Push $R8
  Push $R7
  Push $6
  ${If} ${FileExists} "$INSTDIR\ferry.exe.old-*"
    DetailPrint "正在清理旧版残留文件..."
    Delete "$INSTDIR\ferry.exe.old-*"
  ${EndIf}
  ReadRegStr $R7 HKCU "Software\Ferry" "PathChoice"
  ${If} $R7 == ""
  ${AndIfNot} ${Silent}
  ${AndIf} $PassiveMode <> 1
  ${AndIf} $UpdateMode <> 1
    nsExec::Exec '"$INSTDIR\ferry.exe" path check'
    Pop $R8
    ${If} $R8 == 1
      MessageBox MB_YESNO|MB_ICONQUESTION "把 ferry 命令加入 PATH 吗？$\r$\n$\r$\n加入后在 cmd、PowerShell 和编程软件（Claude Code、Cursor 等）里可以直接输入 ferry。只改当前用户的设置，以后可以在 Ferry 的「设置 → 命令行与 MCP」里移除。" /SD IDNO IDNO ferry_path_no
        StrCpy $R7 "yes"
        Goto ferry_path_done
      ferry_path_no:
        StrCpy $R7 "no"
      ferry_path_done:
      WriteRegStr HKCU "Software\Ferry" "PathChoice" $R7
    ${EndIf}
  ${EndIf}
  ${If} $R7 == "yes"
    DetailPrint "正在同步命令行 PATH 环境变量..."
    nsExec::Exec '"$INSTDIR\ferry.exe" path add'
    Pop $R8
  ${EndIf}
  DetailPrint "Ferry ${VERSION} 安装完成"
  !insertmacro FERRY_LOG "安装 ${VERSION} 完成（PathChoice=$R7）"
  Pop $6
  Pop $R7
  Pop $R8
!macroend

;  安全从 HKCU\Environment\Path 移除 $INSTDIR（保留 PathChoice、保留 REG_EXPAND_SZ/REG_SZ、不截断超长 PATH），
;  仅在卸载确认并通过 CheckIfAppIsRunning 后于 NSIS_HOOK_POSTUNINSTALL 调用，避免用户在运行提示框点取消时提前破坏 PATH。
Function un.FerryRemoveFromUserPath
  Push $R8
  Push $0
  System::Call 'kernel32::SetEnvironmentVariableW(w "FERRY_UNINSTALL_DIR", w "$INSTDIR")'
  nsExec::Exec `"$SYSDIR\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -WindowStyle Hidden -Command "$$t=$$env:FERRY_UNINSTALL_DIR; if (-not $$t) { exit 3 }; $$t=$$t.Trim().Trim([char]34).Trim().TrimEnd('\','/'); if (-not $$t) { exit 3 }; $$k=[Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment',$$true); if (-not $$k) { exit 3 }; try { $$raw=$$k.GetValue('Path',$$null,[Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames); if ($$null -eq $$raw) { exit 3 }; $$kind=$$k.GetValueKind('Path'); $$parts=[string]$$raw -split ';'; $$keep=New-Object System.Collections.Generic.List[string]; $$rm=$$false; foreach ($$p in $$parts) { $$n=$$p.Trim().Trim([char]34).Trim().TrimEnd('\','/'); if ($$n.Equals($$t,[System.StringComparison]::OrdinalIgnoreCase)) { $$rm=$$true } else { [void]$$keep.Add($$p) } }; if ($$rm) { $$k.SetValue('Path',($$keep -join ';'),$$kind); exit 0 } else { exit 3 } } finally { $$k.Close() }"`
  Pop $R8
  System::Call 'kernel32::SetEnvironmentVariableW(w "FERRY_UNINSTALL_DIR", p 0)'
  ${If} $R8 == 0
    System::Call 'user32::SendMessageTimeoutW(p 0xffff, i 0x001A, p 0, w "Environment", i 0x0002, i 3000, *p .r0)'
  ${EndIf}
  Pop $0
  Pop $R8
FunctionEnd

;  注意：Tauri NSIS 模板将 NSIS_HOOK_PREUNINSTALL 放在 CheckIfAppIsRunning 之前；
;  用户若在「Ferry 正在运行」确认框点击取消会在此中止卸载，因此绝不在此处修改用户 PATH，改在 NSIS_HOOK_POSTUNINSTALL 中移除。
!macro NSIS_HOOK_PREUNINSTALL
!macroend

!macro NSIS_HOOK_POSTUNINSTALL
  ${If} $UpdateMode <> 1
    Call un.FerryRemoveFromUserPath
  ${EndIf}
  Delete "$INSTDIR\ferry.exe.old-*"
  ${If} $DeleteAppDataCheckboxState = 1
  ${AndIf} $UpdateMode <> 1
    ${If} ${FileExists} "$INSTDIR\data\*.*"
      MessageBox MB_YESNO|MB_ICONEXCLAMATION|MB_DEFBUTTON2 "将删除 Ferry 的全部数据：$\r$\n$INSTDIR\data$\r$\n$\r$\n包括设置、项目列表、密钥、主机公钥记录、构建日志、JDK 缓存。私钥删除后无法恢复，用它配置的免密登录会失效。$\r$\n（项目的 ferry.yaml 不在这里，不受影响；设置里手动指定的其他存放位置也不会删除。）$\r$\n$\r$\n确定删除吗？" /SD IDNO IDNO ferry_keep_data
        RMDir /r "$INSTDIR\data"
      ferry_keep_data:
    ${EndIf}
    ; 安装目录不可写时（或旧版本）数据在用户目录
    ${If} ${FileExists} "$APPDATA\Ferry\*.*"
      MessageBox MB_YESNO|MB_ICONEXCLAMATION|MB_DEFBUTTON2 "用户目录里还有 Ferry 的数据：$\r$\n$APPDATA\Ferry$\r$\n$\r$\n一并删除吗？" /SD IDNO IDNO ferry_keep_user_data
        RMDir /r "$APPDATA\Ferry"
      ferry_keep_user_data:
    ${EndIf}
  ${EndIf}
  ${If} $UpdateMode <> 1
    ; 非递归删除空安装目录（若保留了 data 等用户数据目录则安全跳过）
    RMDir "$INSTDIR"
  ${EndIf}
!macroend
