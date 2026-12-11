// Package dockerimport is the scan of Import from Docker (SPEC section 14;
// Phase 4 build plan, piece 2). It reads the Docker engine on this PC and
// the files compose recorded, and turns each compose project into an import
// plan. It changes nothing: not in Docker (it lists and inspects, and runs
// only package docker's read-only commands), not in NextServer (no store,
// engine or API). Creating the site from a plan is the engine's job.
//
// # What it produces
//
// [Scanner.Overview] lists every compose project with its containers and a
// one-line verdict (importable, needs a repo, cannot import), plus the
// containers no compose project started (listed, not importable in v1). It
// reads compose files and Git clones but runs nothing in containers.
//
// [Scanner.Plan] makes the [Plan] for one project: the suggested site name,
// the source, the site type and commands, the web service, background
// processes and release command, the settings, domains, the database,
// Redis, volumes, the containers Switch over stops, and what needs
// attention. For the database it runs postgres --version and the three
// fixed psql queries in the database container.
//
// A Plan never holds a secret. Settings carry a name, a decision (kept,
// replaced with NextServer's database, Redis or storage path, dropped, or
// needs attention) and a reason, never a value; Git remotes are reduced to
// owner/repo; commands have passwords masked. It is safe to return from the
// API and to store. At import time the engine calls [Scanner.Values], which
// inspects the containers again, checks they still match the plan (IDs,
// image IDs and setting names, through Plan.Fingerprint; otherwise a
// [ChangedError]) and returns the kept values and the database password.
//
// # How it decides
//
//   - Projects and services come from compose's labels on the containers
//     (com.docker.compose.project, .service, .project.config_files,
//     .project.working_dir). One-off containers (docker compose run) are
//     ignored. Of a scaled service, a running container is its
//     representative.
//   - Compose files are read through [FS] at the paths Docker recorded,
//     mapped to Windows ([HostCandidates]): Windows paths as they are,
//     \\wsl$ and \\wsl.localhost both ways, /mnt/c and
//     /run/desktop/mnt/host/c to C:\. A bare Linux path (WSL, or a
//     self-hosted runner's container as S9 saw) is unreadable unless
//     Options.WSLDistros names a distro, and the plan asks for the repo.
//     Several files are merged in order; relative build folders resolve
//     against the project folder (working_dir), as compose does.
//     include:, extends: and ${...} are not resolved and are listed.
//   - The web service is the one that publishes a host port or carries a
//     routing label, leaving out database, cache and reverse-proxy images.
//     Of several, the first by: built from source, running, has a routing
//     label, lowest published host port, name. The others are listed as
//     alternatives.
//   - Background processes are the other services running the same image
//     or built from the same folder; one that has exited and does not
//     restart becomes the release command. Commands are compose's
//     command: (after the image's entrypoint), else the image's Entrypoint
//     and Cmd; entrypoint wrappers (docker-entrypoint.sh, tini, dumb-init)
//     are dropped and sh -c "..." unwrapped.
//   - Source: the build folder's Git clone (read from its files, no
//     git.exe) when its origin is on GitHub, with the branch (missing on a
//     detached HEAD); a GitHub build URL; else the build folder; else
//     missing. The site type and commands come from [Inspector] (package
//     detect) on the source.
//   - Settings are the web container's environment. Ones equal to the
//     image's own are dropped, as are PORT, HOST and HOSTNAME (NextServer
//     sets them), names NextServer reserves, and nginx-proxy's
//     VIRTUAL_HOST and friends (their hostnames become domains). A value
//     whose host (URL, host:port or bare name) resolves to the planned
//     database or Redis container is replaced; one under a volume's mount
//     point is rewritten to the storage folder; one pointing at a secrets
//     file, a bind mount, another container or an unknown single-label host
//     needs attention. A connection given in separate settings is found
//     through its host setting (DB_HOST=db, PGHOST=db:5432) when no
//     postgres URL names the database; that setting's companions (the
//     PG* family, <PREFIX>_USER/PASSWORD/NAME/PORT and their variants) and
//     POSTGRES_USER/PASSWORD/DB/PORT on the app are replaced with the
//     managed database's user, password, name and port, as is a password
//     setting holding the database container's password. Look-alikes that
//     match no known name are kept and need attention.
//   - Hosts resolve like Docker's DNS: container names, network aliases and
//     DNS names on the web container's networks, in any project. The
//     database is the first of DATABASE_URL, POSTGRES_URL, *_DATABASE_URL
//     or any postgres:// value that names a container. It is checked
//     against Options.ManagedPostgresMajor and ManagedExtensions;
//     POSTGRES_PASSWORD_FILE, a stopped container or failing commands make
//     the check fail (import without the database), a newer major version
//     or a missing extension stops the import.
//   - Switch over stops the web and background containers, and the
//     database and Redis containers only when no container outside the
//     project uses them.
package dockerimport
