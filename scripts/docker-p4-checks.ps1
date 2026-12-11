<#
.SYNOPSIS
  Checks for the "docker" step of scripts\test-service.ps1 (Phase 4, import
  from Docker), dot-sourced by it. Pure functions over JSON the API and the
  fixture app return, so they can run without Docker:

    . scripts\docker-p4-checks.ps1
    $plan = (Get-Content -Raw scripts\fixtures\nextserver-p4\plan.sample.json | ConvertFrom-Json).plan
    Test-P4Plan $plan            # no output: the plan is what the fixture should give

  plan.sample.json is the plan the scanner (internal\dockerimport) makes
  for the fixture's compose.yaml and build folder over a fake engine that
  answers like Docker (made 2026-11-16; not recorded from real Docker). The
  step saves the real plan in scripts\docker-step-result.json.

  Windows PowerShell 5.1 and PowerShell 7.
#>

# What the fixture is (scripts\fixtures\nextserver-p4\compose.yaml).
function Get-P4Fixture {
    @{
        Project  = 'nextserver-p4'
        Port     = 18190
        Url      = 'http://127.0.0.1:18190'
        Domain   = 'p4.nextserver.test'
        Volume   = 'nextserver-p4_uploads'
        Label    = 'nextserver.p4.fixture'
        DbUser   = 'shop'
        DbName   = 'shop'
        DbPassword = 'p4-fixture-db-password' # the fixture's own; protects nothing
        # container -> expected state and restart policy before the step
        Containers = [ordered]@{
            'nextserver-p4-web-1'     = @{ Role = 'web'; State = 'running'; Restart = 'unless-stopped' }
            'nextserver-p4-worker-1'  = @{ Role = 'background'; State = 'running'; Restart = 'unless-stopped' }
            'nextserver-p4-migrate-1' = @{ Role = 'release'; State = 'exited'; Restart = 'no' }
            'nextserver-p4-db-1'      = @{ Role = 'database'; State = 'running'; Restart = 'unless-stopped' }
            'nextserver-p4-redis-1'   = @{ Role = 'redis'; State = 'running'; Restart = 'always' }
        }
    }
}

# The containers Switch over stops (all but the release), as "name/role/policy".
function Get-P4StopList {
    $f = Get-P4Fixture
    $out = @()
    foreach ($k in $f.Containers.Keys) {
        $c = $f.Containers[$k]
        if ($c.Role -ne 'release') { $out += "$k/$($c.Role)/$($c.Restart)" }
    }
    return @($out | Sort-Object)
}

# Compares a plan (docs\api.md 15.1) with what the fixture must give.
# Returns the problems as strings; none means the plan is right.
function Test-P4Plan($Plan) {
    $f = Get-P4Fixture
    $p = New-Object System.Collections.Generic.List[string]
    if ($null -eq $Plan) { $p.Add('no plan'); return $p.ToArray() }
    if ($Plan.project -ne $f.Project) { $p.Add("project is '$($Plan.project)', want $($f.Project)") }
    if ($Plan.verdict -ne 'importable') { $p.Add("verdict is '$($Plan.verdict)' ($($Plan.reason)), want importable") }
    if ($Plan.name -ne $f.Project) { $p.Add("suggested name is '$($Plan.name)', want $($f.Project)") }

    # Source: the build folder, a Git clone whose remote is not on GitHub.
    $s = $Plan.source
    if ($s.kind -ne 'folder' -or $s.from -ne 'build_folder') { $p.Add("source is kind '$($s.kind)' from '$($s.from)', want folder from build_folder") }
    if ("$($s.path)" -notlike '*\nextserver-p4\app') { $p.Add("source path is '$($s.path)', want the fixture's app folder") }
    if ("$($s.reason)" -notmatch 'not on GitHub') { $p.Add("source reason '$($s.reason)' does not say the remote is not on GitHub") }
    if (@($Plan.missing).Count -ne 0) { $p.Add("missing is '$(@($Plan.missing) -join ', ')', want nothing") }

    # What inspecting the build folder found.
    $d = $Plan.detect
    if ($null -eq $d) { $p.Add('no detect (the build folder was not inspected)') }
    else {
        if ($d.type -ne 'node') { $p.Add("detect type '$($d.type)', want node") }
        if ($d.startCommand -ne 'node server.js') { $p.Add("detect startCommand '$($d.startCommand)', want 'node server.js'") }
        if ($d.installCommand -ne 'npm ci') { $p.Add("detect installCommand '$($d.installCommand)', want 'npm ci'") }
        foreach ($pr in @($d.problems)) { if ($pr.blocking) { $p.Add("detect problem (blocking): $($pr.code) $($pr.message)") } }
    }

    # Web, background, release.
    $w = $Plan.web
    if ($null -eq $w) { $p.Add('no web service') }
    else {
        if ($w.service -ne 'web' -or $w.container -ne 'nextserver-p4-web-1') { $p.Add("web is $($w.service) ($($w.container)), want web (nextserver-p4-web-1)") }
        if ($w.restartPolicy -ne 'unless-stopped') { $p.Add("web restart policy '$($w.restartPolicy)', want unless-stopped") }
        if (-not (@($w.ports) | Where-Object { $_ -like "*:$($f.Port)->3000/tcp" })) { $p.Add("web ports '$(@($w.ports) -join ', ')' do not publish $($f.Port)->3000") }
        if ($w.command -ne 'node server.js') { $p.Add("web command '$($w.command)', want 'node server.js'") }
    }
    if (@($Plan.webAlternatives).Count -ne 0) { $p.Add("webAlternatives '$(@($Plan.webAlternatives) -join ', ')', want none") }
    $bg = @($Plan.background)
    if ($bg.Count -ne 1) { $p.Add("$($bg.Count) background services ($(($bg | ForEach-Object { $_.service }) -join ', ')), want worker only") }
    elseif ($bg[0].service -ne 'worker' -or $bg[0].command -ne 'node worker.js' -or $bg[0].commandFrom -ne 'compose') {
        $p.Add("background is $($bg[0].service) '$($bg[0].command)' from $($bg[0].commandFrom), want worker 'node worker.js' from compose")
    }
    $r = $Plan.release
    if ($null -eq $r) { $p.Add('no release command (migrate)') }
    elseif ($r.service -ne 'migrate' -or $r.command -ne 'node migrate.js' -or $r.restartPolicy -ne 'no') {
        $p.Add("release is $($r.service) '$($r.command)' restart $($r.restartPolicy), want migrate 'node migrate.js' restart no")
    }

    # Settings: decision/replace/form by name.
    $want = [ordered]@{
        DATABASE_URL     = 'replaced/database/url'
        DB_HOST          = 'replaced/database/host'
        DB_PORT          = 'replaced/database_port/value'
        DB_USER          = 'replaced/database_user/value'
        DB_PASSWORD      = 'replaced/database_password/value'
        DB_NAME          = 'replaced/database_name/value'
        REDIS_URL        = 'replaced/redis/url'
        UPLOADS_DIR      = 'replaced/storage_path/path'
        SESSION_SECRET   = 'kept//'
        PUBLIC_SITE_NAME = 'kept//'
        NODE_ENV         = 'dropped//'
        PORT             = 'dropped//'
    }
    $byName = @{}
    foreach ($st in @($Plan.settings)) { $byName[$st.name] = $st }
    foreach ($n in $want.Keys) {
        $st = $byName[$n]
        if ($null -eq $st) { $p.Add("setting $n is not in the plan"); continue }
        $got = "$($st.decision)/$($st.replace)/$($st.form)"
        $exp = $want[$n]
        if ($exp -like 'dropped/*') { $got = "$($st.decision)//" }
        if ($got -ne $exp) { $p.Add("setting $n is $got, want $exp") }
    }
    if ($byName['UPLOADS_DIR'] -and ($byName['UPLOADS_DIR'].volume -ne $f.Volume -or $byName['UPLOADS_DIR'].subPath)) {
        $p.Add("UPLOADS_DIR points into volume '$($byName['UPLOADS_DIR'].volume)' sub '$($byName['UPLOADS_DIR'].subPath)', want $($f.Volume) itself")
    }
    if ($byName.ContainsKey('WORKER_INTERVAL_MS')) { $p.Add('WORKER_INTERVAL_MS (set only by the worker) is among the settings') }
    foreach ($st in @($Plan.settings)) {
        if ($st.decision -eq 'attention') { $p.Add("setting $($st.name) needs attention: $($st.reason) $($st.message)") }
    }

    # Domains.
    $hosts = @($Plan.domains | ForEach-Object { "$($_.host)<$($_.from)" })
    if (($hosts -join ',') -ne "$($f.Domain)<traefik") { $p.Add("domains '$($hosts -join ', ')', want $($f.Domain) from traefik") }

    # Database.
    $db = $Plan.database
    if ($null -eq $db) { $p.Add('no database') }
    else {
        if ($db.container -ne 'nextserver-p4-db-1' -or $db.name -ne $f.DbName -or $db.user -ne $f.DbUser -or $db.setting -ne 'DATABASE_URL' -or $db.host -ne 'db') {
            $p.Add("database is $($db.container) db '$($db.name)' user '$($db.user)' from $($db.setting) host '$($db.host)', want nextserver-p4-db-1 db shop user shop from DATABASE_URL host db")
        }
        if ($db.verdict -ne 'ok') { $p.Add("database verdict '$($db.verdict)': $($db.reason)") }
        if ($db.serverMajor -ne 16) { $p.Add("database server major $($db.serverMajor) ('$($db.serverVersion)'), want 16") }
        if (-not $db.managedMajor -or $db.managedMajor -lt 16) { $p.Add("managed PostgreSQL major is '$($db.managedMajor)'") }
        if (@($db.extensions) -notcontains 'pgcrypto') { $p.Add("database extensions '$(@($db.extensions) -join ', ')' lack pgcrypto") }
        if (@($db.missingExtensions).Count -ne 0) { $p.Add("extensions missing in the managed build: $(@($db.missingExtensions) -join ', ')") }
        if ($db.shared) { $p.Add('the database is marked shared') }
        if (-not ($db.sizeBytes -gt 0)) { $p.Add("database size $($db.sizeBytes)") }
    }

    # Redis.
    $rd = $Plan.redis
    if ($null -eq $rd) { $p.Add('no redis') }
    else {
        if ($rd.container -ne 'nextserver-p4-redis-1') { $p.Add("redis container $($rd.container)") }
        if (@($rd.settings) -notcontains 'REDIS_URL') { $p.Add("redis settings '$(@($rd.settings) -join ', ')' lack REDIS_URL") }
        if ($rd.shared) { $p.Add('redis is marked shared') }
    }

    # Volumes: the uploads volume only, copied by default.
    $vs = @($Plan.volumes)
    if ($vs.Count -ne 1) { $p.Add("$($vs.Count) volumes ($(($vs | ForEach-Object { $_.name }) -join ', ')), want $($f.Volume) only") }
    else {
        $v = $vs[0]
        if ($v.name -ne $f.Volume -or $v.destination -ne '/app/uploads') { $p.Add("volume $($v.name) at $($v.destination), want $($f.Volume) at /app/uploads") }
        if (-not $v.copy) { $p.Add("volume $($v.name) is not copied by default (size $($v.sizeBytes))") }
        if ($v.sizeBytes -lt 0) { $p.Add("volume $($v.name) has no size") }
        if (@($v.settings) -notcontains 'UPLOADS_DIR') { $p.Add("volume $($v.name) does not list UPLOADS_DIR") }
    }

    # Stop list: web, worker, db, redis with their policies; not migrate.
    $stop = @($Plan.stop | ForEach-Object { "$($_.container)/$($_.role)/$($_.restartPolicy)" } | Sort-Object)
    $wantStop = @(Get-P4StopList)
    if (($stop -join ',') -ne ($wantStop -join ',')) { $p.Add("stop list '$($stop -join ', ')', want '$($wantStop -join ', ')'") }

    # Needs attention: exactly the worker's own setting.
    $att = @($Plan.attention)
    $ws = @($att | Where-Object { $_.kind -eq 'worker_settings' -and $_.service -eq 'worker' -and "$($_.message)" -match 'WORKER_INTERVAL_MS' })
    if ($ws.Count -ne 1) { $p.Add('attention does not name WORKER_INTERVAL_MS of the worker') }
    foreach ($a in $att) {
        if (-not ($a.kind -eq 'worker_settings' -and $a.service -eq 'worker')) { $p.Add("unexpected attention: $($a.kind) $($a.service) $($a.setting): $($a.message)") }
    }

    # The containers the fingerprint covers.
    $cs = @($Plan.containers | ForEach-Object { "$($_.name)/$($_.role)" } | Sort-Object)
    $wantCs = @($f.Containers.Keys | ForEach-Object { "$_/$($f.Containers[$_].Role)" } | Sort-Object)
    if (($cs -join ',') -ne ($wantCs -join ',')) { $p.Add("plan containers '$($cs -join ', ')', want '$($wantCs -join ', ')'") }
    if ("$($Plan.fingerprint)" -notlike 'v1:*') { $p.Add("fingerprint '$($Plan.fingerprint)'") }
    return $p.ToArray()
}

# Compares the fixture app's /data from Docker and from the NextServer
# site: the same rows and checksums, the same uploads (files, digest, the
# manifest token migrate wrote once), Redis answering on both, pgcrypto
# working in NextServer's database. Returns the problems.
function Compare-P4Data($Docker, $Ns) {
    $p = New-Object System.Collections.Generic.List[string]
    foreach ($side in @(@{ Name = 'Docker'; D = $Docker; Platform = 'linux' }, @{ Name = 'NextServer'; D = $Ns; Platform = 'win32' })) {
        $d = $side.D
        if ($null -eq $d) { $p.Add("$($side.Name): no /data answer"); continue }
        if (-not $d.db.ok) { $p.Add("$($side.Name): database not readable: $($d.db.error)") }
        elseif (-not $d.db.pgcrypto) { $p.Add("$($side.Name): pgcrypto's digest() gave a wrong answer") }
        if (-not $d.redis.ok) { $p.Add("$($side.Name): Redis did not answer: $($d.redis.error)") }
        if (-not $d.uploads.ok) { $p.Add("$($side.Name): uploads not readable: $($d.uploads.error)") }
        if ($d.platform -ne $side.Platform) { $p.Add("$($side.Name): app runs on '$($d.platform)', want $($side.Platform)") }
    }
    if ($null -eq $Docker -or $null -eq $Ns) { return $p.ToArray() }
    foreach ($k in 'items', 'notes', 'itemsMd5', 'notesMd5', 'latestNote') {
        if ("$($Docker.db.$k)" -ne "$($Ns.db.$k)") { $p.Add("db.$k differs: Docker '$($Docker.db.$k)', NextServer '$($Ns.db.$k)'") }
    }
    foreach ($k in 'files', 'digest', 'hello', 'manifestToken') {
        if ("$($Docker.uploads.$k)" -ne "$($Ns.uploads.$k)") { $p.Add("uploads.$k differs: Docker '$($Docker.uploads.$k)', NextServer '$($Ns.uploads.$k)'") }
    }
    if ($p.Count -eq 0 -and ("$($Docker.uploads.names)" -ne "$($Ns.uploads.names)")) { $p.Add('the upload file names differ') }
    return $p.ToArray()
}

# One line summing up a /data answer, for the log.
function Format-P4Data($D) {
    if ($null -eq $D) { return '(no answer)' }
    return ("{0}: items {1}, notes {2}, items md5 {3}, notes md5 {4}, pgcrypto {5}, redis {6}, uploads {7} files digest {8}, worker {9} ({10} s ago)" -f
        $D.platform, $D.db.items, $D.db.notes, "$($D.db.itemsMd5)".Substring(0, [Math]::Min(8, "$($D.db.itemsMd5)".Length)),
        "$($D.db.notesMd5)".Substring(0, [Math]::Min(8, "$($D.db.notesMd5)".Length)), $D.db.pgcrypto, $D.redis.ok, $D.uploads.files,
        "$($D.uploads.digest)".Substring(0, [Math]::Min(8, "$($D.uploads.digest)".Length)), $D.worker.platform, $D.worker.ageSeconds)
}

# The commands NextServer runs in the database container (internal\docker\
# command.go), with what the plan and the import say about each. The
# product runs them through the engine's exec API; this reports which one
# failed, if any, from the plan's database check (postgres --version and
# the three psql queries) and the import's database step (pg_dump).
function Get-P4ArgvReport($Plan, $Import) {
    $f = Get-P4Fixture
    $us = '<US>' # psql's field separator is the ASCII unit separator (0x1F)
    $psql = "psql --no-psqlrc --quiet --no-align --tuples-only --field-separator=$us --set=ON_ERROR_STOP=1 --no-password --username=$($f.DbUser) --dbname=$($f.DbName) --command="
    $rows = @(
        [pscustomobject]@{ Command = 'postgres --version'; Argv = 'postgres --version'; Result = ''; Detail = '' }
        [pscustomobject]@{ Command = 'psql (server version)'; Argv = $psql + '"select current_setting(''server_version''), current_setting(''server_version_num'')"'; Result = ''; Detail = '' }
        [pscustomobject]@{ Command = 'psql (databases)'; Argv = $psql + '"select datname, pg_database_size(datname) from pg_database where datallowconn and not datistemplate order by 1"'; Result = ''; Detail = '' }
        [pscustomobject]@{ Command = 'psql (extensions)'; Argv = $psql + '"select extname, extversion from pg_extension order by 1"'; Result = ''; Detail = '' }
        [pscustomobject]@{ Command = 'pg_dump'; Argv = "pg_dump --format=custom --no-password --username=$($f.DbUser) --dbname=$($f.DbName)"; Result = ''; Detail = '' }
    )
    $db = $null
    if ($null -ne $Plan) { $db = $Plan.database }
    $reason = "$($db.reason)"
    # Which check failed, from the plan's reason (internal\dockerimport\postgres.go).
    $failedAt = -1
    if ($null -eq $db) { $failedAt = 0; $reason = 'the plan has no database' }
    elseif ($db.verdict -eq 'check_failed') {
        if ($reason -match 'own tools|postgres --version') { $failedAt = 0 }
        elseif ($reason -match 'server version') { $failedAt = 1 }
        elseif ($reason -match 'list the databases|does not exist') { $failedAt = 2 }
        elseif ($reason -match 'extensions of') { $failedAt = 3 }
        else { $failedAt = 0 } # not running, password file: nothing ran
    }
    for ($i = 0; $i -lt 4; $i++) {
        if ($failedAt -ge 0 -and $i -gt $failedAt) { $rows[$i].Result = 'NOT RUN'; continue }
        if ($i -eq $failedAt) { $rows[$i].Result = 'FAIL'; $rows[$i].Detail = $reason; continue }
        $rows[$i].Result = 'OK'
    }
    if ($failedAt -lt 0) {
        $rows[0].Detail = "ran (server PostgreSQL $($db.serverMajor))"
        $rows[1].Detail = "$($db.serverVersion)"
        $rows[2].Detail = "database $($db.name): $($db.sizeBytes) bytes"
        $rows[3].Detail = (@($db.extensions) -join ', ')
        if (-not $db.serverVersion) { $rows[1].Result = 'FAIL'; $rows[1].Detail = 'no server version in the plan' }
        if (-not ($db.sizeBytes -gt 0)) { $rows[2].Result = 'FAIL'; $rows[2].Detail = "no size for database $($db.name)" }
        if (@($db.extensions).Count -eq 0) { $rows[3].Result = 'FAIL'; $rows[3].Detail = 'no extensions listed (plpgsql is always there)' }
    }
    # pg_dump: the import's database step streamed it out of the container.
    $dump = $rows[4]
    $step = $null
    if ($null -ne $Import) { $step = @($Import.steps | Where-Object { $_.name -eq 'database' })[0] }
    if ($failedAt -ge 0) { $dump.Result = 'NOT RUN'; $dump.Detail = 'the database check failed first' }
    elseif ($null -eq $step) { $dump.Result = 'NOT RUN'; $dump.Detail = 'no import ran' }
    elseif ($step.status -eq 'done') { $dump.Result = 'OK'; $dump.Detail = 'the import copied the database (pg_dump, pg_restore --list, restore)' }
    elseif ($step.status -eq 'failed') {
        $dump.Result = 'FAIL'
        $msg = "$($Import.error.message)"
        if (-not $msg) { $msg = "$($step.message)" }
        $dump.Detail = "the import's database step failed: $msg (pg_dump or the restore after it; the message says which)"
    } else { $dump.Result = 'NOT RUN'; $dump.Detail = "the import's database step is $($step.status)" }
    return $rows
}
