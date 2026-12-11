<#
.SYNOPSIS
  On the DEVELOPMENT PC: builds bin\nextserver.exe and packs what the Docker
  PC needs for the Phase 4 acceptance step into
  scripts\kit\nextserver-p4-kit.zip.

    powershell -ExecutionPolicy Bypass -File scripts\make-docker-kit.ps1 [-NoWeb] [-SkipBuild]

.DESCRIPTION
  1. Runs build.ps1 -Web (the admin UI is embedded, so the import screens can
     be looked at on the Docker PC too). -NoWeb builds without the UI;
     -SkipBuild packs the bin\nextserver.exe already there.
  2. Lays the kit out like the repository, so scripts\test-service.ps1 finds
     bin\nextserver.exe next to it unchanged:
       nextserver-p4-kit\RUN-PHASE4-ON-DOCKER-PC.md
       nextserver-p4-kit\bin\nextserver.exe (+ .sha256)
       nextserver-p4-kit\scripts\test-service.ps1, docker-p4-checks.ps1
       nextserver-p4-kit\scripts\fixtures\nextserver-p4\ (without app\)
  No Go toolchain, svcrun or other test tooling is needed on the Docker PC.
#>
[CmdletBinding()]
param(
    [switch]$NoWeb,
    [switch]$SkipBuild
)
$ErrorActionPreference = 'Stop'
$repo = Split-Path -Parent $PSScriptRoot
$exe = Join-Path $repo 'bin\nextserver.exe'

if (-not $SkipBuild) {
    if ($NoWeb) { & (Join-Path $repo 'build.ps1') } else { & (Join-Path $repo 'build.ps1') -Web }
}
if (-not (Test-Path -LiteralPath $exe)) { throw "$exe does not exist; run without -SkipBuild" }
$ErrorActionPreference = 'Continue'
$v = (& $exe version 2>&1 | Out-String).Trim()
$code = $LASTEXITCODE
$ErrorActionPreference = 'Stop'
if ($code -ne 0) { throw "nextserver version failed (exit $code): $v" }
Write-Host "packing $v"

$out = Join-Path $PSScriptRoot 'kit'
$stage = Join-Path $out 'stage'
$kit = Join-Path $stage 'nextserver-p4-kit'
if (Test-Path -LiteralPath $stage) { Remove-Item -LiteralPath $stage -Recurse -Force }
$fixSrc = Join-Path $PSScriptRoot 'fixtures\nextserver-p4'
$fixDst = Join-Path $kit 'scripts\fixtures\nextserver-p4'
New-Item -ItemType Directory -Force -Path (Join-Path $kit 'bin'), $fixDst | Out-Null
Copy-Item -LiteralPath $exe -Destination (Join-Path $kit 'bin')
$hash = (Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash
Set-Content -LiteralPath (Join-Path $kit 'bin\nextserver.exe.sha256') -Value "$hash  nextserver.exe  ($v)" -Encoding ascii
Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'RUN-PHASE4-ON-DOCKER-PC.md') -Destination $kit
foreach ($f in 'test-service.ps1', 'docker-p4-checks.ps1') { Copy-Item -LiteralPath (Join-Path $PSScriptRoot $f) -Destination (Join-Path $kit 'scripts') }
Get-ChildItem -LiteralPath $fixSrc -Force | Where-Object { $_.Name -ne 'app' } | Copy-Item -Destination $fixDst -Recurse -Force

$zip = Join-Path $out 'nextserver-p4-kit.zip'
if (Test-Path -LiteralPath $zip) { Remove-Item -LiteralPath $zip -Force }
Compress-Archive -Path $kit -DestinationPath $zip
Remove-Item -LiteralPath $stage -Recurse -Force
Write-Host ("kit: {0} ({1:N1} MB); nextserver.exe SHA256 {2}" -f $zip, ((Get-Item -LiteralPath $zip).Length / 1MB), $hash) -ForegroundColor Green
