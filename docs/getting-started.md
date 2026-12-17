# Getting Started

WISP is a single Windows x64 executable that installs as a Windows service and manages Node.js, Next.js, and static sites through a local web UI.

## Installing

1. Download `WISP.exe` from the [Releases](../../releases) page (or build it from source with `.\build.ps1 -Web`).
2. Double-click `WISP.exe` and click **Install**.
   - By default, WISP installs to `C:\WISP` and registers the `WISP` Windows service (automatic start with restart-on-failure recovery).
   - If you have an installation from before the rename, use its original uninstaller to stop and remove its services before installing WISP. Keep the old data folder until you have migrated your sites and databases. WISP uses new service and registry names and a new install folder.
   - **Avoid user-profile folders** (`Desktop`, `Downloads`, `Documents`): per-site Windows virtual accounts cannot access files inside a user profile, so WISP refuses to install there.
   - To choose a custom folder from an elevated PowerShell prompt:
     ```powershell
     .\WISP.exe install --dir D:\WISP
     ```
3. WISP opens the admin UI in your browser (default `http://127.0.0.1:7080`).

### First-run setup wizard

On first launch, a short wizard walks you through:

1. **Admin password** (required, minimum 8 characters).
2. **Cloudflare Tunnel** (optional — put your sites on the internet without opening router ports).
3. **GitHub** (optional — enable automatic deploys from private or public repositories).
4. **Built-in PostgreSQL** (optional — run a managed local PostgreSQL server).
5. **Default backup location** (optional — local drive, USB disk, or `\\server\share`).

Every step after setting the admin password can be skipped and configured later under **Settings**.

## Adding Your First Site

Click **Add site** and choose a code source:

- **GitHub repository:** Sign in with GitHub (device flow, read-only permissions) or paste a fine-grained personal access token, then select a repository and branch. Public repositories also work without signing in (manual deploys only).
- **Local folder:** Point WISP at a folder on disk. On each deploy, WISP copies the folder into a release directory (respecting `.gitignore` and hard-linking unchanged static assets to keep repeat deploys fast).
- **Live folder (static sites without a build step):** Enable **Serve live from this folder** to serve static files directly from the folder with no copy or deploy step—any edited file is live immediately.

WISP inspects the project automatically to detect the framework (`Next.js`, `Node.js`, or `static`), package manager (`pnpm` or `npm`), Node.js version, build/start commands, and example environment files. If the required Node.js or pnpm version is not yet installed, WISP downloads a verified portable build into `tools/` automatically.

## Environment Variables & Secrets

- **Encrypted at rest:** All site variables and tokens are encrypted with AES-256-GCM using a key sealed by Windows DPAPI. Plaintext secrets are never written to disk; they are injected into the process environment at build and run time.
- **Example file mirroring:** If your project includes `.env.example` (or `.env.production.example`, `.env.sample`, etc.), WISP mirrors its structure on the site's **Environment** page so you can fill in values, generate random 32-byte secrets, or hide optional rows.
- **Stored settings win:** Variables set in WISP take precedence over any `.env` file bundled in the repository.
- **Next.js build-time variables:** Changing a `NEXT_PUBLIC_*` variable flags the site as needing a rebuild rather than a simple restart.

## Persistent Storage (`WISP_STORAGE`)

Because each deploy runs from a fresh release directory, files written at runtime (uploads, generated keys, scratch files) should live outside the release folder.

- WISP creates `sites/<site>/storage/` for every site and injects its absolute path as `WISP_STORAGE` into install, build, release, web, and background processes.
- Storage folders survive deploys, rollbacks, and release pruning, and are included in whole-site backups by default.

## Moving to Another PC

DPAPI-encrypted secrets are tied to the machine that created them. To migrate your configuration:

1. Go to **Settings → Move to another PC** and export a passphrase-protected bundle (minimum 12-character passphrase, encrypted with Argon2id + AES-256-GCM).
2. On the new PC, import the bundle to preview and restore site variables, personal access tokens, Cloudflare API tokens, and backup share credentials.
3. For full site data (database, Redis, settings, and storage files), see [Databases & Backups](databases.md#whole-site-backups).

## Updating & Uninstalling

- **Updating:** Double-click a newer `WISP.exe` (or replace the binary and restart the service). WISP compares the running version and offers to update in place.
- **Uninstalling:** Double-click `WISP.exe` and click **Uninstall**, or run `WISP.exe uninstall` as administrator. This removes the Windows services, per-site virtual accounts, firewall rules, and registry key (`HKLM\SOFTWARE\WISP`). Deleting the install folder afterward removes everything cleanly.
