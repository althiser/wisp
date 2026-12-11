<#
.SYNOPSIS
  Brings up the Phase 4 fixture: compose project "nextserver-p4" (see
  compose.yaml for what each service is for).

    powershell -ExecutionPolicy Bypass -File fixture-up.ps1 [-Remote <url>]

.DESCRIPTION
  Run as the signed-in user with Docker Desktop running (Linux containers).
  Needs internet the first time (pulls node:22-alpine, postgres:16 and
  redis:7-alpine, and npm installs pg while building).

  1. Makes app\ from app-src\: a Git clone on branch main with the remote
     -Remote (default https://git.nextserver.test/nextserver-test/p4-fixture-app.git,
     a GitHub-style URL on a host that is not GitHub, so the import uses the
     folder; a github.com remote would make NextServer fetch that repo from
     GitHub, and the fixture's repo does not exist there). Without git.exe it
     writes the few .git files NextServer reads. Re-running refreshes app\
     from app-src\ and commits any change.
  2. docker compose up -d --build --force-recreate for this project only.
     Recreating puts every container back in its starting state (running,
     original restart policies), also after the test step's Switch over and
     "Done with Docker" left them stopped with restart policy "no". The
     database and uploads volumes are kept.
  3. Waits until http://127.0.0.1:18190/data reports the database, pgcrypto,
     Redis, the uploads and the worker's heartbeat, and the migrate container
     exited with code 0.

  Touches nothing in Docker outside project nextserver-p4. Exit code 0 when
  the fixture is up and answering.
#>
[CmdletBinding()]
param(
    [string]$Remote = 'https://git.nextserver.test/nextserver-test/p4-fixture-app.git'
)
# Not 'Stop': in Windows PowerShell 5.1 that turns any stderr line from docker
# or git (compose writes its progress there) into a terminating error. Exit
# codes are checked explicitly instead.
$ErrorActionPreference = 'Continue'
$here    = $PSScriptRoot
$project = 'nextserver-p4'
$app     = Join-Path $here 'app'
$src     = Join-Path $here 'app-src'
$url     = 'http://127.0.0.1:18190'

function Fail([string]$Text) {
    Write-Host $Text -ForegroundColor Red
    exit 1
}

if (-not (Get-Command docker -ErrorAction SilentlyContinue)) { Fail 'The docker command was not found. Install and start Docker Desktop first.' }
$null = & docker version --format '{{.Server.Version}}' 2>&1
if ($LASTEXITCODE -ne 0) { Fail 'Docker engine not reachable. Start Docker Desktop, wait until it says "Engine running", then run this script again.' }
$os = (& docker version --format '{{.Server.Os}}' 2>$null | Out-String).Trim()
if ($os -and $os -ne 'linux') { Fail "Docker runs $os containers; switch Docker Desktop to Linux containers." }

# 1. The build folder, as a Git clone (fixture\app is not in the repository).
New-Item -ItemType Directory -Force -Path $app | Out-Null
Get-ChildItem -LiteralPath $src -Force | Copy-Item -Destination $app -Recurse -Force
$git = Get-Command git -ErrorAction SilentlyContinue
if ($git) {
    Push-Location $app
    try {
        $gc = @('-c', 'user.name=P4 Fixture', '-c', 'user.email=p4@example.invalid', '-c', 'commit.gpgsign=false', '-c', 'core.autocrlf=false')
        if (-not (Test-Path (Join-Path $app '.git'))) {
            & git init -q
            & git symbolic-ref HEAD refs/heads/main
            & git remote add origin $Remote
            if ($LASTEXITCODE -ne 0) { Fail 'git init / remote add failed' }
        } else {
            & git remote set-url origin $Remote
            if ($LASTEXITCODE -ne 0) { & git remote add origin $Remote }
        }
        & git @gc add -A 2>&1 | Out-Null
        $changes = & git status --porcelain 2>$null
        if ($changes) {
            & git @gc commit -q -m 'P4 fixture app' 2>&1 | Out-Null
            if ($LASTEXITCODE -ne 0) { Fail 'git commit in fixture\app failed' }
            Write-Host "fixture\app: committed (branch main, origin $Remote)"
        } else {
            Write-Host "fixture\app: up to date (branch main, origin $Remote)"
        }
    } finally { Pop-Location }
} else {
    # No git.exe: write the few files NextServer reads (no real objects).
    $g = Join-Path $app '.git'
    New-Item -ItemType Directory -Force -Path (Join-Path $g 'refs\heads') | Out-Null
    Set-Content -Encoding ascii -Path (Join-Path $g 'HEAD') -Value 'ref: refs/heads/main'
    if (-not (Test-Path (Join-Path $g 'refs\heads\main'))) {
        Set-Content -Encoding ascii -Path (Join-Path $g 'refs\heads\main') -Value 'a4f00d1e00000000000000000000000000000000'
    }
    Set-Content -Encoding ascii -Path (Join-Path $g 'config') -Value "[core]`n`tbare = false`n[remote `"origin`"]`n`turl = $Remote`n`tfetch = +refs/heads/*:refs/remotes/origin/*`n"
    Write-Host 'fixture\app: git.exe not found; wrote a minimal .git (HEAD, config, ref) for NextServer to read' -ForegroundColor Yellow
}

# 2. Bring it up (recreated, so restart policies and states are the originals).
Push-Location $here
try {
    & docker compose -f compose.yaml -p $project up -d --build --force-recreate --remove-orphans
    $code = $LASTEXITCODE
} finally { Pop-Location }
if ($code -ne 0) { Fail "docker compose up failed (exit $code). Its output is above." }

# 3. Wait for the app to report everything.
Write-Host "waiting for $url/data ..."
$last = ''
$ok = $false
$t0 = Get-Date
while (((Get-Date) - $t0).TotalSeconds -lt 180) {
    try {
        $r = Invoke-WebRequest -UseBasicParsing -TimeoutSec 5 "$url/data"
        $d = $r.Content | ConvertFrom-Json
        $last = "db $($d.db.ok) pgcrypto $($d.db.pgcrypto) redis $($d.redis.ok) uploads $($d.uploads.ok) worker $($d.worker.ok)"
        if ($d.ok -and $d.worker.ok) { $ok = $true; break }
    } catch { $last = $_.Exception.Message }
    Start-Sleep -Seconds 2
}
$migrateExit = (& docker inspect -f '{{.State.Status}} {{.State.ExitCode}}' "$project-migrate-1" 2>$null | Out-String).Trim()
& docker ps -a --filter "label=com.docker.compose.project=$project" --format 'table {{.Names}}\t{{.Status}}\t{{.Ports}}'
foreach ($s in 'web', 'worker', 'migrate', 'db', 'redis') {
    $pol = (& docker inspect -f '{{.HostConfig.RestartPolicy.Name}}' "$project-$s-1" 2>$null | Out-String).Trim()
    Write-Host ("  {0,-24} restart policy {1}" -f "$project-$s-1", $pol)
}
if ($migrateExit -ne 'exited 0') { Fail "the migrate container is '$migrateExit', want 'exited 0' (docker logs $project-migrate-1)" }
if (-not $ok) { Fail "the app did not report everything within 180 s (last: $last). See docker compose -p $project logs." }
Write-Host "Fixture is up: $url/data answers ($last). Next: run scripts\test-service.ps1 -Only docker from an administrator PowerShell." -ForegroundColor Green
exit 0
