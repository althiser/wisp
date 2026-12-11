<#
.SYNOPSIS
  Removes the Phase 4 fixture: only compose project "nextserver-p4".

    powershell -ExecutionPolicy Bypass -File fixture-down.ps1 [-Force] [-RemoveClone]

.DESCRIPTION
  Removes the project's containers, its network and the locally built app
  images (docker compose down --rmi local). Its named volumes (the seeded
  database and the uploads) are removed only after you confirm, or with
  -Force, and only volumes carrying both this project's compose label and
  the label nextserver.p4.fixture=true. -RemoveClone also deletes app\ (the
  Git clone fixture-up.ps1 made). Nothing else in Docker is touched.
#>
[CmdletBinding()]
param(
    [switch]$Force,
    [switch]$RemoveClone
)
# Not 'Stop': in Windows PowerShell 5.1 that turns docker's stderr progress
# into a terminating error. Exit codes are checked explicitly instead.
$ErrorActionPreference = 'Continue'
$here    = $PSScriptRoot
$project = 'nextserver-p4'

if (-not (Get-Command docker -ErrorAction SilentlyContinue)) { Write-Host 'The docker command was not found.' -ForegroundColor Red; exit 1 }
Push-Location $here
try {
    & docker compose -f compose.yaml -p $project down --rmi local
    $code = $LASTEXITCODE
} finally { Pop-Location }
if ($code -ne 0) { Write-Host "docker compose down failed (exit $code)" -ForegroundColor Red; exit 1 }

$vols = @(& docker volume ls -q --filter "label=com.docker.compose.project=$project" --filter 'label=nextserver.p4.fixture=true' 2>$null | Where-Object { $_ })
if ($vols.Count -eq 0) {
    Write-Host 'No fixture volumes left.'
} else {
    Write-Host 'Fixture volumes:'; $vols | ForEach-Object { Write-Host "  $_" }
    $remove = [bool]$Force
    if (-not $remove) {
        $a = Read-Host 'Remove these volumes (the fixture database and uploads)? [y/N]'
        $remove = $a -match '^(y|yes)$'
    }
    if ($remove) {
        foreach ($v in $vols) {
            & docker volume rm $v | Out-Null
            if ($LASTEXITCODE -eq 0) { Write-Host "removed $v" } else { Write-Host "could not remove $v" -ForegroundColor Yellow }
        }
    } else {
        Write-Host 'Volumes kept.'
    }
}
$app = Join-Path $here 'app'
if ($RemoveClone -and (Test-Path -LiteralPath $app)) {
    Remove-Item -LiteralPath $app -Recurse -Force
    Write-Host "removed $app"
} elseif (Test-Path -LiteralPath $app) {
    Write-Host "app\ (the Git clone) is left on disk; pass -RemoveClone to delete it."
}
exit 0
