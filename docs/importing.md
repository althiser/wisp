# Importing Existing Sites (Docker & IIS)

NextServer includes guided, non-destructive importers for migrating existing **Docker Compose** stacks and **IIS + PM2** apps on the same Windows machine.

Both importers follow the same safe workflow:

1. **Plan (read-only):** Scans your existing setup and previews what NextServer will create—nothing in Docker, IIS, or PM2 is modified.
2. **Import & test:** Creates and deploys the site in NextServer on `http://<site>.localhost` while your original Docker containers or IIS/PM2 site keep serving live traffic.
3. **Switch over:** Stops the old container/site, waits for ports to free, attaches your real domains (and HTTPS certificates), and verifies the site is responding.
4. **Switch back** *(if anything goes wrong)*: Reverses the switchover and restarts your original Docker containers or IIS + PM2 app.
5. **Done:** Clears the import tracking record once you're happy with NextServer (your original Docker/IIS configuration is never deleted automatically).

---

## Importing from Docker Compose

NextServer connects to the local Docker Desktop engine and inspects running Compose projects:

- **What it detects:** App services, background worker services, migration/release commands, environment variables (excluding base image defaults), local source folders, GitHub remotes (offering to link the repo for auto-deploys), and attached Postgres/Redis containers.
- **Database migration:** If your Compose stack includes PostgreSQL, NextServer streams `pg_dump` directly from the container and restores it into NextServer's managed PostgreSQL (checking required extensions first). During **Switch over**, it performs a fresh copy so writes made during testing aren't lost.
- **Volume paths:** Linux container paths (such as `/data/...` or `/secrets/...`) can be repointed to the site's `NEXTSERVER_STORAGE` folder right from the review screen.

## Importing from IIS + PM2

NextServer reads IIS configuration (`applicationHost.config` and `web.config` URL Rewrite rules) and PM2 process lists (`dump.pm2` / `PM2_HOME`) on the local server:

- **What it supports:** IIS sites that reverse-proxy to local Node.js apps managed by PM2, as well as static IIS sites. (Classic ASP.NET, PHP, or remote upstream rewrites are flagged as unsupported.)
- **HTTPS certificates:** Existing IIS HTTPS bindings automatically map to the **Windows certificate store** source in NextServer with **Follow renewals** enabled.
- **Port conflicts:** If other IIS sites share the same IP and port (e.g., `443`), the plan flags them before you switch over so you can either import them together or assign NextServer its own IP address.
- **Switch over:** Stops the PM2 process (`pm2 stop` + `pm2 save`), disables auto-start and stops the IIS site (`appcmd`), binds the ports in NextServer, and verifies each domain over HTTPS.
