# 打 Windows 安装包（NSIS）：可选升版本号，先做检查（go vet、gofmt、go test、界面类型检查），再构建，最后列出安装包。
#   powershell -File scripts\package.ps1                  # 用现在的版本号打包
#   powershell -File scripts\package.ps1 -Bump            # 版本号末位加 1 再打包，逢十进一（0.14.1 -> 0.14.2，0.14.9 -> 0.15.0）
#   powershell -File scripts\package.ps1 -Version 0.13.0  # 指定版本号再打包
#   powershell -File scripts\package.ps1 -Bump -SkipCheck # 跳过检查，直接打包（比如刚检查过）
#   powershell -File scripts\package.ps1 -StrictFmt       # 严格模式：发现未 gofmt 的文件直接报错停止（默认自动执行 gofmt -w）
#   powershell -File scripts\package.ps1 -Open            # 打好后在资源管理器里选中安装包
#   powershell -File scripts\package.ps1 -Ask             # 先问要不要升版本号（双击 scripts\package.cmd 就是这样）
#
# 版本号写在四个文件里：desktop/package.json、desktop/package-lock.json、desktop/src-tauri/tauri.conf.json、
# desktop/src-tauri/Cargo.toml（Cargo.lock 里的也一起改），脚本会一起改。只改文件，不提交。
#
# Go、Rust、Node 不在 PATH 里时，依次到 -GoDir、-CargoDir、-NodeDir 找（默认是这台机器上的安装位置）。
param(
    [string]$Version = '',
    [switch]$Bump,
    [switch]$SkipCheck,
    [switch]$StrictFmt,
    [switch]$Open,
    [switch]$Ask,
    [string]$GoDir = 'E:\go\install\bin',
    [string]$CargoDir = 'E:\rust\cargo\bin',
    [string]$NodeDir = 'E:\node\install'
)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$desktop = Join-Path $root 'desktop'
. (Join-Path $PSScriptRoot 'desktop-version.ps1')

function Step($text) { Write-Host "`n==> $text" -ForegroundColor Cyan }

# ---- 工具：找不到就加上默认目录
function Use-Tool([string]$cmd, [string]$dir) {
    if (Get-Command $cmd -ErrorAction SilentlyContinue) { return }
    if ($dir -and (Test-Path (Join-Path $dir "$cmd.exe"))) {
        $env:PATH = "$dir;$env:PATH"
        return
    }
    throw "找不到 $cmd：请把它加进 PATH，或用参数指定所在目录（-GoDir / -CargoDir / -NodeDir）"
}
Use-Tool 'go' $GoDir
Use-Tool 'cargo' $CargoDir
Use-Tool 'node' $NodeDir
# Rust 装在 <目录>\cargo\bin、<目录>\rustup 这种结构下（如 E:\rust）而没设置环境变量时补上
$rustHome = Split-Path -Parent (Split-Path -Parent (Split-Path -Parent (Get-Command cargo).Source))
if (-not $env:CARGO_HOME -and (Test-Path (Join-Path $rustHome 'cargo'))) { $env:CARGO_HOME = Join-Path $rustHome 'cargo' }
if (-not $env:RUSTUP_HOME -and (Test-Path (Join-Path $rustHome 'rustup'))) { $env:RUSTUP_HOME = Join-Path $rustHome 'rustup' }

# ---- 版本号
$versionFiles = @(Read-DesktopVersionFiles $root -AllowMissingCargoLock)
$current = ($versionFiles | Where-Object File -eq 'desktop/src-tauri/tauri.conf.json').Versions[0]

if ($Bump -and $Version) { throw '-Bump 和 -Version 只能用一个' }
if ($Ask -and -not $Bump -and -not $Version) {
    $next = Next-DesktopVersion $current
    Write-Host "`n现在的版本号是 $current。" -ForegroundColor Cyan
    $a = (Read-Host "升到 $next 再打包？（输入 y 回车 = 升到 $next；也可以直接输入版本号，如 0.13.0；直接回车 = 不改）").Trim()
    if ($a.ToLower() -eq 'y') { $Bump = $true }
    elseif ($a) { $Version = $a }
}
if ($Bump) {
    $Version = Next-DesktopVersion $current
}
if ($Version -and $Version -notmatch '^\d+\.\d+\.\d+$') { throw "版本号格式不对：$Version（应为 x.y.z）" }

# ---- 检查：默认都做，有一项没过就停下，版本号也不改（-SkipCheck 跳过）
if ($SkipCheck) {
    Step '跳过检查（-SkipCheck）'
} else {
    Push-Location $root
    try {
        Step 'gofmt 检查（internal cmd scripts）'
        $bad = @(& gofmt -l internal cmd scripts | Where-Object { $_ })
        if ($bad.Count -gt 0) {
            if ($StrictFmt) {
                throw "这些文件没有 gofmt：`n$($bad -join "`n")"
            }
            Write-Host "发现 $($bad.Count) 个未格式化的 Go 文件，自动执行 gofmt -w：" -ForegroundColor Yellow
            $bad | ForEach-Object { Write-Host "  $_" -ForegroundColor Yellow }
            & gofmt -w @bad
            if ($LASTEXITCODE) { throw 'gofmt -w 执行失败' }
            $stillBad = @(& gofmt -l internal cmd scripts | Where-Object { $_ })
            if ($stillBad.Count -gt 0) {
                throw "自动 gofmt 后仍有未格式化文件：`n$($stillBad -join "`n")"
            }
            Write-Host '已自动完成 gofmt 格式化，继续检查。' -ForegroundColor Green
        }
        Step 'go vet ./...'
        & go vet ./...
        if ($LASTEXITCODE) { throw 'go vet 没通过' }
        Step 'go test ./...'
        $testLines = [System.Collections.Generic.List[string]]::new()
        $prevEap = $ErrorActionPreference
        $ErrorActionPreference = 'Continue'
        try {
            & go test ./... 2>&1 | ForEach-Object {
                $line = $_.ToString()
                $testLines.Add($line)
                Write-Host $line
            }
            $testExit = $LASTEXITCODE
        } finally {
            $ErrorActionPreference = $prevEap
        }
        if ($testExit) {
            $failSummary = @($testLines | Where-Object { $_ -match '^--- FAIL:|^FAIL\s+\S+|\.go:\d+:' })
            if ($failSummary.Count -gt 0) {
                Write-Host "`n失败用例汇总：" -ForegroundColor Red
                $failSummary | Select-Object -Last 30 | ForEach-Object { Write-Host "  $_" -ForegroundColor Red }
            }
            throw 'go test 没通过'
        }
    } finally { Pop-Location }
    Push-Location $desktop
    try {
        Step '界面类型检查（vue-tsc）'
        & npx vue-tsc --noEmit -p .
        if ($LASTEXITCODE) { throw '类型检查没通过' }
    } finally { Pop-Location }
}

if ($Version) {
    Step "同步版本号到 $Version"
    Write-DesktopVersions $versionFiles $Version
    $current = $Version
} else {
    Step "版本号 $current（不改）"
}

# ---- 构建安装包（会先构建内置的 ferry 和 agent，再构建界面和 Rust，最后用 NSIS 打包）
Step '构建安装包（几分钟）'
$started = Get-Date
Push-Location $desktop
try {
    & npx tauri build
    if ($LASTEXITCODE) { throw '构建失败，看上面的输出' }
} finally { Pop-Location }

$setup = Join-Path $desktop "src-tauri\target\release\bundle\nsis\Ferry_${current}_x64-setup.exe"
if (-not (Test-Path $setup)) { throw "构建完成，但没找到安装包：$setup" }
$size = (Get-Item $setup).Length / 1MB
$mins = ((Get-Date) - $started).TotalMinutes
Write-Host ("`n安装包  {0}`n大小    {1:N1} MB，用时 {2:N1} 分钟" -f $setup, $size, $mins) -ForegroundColor Green
if ($Open) { & explorer.exe "/select,`"$setup`"" }
