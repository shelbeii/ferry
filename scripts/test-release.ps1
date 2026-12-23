# Release script integration checks against disposable local Git repositories; nothing is sent to GitHub.
# Run: powershell -NoProfile -ExecutionPolicy Bypass -File scripts\test-release.ps1
$ErrorActionPreference = 'Stop'
$releaseScript = Join-Path $PSScriptRoot 'release.ps1'
$shell = (Get-Process -Id $PID).Path
$realGit = (Get-Command git -CommandType Application | Select-Object -First 1).Source.Replace("'", "''")
$tempParent = [IO.Path]::GetFullPath([IO.Path]::GetTempPath()).TrimEnd('\', '/')
$testRoot = Join-Path $tempParent ('ferry-release-tests-' + [Guid]::NewGuid().ToString('N'))
$utf8 = New-Object System.Text.UTF8Encoding($false)
$checks = 0
$unicodeSubject = 'Release ' + (-join ([char[]]@(0x4e2d, 0x6587, 0x53d1, 0x5e03))) + ' ' + [char]::ConvertFromUtf32(0x1f6a2)

function Write-TestFile([string]$path, [string]$content) {
    New-Item -ItemType Directory -Force (Split-Path -Parent $path) | Out-Null
    [IO.File]::WriteAllText($path, $content, $utf8)
}

function Test-Git([string[]]$GitArgs) {
    $savedPreference = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $output = @(& git @GitArgs 2>&1)
        $code = $LASTEXITCODE
    } finally { $ErrorActionPreference = $savedPreference }
    if ($code -ne 0) { throw "Git test setup failed: git $($GitArgs -join ' ')`n$($output -join "`n")" }
    $output | ForEach-Object { $_.ToString() }
}

function Assert([bool]$condition, [string]$message) {
    if (-not $condition) { throw $message }
    $script:checks++
    Write-Host "PASS: $message"
}

function New-Fixture([string]$name) {
    $base = Join-Path $testRoot $name
    $repo = Join-Path $base 'repo'
    $bare = Join-Path $base 'remote.git'
    New-Item -ItemType Directory -Force $repo | Out-Null
    Test-Git -GitArgs @('init', '--bare', '--initial-branch=main', $bare) | Out-Null
    Test-Git -GitArgs @('init', '--initial-branch=main', $repo) | Out-Null
    Test-Git -GitArgs @('-C', $repo, 'config', 'user.name', 'Release Test') | Out-Null
    Test-Git -GitArgs @('-C', $repo, 'config', 'user.email', 'release-test@example.invalid') | Out-Null
    $remote = 'https://github.com/ferry-release-tests/ferry.git'
    # Repository-local URL rewriting keeps all fetches/pushes inside the fixture.
    Test-Git -GitArgs @('-C', $repo, 'config', ('url.' + $bare.Replace('\', '/') + '.insteadOf'), $remote) | Out-Null
    Test-Git -GitArgs @('-C', $repo, 'remote', 'add', 'origin', $remote) | Out-Null
    $fixtureScript = Join-Path $repo 'scripts\release.ps1'
    New-Item -ItemType Directory -Force (Split-Path -Parent $fixtureScript) | Out-Null
    Copy-Item -LiteralPath $releaseScript -Destination $fixtureScript
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'desktop-version.ps1') -Destination (Join-Path $repo 'scripts\desktop-version.ps1')
    # get-url expands insteadOf, so emulate only its displayed URL; all real Git I/O stays local.
    $bootstrap = @'
param([switch]$DryRun, [switch]$Yes, [switch]$NoOpen, [switch]$SkipE2E, [switch]$SkipCICheck)
if ($env:FERRY_RELEASE_TEST_ANSWERS) {
    $answers = [System.Collections.Generic.Queue[string]]::new([string[]]($env:FERRY_RELEASE_TEST_ANSWERS -split ','))
    function Read-Host([string]$Prompt) { return $answers.Dequeue() }
}
function git {
    $queryArgs = $args
    if ($args.Count -ge 3 -and $args[0] -eq '-c' -and $args[1] -eq 'i18n.logOutputEncoding=utf-8') {
        $queryArgs = $args[2..($args.Count - 1)]
    }
    if (($queryArgs -join ' ') -eq 'remote get-url origin') {
        $global:LASTEXITCODE = 0
        return 'https://github.com/ferry-release-tests/ferry.git'
    }
    if ($env:FERRY_RELEASE_TEST_FAIL_QUERY -and $queryArgs[0] -eq $env:FERRY_RELEASE_TEST_FAIL_QUERY) {
        $global:LASTEXITCODE = 128
        return 'Simulated remote query failure'
    }
    & '__GIT__' @args
    $global:LASTEXITCODE = $LASTEXITCODE
}
& (Join-Path $PSScriptRoot 'release.ps1') @PSBoundParameters
exit $LASTEXITCODE
'@
    $runner = Join-Path $repo 'scripts\run-test-release.ps1'
    Write-TestFile $runner $bootstrap.Replace('__GIT__', $realGit)
    Write-TestFile (Join-Path $repo 'desktop\package.json') '{"version":"1.2.3"}'
    Write-TestFile (Join-Path $repo 'desktop\package-lock.json') '{"version":"1.2.3","packages":{"":{"version":"1.2.3"},"node_modules/example":{"version":"1.2.3"}}}'
    Write-TestFile (Join-Path $repo 'desktop\src-tauri\tauri.conf.json') '{"version":"1.2.3"}'
    Write-TestFile (Join-Path $repo 'desktop\src-tauri\Cargo.toml') "[package]`nname = `"ferry-desktop`"`nversion = `"1.2.3`"`n"
    Write-TestFile (Join-Path $repo 'desktop\src-tauri\Cargo.lock') "[[package]]`nname = `"ferry-desktop`"`nversion = `"1.2.3`"`n"
    Test-Git -GitArgs @('-C', $repo, 'add', '.') | Out-Null
    Test-Git -GitArgs @('-C', $repo, 'commit', '-m', 'Initial release fixture') | Out-Null
    Test-Git -GitArgs @('-C', $repo, 'tag', 'v1.2.2') | Out-Null
    Write-TestFile (Join-Path $repo 'README.md') 'New release content'
    Test-Git -GitArgs @('-C', $repo, 'add', 'README.md') | Out-Null
    $message = Join-Path $repo '.git\test-commit-message'
    Write-TestFile $message $unicodeSubject
    Test-Git -GitArgs @('-C', $repo, 'commit', '-F', $message) | Out-Null
    Test-Git -GitArgs @('-C', $repo, 'push', '-u', 'origin', 'main', '--tags') | Out-Null
    return @{ Repo = $repo; Bare = $bare; Script = $runner }
}

function Run-Release($fixture, [string[]]$ScriptArgs, [int]$want, [switch]$Capture) {
    $savedPreference = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $output = @(& $shell -NoProfile -ExecutionPolicy Bypass -File $fixture.Script @ScriptArgs 2>&1)
        $code = $LASTEXITCODE
    } finally { $ErrorActionPreference = $savedPreference }
    if ($code -ne $want) { throw "Release returned $code, expected $want`n$($output -join "`n")" }
    if ($Capture) { return $output -join "`n" }
}

function Publish-Previous($fixture, [string]$tag) {
    Test-Git -GitArgs @('-C', $fixture.Repo, 'tag', '-a', $tag, 'HEAD~1', '-m', 'Previous release') | Out-Null
    Test-Git -GitArgs @('-C', $fixture.Repo, 'push', 'origin', "refs/tags/$tag") | Out-Null
}

try {
    $f = New-Fixture 'normal'
    # Load the real Git reader without executing the release flow, and exercise legacy console decoding.
    $tokens, $parseErrors = $null, $null
    $ast = [System.Management.Automation.Language.Parser]::ParseFile($releaseScript, [ref]$tokens, [ref]$parseErrors)
    $helper = $ast.Find({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq 'Invoke-Git' }, $true)
    . ([scriptblock]::Create($helper.Extent.Text))
    $savedEncoding = [Console]::OutputEncoding
    Push-Location $f.Repo
    try {
        [Console]::OutputEncoding = [Text.Encoding]::GetEncoding(936)
        $subject = Invoke-Git -GitArgs @('log', '-1', '--format=%s')
        Assert ($subject -ceq $unicodeSubject) 'Chinese and emoji commit messages survive a GBK console'
        $subjects = @(Invoke-Git -GitArgs @('log', '-2', '--format=%s'))
        Assert ($subjects.Count -eq 2 -and $subjects[0] -ceq $unicodeSubject -and $subjects[1] -eq 'Initial release fixture') 'Git commit lines remain separate after decoding'
        Assert ([Console]::OutputEncoding.CodePage -eq 936) 'Git reading restores the original console encoding'
        Test-Git -GitArgs @('config', 'i18n.logOutputEncoding', 'GB18030') | Out-Null
        $subject = Invoke-Git -GitArgs @('log', '-1', '--format=%s')
        Assert ($subject -ceq $unicodeSubject) 'Commit messages are UTF-8 even with legacy Git log output settings'
        Assert ((Test-Git -GitArgs @('config', '--get', 'i18n.logOutputEncoding')) -eq 'GB18030') 'Git reading leaves repository encoding settings unchanged'
        Test-Git -GitArgs @('config', '--unset', 'i18n.logOutputEncoding') | Out-Null
    } finally {
        [Console]::OutputEncoding = $savedEncoding
        Pop-Location
    }
    Run-Release $f @('-DryRun') 0
    Assert (-not (Test-Git -GitArgs @('-C', $f.Repo, 'tag', '--list', 'v1.2.3'))) 'DryRun does not create a local tag'
    Assert (-not (Test-Git -GitArgs @('-C', $f.Repo, 'ls-remote', '--tags', 'origin', 'refs/tags/v1.2.3'))) 'DryRun does not push a tag'

    Write-TestFile (Join-Path $f.Repo '.claude\local.txt') 'Local tool state'
    Write-TestFile (Join-Path $f.Repo '.agents\hooks.json') '{}'
    Run-Release $f @('-DryRun') 0
    Assert $true 'Local .claude and .agents files do not block release'
    Write-TestFile (Join-Path $f.Repo 'new.go') 'package main'
    Run-Release $f @('-DryRun') 1
    Remove-Item -LiteralPath (Join-Path $f.Repo 'new.go')
    Assert $true 'Untracked source files block release'

    $conf = Join-Path $f.Repo 'desktop\src-tauri\tauri.conf.json'
    Write-TestFile $conf '{"version":"1.2.4"}'
    Run-Release $f @('-DryRun') 1
    Write-TestFile $conf '{"version":"1.2.3"}'
    Assert $true 'Inconsistent desktop versions block release'

    Write-TestFile (Join-Path $f.Repo 'README.md') 'Uncommitted changes'
    Run-Release $f @('-DryRun') 1
    Write-TestFile (Join-Path $f.Repo 'README.md') 'New release content'
    Assert $true 'Uncommitted changes block release'

    $savedQuery = $env:FERRY_RELEASE_TEST_FAIL_QUERY
    try {
        $env:FERRY_RELEASE_TEST_FAIL_QUERY = 'ls-remote'
        Run-Release $f @('-Yes', '-NoOpen') 1
    } finally { $env:FERRY_RELEASE_TEST_FAIL_QUERY = $savedQuery }
    Assert (-not (Test-Git -GitArgs @('-C', $f.Repo, 'tag', '--list', 'v1.2.3'))) 'Remote query failure never creates a release tag'

    Test-Git -GitArgs @('-C', $f.Repo, 'tag', '-a', 'v1.2.3', '-m', 'Previously failed push') | Out-Null
    Run-Release $f @('-DryRun') 0
    Assert $true 'A local tag at HEAD can be retried'
    Run-Release $f @('-Yes', '-NoOpen', '-SkipE2E') 1
    Assert (-not (Test-Git -GitArgs @('-C', $f.Repo, 'ls-remote', '--tags', 'origin', 'refs/tags/v1.2.3'))) 'A retry cannot override an existing tag that runs E2E'
    Run-Release $f @('-Yes', '-NoOpen') 0
    $head = Test-Git -GitArgs @('-C', $f.Repo, 'rev-parse', 'HEAD')
    $tagCommit = Test-Git -GitArgs @('--git-dir', $f.Bare, 'rev-parse', 'refs/tags/v1.2.3^{}')
    Assert ($head -eq $tagCommit) 'Release pushes the annotated tag at HEAD'
    Run-Release $f @('-Yes', '-NoOpen') 0
    Assert $true 'An existing remote tag is handled without recreating it'

    $skip = New-Fixture 'skip-e2e'
    $e2eFormat = '--format=%(objecttype) %(trailers:key=Ferry-Release-E2E,valueonly,unfold)'
    Run-Release $skip @('-DryRun', '-SkipE2E') 0
    Assert (-not (Test-Git -GitArgs @('-C', $skip.Repo, 'tag', '--list', 'v1.2.3'))) 'Previewing a release with E2E skipped does not create a tag'
    Run-Release $skip @('-Yes', '-NoOpen', '-SkipE2E') 0
    $tagDetails = (Test-Git -GitArgs @('--git-dir', $skip.Bare, 'for-each-ref', $e2eFormat, 'refs/tags/v1.2.3')) -join "`n"
    Assert ($tagDetails.Trim() -ceq 'tag skip') '-SkipE2E stores the choice in the pushed annotated tag'

    $interactive = New-Fixture 'interactive-e2e'
    $savedAnswers = $env:FERRY_RELEASE_TEST_ANSWERS
    try {
        $env:FERRY_RELEASE_TEST_ANSWERS = 'n,y'
        Run-Release $interactive @('-NoOpen') 0
    } finally { $env:FERRY_RELEASE_TEST_ANSWERS = $savedAnswers }
    $tagDetails = (Test-Git -GitArgs @('--git-dir', $interactive.Bare, 'for-each-ref', $e2eFormat, 'refs/tags/v1.2.3')) -join "`n"
    Assert ($tagDetails.Trim() -ceq 'tag skip') 'Answering n to the interactive E2E prompt skips E2E after release confirmation'

    $bump = New-Fixture 'bump'
    Publish-Previous $bump 'v1.2.3'
    $before = Test-Git -GitArgs @('-C', $bump.Repo, 'rev-parse', 'HEAD')
    $preview = Run-Release $bump @('-DryRun') 0 -Capture
    Assert ($preview -match 'Ferry 1\.2\.4') 'A published version with new commits previews the next version'
    Assert ((Test-Git -GitArgs @('-C', $bump.Repo, 'rev-parse', 'HEAD')) -eq $before) 'An automatic bump preview does not commit'
    Assert (-not (Test-Git -GitArgs @('-C', $bump.Repo, 'status', '--porcelain'))) 'An automatic bump preview does not modify the workspace'
    Assert (-not (Test-Git -GitArgs @('-C', $bump.Repo, 'tag', '--list', 'v1.2.4'))) 'An automatic bump preview does not create a new tag'
    $hook = Join-Path $bump.Bare 'hooks\update'
    Write-TestFile $hook @'
#!/bin/sh
test "$1" != refs/tags/v1.2.4
'@
    Run-Release $bump @('-Yes', '-NoOpen') 1
    Assert ((Test-Git -GitArgs @('--git-dir', $bump.Bare, 'rev-parse', 'refs/heads/main')) -eq $before) 'A rejected tag leaves the remote main unchanged'
    Assert ((Test-Git -GitArgs @('-C', $bump.Repo, 'tag', '--list', 'v1.2.4')) -eq 'v1.2.4') 'A rejected push leaves a local release to retry'
    Remove-Item -LiteralPath $hook
    Run-Release $bump @('-Yes', '-NoOpen') 0
    $head = Test-Git -GitArgs @('-C', $bump.Repo, 'rev-parse', 'HEAD')
    $tagCommit = Test-Git -GitArgs @('--git-dir', $bump.Bare, 'rev-parse', 'refs/tags/v1.2.4^{}')
    Assert ($head -eq $tagCommit -and (Test-Git -GitArgs @('--git-dir', $bump.Bare, 'rev-parse', 'refs/heads/main')) -eq $head) 'Automatic release pushes the version commit and matching tag'
    Assert ((Test-Git -GitArgs @('-C', $bump.Repo, 'rev-parse', 'HEAD~1')) -eq $before) 'The version commit includes the new code'
    . (Join-Path $PSScriptRoot 'desktop-version.ps1')
    $files = @(Read-DesktopVersionFiles $bump.Repo)
    $versions = @($files | ForEach-Object { $_.Versions })
    Assert ($versions.Count -eq 6 -and -not ($versions | Where-Object { $_ -ne '1.2.4' })) 'All six version records are updated'
    $lockText = [IO.File]::ReadAllText((Join-Path $bump.Repo 'desktop\package-lock.json'))
    Assert ($lockText.Contains('"node_modules/example":{"version":"1.2.3"}')) 'Dependency lock entries are preserved during the bump'
    Run-Release $bump @('-Yes', '-NoOpen') 0
    Assert ((Test-Git -GitArgs @('-C', $bump.Repo, 'rev-parse', 'HEAD')) -eq $head) 'Rerunning the same release does not bump the version again'

    $rollover = New-Fixture 'rollover'
    Publish-Previous $rollover 'v1.2.9'
    Publish-Previous $rollover 'v9.9.9-rc.1'
    $preview = Run-Release $rollover @('-DryRun') 0 -Capture
    Assert ($preview -match 'Ferry 1\.3\.0') 'The next version follows the latest stable remote tag and the packaging rollover'

    $prereleaseHead = New-Fixture 'prerelease-head'
    Test-Git -GitArgs @('-C', $prereleaseHead.Repo, 'tag', '-a', 'v1.2.3-rc.1', 'HEAD', '-m', 'Prerelease at HEAD') | Out-Null
    Test-Git -GitArgs @('-C', $prereleaseHead.Repo, 'push', 'origin', 'refs/tags/v1.2.3-rc.1') | Out-Null
    $prePreview = Run-Release $prereleaseHead @('-DryRun') 0 -Capture
    Assert ($prePreview -match 'v1\.2\.2') 'Previous release ignores -rc.* prerelease tags at HEAD (P2-63)'

    $rejected = New-Fixture 'commit-rejected'
    Publish-Previous $rejected 'v1.2.3'
    $hook = Join-Path $rejected.Repo '.git\hooks\pre-commit'
    Write-TestFile $hook "#!/bin/sh`nexit 1`n"
    Run-Release $rejected @('-Yes', '-NoOpen') 1
    Assert (-not (Test-Git -GitArgs @('-C', $rejected.Repo, 'status', '--porcelain'))) 'A rejected version commit restores the original files'
    Assert (-not (Test-Git -GitArgs @('-C', $rejected.Repo, 'tag', '--list', 'v1.2.4'))) 'A rejected version commit never creates a tag'

    $ahead = New-Fixture 'ahead'
    Write-TestFile (Join-Path $ahead.Repo 'README.md') 'New local commit'
    Test-Git -GitArgs @('-C', $ahead.Repo, 'add', 'README.md') | Out-Null
    Test-Git -GitArgs @('-C', $ahead.Repo, 'commit', '-m', 'Not yet pushed') | Out-Null
    Run-Release $ahead @('-Yes', '-NoOpen') 0
    $head = Test-Git -GitArgs @('-C', $ahead.Repo, 'rev-parse', 'HEAD')
    $remoteHead = Test-Git -GitArgs @('--git-dir', $ahead.Bare, 'rev-parse', 'refs/heads/main')
    Assert ($head -eq $remoteHead) 'Release also pushes outstanding main commits'

    $wrongTag = New-Fixture 'wrong-tag'
    Test-Git -GitArgs @('-C', $wrongTag.Repo, 'tag', '-a', 'v1.2.3', 'HEAD~1', '-m', 'Wrong commit') | Out-Null
    Run-Release $wrongTag @('-DryRun') 1
    Assert $true 'A local release tag at another commit is rejected'

    $ciGate = New-Fixture 'ci-gate'
    $ciHead = (Test-Git -GitArgs @('-C', $ciGate.Repo, 'rev-parse', 'HEAD')).Trim()
    $savedCI = $env:FERRY_RELEASE_TEST_CI_JSON
    try {
        $env:FERRY_RELEASE_TEST_CI_JSON = "{`"workflow_runs`":[{`"head_sha`":`"$ciHead`",`"status`":`"completed`",`"conclusion`":`"failure`",`"html_url`":`"https://github.com/ferry-release-tests/ferry/actions/runs/1`"}]}"
        Run-Release $ciGate @('-DryRun') 1
        Assert $true 'Failed main CI blocks release before tagging'
        Run-Release $ciGate @('-DryRun', '-SkipCICheck') 0
        Assert $true '-SkipCICheck bypasses a failed main CI gate when explicitly requested'

        $env:FERRY_RELEASE_TEST_CI_JSON = "{`"workflow_runs`":[{`"head_sha`":`"$ciHead`",`"status`":`"in_progress`",`"conclusion`":null,`"html_url`":`"https://github.com/ferry-release-tests/ferry/actions/runs/2`"}]}"
        Run-Release $ciGate @('-DryRun') 1
        Assert $true 'In-progress main CI blocks release until cross-platform tests complete'

        $env:FERRY_RELEASE_TEST_CI_JSON = "{`"workflow_runs`":[{`"head_sha`":`"$ciHead`",`"status`":`"completed`",`"conclusion`":`"success`",`"html_url`":`"https://github.com/ferry-release-tests/ferry/actions/runs/3`"}]}"
        $ciOk = Run-Release $ciGate @('-DryRun') 0 -Capture
        Assert ($ciOk -match '已通过') 'Green main CI passes the pre-release gate'

        $env:FERRY_RELEASE_TEST_CI_JSON = '__ERROR__'
        $ciWarn = Run-Release $ciGate @('-DryRun') 0 -Capture
        Assert ($ciWarn -match '无法查询') 'GitHub API errors warn gracefully without false-blocking release'
    } finally { $env:FERRY_RELEASE_TEST_CI_JSON = $savedCI }

    $tokHelper = $ast.Find({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq 'Get-GitHubToken' }, $true)
    . ([scriptblock]::Create($tokHelper.Extent.Text))
    $savedGHToken, $savedGHCliToken = $env:GITHUB_TOKEN, $env:GH_TOKEN
    try {
        $env:GITHUB_TOKEN = ' tok-primary '
        $env:GH_TOKEN = 'tok-fallback'
        Assert ((Get-GitHubToken) -eq 'tok-primary') 'Get-GitHubToken prefers GITHUB_TOKEN and trims whitespace'
        $env:GITHUB_TOKEN = ''
        Assert ((Get-GitHubToken) -eq 'tok-fallback') 'Get-GitHubToken falls back to GH_TOKEN when GITHUB_TOKEN is unset'
    } finally {
        $env:GITHUB_TOKEN = $savedGHToken
        $env:GH_TOKEN = $savedGHCliToken
    }

    Write-Host "`n$checks release checks passed."
} finally {
    $resolved = [IO.Path]::GetFullPath($testRoot)
    if ((Split-Path -Parent $resolved) -ne $tempParent -or (Split-Path -Leaf $resolved) -notlike 'ferry-release-tests-*') {
        throw "Unsafe temporary cleanup path: $resolved"
    }
    if (Test-Path -LiteralPath $resolved) { Remove-Item -LiteralPath $resolved -Recurse -Force }
}
