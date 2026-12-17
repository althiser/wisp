<#
.SYNOPSIS
  Builds bin\WISP.exe; with -Test also runs go vet and go test.

.DESCRIPTION
  Requires go on PATH (and pnpm or npm when -Web is passed).

.PARAMETER Test
  Run "go vet ./..." and "go test ./..." after building.

.PARAMETER Live
  With -Test, also run the opt-in tests that download real Node and pnpm
  builds (cached under .cache\live-tools).

.PARAMETER Web
  Build the admin UI in web\ first (pnpm if available, otherwise npm) and
  embed web\dist in the binary. The checked-in placeholder in
  internal\webui\dist is restored after the Go build, so the working tree
  stays clean. Without -Web the binary embeds whatever is in
  internal\webui\dist (normally the placeholder page).

.PARAMETER Bump
  Increment the patch number in VERSION by +0.0.1 and write it back to disk
  (ignored when -Version is passed).

.PARAMETER Version
  Version string embedded in the binary (WISP.exe version) and in its
  Windows file details.
#>
[CmdletBinding()]
param(
    [switch]$Test,
    [switch]$Live,
    [switch]$Web,
    [switch]$Bump,
    [string]$Version = '',
    [string]$ReleaseRepo = ''
)

$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot

# Version management: when -Version is omitted, read VERSION from the repo
# root. Only bump the patch number when -Bump is explicitly passed.
$versionFile = Join-Path $root 'VERSION'
if (-not $Version) {
    if (Test-Path $versionFile) {
        $Version = (Get-Content $versionFile -Raw).Trim()
    } else {
        $Version = '0.5.0'
    }
    if ($Bump -and $Version -match '^(\d+)\.(\d+)\.(\d+)(.*)$') {
        $Version = "$($Matches[1]).$($Matches[2]).$([int]$Matches[3] + 1)$($Matches[4])"
        Set-Content -Path $versionFile -Value $Version -NoNewline
    }
}

# Publisher shown in the exe's file details (CompanyName, LegalCopyright).
$Publisher = 'WISP'
# Build-time tool that turns cmd\wisp\winres\winres.json into a .syso;
# run with "go run", so it is not a dependency in go.mod.
$GoWinres = 'github.com/tc-hib/go-winres@v0.3.3'

$saved = @{}
$touched = 'GOROOT', 'GOPATH', 'GOMODCACHE', 'GOCACHE', 'GOENV', 'GOTOOLCHAIN', 'PATH', 'CGO_ENABLED', 'GOOS', 'GOARCH', 'WISP_LIVE_TESTS'
foreach ($name in $touched) { $saved[$name] = [Environment]::GetEnvironmentVariable($name, 'Process') }

# Native tools write progress to stderr. Windows PowerShell turns that into
# terminating errors under 'Stop' (pnpm.ps1 inherits the preference), so
# native calls run under 'Continue' and are judged by their exit code only.
function Invoke-Go([string[]]$GoArgs) {
    $ErrorActionPreference = 'Continue'
    & go @GoArgs | Out-Host
    if ($LASTEXITCODE -ne 0) { throw "go $($GoArgs -join ' ') failed with exit code $LASTEXITCODE" }
}

function Invoke-Tool([string]$Exe, [string[]]$ToolArgs) {
    $ErrorActionPreference = 'Continue'
    & $Exe @ToolArgs | Out-Host
    if ($LASTEXITCODE -ne 0) { throw "$Exe $($ToolArgs -join ' ') failed with exit code $LASTEXITCODE" }
}

# Builds web\ and returns the path of its dist folder.
function Build-Web([string]$WebDir) {
    if (-not (Test-Path (Join-Path $WebDir 'package.json'))) { throw "-Web: $WebDir\package.json not found" }
    Push-Location $WebDir
    try {
        if (Get-Command pnpm -ErrorAction SilentlyContinue) {
            Write-Host 'pnpm install --frozen-lockfile; pnpm run build'
            Invoke-Tool 'pnpm' @('install', '--frozen-lockfile')
            Invoke-Tool 'pnpm' @('run', 'build')
        } elseif (Get-Command npm -ErrorAction SilentlyContinue) {
            # npm cannot read pnpm-lock.yaml, so this install is not frozen.
            Write-Host 'pnpm not found; npm install; npm run build'
            Invoke-Tool 'npm' @('install', '--no-audit', '--no-fund')
            Invoke-Tool 'npm' @('run', 'build')
        } else {
            throw '-Web needs pnpm or npm on PATH'
        }
    }
    finally { Pop-Location }
    $dist = Join-Path $WebDir 'dist'
    if (-not (Test-Path (Join-Path $dist 'index.html'))) { throw "-Web: the build did not produce $dist\index.html" }
    return $dist
}

# Writes cmd\wisp\rsrc_windows_amd64.syso (app icon, version details
# and manifest) from winres\winres.json, filled in with this build's version.
function Build-Resources([string]$CmdDir) {
    $syso = Join-Path $CmdDir 'rsrc_windows_amd64.syso'
    if (Test-Path $syso) { Remove-Item -Force $syso }
    $m = [regex]::Match($Version, '^\D*(\d+)(?:\.(\d+))?(?:\.(\d+))?(?:\.(\d+))?')
    if (-not $m.Success) { throw "-Version $Version does not start with a number" }
    $numeric = (1..4 | ForEach-Object { if ($m.Groups[$_].Success) { [int]$m.Groups[$_].Value } else { 0 } }) -join '.'
    $resourceDir = Join-Path $CmdDir 'winres'
    $json = [IO.File]::ReadAllText((Join-Path $resourceDir 'winres.json'))
    $build = "Built $BuildTime"
    if ($Commit) { $build += ", commit $Commit" }
    $values = @{ version = $Version; numeric = $numeric; year = (Get-Date).Year; publisher = $Publisher; build = $build }
    foreach ($k in $values.Keys) { $json = $json.Replace("{{$k}}", ($values[$k] -replace '[\\"]', '\$0')) }
    # go-winres resolves the icon path relative to the input JSON.
    $tmp = Join-Path $resourceDir (".winres-" + [guid]::NewGuid().ToString('N') + '.json')
    [IO.File]::WriteAllText($tmp, $json, (New-Object Text.UTF8Encoding $false))
    try {
        Write-Host "go-winres -> $syso (file version $numeric)"
        Invoke-Go @('run', $GoWinres, 'make', '--in', $tmp, '--arch', 'amd64', '--out', (Join-Path $CmdDir 'rsrc'))
    }
    finally { Remove-Item -Force $tmp }
    if (-not (Test-Path $syso)) { throw "go-winres did not produce $syso" }
}

Push-Location $root
try {
    if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
        throw 'go is not on PATH. Install Go (see go.mod for the required version) and try again.'
    }
    $env:CGO_ENABLED = '0'
    $env:GOOS = 'windows'
    $env:GOARCH = 'amd64'

    # Build stamp: development builds share a version string, so the
    # WISP window compares build time (and commit) to tell an update
    # from the installed build.
    $BuildTime = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
    $Commit = ''
    if (Get-Command git -ErrorAction SilentlyContinue) {
        $ErrorActionPreference = 'Continue'
        $Commit = (& git -C $root rev-parse --short=12 HEAD 2>$null)
        if ($LASTEXITCODE -ne 0 -or -not $Commit) { $Commit = '' }
        elseif (& git -C $root status --porcelain --untracked-files=no 2>$null) { $Commit += '-dirty' }
        if (-not $ReleaseRepo) {
            if ($env:GITHUB_REPOSITORY) {
                $ReleaseRepo = $env:GITHUB_REPOSITORY.Trim()
            } else {
                $remoteUrl = (& git -C $root remote get-url origin 2>$null)
                if ($LASTEXITCODE -eq 0 -and $remoteUrl -match 'github\.com[:/]([^/]+/[^/.]+?)(?:\.git)?$') {
                    $ReleaseRepo = $Matches[1]
                }
            }
        }
        $ErrorActionPreference = 'Stop'
    } elseif (-not $ReleaseRepo -and $env:GITHUB_REPOSITORY) {
        $ReleaseRepo = $env:GITHUB_REPOSITORY.Trim()
    }

    $bin = Join-Path $root 'bin'
    New-Item -ItemType Directory -Force -Path $bin | Out-Null
    $out = Join-Path $bin 'WISP.exe'
    $embedDir = Join-Path $root 'internal\webui\dist'
    $backup = $null
    try {
        if ($Web) {
            $dist = Build-Web (Join-Path $root 'web')
            # Keep the placeholder aside, put the real bundle in its place.
            $backup = Join-Path ([IO.Path]::GetTempPath()) ("wisp-webui-" + [guid]::NewGuid().ToString('N'))
            Copy-Item -Recurse -Force $embedDir $backup
            Get-ChildItem -Force $embedDir | Where-Object { $_.Name -ne '.gitignore' } | Remove-Item -Recurse -Force
            Copy-Item -Recurse -Force (Join-Path $dist '*') $embedDir
            Write-Host "embedded UI from $dist"
        }
        Build-Resources (Join-Path $root 'cmd\wisp')
        Write-Host "go build -> $out (version $Version, built $BuildTime, commit $Commit)"
        # Intentionally omit "-s -w": stripping Go symbol tables frequently triggers
        # Windows Defender ML false positives (e.g. Trojan:Win32/Bearfoos.A!ml).
        $ldFlags = "-X main.version=$Version -X main.buildTime=$BuildTime -X main.commit=$Commit"
        if ($ReleaseRepo) { $ldFlags += " -X main.releaseRepo=$ReleaseRepo" }
        if ($env:WISP_GITHUB_APP_SLUG) {
            if ($env:WISP_GITHUB_APP_SLUG -notmatch '^[a-zA-Z0-9-]+$') { throw 'Invalid WISP_GITHUB_APP_SLUG' }
            $ldFlags += " -X wisp/internal/github.AppSlug=$env:WISP_GITHUB_APP_SLUG"
        }
        Invoke-Go @('build', '-trimpath', '-ldflags', $ldFlags, '-o', $out, './cmd/wisp')
    }
    finally {
        if ($backup) {
            Get-ChildItem -Force $embedDir | Remove-Item -Recurse -Force
            Copy-Item -Recurse -Force (Join-Path $backup '*') $embedDir
            Get-ChildItem -Force $backup | Where-Object { $_.Name -like '.*' } | ForEach-Object { Copy-Item -Force $_.FullName $embedDir }
            Remove-Item -Recurse -Force $backup
        }
    }

    if ($Test) {
        if ($Live) { $env:WISP_LIVE_TESTS = '1' }
        Write-Host 'go vet ./...'
        Invoke-Go @('vet', './...')
        Write-Host 'go test ./...'
        Invoke-Go @('test', '-count=1', '-timeout', '15m', './...')
    }
    Write-Host 'OK'
}
finally {
    Pop-Location
    foreach ($name in $touched) { [Environment]::SetEnvironmentVariable($name, $saved[$name], 'Process') }
}
