# Databases, Redis & Backups

WISP includes optional managed **PostgreSQL** and per-site **Redis**, a built-in **database browser**, and automated **whole-site backups**.

## Managed PostgreSQL

### Enabling PostgreSQL

1. Go to **Settings → Databases** and enable the built-in PostgreSQL server.
2. Choose a local fixed-disk data folder (default `pgdata\`) and port (default `5433`, avoiding conflicts with existing PostgreSQL installs).
3. WISP downloads a verified portable PostgreSQL build, checks for the Visual C++ runtime, initializes the cluster with `scram-sha-256` authentication on `127.0.0.1`, and runs it under its own Windows virtual account (`NT SERVICE\WISP-postgres`).

### Per-site databases

- From a site's **Database** tab, click **Create database** to provision an isolated database and role with a generated password.
- Public connect rights are revoked so no site's role can access another site's database.
- WISP sets `DATABASE_URL` (variable name customizable) for the site. If the site already has its own `DATABASE_URL`, WISP asks for confirmation before replacing it.
- Deleting a site asks whether to drop or keep its database (default: keep).

### Multiple versions & extension packs

- You can install additional PostgreSQL major versions under **Settings → Databases**—each runs as its own isolated Windows service, port, and data directory.
- **Move to version…** dumps and restores a database into another installed PostgreSQL version and updates the site's connection string.
- **Extension packs:** WISP supports checksummed Windows extension packs (such as **PostGIS** and **TimescaleDB** on PostgreSQL 18). Packs are tracked per database so backups, restores, and version moves preserve them automatically.

### Database browser & SQL editor

Click **Open** on any managed database in **Settings → Databases** to launch the built-in browser:

- **Explore:** Browse schemas, tables, views, materialized views, functions, sequences, extensions, and triggers.
- **Grid view & editing:** Sort/filter paged tables (100 rows/page). Editing requires turning on **Allow changes** and previews the exact SQL before running.
- **SQL editor:** Run queries with `Ctrl+Enter`, cancel long-running queries, adjust row limits/timeouts, and export results to CSV.
- **Safety defaults:** Sessions start in **read-only mode** using the database's own role (not superuser). Destructive statements (`DROP`, `TRUNCATE`) always prompt for confirmation.

### Copying a database from elsewhere

From **Settings → Databases** or a site's **Database** tab, you can bring in an existing database two ways:

- **Copy from an existing server:** Provide a reachable PostgreSQL connection URL. WISP checks versions and extensions, dumps and restores into a managed database, and keeps the previous URL under **Previous address** so you can switch back if needed.
- **Restore from a file:** Upload or point to a `pg_dump` custom (`.dump`), tar, directory, or plain `.sql` file.

## Built-in Redis (Per Site)

Apps using BullMQ, `ioredis`, `node-redis`, `connect-redis`, or `rate-limiter-flexible` can enable an isolated per-site Redis instance from the site's **Database** tab (or during site creation):

- Each site gets its own `redis-server` process on `127.0.0.1` (ports `6380–6479`), its own generated password, persistence (AOF + RDB snapshots), and configurable memory cap (default `256 MB` with `noeviction` for job queues).
- WISP automatically injects `REDIS_URL` into all processes for the site. If you set your own `REDIS_URL` on the **Environment** tab, your value takes precedence.
- Redis runs inside the site's existing Windows virtual account and persists across redeploys.

## Whole-Site Backups

Backups are **per site** and bundle everything needed to recover that site into a single `.wispbak` archive:

- `database.dump` (PostgreSQL custom-format dump, if enabled)
- `redis.rdb` (fresh Redis snapshot, if enabled)
- `settings.nxsx` (site environment variables encrypted with your **backup password**)
- `storage/` (the site's `WISP_STORAGE` folder, optional)
- `site.json` (site configuration metadata, no secrets)
- `manifest.json` (SHA-256 checksums for every file and part)

### Configuration & Schedules

Configure global defaults under **Settings → Backups** (and override per site if needed):

- **Schedule:** Off, daily (default `03:00` local time), every *N* hours, or weekly.
- **Destination:** Any local folder, external drive, or UNC network path (`\\server\share` with saved credentials—mapped drive letters are not used because services run in session 0).
- **Retention:** Keep the last *N* backups (default `14`). WISP only prunes its own verified backup files.
- **Backup password:** Set once (minimum 12 characters) so unattended scheduled backups can seal environment variables. *A lost backup password cannot be recovered.*

### Restoring

- **Restore into an existing site:** Choose a backup from the site's **Backups** tab (or by file path) and select which parts to restore. WISP verifies all SHA-256 checksums, takes a safety backup first, and swaps restored parts cleanly.
- **Restore onto a new PC:** Under **Settings → Backups**, load a `.wispbak` file to recreate the site, its database, Redis, settings, and storage folder on another WISP installation.
- **Earlier WISP backups:** WISP can also restore `.nsbackup` archives created by earlier WISP releases. Keep their original filenames.
