# 在 GitHub 上发布当前 main。已有发布之后新增了提交时，会在确认后同步递增版本号。
# GitHub 上的「发布」工作流（.github/workflows/release.yml）随后构建 Windows、macOS、Linux 的安装包，建好 Release。
#   双击 scripts\release.cmd
#   powershell -File scripts\release.ps1            # 和双击一样，先选是否运行全量 E2E，再确认发布
#   powershell -File scripts\release.ps1 -DryRun    # 预览版本与提交，不写版本文件、不推送
#   powershell -File scripts\release.ps1 -Yes       # 不问，直接发布
#   powershell -File scripts\release.ps1 -Yes -SkipE2E  # 自动发布，跳过 GitHub 全量 E2E
#   powershell -File scripts\release.ps1 -Yes -NoOpen  # 自动发布，不打开浏览器
#   powershell -File scripts\release.ps1 -SkipCICheck  # 跳过发版前的 GitHub 三平台门禁（test.yml）状态核验
#
# 发布前要求在 main 分支、工作区干净、本地包含远程 main 的全部提交，且默认核验 GitHub 三平台 CI 门禁已通过。
param(
    [switch]$DryRun,
    [switch]$Yes,
    [switch]$NoOpen,
    [switch]$SkipE2E,
    [switch]$SkipCICheck
)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root
. (Join-Path $PSScriptRoot 'desktop-version.ps1')

function Step($text) { Write-Host "`n==> $text" -ForegroundColor Cyan }
function Fail($text) { Write-Host "`n✗ $text" -ForegroundColor Red; exit 1 }

# 每个 git 查询都检查退出码，避免把网络失败误认为标签不存在。
# Windows PowerShell 5.1 会把原生命令的 stderr 当作错误记录，先收集再按退出码判断。
function Invoke-Git([string[]]$GitArgs) {
    $savedPreference = $ErrorActionPreference
    $savedEncoding = [Console]::OutputEncoding
    $ErrorActionPreference = 'Continue'
    try {
        # PowerShell 5.1 按 Console.OutputEncoding 解码外部程序；与 Git 的 UTF-8 输出保持一致。
        [Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false)
        $output = @(& git -c i18n.logOutputEncoding=utf-8 @GitArgs 2>&1)
        $code = $LASTEXITCODE
    } finally {
        [Console]::OutputEncoding = $savedEncoding
        $ErrorActionPreference = $savedPreference
    }
    if ($code -ne 0) { throw "git $($GitArgs -join ' ') 失败（退出码 $code）：`n$($output -join "`n")" }
    $output | ForEach-Object { $_.ToString() }
}

# 连 GitHub 偶尔失败（网络）：最多试 3 次
function Git-Retry([string]$what) {
    for ($i = 1; $i -le 3; $i++) {
        try {
            Invoke-Git -GitArgs $args | ForEach-Object { Write-Host $_ }
            return
        } catch {
            Write-Host $_.Exception.Message -ForegroundColor Yellow
        }
        if ($i -lt 3) {
            Write-Host "  $what 失败，5 秒后重试（第 $($i + 1) 次）" -ForegroundColor Yellow
            Start-Sleep -Seconds 5
        }
    }
    Fail "$what 失败：检查网络、代理，能打开 github.com 后再试"
}

function Ask([string]$question) {
    if ($Yes) { return $true }
    $a = Read-Host "$question（输入 y 回车确认，直接回车取消）"
    return $a.Trim().ToLower() -eq 'y'
}

function Test-LocalInsteadOfRemote([string]$RemoteUrl) {
    $saved = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $lines = @(& git config --local --get-regexp '^url\..*\.insteadOf$' 2>$null)
        $code = $LASTEXITCODE
    } finally { $ErrorActionPreference = $saved }
    if ($code -ne 0) { return $false }
    foreach ($line in $lines) {
        if ($line -match '^url\.(.+)\.insteadof\s+(.+)$') {
            $target = $Matches[1].Trim()
            $prefix = $Matches[2].Trim()
            if ($RemoteUrl.StartsWith($prefix) -and $target -notmatch '^(https?|ssh)://' -and $target -notmatch '^git@') {
                return $true
            }
        }
    }
    return $false
}

function Test-GitAncestor([string]$Older, [string]$Newer) {
    if (-not $Older -or -not $Newer) { return $false }
    $saved = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        & git merge-base --is-ancestor $Older $Newer 2>$null | Out-Null
        return $LASTEXITCODE -eq 0
    } finally { $ErrorActionPreference = $saved }
}

function Get-GitHubToken {
    if ($env:GITHUB_TOKEN) { return $env:GITHUB_TOKEN.Trim() }
    if ($env:GH_TOKEN) { return $env:GH_TOKEN.Trim() }
    # 非交互式复用本机 Git 凭据管理器中已登录的 github.com 凭据（额度从 60/h 提升到 5000/h，绝不弹窗）
    try {
        $psi = New-Object System.Diagnostics.ProcessStartInfo
        $psi.FileName = 'git'
        $psi.Arguments = '-c credential.interactive=never credential fill'
        $psi.UseShellExecute = $false
        $psi.RedirectStandardInput = $true
        $psi.RedirectStandardOutput = $true
        $psi.RedirectStandardError = $true
        $psi.EnvironmentVariables['GIT_TERMINAL_PROMPT'] = '0'
        $psi.EnvironmentVariables['GCM_INTERACTIVE'] = 'never'
        $proc = [System.Diagnostics.Process]::Start($psi)
        if (-not $proc) { return '' }
        try {
            $proc.StandardInput.Write("protocol=https`nhost=github.com`n`n")
            $proc.StandardInput.Close()
            $errTask = $proc.StandardError.ReadToEndAsync()
            $outTask = $proc.StandardOutput.ReadToEndAsync()
            if (-not $proc.WaitForExit(5000)) {
                try { $proc.Kill() } catch {}
                return ''
            }
            if ($proc.ExitCode -ne 0) { return '' }
            $outText = $outTask.GetAwaiter().GetResult()
            $null = $errTask.Wait(1000)
            foreach ($line in ($outText -split "`r?`n")) {
                if ($line -like 'password=*') {
                    return $line.Substring(9).Trim()
                }
            }
        } finally {
            $proc.Dispose()
        }
    } catch {}
    # 若使用 SSH remote 未缓存 HTTPS 凭据，尝试非交互读取 gh CLI 令牌
    if (Get-Command gh -ErrorAction SilentlyContinue) {
        try {
            $ghPsi = New-Object System.Diagnostics.ProcessStartInfo
            $ghPsi.FileName = 'gh'
            $ghPsi.Arguments = 'auth token'
            $ghPsi.UseShellExecute = $false
            $ghPsi.RedirectStandardOutput = $true
            $ghPsi.RedirectStandardError = $true
            $ghProc = [System.Diagnostics.Process]::Start($ghPsi)
            if ($ghProc) {
                try {
                    $ghErr = $ghProc.StandardError.ReadToEndAsync()
                    $ghOut = $ghProc.StandardOutput.ReadToEndAsync()
                    if ($ghProc.WaitForExit(3000) -and $ghProc.ExitCode -eq 0) {
                        $tok = $ghOut.GetAwaiter().GetResult().Trim()
                        $null = $ghErr.Wait(500)
                        if ($tok) { return $tok }
                    } elseif (-not $ghProc.HasExited) {
                        try { $ghProc.Kill() } catch {}
                    }
                } finally {
                    $ghProc.Dispose()
                }
            }
        } catch {}
    }
    return ''
}

function Assert-MainCIGreen([string]$Repo, [string]$RemoteUrl, [string]$Head, [int]$Ahead) {
    if ($SkipCICheck) {
        Write-Host "`n已按 -SkipCICheck 跳过 GitHub 三平台门禁（test.yml）状态核验。" -ForegroundColor Yellow
        return
    }
    $mockJson = $env:FERRY_RELEASE_TEST_CI_JSON
    if (-not $mockJson -and (Test-LocalInsteadOfRemote $RemoteUrl)) {
        return
    }
    if ($Ahead -gt 0) {
        Write-Host "`n⚠ 本地有 $Ahead 个提交尚未推送到 origin/main，GitHub 三平台门禁（Linux / macOS / Windows）尚未在最新提交上运行。" -ForegroundColor Yellow
        Write-Host "  建议先 git push origin main 并等待「Go 与桌面端门禁测试」全绿后再发版，避免浪费版本号与标签。" -ForegroundColor Yellow
        return
    }
    $codeSha = @(Invoke-Git -GitArgs @('log', '-n', '1', '--format=%H', $Head, '--', '*.go', 'go.mod', 'go.sum', 'desktop', 'scripts', 'test/e2e', '.github/workflows/test.yml') | Where-Object { $_ -and $_.Trim() }) | Select-Object -First 1
    if ($codeSha) { $codeSha = $codeSha.Trim() }
    if (-not $codeSha) { $codeSha = $Head }

    Step '核验 GitHub 三平台门禁（Go 与桌面端门禁测试）状态'
    $resp = $null
    try {
        if ($mockJson) {
            if ($mockJson -eq '__ERROR__') { throw 'Simulated GitHub API error (403 rate limit)' }
            $resp = $mockJson | ConvertFrom-Json
        } else {
            [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
            $baseHeaders = @{
                'User-Agent' = 'ferry-release-script'
                'Accept'     = 'application/vnd.github+json'
            }
            $uri = "https://api.github.com/repos/$Repo/actions/workflows/test.yml/runs?branch=main&per_page=10"
            $token = Get-GitHubToken
            if ($token) {
                $authHeaders = $baseHeaders.Clone()
                $authHeaders['Authorization'] = "Bearer $token"
                try {
                    $resp = Invoke-RestMethod -Uri $uri -Headers $authHeaders -TimeoutSec 10
                } catch {
                    # 若本机存储凭据过期或权限受限，回退匿名查询一次（公开仓库可用）
                    $resp = Invoke-RestMethod -Uri $uri -Headers $baseHeaders -TimeoutSec 10
                }
            } else {
                $resp = Invoke-RestMethod -Uri $uri -Headers $baseHeaders -TimeoutSec 10
            }
        }
    } catch {
        Write-Host "⚠ 无法查询 GitHub 三平台门禁状态（$($_.Exception.Message)），请自行确认 Actions 已全绿：https://github.com/$Repo/actions/workflows/test.yml" -ForegroundColor Yellow
        return
    }

    $match = $null
    foreach ($run in @($resp.workflow_runs)) {
        $sha = [string]$run.head_sha
        if (-not $sha) { continue }
        if ($sha -eq $Head -or ((Test-GitAncestor $codeSha $sha) -and (Test-GitAncestor $sha $Head))) {
            $match = $run
            break
        }
    }
    if (-not $match) {
        $shortCode = $codeSha.Substring(0, [Math]::Min(7, $codeSha.Length))
        Write-Host "⚠ GitHub 上尚未找到覆盖最新代码提交（$shortCode）的「Go 与桌面端门禁测试」记录，请先确认 Actions 门禁已通过：https://github.com/$Repo/actions/workflows/test.yml" -ForegroundColor Yellow
        return
    }
    $runUrl = if ($match.html_url) { $match.html_url } else { "https://github.com/$Repo/actions/workflows/test.yml" }
    if ($match.status -ne 'completed') {
        Fail "GitHub 三平台门禁（Go 与桌面端门禁测试）仍在运行中（状态：$($match.status)）：$runUrl`n请等待 Linux / macOS / Windows 门禁全绿后再发版；如确需绕过可传 -SkipCICheck"
    }
    if ($match.conclusion -ne 'success') {
        Fail "GitHub 三平台门禁（Go 与桌面端门禁测试）未通过（结果：$($match.conclusion)）：$runUrl`n请先修复 Linux / macOS / Windows 失败项再发版，避免浪费版本号与标签；如确需绕过可传 -SkipCICheck"
    }
    $shortRun = ([string]$match.head_sha).Substring(0, [Math]::Min(7, ([string]$match.head_sha).Length))
    Write-Host "✓ GitHub 三平台门禁（Go 与桌面端门禁测试）已通过（提交 $shortRun）" -ForegroundColor Green
}

if (-not (Get-Command git -ErrorAction SilentlyContinue)) { Fail '找不到 git：请先安装 Git，并加进 PATH' }

# ---- 版本号和仓库
$versionFiles = @(Read-DesktopVersionFiles $root)
$current = $versionFiles[0].Versions[0]
$versionPattern = '(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)'
if ($current -notmatch "^$versionPattern$") { Fail "正式版版本号应为 x.y.z：$current" }
foreach ($entry in $versionFiles) {
    foreach ($recorded in $entry.Versions) {
        if ($recorded -ne $current) { Fail "$($entry.File) 的版本号（$recorded）与 package.json（$current）不一致：请先用 package.ps1 同步版本号并提交" }
    }
}
$remote = (Invoke-Git -GitArgs @('remote', 'get-url', 'origin')).Trim()
$repo = ([regex]'github\.com[:/](.+?)(\.git)?$').Match($remote).Groups[1].Value
if (-not $repo) { Fail "origin 不是 GitHub 仓库：$remote" }

# ---- 分支、本地修改
$branch = (Invoke-Git -GitArgs @('rev-parse', '--abbrev-ref', 'HEAD')).Trim()
if ($branch -ne 'main') { Fail "现在在 $branch 分支：请切到 main 再发布" }
$dirty = @(Invoke-Git -GitArgs @('status', '--porcelain', '--untracked-files=no'))
if ($dirty) { Fail "有还没提交的修改，先提交（发布的是已提交的代码）：`n$($dirty -join "`n")" }
$untracked = @(Invoke-Git -GitArgs @('ls-files', '--others', '--exclude-standard') | Where-Object { $_ -notlike '.claude/*' -and $_ -notlike '.agents/*' })
if ($untracked) { Fail "有尚未加入提交的文件：`n$($untracked -join "`n")`n请提交需要发布的文件，或将本地文件加入忽略规则" }

# ---- 和 GitHub 上的比较
Step '读取 GitHub 上的分支和标签'
Git-Retry '读取 GitHub' fetch origin main --tags --quiet
$counts = (Invoke-Git -GitArgs @('rev-list', '--left-right', '--count', 'origin/main...HEAD')).Trim() -split '\s+'
$behind, $ahead = [int]$counts[0], [int]$counts[1]
if ($behind -gt 0) { Fail "GitHub 上的 main 有 $behind 个本地没有的提交：先 git pull 合并，再发布" }

$head = (Invoke-Git -GitArgs @('rev-parse', 'HEAD')).Trim()
$releaseTags = @{}
foreach ($line in @(Invoke-Git -GitArgs @('ls-remote', '--tags', 'origin', 'refs/tags/v*'))) {
    if ($line -match "^(?<oid>[0-9a-f]{40,64})\s+refs/tags/(?<tag>v$versionPattern)(?<peeled>\^\{\})?$") {
        # 轻量标签直接指向提交，附注标签使用剥离后的提交。
        if ($Matches['peeled'] -or -not $releaseTags.ContainsKey($Matches['tag'])) {
            $releaseTags[$Matches['tag']] = $Matches['oid']
        }
    }
}
$tag = "v$current"
if ($releaseTags[$tag] -eq $head) {
    Write-Host "`nGitHub 上已有标签 $tag，不再重复推送。请到 Actions 查看构建结果；构建失败时重新运行该工作流。" -ForegroundColor Yellow
    Write-Host "构建页面：https://github.com/$repo/actions/workflows/release.yml"
    Write-Host "Release 页面：https://github.com/$repo/releases/tag/$tag"
    exit 0
}
$version = $current
$latest = $releaseTags.Keys | Sort-Object { [version]($_.Substring(1)) } -Descending | Select-Object -First 1
if ($latest -and [version]$current -le [version]($latest.Substring(1))) {
    $latestHead = $releaseTags[$latest]
    if ($latestHead -eq $head) { Fail "当前提交已有发布标签 $latest，但文件里的版本号是 $current：请检查版本号" }
    $outside = (Invoke-Git -GitArgs @('rev-list', '--count', "$head..$latestHead")).Trim()
    if ($outside -ne '0') { Fail "当前 main 未包含已发布的 $latest：请先同步发布历史" }
    $version = Next-DesktopVersion ($latest.Substring(1))
    $tag = "v$version"
}
$bump = $version -ne $current
Step "要发布 Ferry $version（标签 $tag，仓库 $repo）"
if ($bump) { Write-Host "版本号将从 $current 自动更新到 $version，并提交到 main。" }
$localTag = Invoke-Git -GitArgs @('tag', '--list', $tag)
if ($localTag) {
    $tagCommit = (Invoke-Git -GitArgs @('rev-list', '-n', '1', $tag)).Trim()
    if ($bump -or $tagCommit -ne $head) { Fail "本地标签 $tag 指向另一份发布内容：请先检查该标签" }
}

# ---- 要发布的内容
# 仅从正式版祖先标签（vX.Y.Z）计算上一次正式发布，排除 -rc.* 等预发布标签
$prev = @(
    Invoke-Git -GitArgs @('tag', '--merged', 'HEAD', '--list', 'v*') |
        Where-Object { $_ -and $_ -ne $tag -and $_ -match "^v$versionPattern$" } |
        Sort-Object { [version]($_.Substring(1)) } -Descending |
        Select-Object -First 1
)[0]
$log = if ($prev) { @(Invoke-Git -GitArgs @('log', '--oneline', "$prev..HEAD")) } else { @(Invoke-Git -GitArgs @('log', '--oneline', '-20')) }
if ($prev -and -not $log) { Fail "当前提交就是上次发布的 $prev：没有新的提交，不用再发布" }
Write-Host ''
Write-Host ("提交：{0}" -f (Invoke-Git -GitArgs @('log', '-1', '--format=%h %s')))
if ($prev) { Write-Host "上次发布：$prev，之后有 $(@($log).Count) 个提交：" } else { Write-Host '最近的提交：' }
$log | Select-Object -First 30 | ForEach-Object { Write-Host "  $_" }
if (@($log).Count -gt 30) { Write-Host "  ……" }
if ($ahead -gt 0) { Write-Host "`n本地有 $ahead 个提交还没推送到 GitHub，发布时会将 main 和标签一起推送。" -ForegroundColor Yellow }
Assert-MainCIGreen -Repo $repo -RemoteUrl $remote -Head $head -Ahead $ahead

$skipReleaseE2E = [bool]$SkipE2E
if ($localTag) {
    $tagDetails = (Invoke-Git -GitArgs @('for-each-ref', '--format=%(objecttype) %(trailers:key=Ferry-Release-E2E,valueonly,unfold)', "refs/tags/$tag")) -join "`n"
    $skipReleaseE2E = $tagDetails.Trim() -ceq 'tag skip'
    if ($SkipE2E -and -not $skipReleaseE2E) { Fail "本地标签 $tag 已选择运行全量 E2E，请去掉 -SkipE2E 后重试" }
    Write-Host "沿用本地标签 $tag 的 E2E 选择。"
} elseif (-not $DryRun -and -not $Yes -and -not $SkipE2E) {
    do {
        $answer = (Read-Host '运行 GitHub 全量 E2E 发版门禁？（y 运行，n 跳过，直接回车运行）').Trim()
    } until ($answer -in '', 'y', 'n')
    $skipReleaseE2E = $answer -eq 'n'
}
if ($skipReleaseE2E) { Write-Host 'GitHub 全量 E2E 发版门禁：跳过' }
else { Write-Host 'GitHub 全量 E2E 发版门禁：运行' }

if ($DryRun) {
    Write-Host "`n（只检查：-DryRun，未修改版本文件、未提交、未推送）" -ForegroundColor Green
    exit 0
}
if (-not (Ask "`n发布 Ferry $version 到 GitHub？")) {
    Write-Host '已取消'
    exit 0
}
if ((Invoke-Git -GitArgs @('rev-parse', '--abbrev-ref', 'HEAD')).Trim() -ne $branch -or
    (Invoke-Git -GitArgs @('rev-parse', 'HEAD')).Trim() -ne $head) {
    Fail '确认前后当前分支或提交发生了变化，请检查后重试'
}

# ---- 提交版本号、打标签、推送
if ($bump) {
    Step "提交版本号 $version"
    try {
        Write-DesktopVersions $versionFiles $version
        foreach ($entry in @(Read-DesktopVersionFiles $root)) {
            if ($entry.Versions | Where-Object { $_ -ne $version }) { throw "$($entry.File) 的版本号没有同步到 $version" }
        }
        $paths = @($versionFiles | ForEach-Object { $_.File })
        Invoke-Git -GitArgs (@('commit', '--only', '-m', "发布 Ferry $version", '--') + $paths)
    } catch {
        $reason = $_.Exception.Message
        if ((Invoke-Git -GitArgs @('rev-parse', 'HEAD')).Trim() -eq $head) {
            Write-DesktopVersions $versionFiles $version -Restore
        }
        Fail "无法提交版本号 $version：$reason"
    }
    $head = (Invoke-Git -GitArgs @('rev-parse', 'HEAD')).Trim()
}
if (-not $localTag) {
    Step "打标签 $tag"
    $tagArgs = @('tag', '-a', $tag, $head, '-m', "Ferry $version")
    if ($skipReleaseE2E) { $tagArgs += @('-m', 'Ferry-Release-E2E: skip') }
    Invoke-Git -GitArgs $tagArgs
}
Step "推送 main 和标签 $tag"
Git-Retry '推送发布' push --atomic --no-follow-tags --quiet origin "${head}:refs/heads/main" "refs/tags/${tag}:refs/tags/$tag"

$actions = "https://github.com/$repo/actions/workflows/release.yml"
Write-Host "`n已推送 $tag。GitHub 将构建各平台安装包，全部成功后建立 Release。" -ForegroundColor Green
Write-Host "进度：$actions"
Write-Host "做完后在：https://github.com/$repo/releases/tag/$tag"
if (-not $NoOpen) { Start-Process $actions }
