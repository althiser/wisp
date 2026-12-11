<#
.SYNOPSIS
  End-to-end test of NextServer running as a Windows service. Run it from an
  administrator PowerShell (Windows PowerShell 5.1 or PowerShell 7):

    powershell -ExecutionPolicy Bypass -File scripts\test-service.ps1

.DESCRIPTION
  EXPECTED RUNTIME: about 17 minutes (the upgrade step builds once more)
 (a few more with the optional GitHub
  step) (the first deploy downloads Node and
  pnpm into the test folder, and three sites are installed and built one
  after another); up to 20 minutes when bin\nextserver.exe has to be built
  first (-Web build of the admin UI) or downloads are slow.

  What it does, in order (each step prints PASS, FAIL or SKIP; the summary
  at the end lists them all and an overall result):
    1. build      builds bin\nextserver.exe with build.ps1 -Web if it is
                  missing or -Rebuild is given
    2. install    nextserver install --dir C:\NextServerTest
                  --admin-port 17080 --proxy-port 18080
    3. health     waits for http://127.0.0.1:17080/api/health (mode service)
    4. setup      sets the admin password through the API (session cookie
                  and CSRF token, docs\api.md)
    5. create     creates two Next.js sites (alpha, beta: copies of
                  spikes\s1-node-build\fixture\app) and one static site
                  (docs: scripts\fixtures\static-site), waits for each first
                  deploy and requests each through the proxy as
                  <name>.localhost:18080; alpha has a release command
                  (storage-check.mjs) that counts its deploys in
                  CHECK_FILE=sites\alpha\storage\check\count.txt, a file in
                  its storage folder (NEXTSERVER_STORAGE)
    6. accounts   checks with Get-Process -IncludeUserName that each Next.js
                  site's node.exe runs as NT SERVICE\NextServer-site-<name>
                  and not as SYSTEM; prints icacls of the install folder,
                  its data folder and one site folder; checks that alpha's
                  storage folder exists, that alpha's account has an entry
                  on it and beta's account (or Users, Authenticated Users,
                  Everyone) none, and that the release command wrote 1
    7. redeploy   redeploys alpha while a loop requests it; expects zero
                  failed requests; then checks that alpha's unchanged image
                  public\link-check.png in the new release is a hard link
                  to the previous release's (made by the service), is
                  read-only, and is served by the site's account, and that
                  the storage counter now says 2
    8. crash      ends alpha's node.exe and expects alpha to answer again
                  within 60 seconds
    9. restart    restarts the NextServer service (stands in for a reboot)
                  and expects all three sites to answer again by themselves
   10. delete     deletes beta and expects its service, folder and
                  permission entries to be gone
   11. postgres   enables the built-in PostgreSQL server through the API
                  (port 15433, data folder pgdata\ in the install folder),
                  creates a database for alpha, checks that every
                  postgres.exe runs as NT SERVICE\NextServer-postgres and
                  not as SYSTEM, that alpha received DATABASE_URL (and
                  answers after a restart), that alpha's role can sign in to
                  its database with psql, and that the account has an entry
                  on the data folder but none on data\
   12. backup     sets the backup password, gives alpha a setting and a
                  storage file, backs alpha up (database, settings, storage,
                  site configuration) to a local folder under the real service
                  (Test destination first), checks the .nsbackup file (a zip
                  whose manifest names alpha and those parts; the setting's
                  value is not in it in plain text), changes the data, the
                  setting and the storage file, restores those three parts,
                  and expects all three back, the previous storage folder kept
                  as storage.before-restore-*, alpha answering again and its
                  unchanged DATABASE_URL signing in
   13. backup-share  only when NEXTSERVER_TEST_SHARE (\\server\share\folder),
                  NEXTSERVER_TEST_SHARE_USER and NEXTSERVER_TEST_SHARE_PASSWORD
                  are set: saves that sign-in, runs Test destination, a backup
                  of alpha to the share and a restore plan of that file read
                  by its full path, then removes the sign-in. The password is
                  never printed. Otherwise it prints "skipped" (and counts as
                  passed). The backup file is left on the share
   14. redis      creates the site "cache" (a copy of
                  internal\engine\testdata\redis-app: a Node app using ioredis
                  and BullMQ, with a BullMQ worker as a background process)
                  with Redis turned on; checks that redis-server.exe runs as
                  NT SERVICE\NextServer-site-cache (not SYSTEM) and listens
                  on 127.0.0.1 only, that the app sets and gets a key through
                  REDIS_URL and the worker finishes a job, backs the site up
                  (Redis, storage, site configuration), changes the key and
                  restores every part of that backup under the service,
                  expecting the key back, ends
                  redis-server.exe and expects it back with the data, restarts
                  the NextServer service and expects the data still there,
                  checks that alpha's account (and Users, Everyone,
                  Authenticated Users) has no entry on sites\cache\redis\data
   14a. upgrade   while cache (Redis, a BullMQ background worker) and alpha
                  (its database) run: builds bin\nextserver.exe again
                  (build.ps1 -Web, a new build stamp) and runs
                  "nextserver install" with it, an in-place upgrade; expects
                  success, the new build stamp in HKLM\SOFTWARE\NextServer
                  and the new file in place (no nextserver.exe.new left, no
                  process of the old build left), then alpha answering, the
                  database server and cache's Redis running again with its
                  data, and cache's worker finishing a job. Prints the time
                  the upgrade took and any process the installer had to end
   14b. redis-off turns cache's Redis off with delete (no redis-server.exe
                  left, the folder gone, a restart pending) and deletes the
                  site
   15. tunnel     only when NEXTSERVER_TEST_CF_API_TOKEN (a Cloudflare API
                  token with Cloudflare Tunnel: Edit, DNS: Edit, Zone: Read),
                  NEXTSERVER_TEST_CF_ZONE (example.com) and
                  NEXTSERVER_TEST_CF_HOSTNAME (a name in that zone with no
                  DNS record, e.g. nextserver-test.example.com) are set:
                  adds the hostname to alpha, connects Cloudflare with the
                  token, checks that cloudflared.exe runs as
                  NT SERVICE\NextServer-tunnel (not SYSTEM) and that account's
                  entries (tunnel\ yes, data\ no), makes the hostname public,
                  fetches https://<hostname>/ and expects alpha's page (so the
                  Host header reached the proxy), then removes the record,
                  disconnects (the tunnel is deleted at Cloudflare) and
                  expects no cloudflared.exe left. The token is never
                  printed. A hostname that already has a record is refused,
                  never replaced. Otherwise it prints "skipped" (and counts
                  as passed)
   16. github     only when NEXTSERVER_TEST_GH_TOKEN (a fine-grained GitHub
                  personal access token with Contents: read and Metadata:
                  read), NEXTSERVER_TEST_GH_REPO (owner/name of a private repo
                  it can read, holding a site NextServer can build) and
                  NEXTSERVER_TEST_GH_BRANCH are set: connects GitHub with the
                  token, expects the repo in the list, creates the site "gh"
                  from that repo and branch under the real service, waits for
                  its deploy, expects it to answer through the proxy (below
                  500), checks that auto-deploy is on, deletes the site and
                  disconnects GitHub. The token is never printed. Otherwise it
                  prints "skipped" (and counts as passed)
   16a. docker    Phase 4, import from Docker. Needs Docker Desktop on this
                  PC and the fixture scripts\fixtures\nextserver-p4 up
                  (fixture-up.ps1); otherwise it prints "skipped" (and counts
                  as passed), unless -Only names it, when it fails. Turns on
                  the database server if it is off (port 15433). Checks that
                  GET /api/docker reaches the engine from the LocalSystem
                  service, gets the plan of nextserver-p4 and checks it
                  (web/worker/migrate as site/background/release, the setting
                  decisions including the split DB_* settings, the database
                  ok with pgcrypto, Redis, the uploads volume copied by
                  default, the stop list with the restart policies including
                  redis's "always", the Traefik domain), imports it with no
                  choices beyond the plan's and times it from the request to
                  the site answering (target under 5 minutes), compares the
                  app's /data (rows, checksums, uploads, Redis, pgcrypto) on
                  Docker and NextServer, checks the worker runs under
                  NextServer with the split settings, writes a row to the
                  Docker site, Switch over (containers stopped with restart
                  policy "no", read with docker inspect; the row and its file
                  in NextServer; the port step; the domain answering), Switch
                  back (policies restored, containers running, Docker answers
                  again), Switch over again and Done with Docker (the record
                  goes, the containers stay). Reports each command NextServer
                  ran in the database container (postgres --version, three
                  psql queries, pg_dump) as OK, FAIL or NOT RUN; with
                  -DockerArgv also runs that exact argv through docker exec.
                  Finally deletes the site and its database through the API.
                  The fixture is left stopped (Done with Docker leaves it so);
                  fixture-up.ps1 brings it back. Details in
                  scripts\docker-step-result.json
   17. postgres-off  disables the server; expects no postgres.exe left and
                  the data folder kept
   18. uninstall  nextserver uninstall --no-restart-prompt; expects no
                  service whose name starts with NextServer (this includes
                  NextServer-postgres and NextServer-tunnel) and no entry of
                  the PostgreSQL or tunnel account left on the install folder
                  or pgdata\
   19. leftovers  passes if no NextServer-site-*, NextServer-postgres or
                  NextServer-tunnel profile folder is left, or if the
                  "NextServer cleanup" startup task exists and its script
                  lists every folder that is left
   20. cleanup    removes C:\NextServerTest (unless -Keep) and the temporary
                  site sources (never the cleanup task)
  Uninstall and cleanup always run, also after a failure or Ctrl+C. On a
  failure the script prints the service state, the tail of
  logs\service.log, the relevant site's app log, deploy log and worker log,
  and the service manager's events about NextServer.

  WHAT IT CHANGES ON THIS MACHINE (all removed again at the end unless
  noted):
    - the Windows services NextServer, NextServer-site-alpha,
      NextServer-site-beta, NextServer-site-docs and NextServer-postgres
      (its Windows profile, C:\Windows\ServiceProfiles\NextServer-postgres,
      may be left until a restart; the cleanup task below covers it like the
      site profiles)
    - a download of PostgreSQL (about 50 MB) and of Redis (about 14 MB) into
      the test folder, and npm packages (ioredis, bullmq) for the redis step
    - the service NextServer-site-cache from the redis step to the
      redis-off step (which deletes the site)
    - with NEXTSERVER_TEST_CF_* set: the service NextServer-tunnel, a
      download of cloudflared (about 55 MB) into the test folder, and at
      Cloudflare one tunnel and one DNS record for the given hostname (both
      removed again by the step; the sign-in token is the caller's and is
      not changed)
    - with NEXTSERVER_TEST_GH_* set: the service NextServer-site-gh and its
      folders while the step runs (the site is deleted at the end of it); at
      GitHub nothing is changed (the token is the caller's)
    - with NEXTSERVER_TEST_SHARE set: one .nsbackup file in a
      "nextserver-service-test" folder on that share (left in place)
    - the folder C:\NextServerTest (kept with -Keep; a folder left by an
      earlier run is removed at the start, and so is an earlier test
      installation there)
    - the registry key HKLM\SOFTWARE\NextServer (admin page address)
    - Windows profiles of the three site accounts under
      C:\Windows\ServiceProfiles\NextServer-site-*; Windows sometimes holds
      one until the next restart; those are then removed by the one-time
      startup task "NextServer cleanup" (script in
      %ProgramData%\NextServer-cleanup), which deletes itself afterwards
      and is left in place by this script
    - copies of the fixtures under %TEMP%\nextserver-service-test
    - bin\nextserver.exe when it is built
    - entries in the System event log written by the service manager
  While it runs, the proxy listens on port 18080 on all interfaces and the
  admin UI on 127.0.0.1:17080. No firewall rule is added.

  It refuses to run if a NextServer service is installed anywhere other
  than C:\NextServerTest, so it never touches a real installation.

.PARAMETER Rebuild
  Build bin\nextserver.exe (build.ps1 -Web) even if it exists.

.PARAMETER Keep
  Leave C:\NextServerTest in place after uninstalling (for inspection).

.PARAMETER Only
  Run only these steps besides build, install, health, setup, uninstall,
  leftovers and cleanup, which always run. For example -Only docker on the
  Docker PC (about 10 minutes). A step whose prerequisite is left out is
  skipped as usual.

.PARAMETER DockerArgv
  In the docker step, also run the exact commands NextServer runs in the
  database container (postgres --version, the three psql queries, pg_dump)
  with docker exec, to tell an argv problem from a problem in NextServer's
  exec. They only read; the dump goes to a temporary file that is deleted.

  With Docker on this PC: the docker step stops and starts the fixture's
  containers (project nextserver-p4 only, each must carry the label
  nextserver.p4.fixture=true) and changes their restart policies, through
  NextServer's Switch over and Switch back, exactly as a user would. The
  docker CLI is used to read (docker inspect) and, with -DockerArgv, for
  the read-only commands above.
#>
[CmdletBinding()]
param(
    [switch]$Rebuild,
    [switch]$Keep,
    [string[]]$Only,
    [switch]$DockerArgv
)

$ErrorActionPreference = 'Stop'

# Keep a copy of everything printed, so the result can be reviewed after the window closes.
$TranscriptPath = Join-Path $PSScriptRoot 'test-service-output.txt'
try { Start-Transcript -Path $TranscriptPath -Force | Out-Null } catch { }

$Repo = Split-Path -Parent $PSScriptRoot
$Exe = Join-Path $Repo 'bin\nextserver.exe'
$Root = 'C:\NextServerTest'
$AdminPort = 17080
$ProxyPort = 18080
$AdminUrl = "http://127.0.0.1:$AdminPort"
$Work = Join-Path ([IO.Path]::GetTempPath()) 'nextserver-service-test'
$Password = 'service-test-' + [guid]::NewGuid().ToString('N').Substring(0, 12)
$NextSites = @('alpha', 'beta')
$StaticSite = 'docs'
$AllSites = @('alpha', 'beta', 'docs')
$Started = Get-Date

[Net.ServicePointManager]::Expect100Continue = $false
[Net.ServicePointManager]::DefaultConnectionLimit = 16

$script:results = New-Object System.Collections.Generic.List[object]
$script:cookies = New-Object Net.CookieContainer
$script:csrf = ''
$script:installed = $false
$script:signedIn = $false
$script:deleted = @()
$script:pgData = ''
$script:pgSid = ''
$script:pgPort = 0

# Every step in order, and the ones -Only never leaves out.
$StepNames = @('build', 'install', 'health', 'setup', 'create', 'accounts', 'redeploy', 'crash', 'restart', 'delete', 'postgres', 'backup', 'backup-share', 'redis', 'upgrade', 'redis-off', 'tunnel', 'github', 'docker', 'postgres-off', 'uninstall', 'leftovers', 'cleanup')
$CoreSteps = @('build', 'install', 'health', 'setup', 'uninstall', 'leftovers', 'cleanup')
$OnlySteps = @($Only | ForEach-Object { "$_".Split(',') } | ForEach-Object { $_.Trim().ToLower() } | Where-Object { $_ })

function Test-Wanted([string]$Name) {
    if ($OnlySteps.Count -eq 0) { return $true }
    return ($CoreSteps -contains $Name) -or ($OnlySteps -contains $Name)
}

# The Phase 4 docker step's checks (pure functions over JSON).
. (Join-Path $PSScriptRoot 'docker-p4-checks.ps1')

# ---------------------------------------------------------------- helpers

function Write-Info([string]$Text) { Write-Host "    $Text" }

# Runs a native program with its output (stdout and stderr) shown and
# returned; judged by the exit code only.
function Invoke-Native([string]$File, [string[]]$Arguments) {
    $ErrorActionPreference = 'Continue'
    $lines = @(& $File @Arguments 2>&1 | ForEach-Object { "$_" })
    $code = $LASTEXITCODE
    foreach ($l in $lines) { Write-Host "    | $l" }
    return [pscustomobject]@{ Code = $code; Output = ($lines -join "`n") }
}

function Get-WebError($ErrorRecord) {
    $ex = $ErrorRecord.Exception
    while ($null -ne $ex -and -not ($ex -is [Net.WebException])) { $ex = $ex.InnerException }
    return $ex
}

function Read-Response($Response) {
    $reader = New-Object IO.StreamReader($Response.GetResponseStream())
    try { return $reader.ReadToEnd() } finally { $reader.Close(); $Response.Close() }
}

# Calls the admin API; returns Status, Text and Json (if any).
function Invoke-Api([string]$Method, [string]$Path, $Body = $null, [int]$TimeoutSec = 60) {
    $req = [Net.HttpWebRequest]::Create("$AdminUrl$Path")
    $req.Method = $Method
    $req.CookieContainer = $script:cookies
    $req.Timeout = $TimeoutSec * 1000
    $req.ReadWriteTimeout = $TimeoutSec * 1000
    if ($Method -ne 'GET') { $req.Headers.Add('X-CSRF-Token', $script:csrf) }
    if ($null -ne $Body) {
        $bytes = [Text.Encoding]::UTF8.GetBytes(($Body | ConvertTo-Json -Depth 10 -Compress))
        $req.ContentType = 'application/json'
        $req.ContentLength = $bytes.Length
        $s = $req.GetRequestStream(); $s.Write($bytes, 0, $bytes.Length); $s.Close()
    } elseif ($Method -ne 'GET') {
        $req.ContentLength = 0
    }
    try { $resp = $req.GetResponse() }
    catch {
        $we = Get-WebError $_
        if ($null -eq $we -or $null -eq $we.Response) { throw "$Method $Path failed: $($_.Exception.Message)" }
        $resp = $we.Response
    }
    $code = [int]$resp.StatusCode
    $type = "$($resp.ContentType)"
    $text = Read-Response $resp
    $json = $null
    if ($text -and $type -like 'application/json*') { $json = $text | ConvertFrom-Json }
    return [pscustomobject]@{ Status = $code; Text = $text; Json = $json }
}

function Invoke-ApiOk([string]$Method, [string]$Path, $Body = $null) {
    $r = Invoke-Api $Method $Path $Body
    if ($r.Status -eq 401 -and $script:signedIn) {
        # The session should survive a service restart; sign in again if not.
        Write-Info "the session was not accepted on $Path; signing in again"
        $s = Invoke-Api GET '/api/session'
        $script:csrf = $s.Json.csrfToken
        Invoke-Api POST '/api/login' @{ password = $Password } | Out-Null
        $r = Invoke-Api $Method $Path $Body
    }
    if ($r.Status -ge 300) { throw "$Method $Path answered $($r.Status): $($r.Text)" }
    return $r.Json
}

# Requests a site through the proxy with Host <name>.localhost:<port>.
function Get-Site([string]$Name, [string]$Path = '/', [int]$TimeoutMs = 15000) {
    $req = [Net.HttpWebRequest]::Create("http://127.0.0.1:$ProxyPort$Path")
    $req.Host = "$Name.localhost:$ProxyPort"
    $req.Timeout = $TimeoutMs
    $req.ReadWriteTimeout = $TimeoutMs
    $req.AllowAutoRedirect = $false
    try { $resp = $req.GetResponse() }
    catch {
        $we = Get-WebError $_
        if ($null -eq $we -or $null -eq $we.Response) {
            return [pscustomobject]@{ Status = 0; Text = $_.Exception.Message }
        }
        $resp = $we.Response
    }
    $code = [int]$resp.StatusCode
    return [pscustomobject]@{ Status = $code; Text = (Read-Response $resp) }
}

function Get-Expected([string]$Name) {
    if ($Name -eq $StaticSite) { return 'NextServer static fixture OK' }
    return 'S1 fixture OK'
}

function Test-SiteAnswers([string]$Name) {
    $r = Get-Site $Name
    return ($r.Status -eq 200 -and $r.Text.Contains((Get-Expected $Name)))
}

function Wait-SiteAnswers([string]$Name, [int]$TimeoutSec) {
    $t0 = Get-Date
    $last = $null
    while (((Get-Date) - $t0).TotalSeconds -lt $TimeoutSec) {
        $last = Get-Site $Name
        if ($last.Status -eq 200 -and $last.Text.Contains((Get-Expected $Name))) { return ((Get-Date) - $t0).TotalSeconds }
        Start-Sleep -Milliseconds 500
    }
    $snippet = "$($last.Text)"
    if ($snippet.Length -gt 200) { $snippet = $snippet.Substring(0, 200) }
    throw "$Name.localhost:$ProxyPort did not answer with the expected page within $TimeoutSec s (last: $($last.Status) $snippet)"
}

function Wait-Deploy([string]$Site, [string]$Id, [int]$TimeoutSec) {
    $t0 = Get-Date
    $lastStep = ''
    while (((Get-Date) - $t0).TotalSeconds -lt $TimeoutSec) {
        $d = Invoke-ApiOk GET "/api/sites/$Site/deploys/$Id"
        $running = @($d.steps | Where-Object { $_.status -eq 'running' })
        if ($running.Count -gt 0) {
            $step = $running[0].name
            if ($running[0].detail) { $step += " ($($running[0].detail))" }
            if ($step -ne $lastStep) { Write-Info "$Site deploy #$($d.number): $step"; $lastStep = $step }
        }
        switch ($d.status) {
            'succeeded' { return $d }
            'failed' {
                $log = Invoke-Api GET "/api/sites/$Site/deploys/$Id/log"
                $tail = ($log.Text -split "`n" | Select-Object -Last 40) -join "`n"
                throw "deploy #$($d.number) of $Site failed: $($d.error.message)`n--- deploy log (last 40 lines) ---`n$tail"
            }
            'cancelled' { throw "deploy #$($d.number) of $Site was cancelled" }
        }
        Start-Sleep -Seconds 2
    }
    throw "deploy $Id of $Site did not finish within $TimeoutSec s"
}

function Show-Tail([string]$Path, [int]$Lines) {
    if (Test-Path -LiteralPath $Path) {
        Write-Host "--- $Path (last $Lines lines) ---" -ForegroundColor Yellow
        Get-Content -LiteralPath $Path -Tail $Lines -Encoding UTF8 | ForEach-Object { Write-Host "  $_" }
    } else {
        Write-Host "--- ${Path}: missing ---" -ForegroundColor Yellow
    }
}

function Show-Diagnostics([string[]]$Sites) {
    Write-Host '=================== diagnostics ===================' -ForegroundColor Yellow
    $svcs = @(Get-Service -Name 'NextServer*' -ErrorAction SilentlyContinue)
    if ($svcs.Count -eq 0) { Write-Host '  no NextServer services are registered' }
    foreach ($s in $svcs) { Write-Host "  service $($s.Name): $($s.Status)" }
    $ErrorActionPreference = 'Continue'
    & sc.exe queryex NextServer 2>&1 | ForEach-Object { Write-Host "  $_" }
    Show-Tail (Join-Path $Root 'logs\service.log') 80
    foreach ($site in $Sites) {
        Show-Tail (Join-Path $Root "logs\$site\app.log") 40
        $dl = Get-ChildItem -LiteralPath (Join-Path $Root "logs\$site") -Filter 'deploy-*.log' -ErrorAction SilentlyContinue |
            Sort-Object LastWriteTime | Select-Object -Last 1
        if ($dl) { Show-Tail $dl.FullName 60 }
        Show-Tail (Join-Path $Root "sites\$site\worker.log") 30
        & sc.exe queryex "NextServer-site-$site" 2>&1 | ForEach-Object { Write-Host "  $_" }
    }
    try {
        $events = @(Get-WinEvent -FilterHashtable @{ LogName = 'System'; ProviderName = 'Service Control Manager'; StartTime = $Started } -ErrorAction Stop |
            Where-Object { $_.Message -match 'NextServer' } | Select-Object -First 20)
        Write-Host "--- service manager events about NextServer since the start ($($events.Count)) ---" -ForegroundColor Yellow
        foreach ($e in $events) { Write-Host "  $($e.TimeCreated.ToString('HH:mm:ss')) [$($e.Id)] $($e.Message -replace '\s+', ' ')" }
    } catch {
        Write-Host '--- no service manager events about NextServer since the start ---' -ForegroundColor Yellow
    }
    Write-Host '===================================================' -ForegroundColor Yellow
}

# Runs one step. A step whose prerequisites did not pass is skipped. The
# body throws to fail; Diag names the sites whose logs help on failure.
function Invoke-Step([string]$Name, [string[]]$Needs, [string[]]$Diag, [scriptblock]$Body) {
    if (-not (Test-Wanted $Name)) { return }
    foreach ($n in $Needs) {
        $r = $script:results | Where-Object { $_.Step -eq $n } | Select-Object -First 1
        if ($null -eq $r -or $r.Result -ne 'PASS') {
            $script:results.Add([pscustomobject]@{ Step = $Name; Result = 'SKIP'; Seconds = 0; Detail = "needs $n" })
            Write-Host "`n=== ${Name}: SKIP (needs $n)" -ForegroundColor DarkYellow
            return
        }
    }
    Write-Host "`n=== $Name" -ForegroundColor Cyan
    $t0 = Get-Date
    $script:note = ''
    try {
        & $Body | Out-Null
        $secs = [math]::Round(((Get-Date) - $t0).TotalSeconds, 1)
        $script:results.Add([pscustomobject]@{ Step = $Name; Result = 'PASS'; Seconds = $secs; Detail = $script:note })
        Write-Host "PASS $Name ($secs s) $($script:note)" -ForegroundColor Green
    } catch {
        $secs = [math]::Round(((Get-Date) - $t0).TotalSeconds, 1)
        $msg = "$($_.Exception.Message)"
        $script:results.Add([pscustomobject]@{ Step = $Name; Result = 'FAIL'; Seconds = $secs; Detail = ($msg -split "`n")[0] })
        Write-Host "FAIL $Name ($secs s): $msg" -ForegroundColor Red
        Show-Diagnostics $Diag
    }
}

function Copy-Fixture([string]$From, [string]$To) {
    if (Test-Path -LiteralPath $To) { Remove-Item -LiteralPath $To -Recurse -Force }
    New-Item -ItemType Directory -Force -Path $To | Out-Null
    Get-ChildItem -LiteralPath $From -Force | Where-Object { $_.Name -notin @('node_modules', '.next', 'dist') } |
        Copy-Item -Destination $To -Recurse -Force
}

# Process IDs of a process and all its descendants.
function Get-Tree([int]$RootPid) {
    $all = @(Get-CimInstance Win32_Process | Select-Object ProcessId, ParentProcessId, Name)
    $ids = New-Object System.Collections.Generic.List[int]
    $ids.Add($RootPid)
    for ($i = 0; $i -lt $ids.Count; $i++) {
        foreach ($p in $all) { if ($p.ParentProcessId -eq $ids[$i] -and -not $ids.Contains([int]$p.ProcessId)) { $ids.Add([int]$p.ProcessId) } }
    }
    return $ids
}

# The DACL entries of a path, as SIDs.
function Get-AclEntries([string]$Path) {
    $acl = Get-Acl -LiteralPath $Path
    foreach ($r in $acl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier])) {
        [pscustomobject]@{ Sid = $r.IdentityReference.Value; Rights = "$($r.FileSystemRights)"; Inherited = $r.IsInherited }
    }
}

# Runs SQL with the bundled psql as the role in a connection string; the
# password goes in the environment only and is never printed.
function Invoke-SiteSql([string]$Url, [string]$Sql) {
    $u = [Uri]$Url
    $creds = $u.UserInfo.Split(':', 2)
    $psql = @(Get-ChildItem -Path (Join-Path $Root 'tools\postgres') -Filter psql.exe -Recurse | Select-Object -First 1)
    if ($psql.Count -eq 0) { throw 'psql.exe not found under tools\postgres' }
    $env:PGPASSWORD = [Uri]::UnescapeDataString($creds[1])
    try {
        $ErrorActionPreference = 'Continue'
        $out = & $psql[0].FullName -X -w -q -A -t -v ON_ERROR_STOP=1 -h localhost -p $u.Port -U $creds[0] -d $u.AbsolutePath.TrimStart('/') -c $Sql 2>&1
        $code = $LASTEXITCODE
    } finally { Remove-Item Env:PGPASSWORD -ErrorAction SilentlyContinue }
    return [pscustomobject]@{ Code = $code; Output = ("$out").Trim() }
}

# Waits until a site has no backup job waiting or running and
# returns its backup state.
function Wait-BackupIdle([string]$Site, [int]$TimeoutSec) {
    $t0 = Get-Date
    while (((Get-Date) - $t0).TotalSeconds -lt $TimeoutSec) {
        $b = Invoke-ApiOk GET "/api/sites/$Site/backups"
        if ($null -eq $b.active) { return $b }
        Start-Sleep -Milliseconds 300
    }
    throw "the backup job of $Site did not finish within $TimeoutSec s"
}

# The SID of a site's service account.
function Get-SiteSid([string]$Site) {
    return (New-Object Security.Principal.NTAccount("NT SERVICE\NextServer-site-$Site")).Translate([Security.Principal.SecurityIdentifier]).Value
}

## ---- docker step helpers

# An HTTP request to any URL, optionally with another Host header; returns
# Status (0 when nothing answered), Text and Json (when the body is JSON).
function Invoke-Http([string]$Method, [string]$Url, [string]$HostHeader = '', [int]$TimeoutMs = 15000) {
    $req = [Net.HttpWebRequest]::Create($Url)
    $req.Method = $Method
    if ($HostHeader) { $req.Host = $HostHeader }
    $req.Timeout = $TimeoutMs
    $req.ReadWriteTimeout = $TimeoutMs
    $req.AllowAutoRedirect = $false
    if ($Method -ne 'GET') { $req.ContentLength = 0 }
    try { $resp = $req.GetResponse() }
    catch {
        $we = Get-WebError $_
        if ($null -eq $we -or $null -eq $we.Response) { return [pscustomobject]@{ Status = 0; Text = $_.Exception.Message; Json = $null } }
        $resp = $we.Response
    }
    $code = [int]$resp.StatusCode
    $text = Read-Response $resp
    $json = $null
    try { if ($text -and $text.TrimStart().StartsWith('{')) { $json = $text | ConvertFrom-Json } } catch { }
    return [pscustomobject]@{ Status = $code; Text = $text; Json = $json }
}

# The fixture app's /data, from Docker (Url) or through NextServer's proxy
# (Host header), waiting until it answers with ok (and, with -Worker, a
# worker heartbeat from that platform) or the time is up. Returns the last
# answer's JSON, or $null.
function Wait-P4Data([string]$Url, [string]$HostHeader = '', [int]$TimeoutSec = 60, [string]$WorkerPlatform = '') {
    $t0 = Get-Date
    $last = $null
    do {
        $r = Invoke-Http GET $Url $HostHeader
        if ($r.Status -eq 200 -and $r.Json) {
            $last = $r.Json
            $workerOk = (-not $WorkerPlatform) -or ($last.worker.ok -and $last.worker.platform -eq $WorkerPlatform -and $last.worker.ageSeconds -lt 30)
            if ($last.ok -and $workerOk) { return $last }
        }
        Start-Sleep -Seconds 1
    } while (((Get-Date) - $t0).TotalSeconds -lt $TimeoutSec)
    return $last
}

# docker inspect of the fixture's containers (read-only): name -> State,
# Running, ExitCode, Restart, Labels, Id. A missing container is absent.
function Get-P4Containers {
    $ErrorActionPreference = 'Continue'
    $out = @{}
    foreach ($name in (Get-P4Fixture).Containers.Keys) {
        # Only these fields: the whole inspect JSON can hold keys that differ
        # only in case, which Windows PowerShell's ConvertFrom-Json refuses.
        $text = (& docker inspect --type container --format '{{.Id}}@@{{.State.Status}}@@{{.State.Running}}@@{{.State.ExitCode}}@@{{.HostConfig.RestartPolicy.Name}}@@{{json .Config.Labels}}' $name 2>$null | Out-String).Trim()
        if ($LASTEXITCODE -ne 0 -or -not $text) { continue }
        $f = $text -split '@@', 6
        $labels = @{}
        try { foreach ($p in ($f[5] | ConvertFrom-Json).PSObject.Properties) { $labels[$p.Name] = "$($p.Value)" } } catch { }
        $out[$name] = [pscustomobject]@{ Id = $f[0]; State = $f[1]; Running = ($f[2] -eq 'true'); ExitCode = $f[3]; Restart = $f[4]; Labels = $labels }
    }
    return $out
}

# Polls an import until its state is one of $Until or $Fail (or the time is
# up), printing each step as it starts and ends with its time. Adds the
# step times to $Timings (step -> seconds). Returns the last import.
function Wait-Import([string]$Id, [string[]]$Until, [string[]]$Fail, [int]$TimeoutSec, [hashtable]$Timings) {
    $t0 = Get-Date
    $seen = @{}
    $started = @{}
    $imp = $null
    while (((Get-Date) - $t0).TotalSeconds -lt $TimeoutSec) {
        $imp = Invoke-ApiOk GET "/api/imports/$Id"
        $now = ((Get-Date) - $t0).TotalSeconds
        foreach ($s in @($imp.steps)) {
            if ($s.status -eq 'running' -and -not $started.ContainsKey($s.name)) {
                $started[$s.name] = $now
                Write-Info ("  +{0,5:N1} s  {1}: {2}" -f $now, $s.name, $s.label)
            }
            if ($s.status -in @('done', 'skipped', 'failed') -and -not $seen.ContainsKey($s.name)) {
                $seen[$s.name] = $true
                $from = $now
                if ($started.ContainsKey($s.name)) { $from = $started[$s.name] }
                $secs = [math]::Round($now - $from, 1)
                if ($null -ne $Timings) { $Timings[$s.name] = $secs }
                $msg = ''
                if ($s.message) { $msg = " ($($s.message))" }
                Write-Info ("  +{0,5:N1} s  {1} {2} after {3:N1} s{4}" -f $now, $s.name, $s.status, $secs, $msg)
            }
        }
        if ($imp.state -in $Until -or $imp.state -in $Fail) { return $imp }
        Start-Sleep -Milliseconds 700
    }
    return $imp
}

function Remove-TestInstall {
    $existing = Get-Service -Name 'NextServer' -ErrorAction SilentlyContinue
    if ($existing) {
        Write-Info 'uninstalling a test installation left by an earlier run'
        $installedExe = Join-Path $Root 'nextserver.exe'
        $use = $Exe
        if (Test-Path -LiteralPath $installedExe) { $use = $installedExe }
        Invoke-Native $use @('uninstall', '--no-restart-prompt') | Out-Null
    }
    if (Test-Path -LiteralPath $Root) {
        Write-Info "removing $Root left by an earlier run"
        Remove-Item -LiteralPath $Root -Recurse -Force
    }
}

# ------------------------------------------------------------------ checks

$unknown = @($OnlySteps | Where-Object { $StepNames -notcontains $_ })
if ($unknown.Count -gt 0) {
    Write-Host "FAIL: -Only names unknown steps: $($unknown -join ', '). Steps: $($StepNames -join ', ')." -ForegroundColor Red
    exit 2
}
$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    Write-Host 'FAIL: run this script from an administrator PowerShell (right-click PowerShell or Terminal, "Run as administrator").' -ForegroundColor Red
    exit 2
}
$existing = Get-CimInstance Win32_Service -Filter "Name='NextServer'" -ErrorAction SilentlyContinue
if ($existing -and $existing.PathName -notlike "*$Root\*") {
    Write-Host "FAIL: a NextServer service is already installed ($($existing.PathName)). This script only tests in $Root and will not touch that installation; uninstall it first." -ForegroundColor Red
    exit 2
}
foreach ($p in @($AdminPort, $ProxyPort)) {
    $busy = Get-NetTCPConnection -LocalPort $p -State Listen -ErrorAction SilentlyContinue
    if ($busy -and -not $existing) {
        Write-Host "FAIL: port $p is already in use (process $($busy[0].OwningProcess)); free it and run again." -ForegroundColor Red
        exit 2
    }
}

Write-Host "NextServer service test, $(Get-Date -Format 'yyyy-MM-dd HH:mm:ss'). Expected runtime about 12 minutes (up to 20 with a build)."
Write-Host "Repository $Repo; install folder $Root; admin $AdminUrl; proxy port $ProxyPort."

# ------------------------------------------------------------------- steps

try {
    Invoke-Step 'build' @() @() {
        if ($Rebuild -or -not (Test-Path -LiteralPath $Exe)) {
            Write-Info 'building bin\nextserver.exe with build.ps1 -Web'
            & (Join-Path $Repo 'build.ps1') -Web
            if (-not (Test-Path -LiteralPath $Exe)) { throw 'build.ps1 did not produce bin\nextserver.exe' }
            $script:note = 'built'
        } else {
            $script:note = 'existing binary'
        }
        $v = Invoke-Native $Exe @('version')
        if ($v.Code -ne 0) { throw "nextserver version failed with exit code $($v.Code)" }
    }

    Invoke-Step 'install' @('build') @() {
        Remove-TestInstall
        $script:installed = $true # from here on, always uninstall
        $r = Invoke-Native $Exe @('install', '--dir', $Root, '--admin-port', "$AdminPort", '--proxy-port', "$ProxyPort")
        if ($r.Code -ne 0) { throw "nextserver install failed with exit code $($r.Code)" }
        $svc = Get-CimInstance Win32_Service -Filter "Name='NextServer'"
        Write-Info "service: $($svc.State), start mode $($svc.StartMode), account $($svc.StartName), command $($svc.PathName)"
        if ($svc.StartName -ne 'LocalSystem' -or $svc.StartMode -ne 'Auto') { throw "unexpected service configuration: $($svc.StartName) $($svc.StartMode)" }
    }

    Invoke-Step 'health' @('install') @() {
        $t0 = Get-Date
        $h = $null
        while (((Get-Date) - $t0).TotalSeconds -lt 120) {
            try { $h = Invoke-RestMethod -Uri "$AdminUrl/api/health" -TimeoutSec 5; if ($h.status -eq 'ok') { break } } catch { }
            Start-Sleep -Milliseconds 500
        }
        if ($null -eq $h -or $h.status -ne 'ok') { throw "$AdminUrl/api/health did not answer ok within 120 s" }
        if ($h.mode -ne 'service') { throw "health reports mode '$($h.mode)', want 'service'" }
        $script:note = "version $($h.version), mode $($h.mode)"
    }

    Invoke-Step 'setup' @('health') @() {
        $s = Invoke-ApiOk GET '/api/session'
        if (-not $s.setupRequired) { throw 'a fresh install should ask for the admin password' }
        $script:csrf = $s.csrfToken
        $s2 = Invoke-ApiOk POST '/api/setup' @{ password = $Password }
        if (-not $s2.authenticated) { throw 'setup did not sign in' }
        if ($s2.csrfToken) { $script:csrf = $s2.csrfToken }
        $script:signedIn = $true
        $sites = Invoke-ApiOk GET '/api/sites'
        Write-Info "signed in; $(@($sites.sites).Count) sites"
    }

    Invoke-Step 'create' @('setup') $AllSites {
        New-Item -ItemType Directory -Force -Path $Work | Out-Null
        $nextFixture = Join-Path $Repo 'scripts\fixtures\next-app'
        foreach ($n in $NextSites) { Copy-Fixture $nextFixture (Join-Path $Work $n) }
        # An image the redeploy step expects to be shared between releases.
        New-Item -ItemType Directory -Force -Path (Join-Path $Work 'alpha\public') | Out-Null
        [IO.File]::WriteAllText((Join-Path $Work 'alpha\public\link-check.png'), 'NextServer link check')
        # alpha's release command counts its deploys in a file in the storage
        # folder (CHECK_FILE, inside NEXTSERVER_STORAGE; NextServer makes its
        # folder): the accounts step expects 1, the redeploy step 2.
        $checkJs = @(
            'import { existsSync, readFileSync, writeFileSync } from "node:fs";',
            'import { resolve } from "node:path";',
            'const dir = process.env.NEXTSERVER_STORAGE, file = process.env.CHECK_FILE;',
            'if (!dir || !file || !resolve(file).toLowerCase().startsWith(resolve(dir).toLowerCase() + "\\")) { console.error(`storage check: NEXTSERVER_STORAGE=${dir} CHECK_FILE=${file}`); process.exit(1); }',
            'const n = existsSync(file) ? Number(readFileSync(file, "utf8")) : 0;',
            'writeFileSync(file, String(n + 1));',
            'console.log(`storage check: read ${n}, wrote ${n + 1} to ${file}`);'
        ) -join "`n"
        [IO.File]::WriteAllText((Join-Path $Work 'alpha\storage-check.mjs'), $checkJs)
        Copy-Fixture (Join-Path $Repo 'scripts\fixtures\static-site') (Join-Path $Work $StaticSite)
        $deploys = @{}
        foreach ($n in $AllSites) {
            $body = @{ name = $n; source = @{ kind = 'folder'; path = (Join-Path $Work $n) } }
            if ($n -eq 'alpha') {
                $body.config = @{ releaseCommand = 'node storage-check.mjs' }
                $body.env = @{ CHECK_FILE = (Join-Path $Root 'sites\alpha\storage\check\count.txt') }
            }
            $r = Invoke-ApiOk POST '/api/sites' $body
            Write-Info "created $n ($($r.site.type)); deploy #$($r.deploy.number) queued"
            $deploys[$n] = $r.deploy.id
        }
        foreach ($n in $AllSites) {
            $t0 = Get-Date
            Wait-Deploy $n $deploys[$n] 1200 | Out-Null
            $secs = Wait-SiteAnswers $n 60
            Write-Info ("{0}: deployed in {1:N0} s, answers through the proxy" -f $n, ((Get-Date) - $t0).TotalSeconds)
        }
        foreach ($n in $AllSites) { if (-not (Test-SiteAnswers $n)) { throw "$n stopped answering" } }
        $script:note = "$($AllSites -join ', ') answer at <name>.localhost:$ProxyPort"
    }

    Invoke-Step 'accounts' @('create') $NextSites {
        $problems = @()
        foreach ($n in $NextSites) {
            $site = Invoke-ApiOk GET "/api/sites/$n"
            if ($null -eq $site.process) { $problems += "$n has no process"; continue }
            $want = "NT SERVICE\NextServer-site-$n"
            foreach ($id in (Get-Tree ([int]$site.process.pid))) {
                $p = Get-Process -Id $id -IncludeUserName -ErrorAction SilentlyContinue
                if ($null -eq $p) { continue }
                Write-Info "$n pid $id $($p.ProcessName).exe runs as $($p.UserName)"
                if ($p.UserName -ne $want) { $problems += "$n pid $id ($($p.ProcessName)) runs as '$($p.UserName)', want $want" }
            }
            $w = Get-CimInstance Win32_Service -Filter "Name='NextServer-site-$n'"
            $wp = Get-Process -Id ([int]$w.ProcessId) -IncludeUserName -ErrorAction SilentlyContinue
            if ($wp) { Write-Info "$n worker service pid $($w.ProcessId) runs as $($wp.UserName) (configured $($w.StartName))" }
        }
        $sysNodes = @(Get-Process -Name node -IncludeUserName -ErrorAction SilentlyContinue | Where-Object { $_.UserName -eq 'NT AUTHORITY\SYSTEM' -and $_.Path -like "$Root\*" })
        if ($sysNodes.Count -gt 0) { $problems += "$($sysNodes.Count) node.exe from $Root run as SYSTEM" }
        foreach ($path in @($Root, (Join-Path $Root 'data'), (Join-Path $Root 'sites\alpha'), (Join-Path $Root 'tools'))) {
            Write-Info "icacls $path"
            Invoke-Native 'icacls.exe' @($path) | Out-Null
        }
        $data = @(Get-AclEntries (Join-Path $Root 'data'))
        if (@($data | Where-Object { $_.Sid -like 'S-1-5-80-*' -or $_.Sid -eq 'S-1-5-32-545' }).Count -gt 0) { $problems += 'a site account or the Users group has an entry on the data folder' }
        $alpha = @(Get-AclEntries (Join-Path $Root 'sites\alpha'))
        if (@($alpha | Where-Object { $_.Sid -eq (Get-SiteSid 'alpha') -and -not $_.Inherited }).Count -ne 1) { $problems += 'alpha has no entry of its own on its folder' }
        if (@($alpha | Where-Object { $_.Sid -eq (Get-SiteSid 'beta') }).Count -ne 0) { $problems += "beta has an entry on alpha's folder" }
        $tools = @(Get-AclEntries (Join-Path $Root 'tools'))
        if (@($tools | Where-Object { $_.Sid -eq 'S-1-5-32-545' -and -not $_.Inherited }).Count -ne 1) { $problems += 'tools lacks its Users read-and-execute entry' }
        if (@($tools | Where-Object { $_.Sid -like 'S-1-5-80-*' }).Count -ne 0) { $problems += 'tools still has per-site entries' }
        $owner = (Get-Acl -LiteralPath $Root).GetOwner([Security.Principal.SecurityIdentifier]).Value
        Write-Info "owner of $Root is $owner"
        if ($owner -ne 'S-1-5-32-544') { $problems += "the owner of $Root is $owner, not Administrators" }
        # The storage folder: there, alpha's account can write it (its release
        # command wrote the counter), no other site's account can read it.
        $storage = Join-Path $Root 'sites\alpha\storage'
        $count = Join-Path $storage 'check\count.txt'
        if (-not (Test-Path -LiteralPath $storage -PathType Container)) { $problems += 'alpha has no storage folder' }
        else {
            Write-Info "icacls $storage"
            Invoke-Native 'icacls.exe' @($storage) | Out-Null
            $st = @(Get-AclEntries $storage)
            if (@($st | Where-Object { $_.Sid -eq (Get-SiteSid 'alpha') }).Count -eq 0) { $problems += "alpha's account has no entry on its storage folder" }
            if (@($st | Where-Object { $_.Sid -eq (Get-SiteSid 'beta') -or $_.Sid -eq 'S-1-5-32-545' -or $_.Sid -eq 'S-1-5-11' -or $_.Sid -eq 'S-1-1-0' }).Count -ne 0) { $problems += "beta, Users, Authenticated Users or Everyone has an entry on alpha's storage folder" }
            $api = Invoke-ApiOk GET '/api/sites/alpha/storage'
            if ($api.path -ne $storage) { $problems += "GET /api/sites/alpha/storage says $($api.path)" }
            if (-not (Test-Path -LiteralPath $count)) { $problems += "alpha's release command left no storage\check\count.txt" }
            else {
                $c = (Get-Content -Raw -LiteralPath $count).Trim()
                $fileOwner = (Get-Acl -LiteralPath $count).GetOwner([Security.Principal.NTAccount]).Value
                Write-Info "storage\check\count.txt says $c (owner $fileOwner); API: $($api.bytes) bytes in $($api.files) files"
                if ($c -ne '1') { $problems += "storage\check\count.txt says '$c' after the first deploy, want 1" }
            }
        }
        if ($problems.Count -gt 0) { throw ($problems -join '; ') }
        $script:note = 'node.exe runs as each site''s own service account; alpha''s storage folder is its own'
    }

    Invoke-Step 'redeploy' @('create') @('alpha') {
        $r = Invoke-ApiOk POST '/api/sites/alpha/redeploy' @{}
        $id = $r.deploy.id
        $ok = 0; $fail = 0; $first = ''
        $lastPoll = Get-Date
        $done = $false
        $doneAt = $null
        while ($true) {
            $g = Get-Site 'alpha'
            if ($g.Status -eq 200 -and $g.Text.Contains('S1 fixture OK')) { $ok++ } else {
                $fail++
                if (-not $first) { $first = "$($g.Status) $($g.Text)"; if ($first.Length -gt 200) { $first = $first.Substring(0, 200) } }
            }
            if (-not $done -and ((Get-Date) - $lastPoll).TotalSeconds -ge 1) {
                $lastPoll = Get-Date
                $d = Invoke-ApiOk GET "/api/sites/alpha/deploys/$id"
                if ($d.status -eq 'succeeded') { $done = $true; $doneAt = Get-Date }
                elseif ($d.status -in @('failed', 'cancelled')) { throw "redeploy $($d.status): $($d.error.message)" }
            }
            if ($done -and ((Get-Date) - $doneAt).TotalSeconds -ge 3) { break }
            if (((Get-Date) - $lastPoll).TotalSeconds -gt 900) { throw 'redeploy did not finish within 15 minutes' }
        }
        Write-Info "requests during the redeploy: $ok ok, $fail failed"
        if ($fail -ne 0) { throw "$fail of $($ok + $fail) requests failed during the redeploy (first: $first)" }
        if ($ok -eq 0) { throw 'no request succeeded during the redeploy' }
        # The unchanged image is shared with the previous release, read-only,
        # and the site's account can read it through the new release.
        $copies = @(Get-ChildItem -LiteralPath (Join-Path $Root 'sites\alpha\releases') -Directory |
            ForEach-Object { Join-Path $_.FullName 'public\link-check.png' } | Where-Object { Test-Path -LiteralPath $_ })
        if ($copies.Count -lt 2) { throw "expected link-check.png in two releases, found $($copies.Count)" }
        $names = @(& fsutil.exe hardlink list $copies[0] 2>$null)
        Write-Info "link-check.png has $($names.Count) names: $($names -join ', ')"
        if ($names.Count -lt 2) { throw 'link-check.png is not shared between releases (one name only)' }
        foreach ($c in $copies) { if (-not (Get-Item -LiteralPath $c).IsReadOnly) { throw "$c is not read-only" } }
        $img = Get-Site 'alpha' '/link-check.png'
        if ($img.Status -ne 200 -or -not $img.Text.Contains('NextServer link check')) { throw "alpha did not serve link-check.png: $($img.Status)" }
        # The release command read the first deploy's counter from the storage folder.
        $count = Join-Path $Root 'sites\alpha\storage\check\count.txt'
        $c = if (Test-Path -LiteralPath $count) { (Get-Content -Raw -LiteralPath $count).Trim() } else { '(missing)' }
        Write-Info "storage\check\count.txt says $c after the redeploy"
        if ($c -ne '2') { throw "storage\check\count.txt says '$c' after the redeploy, want 2 (kept from the first deploy and counted up)" }
        $script:note = "$ok requests, 0 failed; link-check.png shared ($($names.Count) names), read-only, served; storage counter kept (2)"
    }

    Invoke-Step 'crash' @('create') @('alpha') {
        $site = Invoke-ApiOk GET '/api/sites/alpha'
        if ($null -eq $site.process) { throw 'alpha has no process' }
        $old = [int]$site.process.pid
        Write-Info "ending alpha's node.exe (pid $old) as if it crashed"
        $k = Invoke-Native 'taskkill.exe' @('/F', '/PID', "$old")
        if ($k.Code -ne 0) { throw "taskkill could not end pid $old" }
        Start-Sleep -Milliseconds 200
        $secs = Wait-SiteAnswers 'alpha' 60
        $site = Invoke-ApiOk GET '/api/sites/alpha'
        if ($null -eq $site.process -or [int]$site.process.pid -eq $old) { throw 'alpha answers, but not from a new process' }
        Write-Info ("alpha answers again after {0:N1} s from pid {1} (restarts: {2})" -f $secs, $site.process.pid, $site.process.restarts)
        $script:note = ("answered again after {0:N1} s" -f $secs)
    }

    Invoke-Step 'restart' @('create') $AllSites {
        $t0 = Get-Date
        Write-Info 'stopping the NextServer service'
        Stop-Service -Name NextServer -WarningAction SilentlyContinue
        $stopped = ((Get-Date) - $t0).TotalSeconds
        $left = @(Get-Service -Name 'NextServer-site-*' | Where-Object { $_.Status -ne 'Stopped' })
        if ($left.Count -gt 0) { throw "site services still running after the main service stopped: $($left.Name -join ', ')" }
        $orphans = @(Get-Process -Name node -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "$Root\*" })
        if ($orphans.Count -gt 0) { throw "$($orphans.Count) node.exe still run after the service stopped" }
        Write-Info ("stopped in {0:N1} s with no site process left; starting it" -f $stopped)
        Start-Service -Name NextServer
        foreach ($n in $AllSites) {
            $secs = Wait-SiteAnswers $n 300
            Write-Info ("{0} answers {1:N1} s after the start" -f $n, $secs)
        }
        $script:note = ("all sites back {0:N0} s after the stop" -f ((Get-Date) - $t0).TotalSeconds)
    }

    Invoke-Step 'delete' @('create') @('beta') {
        $betaSid = Get-SiteSid 'beta'
        $r = Invoke-Api DELETE '/api/sites/beta' @{ confirm = 'beta' } 120
        if ($r.Status -ne 204) { throw "DELETE /api/sites/beta answered $($r.Status): $($r.Text)" }
        $script:deleted += 'beta'
        $t0 = Get-Date
        while (Get-Service -Name 'NextServer-site-beta' -ErrorAction SilentlyContinue) {
            if (((Get-Date) - $t0).TotalSeconds -gt 60) { throw 'the service NextServer-site-beta still exists 60 s after the delete' }
            Start-Sleep -Milliseconds 500
        }
        while (Test-Path -LiteralPath (Join-Path $Root 'sites\beta')) {
            if (((Get-Date) - $t0).TotalSeconds -gt 60) { throw "$Root\sites\beta still exists 60 s after the delete" }
            Start-Sleep -Milliseconds 500
        }
        $g = Get-Site 'beta'
        if ($g.Status -ne 404) { throw "the deleted site answered $($g.Status)" }
        Invoke-Native 'icacls.exe' @($Root) | Out-Null
        if (@(Get-AclEntries $Root | Where-Object { $_.Sid -eq $betaSid }).Count -ne 0) { throw "beta's account still has an entry on $Root" }
        foreach ($n in @('alpha', 'docs')) { if (-not (Test-SiteAnswers $n)) { throw "$n stopped answering after beta was deleted" } }
        $script:note = 'service, folder, permission entry and route gone; other sites unaffected'
    }

    Invoke-Step 'postgres' @('create') @('alpha') {
        $pgPort = 15433
        $busy = Get-NetTCPConnection -LocalPort $pgPort -State Listen -ErrorAction SilentlyContinue
        if ($busy) { throw "port $pgPort is in use (process $($busy[0].OwningProcess))" }
        $data = Join-Path $Root 'pgdata'
        $t0 = Get-Date
        $r = Invoke-Api POST '/api/postgres/enable' @{ dataDir = $data; port = $pgPort } 120
        if ($r.Status -ne 202) { throw "POST /api/postgres/enable answered $($r.Status): $($r.Text)" }
        $last = ''
        while ($true) {
            $pg = Invoke-ApiOk GET '/api/postgres'
            if ($pg.state -ne $last) { Write-Info "database server: $($pg.state)"; $last = $pg.state }
            if ($pg.state -eq 'running') { break }
            if ($pg.state -in @('failed', 'crashed', 'runtime_missing', 'off')) { throw "the database server is $($pg.state): $($pg.error.message) $($pg.runtime.missing -join ', ')" }
            if (((Get-Date) - $t0).TotalSeconds -gt 600) { throw 'the database server did not run within 10 minutes' }
            Start-Sleep -Milliseconds 500
        }
        Write-Info ("running {0:N0} s after enable (version {1})" -f ((Get-Date) - $t0).TotalSeconds, $pg.version)
        $problems = @()
        $want = 'NT SERVICE\NextServer-postgres'
        $procs = @(Get-Process -Name postgres -IncludeUserName -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "$Root\*" })
        if ($procs.Count -eq 0) { throw "no postgres.exe from $Root runs" }
        foreach ($p in $procs) {
            if ($p.UserName -ne $want) { $problems += "postgres pid $($p.Id) runs as '$($p.UserName)', want $want" }
        }
        Write-Info "$($procs.Count) postgres.exe run as $(($procs | Select-Object -ExpandProperty UserName -Unique) -join ', ')"
        $w = Get-CimInstance Win32_Service -Filter "Name='NextServer-postgres'"
        if (-not $w) { throw 'the service NextServer-postgres does not exist' }
        Write-Info "service NextServer-postgres: $($w.State), account $($w.StartName), start mode $($w.StartMode)"
        $pgSid = (New-Object Security.Principal.NTAccount($want)).Translate([Security.Principal.SecurityIdentifier]).Value
        Invoke-Native 'icacls.exe' @($data) | Out-Null
        if (@(Get-AclEntries $data | Where-Object { $_.Sid -eq $pgSid }).Count -eq 0) { $problems += 'the PostgreSQL account has no entry on the data folder' }
        if (@(Get-AclEntries (Join-Path $Root 'data') | Where-Object { $_.Sid -eq $pgSid }).Count -ne 0) { $problems += 'the PostgreSQL account has an entry on data\' }

        $r = Invoke-Api POST '/api/sites/alpha/database' @{} 120
        if ($r.Status -ne 201) { throw "POST /api/sites/alpha/database answered $($r.Status): $($r.Text)" }
        $db = ($r.Text | ConvertFrom-Json).database
        $vars = Invoke-ApiOk GET '/api/sites/alpha/env'
        if (-not ($vars.vars | Where-Object { $_.key -eq 'DATABASE_URL' })) { $problems += 'alpha has no DATABASE_URL variable' }
        $site = Invoke-ApiOk GET '/api/sites/alpha'
        Write-Info "alpha database $($db.name); pending: $($site.pending.action)"
        $url = (Invoke-ApiOk GET '/api/sites/alpha/database/connection').url
        $val = (Invoke-ApiOk GET '/api/sites/alpha/env/DATABASE_URL').value
        if ($url -ne $val) { $problems += 'DATABASE_URL differs from the connection string' }
        Invoke-ApiOk POST '/api/sites/alpha/restart' @{} | Out-Null
        Wait-SiteAnswers 'alpha' 120 | Out-Null
        # Sign in as alpha's role with the bundled psql; the password goes in
        # the environment only and is never printed.
        $u = [Uri]$url
        $creds = $u.UserInfo.Split(':', 2)
        $psql = @(Get-ChildItem -Path (Join-Path $Root 'tools\postgres') -Filter psql.exe -Recurse | Select-Object -First 1)
        if ($psql.Count -eq 0) { throw 'psql.exe not found under tools\postgres' }
        $env:PGPASSWORD = [Uri]::UnescapeDataString($creds[1])
        try {
            $who = & $psql[0].FullName -X -w -A -t -h localhost -p $pgPort -U $creds[0] -d $u.AbsolutePath.TrimStart('/') -c 'SELECT current_user' 2>&1
            $code = $LASTEXITCODE
        } finally { Remove-Item Env:PGPASSWORD -ErrorAction SilentlyContinue }
        if ($code -ne 0 -or "$who".Trim() -ne $db.role) { $problems += "alpha's role could not sign in to its database (exit $code)" }
        if ($problems.Count -gt 0) { throw ($problems -join '; ') }
        $script:pgData = $data
        $script:pgSid = $pgSid
        $script:pgPort = $pgPort
        $script:note = 'postgres.exe runs as NT SERVICE\NextServer-postgres; alpha got DATABASE_URL and signed in'
    }

    Invoke-Step 'backup' @('postgres') @('alpha') {
        $dest = Join-Path $Root 'backup-test'
        $url = (Invoke-ApiOk GET '/api/sites/alpha/database/connection').url
        $r = Invoke-SiteSql $url "CREATE TABLE IF NOT EXISTS notes (id int PRIMARY KEY, body text NOT NULL); TRUNCATE notes; INSERT INTO notes SELECT g, 'note ' || g FROM generate_series(1, 5000) g;"
        if ($r.Code -ne 0) { throw "could not write rows as alpha (exit $($r.Code))" }
        $fingerprint = { (Invoke-SiteSql $url "SELECT count(*) || ':' || md5(string_agg(id::text || body, ',' ORDER BY id)) FROM notes;").Output }
        $original = & $fingerprint
        # A setting and a storage file, like a secret the app generated.
        $settingValue = 'svc-test-' + [guid]::NewGuid().ToString('N')
        Invoke-ApiOk PATCH '/api/sites/alpha/env' @{ set = @{ SVC_TEST_SECRET = $settingValue } } | Out-Null
        $storeDir = Join-Path $Root 'sites\alpha\storage\secrets'
        New-Item -ItemType Directory -Force -Path $storeDir | Out-Null
        $storeFile = Join-Path $storeDir 'app-secrets.json'
        Set-Content -LiteralPath $storeFile -Value '{"key":"generated-1"}' -Encoding ascii -NoNewline
        $pw = Invoke-Api PUT '/api/backups/password' @{ password = 'service test backup password' }
        if ($pw.Status -ne 200 -or $pw.Text.Contains('service test backup password')) { throw "setting the backup password answered $($pw.Status)" }
        Invoke-ApiOk PUT '/api/backups/settings' @{ schedule = @{ kind = 'off' }; destination = $dest; keep = 3 } | Out-Null
        $test = Invoke-ApiOk POST '/api/backups/test' @{ destination = $dest }
        if (-not $test.ok) { throw "Test destination failed on $dest`: $($test.error.message)" }
        $missing = Invoke-ApiOk POST '/api/backups/test' @{ destination = 'Q:\nextserver-no-such-drive' }
        Write-Info "Test destination: ok on $dest; on a missing drive: $($missing.error.message)"

        $t0 = Get-Date
        $r = Invoke-Api POST '/api/sites/alpha/backups' @{}
        if ($r.Status -ne 202) { throw "back up now answered $($r.Status): $($r.Text)" }
        $b = Wait-BackupIdle 'alpha' 300
        $run = $b.runs[0]
        if ($run.status -ne 'succeeded') { throw "the backup failed: $($run.error.message)" }
        foreach ($part in @('database', 'settings', 'storage', 'site')) {
            if ($run.parts -notcontains $part) { throw "the backup has no $part part (parts: $($run.parts -join ', '))" }
        }
        $file = Join-Path $dest $run.file
        if ($run.file -notlike 'nextserver-alpha-*.nsbackup' -or -not (Test-Path -LiteralPath $file)) { throw "no backup file $file" }
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        $zip = [IO.Compression.ZipFile]::OpenRead($file)
        try {
            $entry = $zip.GetEntry('manifest.json')
            if ($null -eq $entry) { throw 'the backup has no manifest.json' }
            $sr = New-Object IO.StreamReader($entry.Open())
            $manifest = $sr.ReadToEnd() | ConvertFrom-Json
            $sr.Close()
        } finally { $zip.Dispose() }
        if ($manifest.site -ne 'alpha' -or $manifest.format -ne 'nextserver-site-backup' -or -not $manifest.keyId) { throw 'the manifest does not describe alpha' }
        if (([IO.File]::ReadAllText($file)).Contains($settingValue)) { throw 'the backup file holds the setting in plain text' }
        Write-Info ("backup {0}: {1:N0} bytes, parts {2}, in {3:N1} s (recorded {4} ms)" -f $run.file, $run.sizeBytes, ($run.parts -join ', '), ((Get-Date) - $t0).TotalSeconds, $run.durationMs)
        $staging = @(Get-ChildItem -LiteralPath (Join-Path $Root 'data\backup-staging') -ErrorAction SilentlyContinue)
        if ($staging.Count -ne 0) { throw "the staging folder is not empty: $($staging.Name -join ', ')" }

        # Change the data, the setting and the storage file; restore those parts.
        $r = Invoke-SiteSql $url "DELETE FROM notes WHERE id % 2 = 0; UPDATE notes SET body = 'changed';"
        if ((& $fingerprint) -eq $original) { throw 'changing the data did not change it' }
        Invoke-ApiOk PATCH '/api/sites/alpha/env' @{ set = @{ SVC_TEST_SECRET = 'changed' } } | Out-Null
        Set-Content -LiteralPath $storeFile -Value '{"key":"generated-2"}' -Encoding ascii -NoNewline
        $plan = Invoke-ApiOk POST '/api/sites/alpha/backups/plan' @{ file = $run.file }
        if ($plan.settings.state -ne 'ready' -or $plan.settings.replace -notcontains 'SVC_TEST_SECRET') { throw "the restore plan does not show the changed setting (state $($plan.settings.state))" }
        $t1 = Get-Date
        $r = Invoke-Api POST '/api/sites/alpha/restore' @{ file = $run.file; parts = @('database', 'settings', 'storage'); confirm = 'alpha' }
        if ($r.Status -ne 202) { throw "restore answered $($r.Status): $($r.Text)" }
        $b = Wait-BackupIdle 'alpha' 600
        $rr = @($b.runs | Where-Object { $_.kind -eq 'restore' })[0]
        if ($rr.status -ne 'succeeded') { throw "the restore failed ($($rr.databaseState)): $($rr.error.message) $(($rr.partResults | ForEach-Object { "$($_.part)=$($_.status)" }) -join ' ')" }
        Write-Info ("restore of database, settings and storage with safety backup {0}: {1:N1} s" -f $rr.safetyFile, ((Get-Date) - $t1).TotalSeconds)
        if ((& $fingerprint) -ne $original) { throw 'the original rows are not back after the restore' }
        if ((Invoke-ApiOk GET '/api/sites/alpha/env/SVC_TEST_SECRET').value -ne $settingValue) { throw 'the setting is not back after the restore' }
        if ((Get-Content -LiteralPath $storeFile -Raw) -ne '{"key":"generated-1"}') { throw 'the storage file is not back after the restore' }
        $before = @(Get-ChildItem -LiteralPath (Join-Path $Root 'sites\alpha') -Directory -Filter 'storage.before-restore-*')
        if ($before.Count -ne 1) { throw "expected one storage.before-restore folder, found $($before.Count)" }
        if ((Invoke-ApiOk GET '/api/sites/alpha/env/DATABASE_URL').value -ne $url) { throw 'DATABASE_URL changed' }
        Wait-SiteAnswers 'alpha' 120 | Out-Null
        Invoke-ApiOk PATCH '/api/sites/alpha/env' @{ delete = @('SVC_TEST_SECRET') } | Out-Null
        $script:note = "backup $($run.sizeBytes) bytes; database, setting and storage file back after the restore; alpha answers"
    }

    Invoke-Step 'backup-share' @('backup') @('alpha') {
        $share = $env:NEXTSERVER_TEST_SHARE
        if (-not $share -or -not $env:NEXTSERVER_TEST_SHARE_USER -or -not $env:NEXTSERVER_TEST_SHARE_PASSWORD) {
            Write-Info 'skipped: set NEXTSERVER_TEST_SHARE, NEXTSERVER_TEST_SHARE_USER and NEXTSERVER_TEST_SHARE_PASSWORD to run it'
            $script:note = 'skipped (no share given)'
            return
        }
        if ($share -notmatch '^\\\\([^\\]+)\\[^\\]+') { throw 'NEXTSERVER_TEST_SHARE must look like \\server\share' }
        $server = $Matches[1].ToLower()
        $dest = $share.TrimEnd('\') + '\nextserver-service-test'
        # The body holds the password: send it without printing it.
        $r = Invoke-Api PUT "/api/backups/signins/$server" @{ username = $env:NEXTSERVER_TEST_SHARE_USER; password = $env:NEXTSERVER_TEST_SHARE_PASSWORD }
        if ($r.Status -ne 200) { throw "saving the sign-in answered $($r.Status)" }
        if ($r.Text.Contains($env:NEXTSERVER_TEST_SHARE_PASSWORD)) { throw 'the API returned the password' }
        try {
            $test = Invoke-ApiOk POST '/api/backups/test' @{ destination = $dest }
            if (-not $test.ok) { throw "Test destination failed on $dest`: $($test.error.message)" }
            Invoke-ApiOk PUT '/api/sites/alpha/backups/settings' @{ schedule = $null; destination = $dest; keep = $null } | Out-Null
            $t0 = Get-Date
            Invoke-Api POST '/api/sites/alpha/backups' @{} | Out-Null
            $b = Wait-BackupIdle 'alpha' 600
            $run = $b.runs[0]
            if ($run.status -ne 'succeeded') { throw "the backup to the share failed: $($run.error.message)" }
            $files = Invoke-ApiOk GET '/api/sites/alpha/backups/files'
            if (-not ($files.files | Where-Object { $_.name -eq $run.file })) { throw "the share does not list $($run.file)" }
            $plan = Invoke-ApiOk POST '/api/sites/alpha/backups/plan' @{ path = "$dest\$($run.file)" }
            if ($plan.site -ne 'alpha' -or @($plan.parts).Count -lt 2) { throw 'the restore plan of the file on the share is wrong' }
            Write-Info ("backed up to {0}\{1} ({2:N0} bytes) in {3:N1} s; read back by its path: parts {4}" -f $dest, $run.file, $run.sizeBytes, ((Get-Date) - $t0).TotalSeconds, (($plan.parts | ForEach-Object { $_.part }) -join ', '))
            $script:note = "backup on $dest"
        } finally {
            Invoke-Api PUT '/api/sites/alpha/backups/settings' @{ schedule = $null; destination = $null; keep = $null } | Out-Null
            Invoke-Api DELETE "/api/backups/signins/$server" | Out-Null
        }
    }
    Invoke-Step 'redis' @('create') @('cache') {
        $problems = @()
        $site = 'cache'
        Copy-Fixture (Join-Path $Repo 'internal\engine\testdata\redis-app') (Join-Path $Work $site)
        # The site's own requests: its page answers "ok" (not Get-Expected).
        $expectSite = {
            param([string]$Path, [string]$Want, [int]$TimeoutSec = 60)
            $t = Get-Date
            $g = $null
            while (((Get-Date) - $t).TotalSeconds -lt $TimeoutSec) {
                $g = Get-Site $site $Path
                if ($g.Status -eq 200 -and $g.Text -eq $Want) { return }
                Start-Sleep -Milliseconds 500
            }
            throw "$site$Path did not answer '$Want' within $TimeoutSec s (last: $($g.Status) $($g.Text))"
        }
        $waitRedis = {
            param([scriptblock]$Ok, [int]$TimeoutSec, [string]$What)
            $t = Get-Date
            while (((Get-Date) - $t).TotalSeconds -lt $TimeoutSec) {
                $r = Invoke-ApiOk GET "/api/sites/$site/redis"
                if (& $Ok $r) { return $r }
                if ($r.state -in @('failed', 'crashed')) { throw "Redis is $($r.state): $($r.error.message)" }
                Start-Sleep -Milliseconds 500
            }
            throw "Redis was not $What within $TimeoutSec s (state $($r.state))"
        }
        $servers = { @(Get-Process -Name redis-server -IncludeUserName -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "$Root\*" }) }

        $t0 = Get-Date
        $c = Invoke-ApiOk POST '/api/sites' @{ name = $site; source = @{ kind = 'folder'; path = (Join-Path $Work $site) }; redis = $true;
            config = @{ backgroundProcesses = @(@{ name = 'worker'; command = 'node worker.js' }) } }
        if (-not $c.site.redis.needed) { $problems += 'the project was not seen as using Redis' }
        Wait-Deploy $site $c.deploy.id 1200 | Out-Null
        & $expectSite '/' 'ok' 120
        $r = & $waitRedis { param($x) $x.state -eq 'running' } 120 'running'
        Write-Info ("{0} deployed with Redis {1} on port {2} in {3:N0} s" -f $site, $r.version, $r.port, ((Get-Date) - $t0).TotalSeconds)

        # Who runs it, and where it listens.
        $procs = & $servers
        if ($procs.Count -ne 1) { throw "$($procs.Count) redis-server.exe from $Root run, want 1" }
        $want = "NT SERVICE\NextServer-site-$site"
        Write-Info "redis-server.exe pid $($procs[0].Id) runs as $($procs[0].UserName)"
        if ($procs[0].UserName -ne $want) { $problems += "redis-server.exe runs as '$($procs[0].UserName)', want $want" }
        $listen = @(Get-NetTCPConnection -State Listen -OwningProcess $procs[0].Id -ErrorAction SilentlyContinue)
        Write-Info "it listens on $(($listen | ForEach-Object { "$($_.LocalAddress):$($_.LocalPort)" }) -join ', ')"
        if ($listen.Count -eq 0 -or @($listen | Where-Object { $_.LocalAddress -ne '127.0.0.1' }).Count -gt 0) { $problems += 'redis-server.exe does not listen on 127.0.0.1 only' }
        if (-not ($listen | Where-Object { $_.LocalPort -eq $r.port })) { $problems += "redis-server.exe does not listen on port $($r.port)" }

        # The app sets and gets a key through REDIS_URL; its worker runs a BullMQ job.
        & $expectSite '/set?k=greeting&v=hello' 'ok'
        & $expectSite '/get?k=greeting' 'hello'
        $job = (Get-Site $site '/add?n=21').Text
        & $expectSite "/job?id=$job" '{"state":"completed","returnvalue":42}' 60
        Write-Info "set/get through REDIS_URL and BullMQ job $($job): ok"

        # A killed server comes back with its data.
        Start-Sleep -Milliseconds 1500 # appendfsync everysec
        $old = $procs[0].Id
        $k = Invoke-Native 'taskkill.exe' @('/F', '/PID', "$old")
        if ($k.Code -ne 0) { throw "taskkill could not end redis-server.exe $old" }
        $t1 = Get-Date
        $r = & $waitRedis { param($x) $x.state -eq 'running' -and $x.restarts -ge 1 } 90 'running again'
        $procs = & $servers
        if ($procs.Count -ne 1 -or $procs[0].Id -eq $old) { throw 'redis-server.exe did not come back as a new process' }
        & $expectSite '/get?k=greeting' 'hello' 60
        Write-Info ("killed redis-server.exe {0}; running again as {1} after {2:N1} s with the data" -f $old, $procs[0].Id, ((Get-Date) - $t1).TotalSeconds)

        # Restarting the control service keeps the data.
        & $expectSite '/set?k=before-restart&v=still' 'ok'
        Stop-Service -Name NextServer -WarningAction SilentlyContinue
        $left = & $servers
        if ($left.Count -gt 0) { $problems += "$($left.Count) redis-server.exe still run after the service stopped" }
        Start-Service -Name NextServer
        & $expectSite '/get?k=before-restart' 'still' 300
        & $expectSite '/get?k=greeting' 'hello' 60
        $procs = & $servers
        if ($procs.Count -ne 1 -or $procs[0].UserName -ne $want) { $problems += 'after the service restart redis-server.exe does not run once as the site account' }
        Write-Info 'after a restart of the service the data is still there'

        # A whole-site backup of the site holds its Redis data; restoring
        # every part of it under the service brings the key back.
        Invoke-Api POST "/api/sites/$site/backups" @{} | Out-Null
        $b = Wait-BackupIdle $site 300
        $brun = $b.runs[0]
        if ($brun.status -ne 'succeeded' -or $brun.parts -notcontains 'redis') { $problems += "the backup of $site failed or has no Redis part: $($brun.error.message)" }
        else {
            & $expectSite '/set?k=greeting&v=changed' 'ok'
            $r = Invoke-Api POST "/api/sites/$site/restore" @{ file = $brun.file; parts = @($brun.parts); confirm = $site }
            if ($r.Status -ne 202) { throw "restore of $site answered $($r.Status): $($r.Text)" }
            $b = Wait-BackupIdle $site 600
            $rr = @($b.runs | Where-Object { $_.kind -eq 'restore' })[0]
            if ($rr.status -ne 'succeeded') { $problems += "the restore of $site failed: $($rr.error.message) $(($rr.partResults | ForEach-Object { "$($_.part)=$($_.status)" }) -join ' ')" }
            & $waitRedis { param($x) $x.state -eq 'running' } 120 'running after the restore' | Out-Null
            & $expectSite '/get?k=greeting' 'hello' 120
            $procs = & $servers
            if ($procs.Count -ne 1 -or $procs[0].UserName -ne $want) { $problems += 'after the restore redis-server.exe does not run once as the site account' }
            Write-Info "restored every part of $($brun.file) ($($brun.parts -join ', ')): the key is back"
        }

        # Another site's account has no entry on the data folder.
        $dataDir = Join-Path $Root "sites\$site\redis\data"
        Invoke-Native 'icacls.exe' @($dataDir) | Out-Null
        $entries = @(Get-AclEntries $dataDir)
        $alphaSid = Get-SiteSid 'alpha'
        foreach ($bad in @($alphaSid, 'S-1-5-32-545', 'S-1-1-0', 'S-1-5-11')) {
            if (@($entries | Where-Object { $_.Sid -eq $bad }).Count -ne 0) { $problems += "$bad has an entry on $dataDir" }
        }
        if (@($entries | Where-Object { $_.Sid -eq (Get-SiteSid $site) }).Count -eq 0) { $problems += "$site's account has no entry on $dataDir" }
        $alphaWorker = Get-CimInstance Win32_Service -Filter "Name='NextServer-site-alpha'"
        Write-Info "alpha's account ($alphaSid, worker $($alphaWorker.State)) has no entry on $dataDir"
        if ($problems.Count -gt 0) { throw ($problems -join '; ') }
        $script:note = "redis-server.exe as $want on 127.0.0.1:$($r.port); set/get and a BullMQ job; survived a kill, a service restart and a restore"
    }

    # Upgrade in place while cache (Redis and a background worker) and alpha
    # (its database on the built-in PostgreSQL server) run: a second build
    # is installed over the first, as the double-click "Update" does.
    Invoke-Step 'upgrade' @('redis', 'postgres') @('alpha', 'cache') {
        $problems = @()
        $installedExe = Join-Path $Root 'nextserver.exe'
        $before = Get-ItemProperty -LiteralPath 'HKLM:\SOFTWARE\NextServer'
        Write-Info "installed build: $($before.Version), built $($before.BuildTime), commit $($before.Commit)"
        # Everything the upgrade must stop and bring back is running.
        if ((Invoke-ApiOk GET '/api/sites/cache/redis').state -ne 'running') { throw 'Redis of cache is not running before the upgrade' }
        if ((Invoke-ApiOk GET '/api/postgres').state -ne 'running') { throw 'the database server is not running before the upgrade' }
        if (-not (Test-SiteAnswers 'alpha')) { throw 'alpha does not answer before the upgrade' }
        $oldProcs = @(Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -eq $installedExe })
        foreach ($p in $oldProcs) { Write-Info "running from the install folder: pid $($p.ProcessId) $($p.CommandLine)" }

        Start-Sleep -Seconds 2 # a different build time
        Write-Info 'building a second bin\nextserver.exe (build.ps1 -Web) to upgrade to'
        & (Join-Path $Repo 'build.ps1') -Web
        $v = Invoke-Native $Exe @('version')
        if ($v.Code -ne 0) { throw "nextserver version failed with exit code $($v.Code)" }

        $t0 = Get-Date
        $r = Invoke-Native $Exe @('install')
        $secs = ((Get-Date) - $t0).TotalSeconds
        if ($r.Code -ne 0) { throw "the upgrade (nextserver install) failed with exit code $($r.Code)" }
        Write-Info ("upgraded in {0:N0} s" -f $secs)

        $after = Get-ItemProperty -LiteralPath 'HKLM:\SOFTWARE\NextServer'
        Write-Info "installed build now: $($after.Version), built $($after.BuildTime), commit $($after.Commit)"
        if (-not $after.BuildTime -or $after.BuildTime -eq $before.BuildTime) { $problems += "the build stamp in HKLM\SOFTWARE\NextServer did not change ($($after.BuildTime))" }
        if ($v.Output -notlike "*built $($after.BuildTime)*") { $problems += "HKLM\SOFTWARE\NextServer says built $($after.BuildTime), the new file says: $($v.Output)" }
        if ((Get-FileHash -LiteralPath $installedExe).Hash -ne (Get-FileHash -LiteralPath $Exe).Hash) { $problems += "$installedExe is not the new build" }
        if (Test-Path -LiteralPath "$installedExe.new") { $problems += "$installedExe.new was left behind" }
        $oldIds = @($oldProcs | ForEach-Object { [int]$_.ProcessId })
        $still = @()
        if ($oldIds.Count -gt 0) { $still = @(Get-Process -Id $oldIds -ErrorAction SilentlyContinue) }
        if ($still.Count -gt 0) { $problems += "process(es) of the old build still run: $(($still | ForEach-Object { $_.Id }) -join ', ')" }
        if ($r.Output -match 'Ended process') { Write-Info 'the installer had to end a process that did not exit by itself (see above)' }

        # Everything comes back by itself.
        if (-not (Wait-SiteAnswers 'alpha' 180)) { $problems += 'alpha does not answer after the upgrade' }
        $t1 = Get-Date
        $red = $null; $pg = $null
        while (((Get-Date) - $t1).TotalSeconds -lt 180) {
            $red = Invoke-ApiOk GET '/api/sites/cache/redis'
            $pg = Invoke-ApiOk GET '/api/postgres'
            if ($red.state -eq 'running' -and $pg.state -eq 'running') { break }
            Start-Sleep -Milliseconds 500
        }
        if ($red.state -ne 'running') { $problems += "Redis of cache is $($red.state) after the upgrade" }
        if ($pg.state -ne 'running') { $problems += "the database server is $($pg.state) after the upgrade" }
        $g = $null
        for ($i = 0; $i -lt 120; $i++) { $g = Get-Site 'cache' '/get?k=greeting'; if ($g.Status -eq 200 -and $g.Text -eq 'hello') { break }; Start-Sleep -Milliseconds 500 }
        if ($g.Text -ne 'hello') { $problems += "cache lost its Redis data in the upgrade (got $($g.Status) $($g.Text))" }
        $job = (Get-Site 'cache' '/add?n=21').Text
        $j = $null
        for ($i = 0; $i -lt 120; $i++) { $j = Get-Site 'cache' "/job?id=$job"; if ($j.Text -eq '{"state":"completed","returnvalue":42}') { break }; Start-Sleep -Milliseconds 500 }
        if ($j.Text -ne '{"state":"completed","returnvalue":42}') { $problems += "the background worker of cache did not finish a job after the upgrade ($($j.Text))" }
        $url = (Invoke-ApiOk GET '/api/sites/alpha/database/connection').url
        if (-not $url) { $problems += 'alpha has no database connection after the upgrade' }
        if ($problems.Count -gt 0) { throw ($problems -join '; ') }
        $script:note = ("{0:N0} s; new build {1}; alpha, its database, cache's Redis data and background worker back" -f $secs, $after.BuildTime)
    }

    Invoke-Step 'redis-off' @('redis') @('cache') {
        $problems = @()
        $site = 'cache'
        $servers = { @(Get-Process -Name redis-server -IncludeUserName -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "$Root\*" }) }
        # Turn it off, deleting the data.
        $off = Invoke-ApiOk DELETE "/api/sites/$site/redis" @{ keepData = $false }
        if ($off.state -ne 'off' -or $off.dataKept) { $problems += "turning Redis off left it $($off.state) (data kept: $($off.dataKept))" }
        Start-Sleep -Seconds 1
        if ((& $servers).Count -gt 0) { $problems += 'redis-server.exe still runs after turning Redis off' }
        if (Test-Path -LiteralPath (Join-Path $Root "sites\$site\redis")) { $problems += "sites\$site\redis is still there after turning Redis off with delete" }
        $s = Invoke-ApiOk GET "/api/sites/$site"
        if ($s.pending.action -ne 'restart') { $problems += 'no pending restart after turning Redis off' }

        # The site goes, like beta, so the later steps and uninstall see the usual sites.
        $d = Invoke-Api DELETE "/api/sites/$site" @{ confirm = $site } 120
        if ($d.Status -ne 204) { $problems += "deleting $site answered $($d.Status)" } else { $script:deleted += $site }
        if ($problems.Count -gt 0) { throw ($problems -join '; ') }
        $script:note = 'turned off with delete; site deleted'
    }

    Invoke-Step 'tunnel' @('create') @('alpha') {
        $token = $env:NEXTSERVER_TEST_CF_API_TOKEN
        $zone = "$env:NEXTSERVER_TEST_CF_ZONE".Trim().ToLower()
        $hostname = "$env:NEXTSERVER_TEST_CF_HOSTNAME".Trim().ToLower()
        if (-not $token -or -not $zone -or -not $hostname) {
            Write-Info 'skipped: set NEXTSERVER_TEST_CF_API_TOKEN, NEXTSERVER_TEST_CF_ZONE and NEXTSERVER_TEST_CF_HOSTNAME to run it'
            $script:note = 'skipped (no Cloudflare token given)'
            return
        }
        if ($hostname -ne $zone -and -not $hostname.EndsWith(".$zone")) { throw 'NEXTSERVER_TEST_CF_HOSTNAME must be in NEXTSERVER_TEST_CF_ZONE' }
        $problems = @()
        $site = Invoke-ApiOk GET '/api/sites/alpha'
        $before = @($site.domains)
        Invoke-ApiOk PATCH '/api/sites/alpha' @{ domains = @($before + $hostname) } | Out-Null
        try {
            # The body holds the token: send it without printing it.
            $r = Invoke-Api POST '/api/cloudflare/token' @{ token = $token } 120
            if ($r.Text -and $r.Text.Contains($token)) { throw 'the API returned the token' }
            if ($r.Status -ne 202) { throw "connecting with the token answered $($r.Status): $($r.Json.error.message)" }
            $t1 = Get-Date
            do {
                Start-Sleep -Milliseconds 500
                $cf = Invoke-ApiOk GET '/api/cloudflare'
                if ($cf.state -in @('failed', 'crashed')) { throw "the tunnel is $($cf.state): $($cf.error.message)" }
                if (((Get-Date) - $t1).TotalSeconds -gt 180) { throw "the tunnel did not connect within 180 s (state $($cf.state))" }
            } while ($cf.state -ne 'connected')
            Write-Info ("tunnel {0} connected with {1} connection(s) after {2:N1} s; cloudflared {3}" -f $cf.tunnel.name, $cf.connections, ((Get-Date) - $t1).TotalSeconds, $cf.version)
            if (-not ($cf.domains | Where-Object { $_.name -eq $zone })) { throw "the token does not connect $zone (domains: $(($cf.domains | ForEach-Object { $_.name }) -join ', '))" }

            $procs = @(Get-Process -Name cloudflared -IncludeUserName -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "$Root\*" })
            if ($procs.Count -ne 1) { $problems += "$($procs.Count) cloudflared.exe from $Root run" }
            foreach ($pr in $procs) {
                Write-Info "cloudflared.exe pid $($pr.Id) runs as $($pr.UserName)"
                if ($pr.UserName -ne 'NT SERVICE\NextServer-tunnel') { $problems += "cloudflared.exe runs as $($pr.UserName)" }
            }
            $w = Get-CimInstance Win32_Service -Filter "Name='NextServer-tunnel'"
            Write-Info "service NextServer-tunnel: $($w.State), account $($w.StartName), start mode $($w.StartMode)"
            $script:tunnelSid = (New-Object Security.Principal.NTAccount('NT SERVICE\NextServer-tunnel')).Translate([Security.Principal.SecurityIdentifier]).Value
            if (@(Get-AclEntries (Join-Path $Root 'tunnel') | Where-Object { $_.Sid -eq $script:tunnelSid }).Count -eq 0) { $problems += 'the tunnel account has no entry on tunnel\' }
            if (@(Get-AclEntries (Join-Path $Root 'data') | Where-Object { $_.Sid -eq $script:tunnelSid }).Count -ne 0) { $problems += 'the tunnel account has an entry on data\' }

            $h = Invoke-ApiOk POST "/api/sites/alpha/public/$hostname" @{}
            if ($h.state -eq 'conflict') { throw "a DNS record already exists for $hostname; choose a hostname without one (this script never replaces records)" }
            $t2 = Get-Date
            while ($h.state -in @('creating', 'checking')) {
                if (((Get-Date) - $t2).TotalSeconds -gt 180) { throw "$hostname stayed $($h.state) for 180 s" }
                Start-Sleep -Milliseconds 500
                $h = (Invoke-ApiOk GET '/api/sites/alpha/public').hostnames | Where-Object { $_.hostname -eq $hostname }
            }
            Write-Info ("{0} is {1} after {2:N1} s" -f $hostname, $h.state, ((Get-Date) - $t2).TotalSeconds)
            if ($h.state -ne 'public') { $problems += "$hostname is $($h.state): $($h.error.message)" }

            # Through Cloudflare from this PC: alpha's page means the Host
            # header reached the proxy.
            $got = $null
            $t3 = Get-Date
            while (((Get-Date) - $t3).TotalSeconds -lt 120) {
                try {
                    $req = [Net.HttpWebRequest]::Create("https://$hostname/")
                    $req.Timeout = 15000
                    $req.AllowAutoRedirect = $false
                    $resp = $req.GetResponse()
                    $got = [pscustomobject]@{ Status = [int]$resp.StatusCode; Text = (Read-Response $resp) }
                    if ($got.Status -eq 200 -and $got.Text.Contains((Get-Expected 'alpha'))) { break }
                } catch { $got = [pscustomobject]@{ Status = 0; Text = $_.Exception.Message } }
                Start-Sleep -Seconds 2
            }
            if (-not ($got.Status -eq 200 -and $got.Text.Contains((Get-Expected 'alpha')))) { $problems += "https://$hostname/ did not show alpha's page (last: $($got.Status) $($got.Text))" }
            else { Write-Info ("https://{0}/ showed alpha's page after {1:N1} s" -f $hostname, ((Get-Date) - $t3).TotalSeconds) }

            $h = Invoke-ApiOk DELETE "/api/sites/alpha/public/$hostname"
            if ($h.state -ne 'available') { $problems += "removing the record left $hostname $($h.state)" }
        } finally {
            $d = Invoke-Api POST '/api/cloudflare/disconnect' @{} 180
            if ($d.Status -eq 200) {
                Write-Info "disconnected: tunnel deleted $($d.Json.tunnelDeleted); removed $(@($d.Json.removed).Count) record(s); left $(@($d.Json.left).Count)"
                if (-not $d.Json.tunnelDeleted) { $problems += 'the tunnel was not deleted at Cloudflare' }
                foreach ($l in @($d.Json.left)) { $problems += "left at Cloudflare: $($l.kind) $($l.name) ($($l.dashboardUrl))" }
            } elseif ($d.Status -ne 409) {
                $problems += "disconnect answered $($d.Status): $($d.Text)"
            }
            Invoke-Api PATCH '/api/sites/alpha' @{ domains = @($before) } | Out-Null
        }
        Start-Sleep -Seconds 2
        $left = @(Get-Process -Name cloudflared -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "$Root\*" })
        if ($left.Count -gt 0) { $problems += "$($left.Count) cloudflared.exe still run after disconnect" }
        foreach ($f in @('config.yml', 'credentials.json', 'tunnel.token')) {
            if (Test-Path -LiteralPath (Join-Path $Root "tunnel\$f")) { $problems += "tunnel\$f is still there after disconnect" }
        }
        if ($problems.Count -gt 0) { throw ($problems -join '; ') }
        $script:note = "$hostname answered through the tunnel as NT SERVICE\NextServer-tunnel; record and tunnel removed"
    }

    Invoke-Step 'github' @('create') @('gh') {
        $token = $env:NEXTSERVER_TEST_GH_TOKEN
        $repo = $env:NEXTSERVER_TEST_GH_REPO
        $branch = $env:NEXTSERVER_TEST_GH_BRANCH
        if (-not $token -or -not $repo -or -not $branch) {
            Write-Info 'skipped: set NEXTSERVER_TEST_GH_TOKEN, NEXTSERVER_TEST_GH_REPO (owner/name, private) and NEXTSERVER_TEST_GH_BRANCH to run it'
            $script:note = 'skipped (no GitHub token given)'
            return
        }
        if ($repo -notmatch '^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$') { throw 'NEXTSERVER_TEST_GH_REPO must look like owner/name' }
        # The body holds the token: send it without printing it.
        $r = Invoke-Api POST '/api/github/token' @{ token = $token }
        if ($r.Text.Contains($token)) { throw 'the API returned the token' }
        if ($r.Status -ne 200) { throw "connecting GitHub with the token answered $($r.Status): $($r.Json.error.message)" }
        try {
            if ($r.Json.state -ne 'connected') { throw "GitHub is $($r.Json.state) after the token" }
            Write-Info "GitHub connected as $($r.Json.account.login) with a token"
            $repos = Invoke-ApiOk GET '/api/github/repos'
            $found = @($repos.repos | Where-Object { $_.fullName -eq $repo })
            if ($found.Count -eq 0) { throw "$repo is not among the $(@($repos.repos).Count) repos the token can read" }
            if (-not $found[0].private) { throw "$repo is not private" }
            $t0 = Get-Date
            $c = Invoke-ApiOk POST '/api/sites' @{ name = 'gh'; source = @{ kind = 'github'; url = "https://github.com/$repo"; branch = $branch } }
            if (-not $c.site.config.autoDeploy) { throw 'auto-deploy is not on for a GitHub site' }
            $d = Wait-Deploy 'gh' $c.deploy.id 1200
            $sha = "$($d.source.commit.sha)"
            if ($sha.Length -ne 40) { throw 'the deploy recorded no commit' }
            $page = $null
            for ($i = 0; $i -lt 60; $i++) {
                $page = Get-Site 'gh'
                if ($page.Status -gt 0 -and $page.Status -lt 500) { break }
                Start-Sleep -Milliseconds 500
            }
            if ($page.Status -eq 0 -or $page.Status -ge 500) { throw "gh.localhost:$ProxyPort answered $($page.Status)" }
            Write-Info ("gh deployed {0} ({1}) from the private repo in {2:N0} s; answers {3}" -f $sha.Substring(0, 7), $d.source.commit.message, ((Get-Date) - $t0).TotalSeconds, $page.Status)
            $s = Invoke-ApiOk GET '/api/sites/gh'
            Write-Info "auto-deploy: $($s.autoDeploy.state)"
            if ($s.autoDeploy.state -ne 'on') { throw "auto-deploy is $($s.autoDeploy.state)" }
            $script:note = "deployed $repo@$($sha.Substring(0, 7)) under the service"
        } finally {
            Invoke-Api DELETE '/api/sites/gh' @{ confirm = 'gh' } | Out-Null
            $g = Invoke-Api POST '/api/github/disconnect'
            if ($g.Status -eq 200) { Write-Info 'GitHub disconnected; site gh deleted' }
        }
    }

    # Phase 4: import the nextserver-p4 Docker fixture, Switch over, Switch
    # back, Switch over again and Done with Docker. Problems that do not stop
    # the run are collected and fail the step at the end, so one run on the
    # Docker PC shows as much as it can.
    Invoke-Step 'docker' @('setup') @('nextserver-p4') {
        $f = Get-P4Fixture
        $site = $f.Project
        $problems = New-Object System.Collections.Generic.List[string]
        $rec = [ordered]@{ started = (Get-Date).ToUniversalTime().ToString('o'); computer = $env:COMPUTERNAME; docker = $null; plan = $null; planProblems = @()
            importSeconds = $null; answerSeconds = $null; timings = [ordered]@{}; data = [ordered]@{}; argv = @(); dockerArgv = @(); imports = [ordered]@{}; problems = @() }
        $resultFile = Join-Path $PSScriptRoot 'docker-step-result.json'
        $importId = $null
        $timings = @{}
        try {
            # Is there anything to test?
            $required = $OnlySteps -contains 'docker'
            $cli = Get-Command docker -ErrorAction SilentlyContinue
            $st = Invoke-ApiOk GET '/api/docker'
            $rec.docker = [ordered]@{ state = $st.state; version = $st.version; apiVersion = $st.apiVersion; message = $st.message }
            Write-Info "GET /api/docker: $($st.state), engine $($st.version), API $($st.apiVersion) $($st.message)"
            $proj = $null
            if ($st.overview) { $proj = @($st.overview.projects | Where-Object { $_.project -eq $site })[0] }
            if (-not $cli -or $st.state -ne 'running' -or $null -eq $proj) {
                $why = if (-not $cli) { 'the docker command is not installed' } elseif ($st.state -ne 'running') { "Docker is $($st.state)" } else { "Docker has no project $site (run scripts\fixtures\nextserver-p4\fixture-up.ps1)" }
                if (-not $required) {
                    Write-Info "skipped: $why"
                    $script:note = "skipped ($why)"
                    $rec = $null
                    return
                }
                throw "-Only docker, but $why"
            }
            # The service is LocalSystem (the install step checked it), so this is what LocalSystem sees.
            $svc = Get-CimInstance Win32_Service -Filter "Name='NextServer'"
            Write-Info "the service runs as $($svc.StartName) and reaches Docker $($st.version) (API $($st.apiVersion)); $(@($st.overview.projects).Count) compose projects"
            if ($svc.StartName -ne 'LocalSystem') { $problems.Add("the NextServer service runs as $($svc.StartName), not LocalSystem") }
            Write-Info "overview of ${site}: $($proj.verdict), web $($proj.web), $($proj.running) of $(@($proj.containers).Count) containers running"
            if ($proj.verdict -ne 'importable' -or $proj.web -ne 'web' -or @($proj.containers).Count -ne 5 -or $proj.running -ne 4) {
                $problems.Add("overview: $($proj.verdict) ($($proj.reason)), web '$($proj.web)', $($proj.running) of $(@($proj.containers).Count) running; want importable, web, 4 of 5")
            }

            # The fixture must be in its starting state, every container labelled.
            $before = Get-P4Containers
            $bad = @()
            foreach ($n in $f.Containers.Keys) {
                $want = $f.Containers[$n]
                $c = $before[$n]
                if ($null -eq $c) { $bad += "$n missing"; continue }
                if ($c.State -ne $want.State -or $c.Restart -ne $want.Restart) { $bad += "$n is $($c.State) with restart $($c.Restart)" }
                if ($c.Labels[$f.Label] -ne 'true') { $bad += "$n lacks the label $($f.Label)" }
            }
            if ($bad.Count -gt 0) { throw "the fixture is not in its starting state ($($bad -join '; ')). Run scripts\fixtures\nextserver-p4\fixture-up.ps1, then this step again" }
            $dockerData = Wait-P4Data "$($f.Url)/data" '' 60 'linux'
            Write-Info "Docker site: $(Format-P4Data $dockerData)"
            if ($null -eq $dockerData -or -not $dockerData.ok) { throw "the Docker site $($f.Url)/data does not report ok: $($dockerData | ConvertTo-Json -Compress -Depth 4)" }
            $rec.data.dockerBefore = $dockerData

            # The database server must run for the database copy.
            $pg = Invoke-ApiOk GET '/api/postgres'
            if ($pg.state -ne 'running') {
                Write-Info "the database server is $($pg.state); turning it on (port 15433)"
                $r = Invoke-Api POST '/api/postgres/enable' @{ dataDir = (Join-Path $Root 'pgdata'); port = 15433 } 120
                if ($r.Status -ne 202) { throw "POST /api/postgres/enable answered $($r.Status): $($r.Text)" }
                $t1 = Get-Date
                do {
                    Start-Sleep -Milliseconds 500
                    $pg = Invoke-ApiOk GET '/api/postgres'
                    if ($pg.state -in @('failed', 'crashed', 'runtime_missing')) { throw "the database server is $($pg.state): $($pg.error.message)" }
                    if (((Get-Date) - $t1).TotalSeconds -gt 600) { throw 'the database server did not run within 10 minutes' }
                } while ($pg.state -ne 'running')
            }

            # The plan.
            $t1 = Get-Date
            $pr = Invoke-ApiOk POST '/api/docker/plan' @{ project = $site }
            $plan = $pr.plan
            $rec.plan = $plan
            Write-Info ("plan in {0:N1} s: {1} ({2}); source {3} {4}" -f ((Get-Date) - $t1).TotalSeconds, $plan.verdict, $plan.reason, $plan.source.kind, $plan.source.path)
            Write-Info "  web $($plan.web.service) '$($plan.web.command)'; background $(($plan.background | ForEach-Object { "$($_.service) '$($_.command)'" }) -join ', '); release $($plan.release.service) '$($plan.release.command)'"
            Write-Info "  settings: $(($plan.settings | Where-Object { $_.decision -ne 'dropped' } | ForEach-Object { "$($_.name)=$($_.decision)$(if ($_.replace) { ":$($_.replace)/$($_.form)" })" }) -join ', ')"
            Write-Info "  database $($plan.database.container) $($plan.database.name) PostgreSQL $($plan.database.serverVersion), $($plan.database.sizeBytes) bytes, extensions $(@($plan.database.extensions) -join ', '): $($plan.database.verdict)"
            Write-Info "  redis $($plan.redis.container); volumes $(($plan.volumes | ForEach-Object { "$($_.name) $($_.sizeBytes) bytes copy=$($_.copy)" }) -join ', '); domains $(($plan.domains | ForEach-Object { $_.host }) -join ', ')"
            Write-Info "  stop: $(($plan.stop | ForEach-Object { "$($_.container) ($($_.role), $($_.restartPolicy))" }) -join ', ')"
            foreach ($a in @($plan.attention)) { Write-Info "  needs attention: $($a.kind) $($a.service): $($a.message)" }
            if ($pr.nameTaken -or $null -ne $pr.import) { throw "the site name $site is taken or an import of $site already exists; remove it first" }
            $pp = @(Test-P4Plan $plan)
            $rec.planProblems = $pp
            foreach ($x in $pp) { $problems.Add("plan: $x") }
            if ($plan.verdict -ne 'importable') { throw "the plan is $($plan.verdict): $($plan.reason)" }
            # Never let Switch over touch anything but the fixture.
            foreach ($s in @($plan.stop)) {
                $c = $before[$s.container]
                if ($null -eq $c -or $c.Id -ne $s.containerId -or $c.Labels[$f.Label] -ne 'true') { throw "the plan would stop $($s.container), which is not a labelled fixture container; refusing to continue" }
            }

            # Import with the plan's own choices, timed to the site answering.
            $t0 = Get-Date
            $r = Invoke-Api POST '/api/imports' @{ project = $site; fingerprint = $plan.fingerprint; name = $plan.name } 120
            if ($r.Status -ne 202) { throw "POST /api/imports answered $($r.Status): $($r.Text)" }
            $importId = $r.Json.id
            Write-Info "import $importId started"
            $imp = Wait-Import $importId @('imported') @('import_failed') 1200 $timings
            $rec.timings.import = $timings.Clone()
            $rec.imports.import = $imp
            $argv = @(Get-P4ArgvReport $plan $imp)
            $rec.argv = $argv
            if ($imp.state -ne 'imported') {
                foreach ($a in $argv) { Write-Info ("  {0,-22} {1,-8} {2}" -f $a.Command, $a.Result, $a.Detail) }
                throw "the import is $($imp.state) at step $($imp.step): $($imp.error.code) $($imp.error.message)"
            }
            $rec.importSeconds = [math]::Round(((Get-Date) - $t0).TotalSeconds, 1)
            $nsData = Wait-P4Data "http://127.0.0.1:$ProxyPort/data" "$site.localhost:$ProxyPort" 120
            $answer = [math]::Round(((Get-Date) - $t0).TotalSeconds, 1)
            $rec.answerSeconds = $answer
            Write-Info ("imported in {0:N1} s; the site answered on {1}.localhost {2:N1} s after the import was started (target under 300 s)" -f $rec.importSeconds, $site, $answer)
            if ($answer -gt 300) { $problems.Add(("the import took {0:N0} s to the site answering, over the 5-minute target (step times: {1})" -f $answer, (($timings.Keys | ForEach-Object { "$_ $($timings[$_]) s" }) -join ', '))) }
            if (@($imp.skipped).Count -gt 0) { $problems.Add("the volume copy left out: $(@($imp.skipped) -join ', ')") }
            foreach ($s in @($imp.steps)) { if ($s.status -ne 'done') { $problems.Add("import step $($s.name) is $($s.status): $($s.message)") } }

            # The command report (postgres --version, psql x3, pg_dump).
            Write-Info 'commands NextServer ran in the database container:'
            foreach ($a in $argv) {
                Write-Info ("  {0,-22} {1,-8} {2}" -f $a.Command, $a.Result, $a.Detail)
                if ($a.Result -ne 'OK') { $problems.Add("command $($a.Command): $($a.Result) $($a.Detail)") }
            }
            if ($DockerArgv) {
                # The same argv through docker exec: read-only, for diagnosis.
                $ErrorActionPreference = 'Continue'
                $env1 = @('-e', 'PGOPTIONS=-c default_transaction_read_only=on', '-e', 'PGCONNECT_TIMEOUT=10', '-e', "PGPASSWORD=$($f.DbPassword)")
                $us = [string][char]0x1f
                $psql = @('psql', '--no-psqlrc', '--quiet', '--no-align', '--tuples-only', "--field-separator=$us", '--set=ON_ERROR_STOP=1', '--no-password', "--username=$($f.DbUser)", "--dbname=$($f.DbName)")
                $runs = @(
                    @{ Name = 'postgres --version'; Argv = @('postgres', '--version') }
                    @{ Name = 'psql (server version)'; Argv = $psql + @("--command=select current_setting('server_version'), current_setting('server_version_num')") }
                    @{ Name = 'psql (databases)'; Argv = $psql + @('--command=select datname, pg_database_size(datname) from pg_database where datallowconn and not datistemplate order by 1') }
                    @{ Name = 'psql (extensions)'; Argv = $psql + @('--command=select extname, extversion from pg_extension order by 1') }
                )
                foreach ($x in $runs) {
                    $o = @(& docker exec @env1 'nextserver-p4-db-1' @($x.Argv) 2>&1 | ForEach-Object { "$_" })
                    $code = $LASTEXITCODE
                    $line = (($o | Select-Object -First 3) -join ' / ').Replace($us, '|')
                    Write-Info ("  docker exec {0,-22} exit {1}: {2}" -f $x.Name, $code, $line)
                    $rec.dockerArgv += [ordered]@{ command = $x.Name; exit = $code; output = $line }
                    if ($code -ne 0) { $problems.Add("docker exec $($x.Name) exited $code`: $line") }
                }
                $dump = Join-Path ([IO.Path]::GetTempPath()) ('nextserver-p4-' + [guid]::NewGuid().ToString('N') + '.dump')
                $errf = "$dump.err"
                $args1 = 'exec -e "PGOPTIONS=-c default_transaction_read_only=on" -e PGCONNECT_TIMEOUT=10 -e PGPASSWORD=' + $f.DbPassword + ' nextserver-p4-db-1 pg_dump --format=custom --no-password --username=' + $f.DbUser + ' --dbname=' + $f.DbName
                try {
                    $proc = Start-Process -FilePath 'docker' -ArgumentList $args1 -NoNewWindow -Wait -PassThru -RedirectStandardOutput $dump -RedirectStandardError $errf
                    $len = 0; $magic = ''
                    if (Test-Path -LiteralPath $dump) {
                        $len = (Get-Item -LiteralPath $dump).Length
                        $fs = [IO.File]::OpenRead($dump); try { $b = New-Object byte[] 5; [void]$fs.Read($b, 0, 5); $magic = [Text.Encoding]::ASCII.GetString($b) } finally { $fs.Close() }
                    }
                    $err = ''
                    if (Test-Path -LiteralPath $errf) { $err = (Get-Content -LiteralPath $errf -TotalCount 2) -join ' / ' }
                    Write-Info ("  docker exec pg_dump               exit {0}: {1:N0} bytes, header '{2}' {3}" -f $proc.ExitCode, $len, $magic, $err)
                    $rec.dockerArgv += [ordered]@{ command = 'pg_dump'; exit = $proc.ExitCode; bytes = $len; header = $magic; output = $err }
                    if ($proc.ExitCode -ne 0 -or $magic -ne 'PGDMP') { $problems.Add("docker exec pg_dump exited $($proc.ExitCode) with $len bytes ('$magic'): $err") }
                } finally {
                    Remove-Item -LiteralPath $dump, $errf -Force -ErrorAction SilentlyContinue
                }
                $ErrorActionPreference = 'Stop'
            }

            # The imported site's settings, compared without printing secrets.
            $siteEnv = Invoke-ApiOk GET "/api/sites/$site/env"
            $names = @($siteEnv.vars | ForEach-Object { $_.key })
            Write-Info "site settings: $(($names | Sort-Object) -join ', ')"
            $val = { param($k) (Invoke-ApiOk GET "/api/sites/$site/env/$k").value }
            $conn = [Uri](Invoke-ApiOk GET "/api/sites/$site/database/connection").url
            $storage = (Invoke-ApiOk GET "/api/sites/$site/storage").path
            $creds = $conn.UserInfo.Split(':', 2)
            $wantVals = [ordered]@{
                DATABASE_URL = $conn.OriginalString; DB_HOST = '127.0.0.1'; DB_PORT = "$($conn.Port)"; DB_USER = [Uri]::UnescapeDataString($creds[0])
                DB_PASSWORD = [Uri]::UnescapeDataString($creds[1]); DB_NAME = $conn.AbsolutePath.TrimStart('/'); UPLOADS_DIR = (Join-Path $storage 'uploads')
                SESSION_SECRET = 'p4-fixture-not-a-real-secret'; PUBLIC_SITE_NAME = 'NextServer P4 fixture'
            }
            foreach ($k in $wantVals.Keys) {
                if ($names -notcontains $k) { $problems.Add("the site has no setting $k"); continue }
                if ((& $val $k) -ne $wantVals[$k]) { $problems.Add("the site's $k is not what the import should have set (value not shown)") }
            }
            foreach ($k in 'REDIS_URL', 'NODE_ENV', 'PORT', 'WORKER_INTERVAL_MS', 'PATH') { if ($names -contains $k) { $problems.Add("the site has a setting $k it should not have") } }
            $s = Invoke-ApiOk GET "/api/sites/$site"
            $bgs = @($s.config.backgroundProcesses | ForEach-Object { "$($_.name): $($_.command)" })
            Write-Info "site: $($s.type), start '$($s.config.startCommand)', release '$($s.config.releaseCommand)', background $($bgs -join ', '), Redis $($s.redis.state), import $($s.import.state)"
            if ($s.config.releaseCommand -ne 'node migrate.js') { $problems.Add("release command '$($s.config.releaseCommand)', want 'node migrate.js'") }
            if (($bgs -join ',') -ne 'worker: node worker.js') { $problems.Add("background processes '$($bgs -join ', ')', want 'worker: node worker.js'") }
            if ($s.redis.state -ne 'running') { $problems.Add("the site's Redis is $($s.redis.state)") }
            if (@($s.domains).Count -ne 0) { $problems.Add("the site has domains before Switch over: $(@($s.domains) -join ', ')") }

            # Same data on both, and the worker runs under NextServer (split settings).
            $nsData = Wait-P4Data "http://127.0.0.1:$ProxyPort/data" "$site.localhost:$ProxyPort" 90 'win32'
            $dockerData = Wait-P4Data "$($f.Url)/data" '' 30 'linux'
            Write-Info "NextServer: $(Format-P4Data $nsData)"
            Write-Info "Docker:     $(Format-P4Data $dockerData)"
            $rec.data.imported = [ordered]@{ docker = $dockerData; nextserver = $nsData }
            foreach ($x in @(Compare-P4Data $dockerData $nsData)) { $problems.Add("after the import: $x") }
            if (-not ($nsData.worker.ok -and $nsData.worker.platform -eq 'win32' -and $nsData.worker.ageSeconds -lt 30)) {
                $problems.Add("the worker does not run under NextServer with the split DB_* settings (heartbeat: $($nsData.worker | ConvertTo-Json -Compress))")
            }

            # ---- Switch over, after writing a row to the Docker site.
            $marker = 'switch-over-' + [guid]::NewGuid().ToString('N').Substring(0, 8)
            $w = Invoke-Http POST "$($f.Url)/write?body=$marker"
            if ($w.Status -ne 200) { throw "writing to the Docker site answered $($w.Status): $($w.Text)" }
            Write-Info "wrote note $($w.Json.id) '$marker' (and uploads\notes\$($w.Json.id).txt) to the Docker site"
            $dockerAfterWrite = Wait-P4Data "$($f.Url)/data" '' 30
            $rec.data.dockerAfterWrite = $dockerAfterWrite
            if ($dockerAfterWrite.db.latestNote -ne $marker) { throw 'the Docker site does not show the row just written' }
            $timings = @{}
            $r = Invoke-Api POST "/api/imports/$importId/switch-over" @{ confirm = $site } 120
            if ($r.Status -ne 202) { throw "Switch over answered $($r.Status): $($r.Text)" }
            Write-Info 'Switch over started'
            $t1 = Get-Date
            $imp = Wait-Import $importId @('switched') @('switch_failed', 'port_busy') 900 $timings
            $rec.timings.switchOver = $timings.Clone()
            $rec.imports.switchOver = $imp
            if ($imp.state -ne 'switched') { throw "Switch over is $($imp.state) at step $($imp.step): $($imp.error.code) $($imp.error.message)" }
            Write-Info ("switched in {0:N1} s" -f ((Get-Date) - $t1).TotalSeconds)
            $port = @($imp.steps | Where-Object { $_.name -eq 'port' })[0]
            Write-Info "port step: $($port.status) $($port.message) (the fixture publishes $($f.Port), not the sites port $ProxyPort, so a skip is expected)"
            if ($port.status -notin @('skipped', 'done')) { $problems.Add("Switch over's port step is $($port.status): $($port.message)") }
            $after = Get-P4Containers
            foreach ($n in $f.Containers.Keys) {
                $c = $after[$n]; $want = $f.Containers[$n]
                if ($null -eq $c) { $problems.Add("after Switch over $n is gone"); continue }
                Write-Info "  $n`: $($c.State), restart $($c.Restart)"
                if ($want.Role -eq 'release') {
                    if ($c.State -ne 'exited' -or $c.Restart -ne 'no') { $problems.Add("after Switch over $n (release) is $($c.State) restart $($c.Restart)") }
                } elseif ($c.Running -or $c.Restart -ne 'no') { $problems.Add("after Switch over $n is $($c.State) with restart $($c.Restart), want stopped with no") }
            }
            foreach ($c in @($imp.switch.containers)) {
                $orig = $f.Containers[$c.name]
                if ($null -eq $orig -or $c.restartPolicy -ne $orig.Restart -or -not $c.stopped -or -not $c.policyChanged -or -not $c.wasRunning) {
                    $problems.Add("switch record of $($c.name): policy $($c.restartPolicy) stopped $($c.stopped) changed $($c.policyChanged) wasRunning $($c.wasRunning)")
                }
            }
            if (@($imp.switch.containers).Count -ne 4) { $problems.Add("Switch over recorded $(@($imp.switch.containers).Count) containers, want 4") }
            $gone = Invoke-Http GET "$($f.Url)/data" '' 5000
            if ($gone.Status -ne 0) { $problems.Add("the Docker site still answers $($gone.Status) after Switch over") }
            $nsData = Wait-P4Data "http://127.0.0.1:$ProxyPort/data" "$site.localhost:$ProxyPort" 120 'win32'
            Write-Info "NextServer: $(Format-P4Data $nsData)"
            $rec.data.switched = $nsData
            if ($nsData.db.latestNote -ne $marker) { $problems.Add("the row written to Docker before Switch over is not in NextServer (latest note '$($nsData.db.latestNote)')") }
            foreach ($x in @(Compare-P4Data $dockerAfterWrite $nsData)) { $problems.Add("after Switch over: $x") }
            Write-Info "earlier storage files kept in: $(@($imp.previous) -join ', ')"
            if (@($imp.previous).Count -lt 1) { $problems.Add('Switch over copied the volume again but recorded no previous folder') }
            Write-Info "domains attached: $(@($imp.switch.domains) -join ', '); hints: $(@($imp.switch.hints) -join ' | ')"
            if (@($imp.switch.domains) -notcontains $f.Domain) { $problems.Add("Switch over attached '$(@($imp.switch.domains) -join ', ')', want $($f.Domain)") }
            if (@($imp.switch.hints).Count -eq 0) { $problems.Add('Switch over gave no DNS hint for the domain (Cloudflare is not connected)') }
            $byDomain = Wait-P4Data "http://127.0.0.1:$ProxyPort/data" "$($f.Domain):$ProxyPort" 30
            if ($null -eq $byDomain -or -not $byDomain.ok) { $problems.Add("the site does not answer as $($f.Domain) after Switch over") }

            # ---- Switch back.
            $timings = @{}
            $r = Invoke-Api POST "/api/imports/$importId/switch-back" @{} 120
            if ($r.Status -ne 202) { throw "Switch back answered $($r.Status): $($r.Text)" }
            Write-Info 'Switch back started'
            $imp = Wait-Import $importId @('imported') @('switch_back_failed') 600 $timings
            $rec.timings.switchBack = $timings.Clone()
            $rec.imports.switchBack = $imp
            if ($imp.state -ne 'imported') { throw "Switch back is $($imp.state) at step $($imp.step): $($imp.error.code) $($imp.error.message)" }
            if ($null -ne $imp.switch) { $problems.Add('the import still has a switch record after Switch back') }
            $back = Get-P4Containers
            foreach ($n in $f.Containers.Keys) {
                $c = $back[$n]; $want = $f.Containers[$n]
                if ($null -eq $c) { $problems.Add("after Switch back $n is gone"); continue }
                Write-Info "  $n`: $($c.State), restart $($c.Restart)"
                if ($c.State -ne $want.State -or $c.Restart -ne $want.Restart) { $problems.Add("after Switch back $n is $($c.State) with restart $($c.Restart), want $($want.State) with $($want.Restart)") }
            }
            $dockerBack = Wait-P4Data "$($f.Url)/data" '' 90 'linux'
            Write-Info "Docker:     $(Format-P4Data $dockerBack)"
            $rec.data.dockerSwitchedBack = $dockerBack
            if ($null -eq $dockerBack -or -not $dockerBack.ok -or $dockerBack.db.latestNote -ne $marker) { $problems.Add('the Docker site does not answer with its data after Switch back') }
            $s = Invoke-ApiOk GET "/api/sites/$site"
            if (@($s.domains) -contains $f.Domain) { $problems.Add("Switch back left $($f.Domain) on the site") }
            if (-not (Wait-P4Data "http://127.0.0.1:$ProxyPort/data" "$site.localhost:$ProxyPort" 60).ok) { $problems.Add('the NextServer site stopped answering after Switch back') }

            # ---- Switch over again, then Done with Docker.
            $timings = @{}
            $r = Invoke-Api POST "/api/imports/$importId/switch-over" @{ confirm = $site } 120
            if ($r.Status -ne 202) { throw "the second Switch over answered $($r.Status): $($r.Text)" }
            Write-Info 'Switch over again'
            $imp = Wait-Import $importId @('switched') @('switch_failed', 'port_busy') 900 $timings
            $rec.timings.switchOver2 = $timings.Clone()
            $rec.imports.switchOver2 = $imp
            if ($imp.state -ne 'switched') { throw "the second Switch over is $($imp.state) at step $($imp.step): $($imp.error.code) $($imp.error.message)" }
            if (@($imp.previous).Count -lt 2) { $problems.Add("after the second Switch over $(@($imp.previous).Count) previous folders, want 2") }
            $r = Invoke-Api POST "/api/imports/$importId/done" @{}
            if ($r.Status -ne 204) { throw "Done with Docker answered $($r.Status): $($r.Text)" }
            $g = Invoke-Api GET "/api/imports/$importId"
            if ($g.Status -ne 404) { $problems.Add("the import is still there after Done with Docker ($($g.Status))") }
            $importId = $null
            if ($null -ne (Invoke-ApiOk GET "/api/sites/$site").import) { $problems.Add("the site still shows an import after Done with Docker") }
            $left = Get-P4Containers
            foreach ($n in $f.Containers.Keys) { if ($null -eq $left[$n]) { $problems.Add("Done with Docker: $n no longer exists (containers must never be deleted)") } }
            Write-Info 'Done with Docker: the record is gone; the containers stay (stopped, restart policy "no"); fixture-up.ps1 brings them back'
            $nsData = Wait-P4Data "http://127.0.0.1:$ProxyPort/data" "$site.localhost:$ProxyPort" 60 'win32'
            if ($null -eq $nsData -or -not $nsData.ok -or $nsData.db.latestNote -ne $marker) { $problems.Add('the NextServer site does not answer with the data after Done with Docker') }
        } finally {
            # Leave Docker as it was where possible, then delete the site and its database.
            if ($null -ne $rec) {
                try {
                    if ($importId) {
                        $g = Invoke-Api GET "/api/imports/$importId"
                        if ($g.Status -eq 200 -and $g.Json.state -in @('switched', 'switch_failed', 'port_busy')) {
                            Write-Info "cleanup: Switch back ($($g.Json.state)) to restore the fixture"
                            Invoke-Api POST "/api/imports/$importId/switch-back" @{} 120 | Out-Null
                            Wait-Import $importId @('imported') @('switch_back_failed') 600 $null | Out-Null
                        }
                        $g = Invoke-Api GET "/api/imports/$importId"
                        if ($g.Status -eq 200 -and $g.Json.state -in @('imported', 'import_failed')) {
                            $d = Invoke-Api DELETE "/api/imports/$importId" @{ confirm = $site } 300
                            Write-Info "cleanup: Remove this import answered $($d.Status)"
                        } elseif ($g.Status -eq 200) {
                            $problems.Add("cleanup: the import is $($g.Json.state); remove it by hand")
                        }
                    }
                    $g = Invoke-Api GET "/api/sites/$site"
                    if ($g.Status -eq 200) {
                        $d = Invoke-Api DELETE "/api/sites/$site" @{ confirm = $site; dropDatabase = $true } 300
                        if ($d.Status -ne 204) { $problems.Add("cleanup: deleting the site answered $($d.Status): $($d.Text)") }
                        else { $script:deleted += $site; Write-Info "cleanup: deleted the site $site and its database" }
                    }
                } catch { $problems.Add("cleanup: $($_.Exception.Message)") }
                $rec.problems = @($problems)
                $rec.finished = (Get-Date).ToUniversalTime().ToString('o')
                try {
                    [IO.File]::WriteAllText($resultFile, ($rec | ConvertTo-Json -Depth 30), (New-Object Text.UTF8Encoding $false))
                    Write-Info "details: $resultFile"
                } catch { Write-Info "could not write $resultFile`: $($_.Exception.Message)" }
            }
        }
        if ($problems.Count -gt 0) { throw ("$($problems.Count) problem(s): " + ($problems -join '; ')) }
        $script:note = ("imported in {0:N0} s to answering; same data; Switch over/back/over and Done with Docker" -f $rec.answerSeconds)
    }

    Invoke-Step 'postgres-off' @('postgres') @('alpha') {
        $problems = @()
        $data = $script:pgData
        $r = Invoke-Api POST '/api/postgres/disable' @{} 180
        if ($r.Status -ne 200) { throw "POST /api/postgres/disable answered $($r.Status): $($r.Text)" }
        $t1 = Get-Date
        while ((Invoke-ApiOk GET '/api/postgres').state -ne 'off') {
            if (((Get-Date) - $t1).TotalSeconds -gt 120) { throw 'the database server did not turn off within 120 s' }
            Start-Sleep -Milliseconds 500
        }
        $left = @(Get-Process -Name postgres -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "$Root\*" })
        if ($left.Count -gt 0) { $problems += "$($left.Count) postgres.exe still run after disable" }
        if (-not (Test-Path -LiteralPath (Join-Path $data 'PG_VERSION'))) { $problems += 'disable removed the data folder' }
        if ($problems.Count -gt 0) { throw ($problems -join '; ') }
        $script:note = 'disabled, no postgres.exe left, data kept'
    }} finally {
    # ------------------------------------------------- always: uninstall
    if ($script:installed) {
        Invoke-Step 'uninstall' @() @() {
            $use = $Exe
            if (-not (Test-Path -LiteralPath $use)) { $use = Join-Path $Root 'nextserver.exe' }
            $r = Invoke-Native $use @('uninstall', '--no-restart-prompt')
            $left = @(Get-Service -Name 'NextServer*' -ErrorAction SilentlyContinue)
            $key = Test-Path 'HKLM:\SOFTWARE\NextServer'
            if ($r.Code -ne 0) { throw "nextserver uninstall failed with exit code $($r.Code)" }
            if ($left.Count -gt 0) { throw "services still registered: $(($left | ForEach-Object { $_.Name }) -join ', ')" }
            if ($key) { throw 'HKLM\SOFTWARE\NextServer still exists' }
            if ($script:pgSid) {
                foreach ($p in @($Root, (Join-Path $Root 'postgres'), $script:pgData)) {
                    if ((Test-Path -LiteralPath $p) -and @(Get-AclEntries $p | Where-Object { $_.Sid -eq $script:pgSid }).Count -ne 0) { throw "the PostgreSQL account still has an entry on $p" }
                }
                if (-not (Test-Path -LiteralPath (Join-Path $script:pgData 'PG_VERSION'))) { throw 'uninstall removed the PostgreSQL data folder' }
                $pgProfile = Join-Path $env:SystemRoot 'ServiceProfiles\NextServer-postgres'
                if (Test-Path -LiteralPath $pgProfile) { Write-Info "profile folder still present: $pgProfile" }
            }
            if ($script:tunnelSid) {
                foreach ($p in @($Root, (Join-Path $Root 'tunnel'))) {
                    if ((Test-Path -LiteralPath $p) -and @(Get-AclEntries $p | Where-Object { $_.Sid -eq $script:tunnelSid }).Count -ne 0) { throw "the tunnel account still has an entry on $p" }
                }
            }
            $script:note = 'no NextServer services left'
        }
        # Profile folders Windows still holds must be listed in the one-time
        # startup task. The task is left in place on purpose: it removes them
        # at the next restart and then deletes itself.
        Invoke-Step 'leftovers' @('uninstall') @() {
            $profileRoot = Join-Path $env:SystemRoot 'ServiceProfiles'
            $profiles = @(Get-ChildItem -LiteralPath $profileRoot -Directory -ErrorAction SilentlyContinue |
                Where-Object { $_.Name -like 'NextServer-site-*' -or ($_.Name -split '\.', 2)[0] -in @('NextServer-postgres', 'NextServer-tunnel') })
            if ($profiles.Count -eq 0) { $script:note = 'no profile folders left'; return }
            foreach ($p in $profiles) { Write-Info "profile folder still present: $($p.FullName)" }
            $task = Get-ScheduledTask -TaskName 'NextServer cleanup' -ErrorAction SilentlyContinue
            if (-not $task) { throw "$($profiles.Count) profile folder(s) left and no 'NextServer cleanup' task" }
            $action = @($task.Actions)[0]
            Write-Info "task: $($action.Execute) $($action.Arguments) as $($task.Principal.UserId), $(@($task.Triggers | ForEach-Object { $_.CimClass.CimClassName }) -join ', ')"
            if ($action.Arguments -notmatch '"([^"]+\.cmd)"') { throw "the task does not run a .cmd file: $($action.Arguments)" }
            $cmd = $Matches[1]
            if (-not (Test-Path -LiteralPath $cmd)) { throw "the task's script $cmd is missing" }
            $text = Get-Content -LiteralPath $cmd -Raw
            Invoke-Native 'icacls.exe' @((Split-Path -Parent $cmd)) | Out-Null
            $missing = @($profiles | Where-Object { $text.IndexOf('"' + $_.FullName + '"', [StringComparison]::OrdinalIgnoreCase) -lt 0 })
            if ($missing.Count -gt 0) { throw "the cleanup script does not list: $(($missing | ForEach-Object { $_.FullName }) -join ', ')" }
            $script:note = "$($profiles.Count) profile folder(s) left, all listed in the startup task (removed at the next restart)"
        }
    }
    Invoke-Step 'cleanup' @() @() {
        if (Test-Path -LiteralPath $Work) { Remove-Item -LiteralPath $Work -Recurse -Force }
        if ($Keep) {
            $script:note = "kept $Root"
        } elseif (Test-Path -LiteralPath $Root) {
            Remove-Item -LiteralPath $Root -Recurse -Force
            $script:note = "removed $Root"
        }
    }

    # ---------------------------------------------------------- summary
    Write-Host "`n==================== summary ====================" -ForegroundColor Cyan
    foreach ($r in $script:results) {
        $color = 'Green'
        if ($r.Result -eq 'FAIL') { $color = 'Red' } elseif ($r.Result -eq 'SKIP') { $color = 'DarkYellow' }
        Write-Host ("{0,-5} {1,-10} {2,7:N1}s  {3}" -f $r.Result, $r.Step, $r.Seconds, $r.Detail) -ForegroundColor $color
    }
    # Every step that should have run (upgrade and redis-off were missing
    # from this list, which made a full passing run count 22 of 20).
    $expected = @($StepNames | Where-Object { Test-Wanted $_ })
    $passed = @($script:results | Where-Object { $_.Result -eq 'PASS' -and $expected -contains $_.Step }).Count
    $missing = @($expected | Where-Object { $n = $_; -not ($script:results | Where-Object { $_.Step -eq $n }) })
    $overall = 'PASS'
    if ($passed -ne $expected.Count) { $overall = 'FAIL' }
    $minutes = [math]::Round(((Get-Date) - $Started).TotalMinutes, 1)
    $extra = ''
    if ($missing.Count -gt 0) { $extra = " (not run: $($missing -join ', '))" }
    Write-Host ("OVERALL {0}: {1} of {2} steps passed in {3} min{4}" -f $overall, $passed, $expected.Count, $minutes, $extra) -ForegroundColor $(if ($overall -eq 'PASS') { 'Green' } else { 'Red' })
    if ($overall -ne 'PASS') { $global:LASTEXITCODE = 1 } else { $global:LASTEXITCODE = 0 }
}
exit $LASTEXITCODE
