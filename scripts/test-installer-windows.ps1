# Windows NSIS 安装包静态与升级冒烟检查脚本。
#
# 安全护栏（默认绝不污染开发机）：
# - 在本机（非 CI 环境）默认仅运行静态配置、NSIS 钩子与二进制 PE/serve 握手校验（等同 -CheckOnly），
#   绝不执行 NSIS setup.exe 以免改写宿主机 HKCU\...\Uninstall 注册表或开始菜单快捷方式。
# - 在 GitHub Actions（$env:CI -eq 'true'）或显式传入 -AllowHostRegistryMutation 时，
#   额外在隔离临时目录执行真实的 NSIS 静默安装 + 占用中 ferry.exe 静默升级（/S /UPDATE /D=...），
#   验证：1) 运行中的 ferry.exe 自动改名为 ferry.exe.old-* 而不阻断升级；
#         2) 安装目录下的 data\settings.json 用户数据完整保留；
#         3) 新装入的 ferry.exe 内嵌 amd64/arm64 双架构 agent 且 ferry serve 协议握手正常。
param(
    [string]$InstallerPath = '',
    [switch]$CheckOnly,
    [switch]$AllowHostRegistryMutation
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$tauriConfPath = Join-Path $root 'desktop\src-tauri\tauri.conf.json'
$hooksPath = Join-Path $root 'desktop\src-tauri\windows\hooks.nsh'
$checks = 0

function Assert-True([bool]$cond, [string]$msg) {
    if (-not $cond) {
        throw "FAIL: $msg"
    }
    $script:checks++
    Write-Host "  PASS: $msg" -ForegroundColor Green
}

function Assert-PEHeader([string]$filePath, [string]$label) {
    Assert-True (Test-Path -LiteralPath $filePath) "$label 存在：$filePath"
    $bytes = [byte[]]::new(2)
    $fs = [IO.File]::OpenRead($filePath)
    try {
        $read = $fs.Read($bytes, 0, 2)
    } finally {
        $fs.Close()
    }
    Assert-True ($read -eq 2 -and $bytes[0] -eq 0x4D -and $bytes[1] -eq 0x5A) "$label 具有合法的 Windows PE (MZ) 文件头"
}

function Test-ValidEmbeddedAgent([object]$agent) {
    return ($null -ne $agent) `
        -and ([string]$agent.sha256 -match '^[0-9a-f]{12,}$') `
        -and (-not [string]::IsNullOrWhiteSpace([string]$agent.size))
}

function Test-FerrySidecar([string]$exePath, [string]$expectedVer) {
    Assert-PEHeader $exePath 'ferry sidecar'
    $isolatedHome = Join-Path ([IO.Path]::GetTempPath()) ('ferry-installer-check-' + [Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Force $isolatedHome | Out-Null
    try {
        $savedHome = $env:FERRY_HOME
        $env:FERRY_HOME = $isolatedHome
        try {
            $savedPref = $ErrorActionPreference
            $ErrorActionPreference = 'Continue'
            try {
                $verLines = @(& $exePath version --json 2>&1)
                $verCode = $LASTEXITCODE
            } finally {
                $ErrorActionPreference = $savedPref
            }
            $verRaw = ($verLines | ForEach-Object { $_.ToString() }) -join "`n"
            Assert-True ($verCode -eq 0) "ferry.exe version --json 正常退出"
            $verObj = $verRaw | ConvertFrom-Json
            Assert-True ($verObj.ok -eq $true) "version --json ok=true"
            if ($expectedVer) {
                $verOk = ($verObj.data.version -eq $expectedVer) -or ($verObj.data.version.StartsWith("$expectedVer+"))
                Assert-True $verOk "ferry.exe 版本号匹配 $expectedVer（实际 $($verObj.data.version)）"
            }
            $archs = @($verObj.data.agents | ForEach-Object { $_.arch })
            Assert-True ($archs -contains 'amd64' -and $archs -contains 'arm64') "内嵌 linux/amd64 与 linux/arm64 双架构 agent"
            foreach ($ag in $verObj.data.agents) {
                Assert-True (Test-ValidEmbeddedAgent $ag) "agent linux/$($ag.arch) 具有有效十六进制 sha256 ($($ag.sha256)) 与非空体积 ($($ag.size))"
            }

            # 验证 ferry serve 常驻 JSON-RPC 握手与优雅退出
            $psi = New-Object System.Diagnostics.ProcessStartInfo
            $psi.FileName = $exePath
            $psi.Arguments = 'serve'
            $psi.RedirectStandardInput = $true
            $psi.RedirectStandardOutput = $true
            $psi.RedirectStandardError = $true
            $psi.UseShellExecute = $false
            $psi.CreateNoWindow = $true
            $psi.EnvironmentVariables['FERRY_HOME'] = $isolatedHome
            $proc = [System.Diagnostics.Process]::Start($psi)
            try {
                $errTask = $proc.StandardError.ReadToEndAsync()
                $lineTask = $proc.StandardOutput.ReadLineAsync()
                if (-not $lineTask.Wait(15000)) {
                    throw "ferry serve 首行握手 15 秒超时"
                }
                $readyLine = $lineTask.GetAwaiter().GetResult()
                Assert-True ($readyLine -match '"ready":true') "ferry serve 首行输出 ready=true 握手消息"
                $proc.StandardInput.WriteLine('{"id":"q1","op":"quit"}')
                $proc.StandardInput.Close()
                Assert-True ($proc.WaitForExit(10000)) "ferry serve 收到 quit 后 10 秒内退出"
                $null = $errTask.Wait(2000)
                Assert-True ($proc.ExitCode -eq 0) "ferry serve 退出码为 0"
            } finally {
                if (-not $proc.HasExited) { $proc.Kill() }
                $proc.Dispose()
            }
        } finally {
            $env:FERRY_HOME = $savedHome
        }
    } finally {
        Remove-Item -LiteralPath $isolatedHome -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Write-Host "==> 1. 校验 tauri.conf.json 与 NSIS hooks.nsh 关键升级与数据保护规则" -ForegroundColor Cyan
$conf = Get-Content -LiteralPath $tauriConfPath -Raw -Encoding UTF8 | ConvertFrom-Json
$expectVersion = [string]$conf.version
Assert-True ($expectVersion -match '^\d+\.\d+\.\d+$') "tauri.conf.json 版本号格式合法 ($expectVersion)"
Assert-True ($conf.bundle.externalBin -contains 'binaries/ferry') "tauri.conf.json 声明 externalBin binaries/ferry"
Assert-True ($conf.bundle.windows.nsis.installMode -eq 'currentUser') "NSIS installMode 为 currentUser"
Assert-True ($conf.bundle.windows.nsis.installerHooks -eq './windows/hooks.nsh') "NSIS installerHooks 挂载 ./windows/hooks.nsh"

$hooksText = Get-Content -LiteralPath $hooksPath -Raw -Encoding UTF8
Assert-True ($hooksText -match 'Function FerryPreInstall') "hooks.nsh 定义 FerryPreInstall 函数"
Assert-True ($hooksText -match 'Rename "\$INSTDIR\\ferry\.exe" "\$INSTDIR\\ferry\.exe\.old-\$9"') "hooks.nsh 包含占用中 ferry.exe 改名为 .old-* 的逻辑"
Assert-True ($hooksText -match '\$\{AndIf\} \$UpdateMode <> 1') "hooks.nsh 在升级模式下保护应用数据目录 data 不被删除"

# B241 回归断言：CopyFiles 失败分支不得回跳 ferry_pre_check 创建 0 字节文件，且 PATH 移除必须在确认卸载后（POSTUNINSTALL）执行
Assert-True ($hooksText -match '(?s)ferry_pre_check:\s*\$\{IfNot\}\s*\$\{FileExists\}\s*"\$INSTDIR\\ferry\.exe"') "hooks.nsh ferry_pre_check 在 FileOpen 前先校验 ferry.exe 存在，避免新建 0 字节空文件"
Assert-True ($hooksText -match '(?s)CopyFiles /SILENT "\$7" "\$INSTDIR\\ferry\.exe".*?Abort "无法更新 \$INSTDIR\\ferry\.exe"') "hooks.nsh CopyFiles 失败分支恢复原文件并中止，绝不落入 FileOpen ... a"
Assert-True ($hooksText -match '(?s)!macro NSIS_HOOK_PREUNINSTALL\s*!macroend') "hooks.nsh NSIS_HOOK_PREUNINSTALL 不再提前移除用户 PATH"
Assert-True ($hooksText -match '(?s)!macro NSIS_HOOK_POSTUNINSTALL.*?Call un\.FerryRemoveFromUserPath') "hooks.nsh 将 PATH 移除延后至卸载确认后的 NSIS_HOOK_POSTUNINSTALL"

# B244 回归自检：未内置占位符必须被严格拒绝，仅合法十六进制摘要与非空体积才通过
Assert-True (-not (Test-ValidEmbeddedAgent ([pscustomobject]@{ arch = 'amd64'; sha256 = '未内置' }))) "未内置 agent 占位符被严格拦截"
Assert-True (-not (Test-ValidEmbeddedAgent ([pscustomobject]@{ arch = 'amd64'; sha256 = 'missing'; size = '4 MB' }))) "missing 占位符被严格拦截"
Assert-True (-not (Test-ValidEmbeddedAgent ([pscustomobject]@{ arch = 'amd64'; sha256 = '0123456789ab'; size = '' }))) "空体积 agent 被严格拦截"
Assert-True (Test-ValidEmbeddedAgent ([pscustomobject]@{ arch = 'amd64'; sha256 = '0123456789ab'; size = '4.2 MB' })) "有效 12 位十六进制 sha256 与非空体积通过校验"

if (-not $InstallerPath) {
    $nsisDir = Join-Path $root 'desktop\src-tauri\target\release\bundle\nsis'
    if (Test-Path -LiteralPath $nsisDir) {
        $found = Get-ChildItem -LiteralPath $nsisDir -Filter '*-setup.exe' | Sort-Object LastWriteTime -Descending | Select-Object -First 1
        if ($found) { $InstallerPath = $found.FullName }
    }
}

if ($InstallerPath) {
    Write-Host "==> 2. 校验 NSIS 安装包产物：$InstallerPath" -ForegroundColor Cyan
    Assert-PEHeader $InstallerPath 'NSIS setup.exe'
    $lenMB = [math]::Round((Get-Item -LiteralPath $InstallerPath).Length / 1MB, 2)
    Assert-True ($lenMB -gt 3) "NSIS 安装包体积合理 (${lenMB} MB > 3 MB)"
}

$sidecarCandidate = Join-Path $root 'desktop\src-tauri\binaries\ferry-x86_64-pc-windows-msvc.exe'
if (Test-Path -LiteralPath $sidecarCandidate) {
    Write-Host "==> 3. 校验已构建的 Windows sidecar 二进制" -ForegroundColor Cyan
    $sidecarExpectVer = if ($env:CI -eq 'true') { $expectVersion } else { '' }
    Test-FerrySidecar $sidecarCandidate $sidecarExpectVer
}

$canMutateRegistry = (-not $CheckOnly) -and (($env:CI -eq 'true') -or $AllowHostRegistryMutation)
if (-not $canMutateRegistry) {
    Write-Host "`n跳过真实执行 NSIS setup.exe（保护开发机 HKCU Uninstall 注册表与开始菜单；在 CI 环境或传 -AllowHostRegistryMutation 时开启全流程安装升级冒烟）。共通过 $checks 项检查。" -ForegroundColor Yellow
    exit 0
}

if (-not $InstallerPath -or -not (Test-Path -LiteralPath $InstallerPath)) {
    throw "CI 模式下必须提供已构建的 NSIS 安装包（未找到 *-setup.exe）"
}

Write-Host "==> 4. 执行 CI 真实 NSIS 静默安装 + 占用中 ferry.exe 热升级 + data 数据保留验证" -ForegroundColor Cyan
$tempInstDir = Join-Path ([IO.Path]::GetTempPath()) ('FerryInstallSmoke-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force $tempInstDir | Out-Null
$lockedProc = $null
try {
    # 首次静默安装（注意 NSIS 要求 /D=... 必须是最后一个参数且不加引号）
    $p1 = Start-Process -FilePath $InstallerPath -ArgumentList "/S /D=$tempInstDir" -Wait -PassThru
    Assert-True ($p1.ExitCode -eq 0) "首次 NSIS 静默安装退出码为 0"

    $installedFerry = Join-Path $tempInstDir 'ferry.exe'
    $installedGui = Join-Path $tempInstDir 'ferry-desktop.exe'
    Assert-PEHeader $installedFerry '安装后的 ferry.exe'
    Assert-PEHeader $installedGui '安装后的 ferry-desktop.exe'

    # 验证首次安装后的 ferry.exe 基本可用
    Test-FerrySidecar $installedFerry $expectVersion

    # 写入用户数据哨兵，验证升级绝不抹除 data 目录
    $dataDir = Join-Path $tempInstDir 'data'
    New-Item -ItemType Directory -Force $dataDir | Out-Null
    $sentinelPath = Join-Path $dataDir 'settings.json'
    $sentinelJson = '{"ui":{"theme":"dark"},"team":{"name":"nsis-upgrade-sentinel"}}'
    [IO.File]::WriteAllText($sentinelPath, $sentinelJson, (New-Object System.Text.UTF8Encoding($false)))

    # 启动一个真实占用 ferry.exe 的后台进程（ferry serve 同步握手 ready=true 并保持 stdin 打开，
    # 复现外部进程长期持有 ferry.exe 句柄时的 NSIS 热升级改名路径）
    $lockPsi = New-Object System.Diagnostics.ProcessStartInfo
    $lockPsi.FileName = $installedFerry
    $lockPsi.Arguments = 'serve'
    $lockPsi.RedirectStandardInput = $true
    $lockPsi.RedirectStandardOutput = $true
    $lockPsi.RedirectStandardError = $true
    $lockPsi.UseShellExecute = $false
    $lockPsi.CreateNoWindow = $true
    $lockPsi.EnvironmentVariables['FERRY_HOME'] = $dataDir
    $lockedProc = [System.Diagnostics.Process]::Start($lockPsi)
    $lockedStdin = $lockedProc.StandardInput
    $lockErrTask = $lockedProc.StandardError.ReadToEndAsync()
    $lockLineTask = $lockedProc.StandardOutput.ReadLineAsync()
    if (-not $lockLineTask.Wait(15000)) {
        throw "FAIL: 占用进程 ferry.exe serve 首行握手 15 秒超时"
    }
    $lockReady = $lockLineTask.GetAwaiter().GetResult()
    if ($lockedProc.HasExited -or -not ($lockReady -match '"ready":true')) {
        $errOut = ''
        try { if ($lockErrTask.Wait(2000)) { $errOut = $lockErrTask.GetAwaiter().GetResult() } } catch {}
        $exitCode = if ($lockedProc.HasExited) { $lockedProc.ExitCode } else { 'running' }
        throw "FAIL: 占用进程 ferry.exe serve 启动失败 (exit=$exitCode ready='$lockReady' stderr='$errOut')"
    }
    Assert-True (-not $lockedProc.HasExited) "模拟外部占用的 ferry.exe serve 正在运行 (PID=$($lockedProc.Id))"

    # 执行静默覆盖升级（/S /UPDATE /D=...）
    $p2 = Start-Process -FilePath $InstallerPath -ArgumentList "/S /UPDATE /D=$tempInstDir" -Wait -PassThru
    Assert-True ($p2.ExitCode -eq 0) "占用状态下 NSIS 静默升级退出码为 0"
    Assert-True (-not $lockedProc.HasExited) "升级期间外部占用的旧 ferry.exe 未被粗暴杀死"

    $oldBins = @(Get-ChildItem -LiteralPath $tempInstDir -Filter 'ferry.exe.old-*')
    if ($oldBins.Count -lt 1) {
        $installLog = Join-Path ([IO.Path]::GetTempPath()) 'ferry-install.log'
        if (Test-Path -LiteralPath $installLog) {
            Write-Host "=== ferry-install.log ===" -ForegroundColor Yellow
            Get-Content -LiteralPath $installLog | ForEach-Object { Write-Host $_ }
        }
    }
    Assert-True ($oldBins.Count -ge 1) "被占用的旧 ferry.exe 已自动改名为 ferry.exe.old-*"
    Assert-PEHeader $installedFerry '升级后新写入的 ferry.exe'
    Assert-True (Test-Path -LiteralPath $sentinelPath) "升级后 data\settings.json 依然存在"
    $afterSentinel = [IO.File]::ReadAllText($sentinelPath, [Text.Encoding]::UTF8)
    Assert-True ($afterSentinel.Contains('nsis-upgrade-sentinel')) "升级后 data\settings.json 用户内容毫发无损"

    # 验证新装入的 ferry.exe 版本、内嵌双架构 agent 与 serve 握手
    Test-FerrySidecar $installedFerry $expectVersion

    # 优雅退出已被改名为 ferry.exe.old-* 的旧进程，确认升级期间它始终健康可响应
    $lockedStdin.WriteLine('{"id":"q2","op":"quit"}')
    $lockedStdin.Close()
    Assert-True ($lockedProc.WaitForExit(10000)) "改名后的旧 ferry.exe 收到 quit 后 10 秒内优雅退出"
    Assert-True ($lockedProc.ExitCode -eq 0) "改名后的旧 ferry.exe 退出码为 0"
} finally {
    if ($lockedProc -and -not $lockedProc.HasExited) {
        $lockedProc.Kill()
        $lockedProc.WaitForExit(3000) | Out-Null
    }
    if ($lockedProc) { $lockedProc.Dispose() }
    Start-Sleep -Milliseconds 300
    Remove-Item -LiteralPath $tempInstDir -Recurse -Force -ErrorAction SilentlyContinue
}

Write-Host "`n全部 $checks 项 Windows 安装包与热升级冒烟检查通过！" -ForegroundColor Green
