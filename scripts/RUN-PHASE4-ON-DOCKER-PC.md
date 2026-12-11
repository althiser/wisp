# Running the Phase 4 acceptance step on the Docker PC

This checks Import from Docker end to end with the real NextServer service: plan, import (timed against the five-minute target), the same data on both sides, Switch over, Switch back, Switch over again and Done with Docker. It uses its own Docker project, `nextserver-p4`, and never touches any other container. Expect about 10 minutes, plus image pulls the first time.

## 0. Get the kit onto the Docker PC

On the development PC:

```powershell
powershell -ExecutionPolicy Bypass -File scripts\make-docker-kit.ps1
```

It runs `build.ps1 -Web` and writes `scripts\kit\nextserver-p4-kit.zip`. Copy the zip to the Docker PC and extract it, for example to `C:\p4`, which gives `C:\p4\nextserver-p4-kit\`. Below, `<kit>` means that folder.

The kit holds `bin\nextserver.exe` (with its SHA256 in `bin\nextserver.exe.sha256`), `scripts\test-service.ps1`, `scripts\docker-p4-checks.ps1` and the fixture in `scripts\fixtures\nextserver-p4\`. Nothing else is needed: no Go and no svcrun.

## 1. Prerequisites

- Windows 10 or 11 x64, signed in. Docker Desktop is running with Linux containers ("Engine running").
- An administrator account for step 3.
- Internet access. Docker pulls `node:22-alpine`, `postgres:16` and `redis:7-alpine`, and npm installs `pg` during the image build. NextServer downloads Node, PostgreSQL (about 50 MB) and Redis (about 14 MB) into its test folder.
- Ports 17080, 18080, 15433 and 18190 are free.
- No other NextServer is installed. The script refuses to run if one is installed anywhere other than `C:\NextServerTest`.
- Optional: `git` on PATH. Without it, the fixture script writes the few `.git` files NextServer reads.

## 2. Bring up the fixture (normal PowerShell, as your user)

```powershell
cd <kit>\scripts\fixtures\nextserver-p4
powershell -ExecutionPolicy Bypass -File .\fixture-up.ps1
```

This makes `app\`, a Git clone of `app-src\`. Its remote is a GitHub-style URL on a host that is not GitHub, so the import builds from the folder. The script then starts the project: web on `http://127.0.0.1:18190/`, a worker, a one-time migrate, Postgres 16 (pgcrypto, 50,000 rows) and Redis. It waits until `http://127.0.0.1:18190/data` reports everything, and ends with "Fixture is up".

Run it again before every run of step 3. It recreates the containers in their starting state. The test leaves them stopped, because Done with Docker leaves them that way.

## 3. Run the step (administrator PowerShell)

Keep Docker Desktop running and stay signed in. Then:

```powershell
powershell -ExecutionPolicy Bypass -File <kit>\scripts\test-service.ps1 -Only docker -DockerArgv
```

This installs NextServer as a service in `C:\NextServerTest`. It then runs the steps `build` (it uses the kit's exe), `install`, `health`, `setup`, `docker`, `uninstall`, `leftovers` and `cleanup`. The uninstall and cleanup steps always run, also after a failure. `-DockerArgv` also runs the exact commands NextServer uses in the database container (`postgres --version`, three read-only `psql` queries and `pg_dump`) through `docker exec`. If something fails, this shows whether the command itself is at fault or NextServer's exec. Leave `-DockerArgv` off to test the product path only.

The step changes these Docker containers: the `nextserver-p4` web, worker, db and redis containers. NextServer stops and starts them and changes their restart policy, as Switch over and Switch back do. The test reads them with `docker inspect`. It refuses to go on if the plan would stop any container without the label `nextserver.p4.fixture=true`.

## 4. Results

- `<kit>\scripts\test-service-output.txt`: everything printed, with PASS or FAIL per step and the summary. The `docker` step prints the plan, each import step with its time, the time to the site answering (target under 300 s), the data on both sides, the database commands as OK, FAIL or NOT RUN, and each Switch over and Switch back check.
- `<kit>\scripts\docker-step-result.json`: the plan, which holds setting names but no values; each import job's final state; step times; the `/data` answers; the command report; and every problem found.

Send both files back. They hold no passwords except the fixture's own, which protects nothing. Look them over anyway.

## 5. Clean up

- NextServer: step 3 already uninstalled it and removed `C:\NextServerTest`. The site and its database are deleted through the API at the end of the step.
- The fixture: `cd <kit>\scripts\fixtures\nextserver-p4`, then run `powershell -ExecutionPolicy Bypass -File .\fixture-down.ps1 -Force -RemoveClone`. This removes only project `nextserver-p4`: its containers, network, built images and volumes, plus the `app\` clone. Without `-Force` it asks before removing the volumes.

## If Windows Defender flags nextserver.exe

During spike S9, Defender quarantined `spikes\svcrun\svcrun.exe` as "Suspicious Behavior". svcrun is test tooling that creates a LocalSystem service running `cmd.exe`, and this kit does not use it. NextServer itself also installs services, so Defender could flag `nextserver.exe` in the same way.

If that happens, do not turn off Defender, and do not add an exclusion. Note the detection name and time from Windows Security, Protection history. Note which step was running and the SHA256 in `bin\nextserver.exe.sha256`. Then send those to us and stop there.
