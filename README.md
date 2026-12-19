# WISP

A single Windows x64 executable that installs as a Windows service and hosts multiple Node.js, Next.js, and static React sites—replacing the manual PM2 + Caddy + `cloudflared` + Task Scheduler stack with one local web UI.

## WISP upgrade compatibility

**WISP 0.6.2 and later are incompatible with earlier releases.** Use the latest WISP release for new installations. If your existing installation was migrated under 0.6.1, finish the one-time secrets conversion on that server before upgrading. After upgrading, use the WISP installer for future updates and create new site backups in the `.wispbak` format.

## Features

- **Single executable, Windows-native:** Double-click `WISP.exe` to install and manage the Windows service. No Docker, WSL, or global Node.js installation required.
- **Per-site isolation:** Each site runs under its own passwordless Windows virtual account (`NT SERVICE\WISP-site-<site>`) and Job Object so site code cannot write to system folders, read secrets, or touch other sites.
- **Zero-downtime deploys & rollback:** Fetches code (GitHub branch polling or local folder), installs with a frozen lockfile, builds with per-site caching (Next.js / Turborepo), runs an optional release command, health-checks the new release on a fresh port, atomically swaps the reverse proxy, drains the old process, and keeps the last 3 releases for one-click rollback.
- **GitHub sign-in & auto-deploy:** Connects via GitHub App device flow (or a fine-grained PAT) with read-only permissions (`Contents: read`, `Metadata: read`) and polls branches via ETag—no public webhook URL required.
- **Reverse proxy, HTTPS & Cloudflare Tunnel:** Hostname-based HTTP/WebSocket reverse proxy with native HTTPS (Windows certificate store, PEM/PFX file, or ACME) and optional automated Cloudflare Tunnel & DNS management.
- **Optional built-in Postgres & Redis:** Managed portable PostgreSQL (multiple versions, extension packs, scheduled local/UNC backups, web database browser & query tool) and optional per-site Redis.
- **Encrypted secrets:** Per-site environment variables and tokens are encrypted at rest using Windows DPAPI.
- **Migration helpers:** Guided import from existing Docker Compose stacks (including Postgres databases) and IIS + PM2 setups.

## Requirements

- **Running WISP:** Windows 10, Windows 11, or Windows Server (x64). Administrator privileges are requested once to install/uninstall the Windows service.
- **Building from source:** Go 1.27+ and Node.js with `pnpm` (or `npm`) for the embedded React admin UI.

## Quick Start

### From a release binary

1. Download `WISP.exe` (and verify its checksum against `SHA256SUMS.txt`) from the [Releases](../../releases) page.
2. Double-click `WISP.exe` and click **Install** to install it to `C:\WISP` (or run `WISP.exe install --dir C:\WISP` from an elevated PowerShell prompt).
3. Complete the one-time setup wizard in the browser to set an admin password and optionally connect GitHub, Cloudflare, or PostgreSQL.

### Build from source

```powershell
# Build the embedded web UI and bin\WISP.exe
.\build.ps1 -Web

# Build and run go vet + unit tests
.\build.ps1 -Test

# Build, embed web UI, and run tests
.\build.ps1 -Web -Test
```

The compiled binary is written to `bin\WISP.exe`.

To add a direct GitHub App installation link, set `WISP_GITHUB_APP_SLUG` to the registered app's slug before building. GitHub Actions releases read the same value from the repository's Actions variables.

Before tagging a release, commit its Markdown notes in `docs/releases/` using the full tag as the filename, such as `docs/releases/v0.6.3.md`. The tag-triggered workflow publishes that file as the GitHub release description.

### Local UI development

```powershell
cd web
pnpm install --frozen-lockfile
pnpm run dev        # Runs Vite against the built-in mock server
```

## On-Demand Portable Tools

WISP does not bundle external runtimes in this repository. When a feature is used for the first time, WISP downloads and verifies the corresponding portable Windows x64 binary into its `tools/` directory:

- **Node.js** (`nodejs.org/dist`, verified with `SHASUMS256.txt`)
- **pnpm** (installed via portable Node's npm)
- **PostgreSQL** (`theseus-rs/postgresql-binaries`, optional)
- **Redis** (`redis-windows`, optional)
- **`cloudflared`** (Cloudflare's Apache-2.0 tunnel client, optional)

## Documentation

- [Getting Started](docs/getting-started.md) — installation, first-run wizard, adding sites, environment variables, and persistent storage
- [Deployments](docs/deployments.md) — deploy pipeline, auto-deploy triggers, rollbacks, build cache, and Next.js specifics
- [Networking, Domains & HTTPS](docs/networking.md) — reverse proxy, Cloudflare Tunnel, and native HTTPS certificates
- [Databases, Redis & Backups](docs/databases.md) — managed PostgreSQL, extension packs, database browser, per-site Redis, and whole-site backups
- [Importing Existing Sites](docs/importing.md) — guided migration from Docker Compose and IIS + PM2
- [Admin API Reference](docs/api.md) — HTTP API for automation and integration

## Security

See [SECURITY.md](SECURITY.md) for details on the per-site isolation model and how to report vulnerabilities.

## License

Released under the [MIT License](LICENSE).
