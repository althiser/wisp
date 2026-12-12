# Deployments

NextServer builds and deploys each site in an isolated release directory (`sites/<site>/releases/<id>/`) so failed builds never take down a running site.

## Deploy Pipeline

For Node.js and Next.js sites, each deploy runs the following steps in order:

1. **Fetch / Copy:** Downloads the exact commit archive from GitHub (no local Git installation required) or copies the local folder (hard-linking unchanged binary assets from the previous release).
2. **Install:** Downloads portable Node.js and pnpm if needed, then installs dependencies with a frozen lockfile.
3. **Build:** Runs the site's build command with all configured environment variables present.
4. **Release command** *(optional)*: Runs a one-off pre-start command such as `pnpm db:migrate`.
5. **Start:** Launches the new release on a fresh localhost port under the site's isolated Windows virtual account (`NT SERVICE\NextServer-site-<site>`).
6. **Health check:** Polls the site's health path (default `/`) via HTTP GET until it responds with a status below `500` (up to 60 seconds).
7. **Swap:** Atomically switches the reverse proxy to the new release.
8. **Background processes** *(if configured)*: Stops the previous release's background workers, waits for them to exit cleanly, and starts the new release's workers (preventing overlapping worker instances).
9. **Drain & stop:** Drains in-flight HTTP requests on the old release (up to 30 seconds) and sends a graceful shutdown signal.
10. **Prune:** Removes older release folders, keeping the 3 most recent releases (plus the active release).

Static sites run steps 1–3, then atomically swap the served directory.

> **Safety guarantees:**
> - A failure at any step before **Swap** leaves the current release serving traffic untouched.
> - Builds are queued and run **one at a time across all sites** to bound memory and CPU usage on the host.

## Triggers

- **Automatic deploys (GitHub):** Enabled by default for GitHub-connected sites. NextServer polls the configured branch every 60 seconds using HTTP ETags (304 responses do not count against GitHub's API rate limit). If multiple commits are pushed while a deploy is running, only the latest commit deploys next. A failed commit is not retried automatically until the branch moves.
- **Automatic deploys (local folder):** Optional (off by default) for local-folder sites that aren't served live. Enable **Deploy automatically when files in this folder change** in **Site Settings** (or when adding the site). NextServer scans the folder's file metadata every 5 seconds using the same ignore rules as folder deploys (`node_modules`, `.next`, `.git`, `*.log`, and `.gitignore`d files are skipped while `.env` files are included), waits for edits to settle for 5 seconds, and runs a zero-downtime deploy. Failed deploys are not retried until a file changes again.
- **Manual deploys:** Use **Deploy latest** or **Redeploy** from the site page at any time.

## Rollback

NextServer keeps the last 3 successful releases on disk. From the site's **Deploys** tab, you can roll back to any kept release:

- NextServer starts the previous release on a fresh port, runs its health check, swaps the proxy, and restarts its background processes.
- **Note:** Rollbacks restore application code only—they do not revert database migrations.

## Build Cache

Because every deploy runs in a fresh release directory, NextServer persists per-site build caches in `sites/<site>/cache/build/` (up to 2 GB per site):

- **Next.js:** Preserves `.next/cache` compiler output across successful builds (excluding runtime `images` and `fetch-cache`).
- **Turborepo:** Sets `TURBO_CACHE_DIR` during builds and resets it automatically if environment variables, Node, or pnpm change.
- Failed or cancelled builds never overwrite the saved cache. You can clear a site's cache anytime from **Site Settings**.

## Next.js Specifics

- **Server Actions encryption key:** NextServer generates a stable per-site `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` once so open browser tabs keep working across deploys.
- **Release ID:** Exposed as `NEXTSERVER_RELEASE_ID` if your app configures `deploymentId`.
- **Standalone output (`output: "standalone"`):** NextServer starts Next.js apps with `next start` by default because the full `node_modules` tree is already on disk and `standalone` mode can break apps that read untraced files relative to the workspace. If `next start` fails during a deploy and a standalone server was built, NextServer automatically tries starting from `.next/standalone/.../server.js`; if that succeeds, it enables **Start from the standalone build** in Site Settings for future deploys.

## Troubleshooting Failed Deploys

When a deploy fails, NextServer inspects the tail of the process output and surfaces targeted diagnostics on the deploy page:

- **Unreachable database or Redis:** Identifies the failing host/port, matches it against your site's `DATABASE_URL` or `REDIS_URL`, flags Docker-only hostnames (like `db` or `redis`), and offers one-click setup of NextServer's built-in PostgreSQL or Redis.
- **Missing environment variables:** Flags variables listed in `.env.example` that appear in the error output and highlights them on the **Environment** tab.
- **Linux/Docker paths:** Detects errors on paths like `/data/...` or `/secrets/...` and offers to repoint the setting to `NEXTSERVER_STORAGE`.
- **Legacy OpenSSL / Webpack 4:** If a build fails with `ERR_OSSL_EVP_UNSUPPORTED` on Node 17+, NextServer automatically retries once with `NODE_OPTIONS=--openssl-legacy-provider` and saves the **Older build tools** setting if it succeeds.
