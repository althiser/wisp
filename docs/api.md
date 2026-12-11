# NextServer Admin API

HTTP API served by the NextServer admin listener (default `http://127.0.0.1:7080/api`). This is the same API used by the built-in web UI and can be used to automate or integrate with NextServer.

## 1. Conventions

### Transport

- Base path `/api`, served by the admin listener (default `127.0.0.1:7080`). The UI is served from `/` on the same listener; any non-`/api` path that is not a file returns `index.html` (client-side routing).
- Request and response bodies are JSON (`Content-Type: application/json; charset=utf-8`) unless stated. Unknown request fields are ignored. Response objects may gain fields; clients ignore unknown ones.
- Field names are `camelCase`. Absent optional values are `null`, never omitted.
- Every API response carries `Cache-Control: no-store`.
- No CORS headers are ever sent.
- The UI bundle has no inline scripts and makes no external requests, so the server may send `Content-Security-Policy: default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'` with the UI. Hashed files under `/assets/` can be cached forever; `index.html` must be `no-cache`.

### Types

| Type | Format |
|---|---|
| Timestamp | RFC 3339 UTC string with milliseconds, e.g. `"2026-11-14T09:30:12.512Z"` |
| Duration | Integer milliseconds, field name ends in `Ms` |
| Size | Integer bytes, field name ends in `Bytes` |
| Site name | The site's ID. 1–40 chars, `^[a-z][a-z0-9-]*[a-z0-9]$` or a single letter, unique, immutable. Also the folder name and the `<name>.localhost` hostname |
| Deploy ID, release ID | Opaque strings (the backend may use ULIDs). Clients never parse them |
| Deploy number | Integer, per site, starts at 1, increments for every deploy including failed ones. Shown to users as `#12` |
| Release number | The number of the deploy that built the release. Shown to users as "Version 12" |

### Errors

Every non-2xx response has this body:

```json
{
  "error": {
    "code": "name_taken",
    "message": "A site with this name already exists.",
    "fields": { "name": "A site with this name already exists." }
  }
}
```

- `code`: stable machine code (table below). The UI switches on it.
- `message`: one plain-language sentence for the user, no jargon, ending with a full stop.
- `fields`: `null`, or a map of request field path → sentence, used to show errors beside form fields. Nested paths use dots (`source.url`, `config.nodeVersion`).

| HTTP | Code | When |
|---|---|---|
| 400 | `invalid_input` | Validation failed; `fields` says where |
| 400 | `bad_request` | Malformed JSON or wrong types |
| 401 | `unauthenticated` | No valid session. The UI goes to the login (or setup) screen |
| 401 | `wrong_password` | Login or password change with a wrong password |
| 403 | `csrf_failed` | Missing or wrong CSRF token, or foreign `Origin` |
| 404 | `not_found` | Unknown site, deploy, release or variable |
| 409 | `setup_done` | `POST /api/setup` after a password exists |
| 409 | `name_taken` | Site name in use |
| 409 | `domain_taken` | Domain used by another site (`fields.domains`) |
| 409 | `invalid_state` | Action not valid in the site's current state (section 5.4) |
| 409 | `deploy_in_progress` | A deploy for this site is already queued or running |
| 409 | `no_release` | Start/restart on a site that has never deployed successfully |
| 409 | `port_in_use` | A port in settings is taken by another program |
| 409 | `variable_exists` | The site already has its own value for the variable a new database would set (section 10.2); send `replace: true` once the user agreed |
| 502 | `cloudflare_error` | Cloudflare could not be reached or refused a request (section 11) |
| 502 | `github_error` | GitHub could not be reached or refused a request (section 12) |
| 502 | `docker_error` | Docker could not be reached or refused a request; `message` is Docker's plain sentence (section 15) |
| 409 | `docker_changed` | The Docker site changed since it was reviewed (section 15); the UI scans it again |
| 409 | `iis_changed` | The IIS site or its PM2 app changed since it was reviewed (section 15a); the UI plans it again |
| 422 | `source_problem` | Source cannot be used; `message` comes from the blocking problem (section 4) |
| 405 | `method_not_allowed` | Known path, wrong method. `Allow` header lists the methods |
| 421 | `bad_host` | The `Host` header is not a loopback address (and LAN access is off): DNS-rebinding defence. Never seen by the UI |
| 429 | `too_many_attempts` | Login throttled. `Retry-After` header in seconds |
| 500 | `internal` | Anything else. `message` is generic; details go to `logs/service.log` |
| 503 | `internal` | An event stream was opened while the server is shutting down |

### Session and CSRF

- Session cookie `ns_session`: random 32 bytes, `HttpOnly; SameSite=Strict; Path=/`, no `Secure` (plain HTTP on localhost). Idle expiry 7 days, sliding. Server-side store; logout and password change delete it.
- CSRF uses a double-submit token. `GET /api/session` sets cookie `ns_csrf` (random 32 bytes, `HttpOnly; SameSite=Strict; Path=/`) if it is missing and returns its value as `csrfToken`.
- Every `POST`, `PUT`, `PATCH` and `DELETE` must send header `X-CSRF-Token` equal to the `ns_csrf` cookie (constant-time compare). This includes setup and login. If an `Origin` header is present it must equal `http://<Host>`. Otherwise: 403 `csrf_failed`.
- `GET` requests never change state. Event streams and downloads are `GET`.
- All endpoints except `GET /api/session`, `POST /api/setup` and `POST /api/login` require a session.

## 2. Session and first run

### `GET /api/session`

```json
{ "setupRequired": false, "authenticated": true, "csrfToken": "k3J…" }
```

`setupRequired` is true until an admin password exists. When it is true, `authenticated` is false.

### `POST /api/setup`

`{ "password": "…" }` → 200 with the session object above, and a session cookie (the user is signed in). Password: at least 8 characters (`invalid_input` otherwise). 409 `setup_done` if a password already exists.

### `POST /api/login`

`{ "password": "…" }` → 200 session object plus cookie. 401 `wrong_password`. After 5 wrong attempts in 5 minutes: 429 `too_many_attempts` until the window passes.

### `POST /api/logout`

→ 204. Deletes the session.

### `POST /api/password`

`{ "current": "…", "new": "…" }` → 204. 401 `wrong_password`, 400 `invalid_input` (`fields.new`). Ends every other session; the current one stays valid.

## 3. System and settings

### `GET /api/system`

```json
{
  "version": "0.1.0",
  "startedAt": "2026-11-14T08:00:00.000Z",
  "proxyPort": 80,
  "proxy": { "port": 80, "listening": true, "reason": null, "heldBy": null, "suggestedPort": null },
  "adminPort": 7080,
  "tools": [
    { "name": "node", "version": "22.12.0", "sizeBytes": 98566144, "usedBy": ["shop", "blog"] },
    { "name": "pnpm", "version": "10.4.1", "sizeBytes": 61865984, "usedBy": ["shop"] }
  ],
  "downloads": [
    { "name": "node", "version": "24.11.1", "receivedBytes": 12582912, "totalBytes": 39845888, "state": "downloading" }
  ]
}
```

- `proxy`: the sites listener (also in `GET /api/settings`). `port` is the configured sites port (always equal to `proxyPort`), whether or not it is bound. A taken port does not stop NextServer: the admin UI and sites keep running, but sites cannot be reached through the proxy until a port is bound. While `listening` is `false`:
  - `reason`: `in_use` (another program listens on the port, including on just one address or IP version, which would take those connections), `not_allowed` (Windows refuses it, for example a reserved port range) or `failed`.
  - `heldBy`: the program holding the port, when it can be found: its file name (`"nginx.exe"`), or `"Windows (IIS or another system service)"` for the System process (PID 4, the Windows HTTP driver); `null` otherwise.
  - `suggestedPort`: a port the proxy could bind just now (8080, 8081, … 8099, never the admin port), or `null` if none of them is free.

  All three are `null` while `listening` is `true`. The state changes with a `system` event. Example while port 80 is taken:
  `{ "port": 80, "listening": false, "reason": "in_use", "heldBy": "Windows (IIS or another system service)", "suggestedPort": 8080 }`
- `tools[].name`: `node` | `pnpm` | `postgres` | `cloudflared`. `postgres` and `cloudflared` have an empty `usedBy`.
- `downloads[].state`: `downloading` | `verifying` | `extracting` | `failed`. Finished downloads leave the list and appear in `tools`. `totalBytes` may be `null` when unknown. `error` is `null` unless `failed`. A download that makes no progress for 2 minutes is reported `failed` (the deploy that needed it says why); a failed download stays listed for 10 minutes.

### `GET /api/settings`

```json
{
  "proxyPort": 80,
  "proxy": { "port": 80, "listening": true, "reason": null, "heldBy": null, "suggestedPort": null },
  "adminPort": 7080,
  "logs": { "maxFileMB": 10, "keepFiles": 5 }
}
```

`proxy` is the same object as in `GET /api/system` (read-only; it is ignored in `PATCH`).

### `PATCH /api/settings`

Any subset of the object above (`logs` may be partial). Returns the full settings.

- Ports: 1–65535, the two must differ. Before saving, the server tries to bind the new port; failure → 409 `port_in_use` with `fields.proxyPort` or `fields.adminPort`.
- `proxyPort` change: the proxy binds the new port without a restart and the port is saved; the old listener stops taking connections and its in-flight requests finish (up to 30 seconds). If the new port is taken, 409 `port_in_use` (`message` and `fields.proxyPort` name the program when it is known) and nothing changes, including `proxy`. Sending the current `proxyPort` while `proxy.listening` is `false` retries that port. On success `localUrl` of every site changes (a `site` event is sent for each, then a `system` event). In console mode an explicit `run --proxy-port` wins over the saved port for that run.
- `adminPort` change: the server binds the new port before replying 200 (409 `port_in_use` otherwise), serves on both, and closes the old listener about one second later; open connections are not cut. The UI moves the browser to `http://<host>:<new port>/settings`. Sessions survive (cookies are host-scoped, not port-scoped). The port is saved and used at the next start (on `127.0.0.1`), unless `run --admin` names an address.
- `logs.maxFileMB`: 1–1000. `logs.keepFiles`: 1–50. Applies to every site's log at its next rotation; lowering `keepFiles` removes the extra old files at once.

## 4. Source inspection

### `POST /api/inspect`

Reads a source before a site is created (or before its source is changed) and returns what NextServer would do with it. Nothing is stored.

Request:

```json
{ "source": { "kind": "folder", "path": "C:\\Sites\\blog" }, "rootDir": null }
```
```json
{ "source": { "kind": "github", "url": "https://github.com/acme/blog", "branch": null }, "rootDir": null }
```

- `kind: "folder"`: an absolute Windows path to a local folder (drive letter or UNC). Each deploy copies the folder, leaving out what its `.gitignore` files ignore (except `.env` and `.env.*` files, which are always copied; `.env.example`-style files follow the normal rules), the folders `node_modules`, `.next`, `.git`, `.claude`, `.tmp`, `.temp`, `.cache`, `.turbo`, `.vercel`, `.vscode`, `.idea`, `.github`, `.husky` and `coverage` at any depth, `.DS_Store` and `Thumbs.db`, and `*.log` at the top. A static site with no build command keeps its output folder even if ignored. Links and junctions are not followed. The UI calls this deploy step "Copy files".
- `kind: "github"`: a public `https://github.com/<owner>/<repo>` URL (a trailing `.git`, `/tree/<branch>` or `/` is accepted and normalised). `branch` `null` means the repo's default branch. Phase 1 accepts github.com only; code is fetched through GitHub's API (an archive, or only the changed files: section 12.3), so other Git hosts are rejected with `fields["source.url"]`. A large repo is not refused for its size (`repoSize` below warns over 1 GB).
- `rootDir`: subfolder holding `package.json` (monorepos), relative, forward slashes; `null` = top level. When the source is a workspace (below), `null` means "the best app" and the response's `rootDir` names the app picked; send an app's `folder` to inspect that app instead.

Response 200 (also when the source has problems):

```json
{
  "source": { "kind": "github", "url": "https://github.com/acme/blog", "branch": "main", "commit": { "sha": "9f2c1e7…", "message": "Fix header", "author": "Ana", "committedAt": "…" } },
  "type": "nextjs",
  "packageManager": "pnpm",
  "packageManagerVersion": "10.4.1",
  "nodeVersion": "22",
  "nodeVersionFrom": "nvmrc",
  "rootDir": null,
  "installCommand": "pnpm install --frozen-lockfile",
  "buildCommand": "pnpm run build",
  "startCommand": "next start",
  "outputDir": null,
  "healthPath": "/",
  "envKeys": ["DATABASE_URL", "NEXT_PUBLIC_SITE_URL"],
  "envHints": [
    { "name": "DATABASE_URL", "description": "Postgres 17", "example": "postgres://localhost:5432/app" }
  ],
  "envFiles": [ { "file": ".env.local", "folder": null, "names": 12 } ],
  "problems": [
    { "code": "submodules", "blocking": true, "message": "This repo uses Git submodules, which NextServer can't fetch." }
  ],
  "workspace": null,
  "needsRedis": true,
  "redisReason": "bullmq",
  "repoSize": { "bytes": 2576980378, "files": 13852, "folders": [ { "folder": "tools", "bytes": 2040109465 } ],
    "warning": "This repo is 2.4 GB on GitHub, mostly tools/ (1.9 GB). The first deploy downloads all of it; later deploys download only the files that changed. To leave a folder out of downloads, add \"tools/** export-ignore\" to the repo's .gitattributes." }
}
```

A workspace source (pnpm, Turborepo) answers like this; everything except `workspace` describes the app in `rootDir`:

```json
{
  "type": "nextjs",
  "rootDir": "apps/web",
  "installCommand": "pnpm install --frozen-lockfile",
  "buildCommand": "pnpm exec turbo run build --filter=@acme/web... --env-mode=loose",
  "startCommand": "next start",
  "workspace": {
    "turbo": true,
    "apps": [
      { "name": "@acme/web", "folder": "apps/web", "type": "nextjs", "website": true },
      { "name": "@acme/worker", "folder": "apps/worker", "type": "node", "website": false }
    ],
    "background": [
      { "name": "@acme/worker", "folder": "apps/worker", "process": "worker", "suggested": true },
      { "name": "loadtest", "folder": "apps/loadtest", "process": "loadtest", "suggested": false }
    ]
  }
}
```

| Field | Notes |
|---|---|
| `source` | Normalised; for `github` the resolved branch and its head commit. For `folder`, `commit` is `null` |
| `type` | `nextjs` \| `node` \| `static` \| `null` (unknown; always comes with a blocking problem, or with `too_large_to_preview`). A Create React App, Vite, Astro or Eleventy project whose start script only runs the tool's development or preview server (`react-scripts start`, `vite`, `astro dev`, `serve -s build`, …) is `static` (SPEC section 4) |
| `packageManager` | `pnpm` \| `npm` |
| `nodeVersion` | Major version string (`"22"`) or an exact one (`"22.12.0"`) |
| `nodeVersionFrom` | `nvmrc` \| `engines` \| `default` |
| `startCommand` | `null` for `static`. Display only: the backend launches `node.exe` directly (SPEC 5) |
| `outputDir` | `static` only, e.g. `dist` |
| `envKeys` | Names the project's example files list that the site must set itself (SPEC section 8, "Settings the project lists"): the variables of the example file the environment page shows and of the other example files (as `projectEnv` in section 5.1), in that order, minus names the app folder's own `.env`, `.env.production`, `.env.local`, `.env.production.local` set and names NextServer supplies (`NODE_ENV`, `PORT`, `HOSTNAME`, reserved names). May be empty |
| `envHints` | One object per `envKeys` name: `example` (the example value: a placeholder hint, never a value to use) and `description` (the trailing comment on its line, else the comment lines right above it, joined; `""` when there is none). The add-site form uses them as placeholder and tooltip |
| `envFiles` | Folder sources: the real env files (`.env`, `.env.local`, `.env.production`, `.env.dev`, …; not examples, test, keys or vault files) in the app folder and the source top, best first for importing (section 8). `folder` is relative to the source top (`null` = the top), `names` counts their variables. Values are never returned. `[]` for GitHub |
| `problems` | Ordered, blocking first. `message` is one plain sentence |
| `workspace` | `null` unless the top of the source declares a workspace: `pnpm-workspace.yaml` with a `packages` list, or `workspaces` in `package.json` (npm; Yarn and Bun workspaces are found but those package managers stay blocked). `apps` are the workspace packages that can run as a site (a `next` dependency, a `start` script, or a Vite, Astro, Create React App or Eleventy build), best guess first: Next.js, then Node, then static; folders under `apps/` before others. Packages with none of these are not listed. `apps` may be empty: then the top folder is inspected as before. `turbo`: the top `package.json` depends on `turbo` and `turbo.json` has a `build` task. With one app it is picked silently; with several the UI asks "Which app?" with `apps[0]` preselected. `apps[].website` is true for apps built with a web framework (`next`, `vite`, `astro`, `react-scripts`, `@11ty/eleventy`, `nuxt`, `@sveltejs/kit`, `@remix-run/serve`, `gatsby`): when any app has it, the UI offers only those as the website |
| `workspace.background` | Packages that could run next to the website as background processes (section 5.7): a `start` script, not a web-framework app, not the app in `rootDir`. `process` is the process name a site would give it (the folder's last part, lower case). `suggested` is true when the package name or folder says it is a long-running worker (`worker`, `workers`, `jobs`, `queue`, `cron`, `scheduler`, `consumer`, `bot`, `daemon`) and the folder is under `apps/` or `services/`, and no part of the name or folder is `loadtest`, `test`, `tests`, `e2e`, `sim`, `bench`, `benchmark`, `script`, `scripts`, `tool`, `tools`, `pipeline`, `seed`, `migrate`, `storybook` or `docs`. May be empty. The UI shows them as "Also run in the background" checkboxes, suggested ones ticked; when the user picks another website it drops that app from the list |
| `buildCommand` (workspace app) | Builds the app and the workspace packages it depends on, nothing else: Turborepo `<pnpm exec \| npx> turbo run build --filter=<name>... --env-mode=loose`; pnpm `pnpm --filter "<name>..." run build`; npm `npm run build --workspace=<dep> && … && npm run build --workspace=<name>` (packages with a build script, dependencies first). `null` when none of them has a build script. Install and build run in the source's top folder, the release command and the app in `rootDir`. A site created with background processes builds those apps in the same command: one more `--filter=<name>...` each (Turborepo, pnpm), or their packages added to the npm chain (each package once, dependencies first) |
| `needsRedis`, `redisReason` | `needsRedis` is true when the project uses Redis (SPEC section 9a): the app's `package.json`, a workspace package it builds (its dependencies, directly or not) or a background process the form suggests depends on `bullmq`, `bull`, `ioredis`, `redis`, `connect-redis` or `rate-limiter-flexible` (`dependencies`, `devDependencies` or `optionalDependencies`), or an example file in the app folder or at the top lists `REDIS_URL`. `redisReason` names the first match (that package, in this order, else `"REDIS_URL"`), `null` when false. `@upstash/redis` alone does not count (it talks to Upstash over HTTPS). Always false for `static`. The add-site form then offers a ticked "Set up Redis" box (create body `redis`) |
| `repoSize` | GitHub sources: the size of the commit's files as a deploy fetches them (paths the repo's `.gitattributes` mark `export-ignore` left out), from the same file list inspection reads: `bytes`, `files`, `folders` (the folders `warning` names, largest first; `[]` when none stands out) and `warning`. `null` for folders and when GitHub's file list is too long to read in one request. `warning` is `null` up to 1 GB; over it, a plain note that never blocks, built from this repo's own folders: one folder when it holds over half the bytes (the second-level one, like `assets/video`, when it alone does, else the top-level one); two or three top-level folders when together they hold over half, each holds at least a tenth and the next one is smaller; else no folder ("This repo is 1.5 GB on GitHub. …"). It ends with the `export-ignore` line for the biggest folder named, or a general one. The add-site form shows it quietly under the check |
| `buildCommandFrom`, `packageBuildCommand` | `"package.json"` when `buildCommand` is the workspace top's own `build` script, else `null` (SPEC section 21): in a pnpm or npm workspace (not Turborepo, whose `turbo.json` already is the recipe) whose top `build` script builds the app (it names the app's package or folder, or builds every package: `-r`, `--recursive`, `--workspaces`, `-ws`, `lerna run`, `nx run-many`), `buildCommand` is `pnpm run build` (`npm run build`) and `packageBuildCommand` the per-package command, which the form offers under Advanced. A site created with background processes keeps the top script |
| `requirements` | What this app needs, checked against this server (section 5.9). `[]` when the source has a blocking problem. A `cant_run` line blocks creating the site unless its ID is sent in the create body's `notNeeded` |
| `nodeVersion` (workspace app) | `.nvmrc` in the app folder, then at the top, then `engines.node`: when both the top and the app set it, both ranges apply (`">=20 <23"`), unless one uses `\|\|`, where the app's wins |

Problem codes. Blocking: `not_found` (folder or repo missing, or the repo is private), `not_a_folder`, `no_package_json`, `submodules`, `lfs`, `yarn_not_supported`, `bun_not_supported`, `no_start_or_output` (no start script and no `dist`/`build` output configured). Non-blocking: `lockfile_mismatch` (pnpm version in lockfile differs from `packageManager`), `no_lockfile` (installs will not be reproducible), `node_version_unavailable` (requested version not published; falls back to newest LTS of that major or the newest LTS), `too_large_to_preview` (a GitHub repo that had to be downloaded to be checked, below, did not arrive within the preview's time: nothing else is filled in, `type` is `null`; the message says the site can still be added, and creating it waits for the download).

Errors: 400 `invalid_input` when the path or URL is malformed (`fields["source.path"]` / `fields["source.url"]`). Network failures reaching GitHub return a `not_found`-style problem with a message saying GitHub could not be reached, not an HTTP error.

Timeouts: the server answers within 15 seconds; the UI debounces calls while the user types.

GitHub sources are inspected without downloading the repo: one `GET /repos/{o}/{r}/git/trees/{sha}?recursive=1` lists every path of the commit, and only the files detection reads are fetched (`GET …/git/blobs/{sha}`, raw, a few at a time): the top's `package.json`, `pnpm-workspace.yaml`, `turbo.json`/`turbo.jsonc`, `.nvmrc`, the start of `pnpm-lock.yaml`, example and real env files, and the `package.json` of the app folder and of each workspace package. Lockfiles and `dist`/`build` folders count by name only. Trees and file contents are kept in memory by SHA, so inspecting the same commit again (another app, the create request) asks GitHub only for the branch head. Every `.gitattributes` of the commit is read (they are small) so that paths marked `export-ignore` are left out, as the archive leaves them out. Submodules (`.gitmodules`) and Git LFS (`.gitattributes` with `filter=lfs`, outside left-out paths) are refused as a download would be. When GitHub's list is truncated (over 100 000 entries or 7 MB) or a file detection reads is over 1 MB (an env file that large is skipped either way), the branch head's archive is downloaded instead, as before. The 15-second promise holds for `POST /api/inspect` only: the inspection `POST /api/sites`, a `PATCH` that changes `source` or `config.rootDir`, and the import job run (section 15) allow 10 minutes for a download.

## 5. Sites

### 5.1 Site object

Every endpoint and event that returns a site returns this whole object.

```json
{
  "name": "shop",
  "type": "nextjs",
  "state": "running",
  "stateChangedAt": "2026-11-14T08:00:03.120Z",
  "serving": true,
  "localUrl": "http://shop.localhost",
  "domains": ["shop.example.com"],
  "source": { "kind": "github", "url": "https://github.com/acme/shop", "branch": "main", "tagPattern": null },
  "workspace": false,
  "config": {
    "rootDir": null,
    "installCommand": "pnpm install --frozen-lockfile",
    "buildCommand": "pnpm run build",
    "startCommand": "next start",
    "releaseCommand": null,
    "releaseFolder": null,
    "outputDir": null,
    "nodeVersion": "22",
    "healthPath": "/",
    "backgroundProcesses": [],
    "autoDeploy": true,
    "copyAllFiles": false,
    "legacyOpenSSL": false,
    "standalone": false,
    "liveFolder": false
  },
  "release": {
    "id": "01JC…", "number": 14,
    "commit": { "sha": "9f2c1e7…", "message": "Fix header", "author": "Ana", "committedAt": "…" },
    "createdAt": "2026-11-13T17:42:00.000Z",
    "standaloneBuilt": true
  },
  "process": {
    "pid": 11234, "port": 4012,
    "startedAt": "2026-11-14T08:00:02.000Z",
    "memoryBytes": 187695104, "cpuPercent": 1.4,
    "restarts": 0
  },
  "crash": null,
  "processes": [
    { "name": "web", "kind": "web", "state": "running", "pid": 11234, "startedAt": "2026-11-14T08:00:02.000Z",
      "restarts": 0, "memoryBytes": 187695104, "cpuPercent": 1.4, "lastError": null, "crash": null }
  ],
  "warning": null,
  "activeDeploy": null,
  "lastDeploy": { "id": "01JC…", "number": 14, "status": "succeeded", "trigger": "manual", "failedStep": null, "finishedAt": "…" },
  "pending": null,
  "autoDeploy": { "state": "on", "message": null, "checkedAt": "2026-11-14T09:30:00.000Z", "head": "9f2c1e7…" },
  "alert": null,
  "projectEnv": {
    "file": ".env.production.example",
    "lines": [
      { "kind": "comment", "text": "Cache" },
      { "kind": "variable", "name": "REDIS_URL", "example": "redis://localhost:6379", "comment": "", "set": false, "asked": true, "hidden": false, "provided": false },
      { "kind": "variable", "name": "NODE_ENV", "example": "production", "comment": "set by the host", "set": false, "asked": false, "hidden": false, "provided": true },
      { "kind": "blank" },
      { "kind": "comment", "text": "Questions: see docs/deploy.md" }
    ],
    "others": [
      { "file": ".env.example", "lines": [ { "kind": "variable", "name": "PREVIEW_PASSWORD", "example": "", "comment": "", "set": false, "asked": false, "hidden": true, "provided": false } ] }
    ]
  },
  "envFiles": [],
  "redis": { "state": "running", "needed": true, "reason": "bullmq", "ownUrl": false, "full": false },
  "import": null,
  "suggestedRepo": null,
  "commandChecks": [],
  "createdAt": "2026-10-02T10:00:00.000Z"
}
```

| Field | Notes |
|---|---|
| `type` | `nextjs` \| `node` \| `static` |
| `state` | Section 5.3 |
| `serving` | True when the proxy routes this site to a live release (or static folder). False means visitors get NextServer's "not running" page |
| `localUrl` | `http://<name>.localhost`, plus `:<proxyPort>` when it is not 80 |
| `domains` | Lowercase hostnames, may be empty. Never `*.localhost` |
| `source` | `{kind:"folder", path}` or `{kind:"github", url, branch, tagPattern}`. `tagPattern` is `null` while the site follows its branch; set (such as `v*` or `release-*`), the site follows the newest tag matching it instead (section 12.4) and `branch` is only what inspection reads |
| `config.releaseFolder` | Where the release command runs: `null` = automatic (the app folder, else the top folder, else the one workspace package whose `package.json` defines every script the command runs; see `commandChecks`), `"."` = the top folder, else a folder relative to the top of the source (`packages/db`). Background processes run in their own `folder` |
| `commandChecks` | Where the release command and each background process run and whether the package scripts they run (`pnpm <script>`, `pnpm run`, `npm run`, `yarn`, `bun run`, split on `&&`, `\|\|`, `;`) and the files they run with plain `node <file>` are there, checked against the current release's code (`[]` without a release or without such commands): `[{ "command": "release" \| "background", "process": "worker" \| null, "folder": "packages/db", "auto": true, "note": "Runs in packages/db, where these scripts are defined." \| null, "problem": "The release command runs `db:migrate`, which isn't a script in apps/web's package.json; it's defined in the top folder." \| null, "fixFolder": "" \| null }]`. `folder` is where it runs (`""` the top folder; with a `problem`, where it is set to run); `fixFolder` the one folder that has what it needs, when exactly one does. A shorthand such as `pnpm prisma` that no folder defines and that has no colon is taken to be a program, not a script. A line that changes folder (`cd`) or picks packages itself (`--filter`, `-C`, `--workspace`, `yarn workspace`) is not checked. A `node` file found in no folder is taken to be build output and not reported here (starting it then fails with the sentence, below) |
| `workspace` | `true` when `config.rootDir` is an app of a workspace at the top of the source (section 4): install and build run in the top folder, the app runs in `rootDir`. The UI then calls `rootDir` "App folder". Sites created before workspace support stay `false` (commands run in `rootDir`, as before) until their `rootDir` is changed |
| `config.*` | All overridable values from inspection. `releaseCommand` `null` = no release step. `buildCommand` `null` = no build script (then no `build` step). `outputDir` only for `static`; `startCommand` `null` for `static`. In a `PATCH`, `null` or `""` clears an optional value; clearing `healthPath` resets it to `/`; clearing `installCommand`, `nodeVersion`, `startCommand` (non-static) or `outputDir` (static) is `invalid_input` |
| `release` | The release currently served (or last served if stopped). `null` until a deploy succeeds. `commit` is `null` for folder sources |
| `process` | `null` when no process runs, and always for `static`. `restarts` counts automatic restarts since the last start by the user or a deploy. `memoryBytes`/`cpuPercent` are the whole Job Object, sampled every 5 seconds; `cpuPercent` is 0–100 of total machine CPU |
| `crash` | Set while `state` is `crashed` or the process is in restart backoff: `{ "exitCode": 1, "at": "…", "count": 5, "retryAt": "…", "suggestions": [] }`. `retryAt` is `null` once `crashed` (no more retries). `suggestions` are read from the process's last lines (section 6.1, Suggestions; also on each process's `crash`). Cleared by a user start/restart or a successful deploy |
| `config.backgroundProcesses` | The site's background processes (section 5.7): `[{ "name": "worker", "folder": "apps/worker", "command": "pnpm start" }]`, in order; `[]` when there are none (every site created before them) |
| `processes` | Every process of the site: first the website (`name` `"web"`, `kind` `"web"`), then each background process (`kind` `"background"`) in `config.backgroundProcesses` order. `[]` for `static`. `state` is `stopped` \| `starting` \| `running` \| `stopping` \| `crashed` for that process alone (the website's is its process state, so it does not say `deploying`). `pid`, `startedAt` (uptime), `memoryBytes` and `cpuPercent` are `null`/0 while it does not run. `restarts` and `crash` as for the site, per process. `lastError` is the last line the process wrote to standard error (else standard output) before it last exited, or `null`; set only for background processes |
| `warning` | `null`, or `{ "code", "process", "message" }` while a background process is in trouble: `background_crashed` (it failed five times in two minutes and is no longer restarted; the UI flags it with `lastError` and offers its Restart) or `background_restarting` (it exited and waits to be restarted). The site's `state` stays driven by the website |
| `activeDeploy` | Deploy summary (below) of the queued or running deploy, else `null` |
| `lastDeploy` | Summary of the most recent finished deploy, else `null` |
| `pending` | `null` or `{ "action": "restart" \| "rebuild", "reasons": ["env" \| "settings" \| "redis"] }`. Section 5.6 |
| `config.autoDeploy` | `true` when a push to the tracked branch deploys the site (section 12.3). On by default for `github` sources; always `false` for folders (setting it `true` there is `invalid_input`) |
| `config.copyAllFiles` | "Copy every file on each deploy" (folder sources; ignored for `github`). `false` (default): a deploy shares unchanged image, font, media, document and archive files with the current release through hard links and keeps those files read-only (SPEC section 7). `true`: every file is copied and nothing is made read-only, for builds that change such files in place. Turned on by NextServer when a deploy only succeeded after it made those files writable (SPEC section 7, "Recovery"); the deploy log says so |
| `autoDeploy` | `null` for folder sources. Otherwise `{ "state", "message", "checkedAt", "head" }`: `state` is `on` (the branch is checked every 60 seconds), `paused` (on, but GitHub is not connected, needs a new sign-in, or its request limit was reached; `message` says which) or `off`. While `on`, `message` is set when the last check failed ("… NextServer tries again at 14:05."). `checkedAt` is the last successful check, `head` the branch head it saw (40 hex), both `null` until the first check. `tag` is the newest matching tag a site following tags saw (`head` is then its commit), else `null` |
| `config.legacyOpenSSL` | "Older build tools": builds, the release command, the app and its background processes run with `--openssl-legacy-provider` in `NODE_OPTIONS` (Node 17 and later; SPEC section 7). `false` by default; turned on by NextServer when a build only worked with it (the deploy log says so). The UI shows the switch only while it is on |
| `config.standalone` | "Start from the standalone build" (`nextjs` sites whose start command is the detected `next start`; SPEC section 7, "Next.js specifics"). `false` (default): the site starts with `next start` even when its build made a standalone server. `true`: it starts with `node server.js` of the standalone build (`.next/static` and `public` are copied next to it first). Turned on by NextServer when a deploy's `next start` did not come up but the standalone server did (the deploy log says so). Ignored while the start command is the user's own. The UI shows the switch while it is on, or when `release.standaloneBuilt` is `true` and the start command is the detected one |
| `config.liveFolder` | "Serve live from this folder" (`static` sites from a local folder with no build command; SPEC section 7, "Live folder"). `false` (default): a deploy copies the folder into a release. `true`: the site is served straight from the source folder (joined with the root and output folders), so files added or changed there are live at once; a deploy only points the site at the folder (one step, `swap`) and copies nothing. Always `false` in a view while it does not apply |
| `release.liveFolder` | The folder the served release serves live (a live-folder site), else `null`. Such a release cannot be rolled back to |
| `release.standaloneBuilt` | `true` when the served release's build made a Next.js standalone server (`output: "standalone"`); left out otherwise (and in the releases list) |
| `projectEnv` | The project's example file, line by line, as the environment page shows it (SPEC section 8, "Settings the project lists"); `null` when the project has no example file. Read at creation and at every deploy's fetch. `file` is the form: the first found of `.env.production.example` / `.sample` / `.template` in the app folder, then at the source top, then `.env.example`, `.env.sample`, `.env.template`, `.env.local.example`, `.env.example.local`, `.env.local.sample`, `.env.local.template`, `.env.dist` in the app folder, then at the top (relative to the source top). `lines` in file order, by `kind`: `comment` (`text`: the comment without its `#` marks and decoration, so `# --- Auth ---` is `"Auth"`; lines that are only marks are left out; a commented-out `# FOO=bar` is a comment), `blank` (one or more blank lines; never first or last), `variable` (`name`; `example`, the value written in the file, a placeholder hint never to be used as a value; `comment`, a trailing `# comment` on the same line, `""` if none; a name listed twice keeps its first line; lines that are not `KEY=value` are left out). `others` are the other example files found, in the same order, each with only `variable` lines for names not listed before; files that add none are left out. On every `variable`: `set` (the site has a value), `asked` (the last failed deploy's app output, `error.output`, named it; cleared by a successful deploy; never on supplied names), `hidden` (the user hid it with `PUT /api/sites/{name}/env/hidden`; only while it has no value), `provided` (NextServer sets it: `NODE_ENV`, `PORT`, `HOSTNAME`, reserved names, `DATABASE_URL` when the site has a managed database, and `REDIS_URL` while the site's Redis is on; the UI shows it read-only unless the site has its own value). Sites created before this field get it at their next deploy |
| `envFiles` | Folder sources: real env files in the app folder and the source top that set names the site has no value for: `{ "file", "folder", "names" }`, `names` counting those names (values are never returned). Read at creation, at every deploy and at an import. `[]` when there are none or for GitHub sources |
| `redis` | The site's Redis in short (section 10.4): `state` (`off` when it is not turned on, else the Redis object's `state`), `needed` and `reason` (the project uses Redis, as `needsRedis` and `redisReason` in section 4; read at creation and at every deploy), `ownUrl` (the site has its own `REDIS_URL` variable, which wins over the one NextServer supplies), `full` (its used memory is near the cap). The UI uses it for the "Turn on Redis" offers |
| `import` | `null`, or the site's import from Docker while NextServer keeps its record (section 15): `{ "id", "state", "step", "error", "actions", "stops" }` as in the Import object; `stops` lists the containers Switch over stops as `"<container> (<role>)"`. The site page shows the Switch over / Switch back banner from it. `null` after "Done with Docker" or "Remove this import" |
| `suggestedRepo` | `null`, or `{ "repo": "acme/shop", "branch": "main" \| null }` on a `folder` site imported from Docker whose build folder is a clone of that GitHub repo (imported from the folder, section 15.2). The site page offers "Link acme/shop (main) for automatic deploys", which opens Settings with the source prefilled; saving it is an ordinary source change (section 5.2). Kept after "Done with Docker"; `null` while the source is `github` |
| `alert` | `null`, or a failed automatic deploy: `{ "code": "auto_deploy_failed", "deployId", "number", "step": "build", "message", "commit": Commit, "at" }`. `message` is the deploy's error sentence. Cleared by the next successful deploy of any kind. The UI shows it on the dashboard and the site page with a link to the deploy's log |

Deploy summary: `{ id, number, status, trigger, step, failedStep, queuePosition, startedAt, finishedAt }` where `step` is the running step name (or `null`), `failedStep` the step that failed (or `null`), `queuePosition` 1-based while `queued`, else `null`.

### 5.2 Endpoints

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/sites` | | `{ "sites": [Site] }`, sorted by name |
| `POST /api/sites` | Create body | 201 `{ "site": Site, "deploy": Deploy }` |
| `GET /api/sites/{name}` | | `Site` |
| `PATCH /api/sites/{name}` | Update body | `Site` |
| `DELETE /api/sites/{name}` | `{ "confirm": "<name>" }` | 204 |
| `GET /api/sites/{name}/storage` | | The storage folder's path and size (section 5.8) |

**Create body**

```json
{
  "name": "shop",
  "source": { "kind": "github", "url": "https://github.com/acme/shop", "branch": null },
  "domains": ["shop.example.com"],
  "env": { "DATABASE_URL": "postgres://…", "NEXT_PUBLIC_SITE_URL": "https://shop.example.com" },
  "config": { "nodeVersion": "20" }
}
```

- `domains` and `env` may be empty. `config` is a partial override; anything not given comes from inspection, which the server runs again (so a stale UI cannot create a site with a blocking problem: 422 `source_problem`).
- On success the site exists in state `deploying` (`serving: false`) and its first deploy (trigger `create`) is queued. The response includes that deploy.
- Validation: `name` (`invalid_input` or 409 `name_taken`), `domains[i]` (valid hostname, not `localhost`/`*.localhost`, unique: 409 `domain_taken`), `env` keys (`^[A-Za-z_][A-Za-z0-9_]*$`, values up to 64 KB).

**Update body**: any of `domains`, `source`, `config` (partial). Returns the updated site.

- `config.copyAllFiles` (create and update) is used by the next deploy; no pending change. `null` is `invalid_input`.
- `config.legacyOpenSSL` (create and update) is used by the next deploy and start; no pending change. `null` is `invalid_input`.
- `config.liveFolder` (create and update): `true` for a site that is not `static`, not from a local folder, or that has (or gets in the same request) a build command is `invalid_input` (`fields["config.liveFolder"]`), as is a folder that does not exist, can't be read or is inside NextServer's folders; `null` is `invalid_input`. While it is on, an update that sets a build command (`fields["config.buildCommand"]`) or a GitHub source (`fields.source`) without also sending `"liveFolder": false` is `invalid_input`. A change of it (or of the source, root or output folder while it is on) queues a deploy at once instead of adding a pending `rebuild`; for a stopped site, or while a deploy is queued or running, it adds a pending `rebuild` (`settings`) instead. Add site sends `true` by default when it applies.
- `config.standalone` (create and update) is used by the next start: a change while the website runs adds a pending `restart` (`settings`). `true` for a site that is not `nextjs` is `invalid_input` (`fields["config.standalone"]`); `null` is `invalid_input`.
- `redis` (create only, default `false`): `true` turns on a Redis server for the site (section 10.4) before its first deploy; its download (if needed) runs while the code is fetched, and the install waits for it. `invalid_input` (`fields.redis`) for a `static` site. With it, `REDIS_URL` from the folder's env files is not imported.
- `importEnvFiles` (create only, folder sources): `true` also stores the values of the folder's real env files (inspection `envFiles`; section 8 for which file wins); a name also in `env` keeps the `env` value.
- `config.autoDeploy` (create and update) turns automatic deploys on or off at once; no pending change. Turning it on, or changing the branch while it is on, checks the branch straight away. A `github` source given to a folder site turns it on; a folder source turns it off.
- **Linking a folder site to GitHub** is a `source` change: `{ "source": { "kind": "github", "url": "https://github.com/acme/shop", "branch": "main" } }`. The repo is inspected first (its branch head is downloaded; a different site type is 422 `source_problem`; a repo NextServer can't read is refused with GitHub's hint, section 4); then `pending` is `rebuild`, automatic deploys turn on, and the next deploy (Deploy latest, or the first push) fetches the branch head from GitHub. Settings, database, storage folder and domains stay. A site imported from Docker from its folder has the repo in `suggestedRepo` (section 5.1).

- `domains` apply immediately.
- `source`, `config.rootDir`, `installCommand`, `buildCommand`, `releaseCommand`, `releaseFolder`, `outputDir`, `nodeVersion` take effect at the next deploy and set `pending` to rebuild (reason `settings`).
- `config.releaseCommand`, `config.releaseFolder` and `config.backgroundProcesses` are checked against the current release's code (`commandChecks` above): a command that can't find its scripts or files where it would run is 400 `invalid_input` with the sentence in `fields["config.releaseCommand"]` (or `fields["config.backgroundProcesses.<i>.command"]`). `"checkCommands": false` in `config` saves it anyway (the next deploy's code may have it). `POST /api/sites/{name}/check-commands` with any of `releaseCommand`, `releaseFolder`, `backgroundProcesses` (as in `config`) returns `{ "checks": [CommandCheck] }` for those values over the saved ones, without saving: the settings page shows where a command runs as it is typed and offers `fixFolder`. A site without a release returns `[]`.
- `source.tagPattern` (github): a glob such as `v*` or `release-*` makes the site follow the newest matching tag instead of the branch; `null` or `""` follows the branch. 400 `invalid_input` (`fields["source.tagPattern"]`) for a pattern that isn't a glob, or for a folder source. On create, the first deploy is the newest matching tag; 409 `invalid_state` when no tag matches yet (nothing is created). Changing it (or the branch) sets `pending` to `rebuild` and, with automatic deploys on, checks at once: the newest matching tag (or the branch head) is deployed when it differs from what last deployed.
- `startCommand` sets `pending` to restart. `healthPath` applies at the next health check, no pending.
- A changed `source` is re-inspected; a blocking problem returns 422 `source_problem`.
- A changed `config.rootDir` is re-inspected too (it may name another app of a workspace; `workspace` follows). `installCommand`, `buildCommand` and `startCommand` (`outputDir` for `static`) that still equal what was detected for the old folder, and are not in the same request, change to what is detected for the new one; edited values stay. A different site type is 422 `source_problem`.
- In a `POST /api/sites` body, leaving `config.rootDir` out in a workspace picks the best app, as inspection does.
- `config.backgroundProcesses` (create and update) replaces the whole list: `[{ "name", "folder", "command" }]`. `folder` is relative to the top of the source (`null` or `""` = the top). On create `name` may be left out (the folder's last part, lower case) and so may `command` (`<pnpm|npm> start`), so the add-site form sends `[{ "folder": "apps/worker" }]` for each ticked box. Rules: `name` matches `^[a-z][a-z0-9-]{0,30}$`, is not `web` and is unique; `command` is one line; at most 8 processes; not on `static` sites (`invalid_input`, fields `config.backgroundProcesses.<i>.name` / `.folder` / `.command`). On a workspace site whose build command is still the detected one, the build command follows the list (a `--filter` per app). A changed list sets `pending` to `rebuild` when the build command changed, else to `restart`.

**Delete**: `confirm` must equal the name (`invalid_input` otherwise). Valid in every state: cancels any deploy, stops the process, removes the site's routes, folders (its storage folder too, section 5.8; the UI says how much it holds when it is not empty), logs and variables, and the site's Windows worker account. Sends `site.deleted`. A site with a database (section 10.2) keeps the database unless the body also has `"dropDatabase": true`; a kept database is reattached when a site of the same name creates a database again.

### 5.3 Site states

| State | Meaning |
|---|---|
| `stopped` | No process and not serving. Either stopped by the user or never successfully deployed |
| `starting` | Process launched, waiting for the health check; also during restart backoff after a crash (`crash.retryAt` set) |
| `running` | Serving the current release. For `static`, the proxy serves the folder |
| `stopping` | Graceful stop in progress (up to 30 s) |
| `crashed` | Five failures in two minutes; retries stopped until the user acts. `serving` is false |
| `deploying` | A deploy is queued or running. `serving` says whether the previous release still answers |

Static sites only use `stopped`, `running` and `deploying`.

A user stop is remembered across service restarts: only sites that were not stopped by the user start at boot.

### 5.4 Site actions

All `POST`, empty body unless shown, each returning the updated `Site` (deploy actions return `{ "site": Site, "deploy": Deploy }`).

| Action | Path | Valid in | Effect |
|---|---|---|---|
| Start | `/api/sites/{name}/start` | `stopped`, `crashed` | Starts the current release. 409 `no_release` if there is none |
| Stop | `/api/sites/{name}/stop` | `starting`, `running`, `crashed` | Graceful stop (SPEC 5). From `crashed` it just clears the crash |
| Restart | `/api/sites/{name}/restart` | `starting`, `running`, `crashed` | Stop then start the same release; clears `pending` if it was `restart` |
| Deploy latest | `/api/sites/{name}/deploy` | `stopped`, `starting`, `running`, `crashed` | New deploy (trigger `manual`) of the branch head, the newest matching tag (a site following tags; 409 `invalid_state` when none matches), or a fresh snapshot of the folder. Body `{ "tag": "v1.2.0" }` (GitHub sites) deploys that tag instead, matching the pattern or not; it does not change what automatic deploys follow, and choosing an older tag does not make them deploy the newest one again |
| Redeploy | `/api/sites/{name}/redeploy` | same as Deploy latest, and a release must exist | New deploy (trigger `redeploy`) of the current release's source snapshot or commit, with fresh install and build. Used to apply build-time changes |
| Roll back | `/api/sites/{name}/rollback` `{ "releaseId": "…" }` | same as Deploy latest | New deploy (trigger `rollback`) that starts a kept release and swaps to it. 404 if the release was pruned; 400 `invalid_input` if it is the current one. Does not undo database migrations |
| Clear build cache | `/api/sites/{name}/clear-build-cache` | any state but `deploying` | Deletes the build work kept between deploys (SPEC 7, "Build cache"); the next build starts from scratch. 409 `invalid_state` while `deploying` |
| Restart one background process | `/api/sites/{name}/processes/{process}/restart` | any state but `deploying` and `stopping`, and a release must exist | Stops that background process (graceful) and starts it again from the current release; the website and other processes are not touched. Clears its `crash`. 404 `not_found` if the site has no background process of that name |
| Cancel deploy | `/api/sites/{name}/deploys/{id}/cancel` | deploy `queued`, or `running` before `swap` | Deploy becomes `cancelled`; the previous release keeps serving. Returns the `Deploy`. Otherwise 409 `invalid_state` |

Anything else → 409 `invalid_state` (or `deploy_in_progress` for a deploy action while `deploying`). Stop, start and restart are not allowed while `deploying` and `stopping`.

A deploy on a `stopped` or `crashed` site leaves it `running` when it succeeds.

### 5.5 Releases

`GET /api/sites/{name}/releases` → `{ "releases": [ { "id", "number", "commit", "createdAt", "current": true } ] }`, newest first. Only kept releases (the last three plus the current one) are listed; these are the valid rollback targets. A site served live from its folder (`config.liveFolder`) lists none, and `POST /api/sites/{name}/rollback` for it is `invalid_state`; releases served live are never listed.

### 5.6 Pending restart or rebuild

`pending` tells the UI a change is saved but not yet live.

- Environment change on a `node` or `nextjs` site → `restart`, except a change to a `NEXT_PUBLIC_*` key on `nextjs` → `rebuild`.
- Any environment change on a `static` site → `rebuild` (everything is build-time).
- Settings changes: see Update body.
- Turning the site's Redis on or off (section 10.4) while the website runs → `restart` (reason `redis`): the website reads `REDIS_URL` at start.
- `rebuild` outranks `restart`. A restart clears `restart`; any successful deploy clears both. If the site is `stopped`, nothing is pending (the next start uses the new values) unless a rebuild is needed.

### 5.7 Background processes

A site is one project: one website process plus zero or more background processes (a queue worker, a scheduler), all from the same release. They share the source, release folder, install, build, environment variables, Windows account and job, and deploy history.

- Each background process runs `command` in `folder` of the release with the site's variables, plus `NEXTSERVER_PROCESS=<name>` and `NEXTSERVER_RELEASE_ID`. It gets no `PORT`, no health check and no route.
- `command`: `<pnpm|npm> start` (or `run <script>`) is resolved from that folder's `package.json`. A script that is `node <file> [args]`, `next start`, or an installed `tsx` or `ts-node` (`tsx src/index.ts`) runs `node.exe` directly; anything else runs through the package manager (or `cmd.exe` for shell syntax). Either way the graceful stop reaches the first Node process that is not a package manager or `tsx` itself, and the site's job ends the whole tree after 30 seconds.
- Supervision is per process with the website's rules (backoff, five failures in two minutes → `crashed`). A background crash never restarts the website. Start, stop and restart of the site apply to every process.
- Deploys and rollbacks: after the swap, the old background processes are stopped (and waited for) before the new ones start, so two copies of one process never run at once; this pauses background work briefly, never the website. A failed health check leaves the old website and old background processes running.

| Field | Notes |
|---|---|
| `NEXTSERVER_PROCESS` | Reserved: the background process's `name`. Not set for the website |

### 5.8 Storage folder

Each site has a storage folder, `sites\<site>\storage` under the NextServer folder (SPEC 7, "Storage folder"): files the app keeps between deploys, what a Docker project keeps in a volume. It is made with the site (older sites: at their next deploy or start), every process of the site gets its absolute path as `NEXTSERVER_STORAGE` (reserved; a variable of that name is `invalid_input`), nothing but deleting the site removes it, and it is not backed up yet.

`GET /api/sites/{name}/storage` →

```json
{ "path": "C:\\NextServer\\sites\\shop\\storage", "bytes": 734003200, "files": 4812, "complete": true }
```

| Field | Notes |
|---|---|
| `path` | Absolute path of the folder |
| `bytes`, `files` | Total size and number of the files in it (a missing folder counts as empty) |
| `complete` | `false` when counting stopped after 3 seconds (a very large folder): `bytes` and `files` are what was counted |

Before every install, build, release command and start, each of the site's settings whose value is an absolute path inside the folder gets its folder made (its parent folder when the last part has a file extension and the name does not end with `_DIR`, `_DIRECTORY` or `_FOLDER`). Nothing outside the storage folder is ever created; a part that is a link or junction is not followed.

### 5.9 What an app needs

What a site's code needs from the server it runs on (SPEC section 21). Requirements are found in the project's own files, kept per site, re-read from each new release by the deploy (after fetching), and checked against this server whenever they are returned. The same lines appear in `POST /api/inspect` (`requirements`), a Docker plan (`plan.requirements`, section 15.1) and an IIS plan (`plan.requirements`, section 15a.1).

**Where they come from.** `CREATE EXTENSION` in `*.sql` files under the app folder, the workspace packages it builds and the top's migration folders (`drizzle`, `migrations`, `prisma`, `db`, …), and `extensions = [...]` in Prisma schemas; connection settings by scheme (`postgres://`, `redis://`, `mongodb://`, `mysql://`, `amqp://`, `smtp://`; `SMTP_HOST`, `S3_ENDPOINT` and the like) in example env files, compose files and the site's settings; lockfile entries with `requiresBuild`/`hasInstallScript` (one `native` line) and non-optional packages whose `os`/`cpu` leave out Windows x64 (`pnpm-lock.yaml`, `package-lock.json`); programs named by `child_process`/`execa` calls in the app's sources and by the install, build and start scripts; `puppeteer`/`playwright` dependencies; `.nvmrc`, `.node-version`, `engines.node` and the Dockerfile's `FROM node:<v>`; the Dockerfile's `RUN` install and build steps, `CMD`/`ENTRYPOINT`, and `apt-get install`/`apk add` packages; compose services by image, and a compose file's `x-nextserver: { needs: [...], ignore: [...] }` (top level or per service). GitHub sources in the Add site preview read only the small files (no lockfile, no source scan); the first deploy reads the rest. The catalog shipped in the exe (`requirements.json`) holds remedies only; a requirement it doesn't know is still listed.

A **line**:

```json
{
  "id": "program:ffmpeg", "kind": "program", "name": "ffmpeg", "title": "FFmpeg",
  "evidence": [ { "file": "src/lib/thumbnail.ts", "line": 5, "text": "return spawn(\"ffmpeg\", [\"-i\", input]);" } ],
  "state": "install", "message": "Needs ffmpeg. It isn't on this server.",
  "action": { "kind": "winget", "label": "Install with winget", "wingetId": "Gyan.FFmpeg",
    "command": "winget install --id Gyan.FFmpeg --exact --silent --accept-package-agreements --accept-source-agreements --scope machine" },
  "useServer": false, "blocking": false
}
```

Optional fields are left out when empty (`setting`, `address`, `version`, `command`, `packages`, `detail`, `found`, `path`).

| Field | Notes |
|---|---|
| `id` | Stable `<kind>:<name>`; acknowledgements are keyed by it |
| `kind` | `extension`, `service`, `native`, `platform`, `program`, `browser`, `node`, `command`, `package` (an apt/apk package the catalog has no Windows equivalent for, or one that is Linux-only) |
| `setting`, `address` | Services: the setting the address was found in and its `host:port` (import plans keep the setting name only, never a container's value). `version`: a Node request. `command`: Docker's command (`command` lines). `packages`, `detail`: the packages and the reason behind `native`, `platform` and Linux-only `package` lines |
| `evidence` | Where it was found: `file` relative to the source top (`""` for the site's settings), `line` (1-based, left out when unknown), `text` (shortened; passwords in URLs masked) |
| `state` | `ready` (`found` says by what: "NextServer's Postgres 18", a program's path), `provide` (NextServer can provide it), `install` (install it on this server), `another_server`, `cant_run` (`blocking` is true), `not_needed` (acknowledged; shown greyed with Undo) |
| `message` | The line's one sentence |
| `action` | The one primary action, or `null`: `winget` (`wingetId`, `command`: `POST /api/requirements/install`), `download` (`url`, the vendor's page), `redis` (turn on the site's Redis, section 10.4), `database` (add the site's database, 10.2), `postgres` (set up Postgres in Settings), `pack` (`pack`: install the extension pack, SPEC section 22), `use_server` (`setting`: paste another server's address), `command` (`command`: use Docker's command), `check` (Check again) |
| `useServer` | Use another server is offered besides `action` |
| `path` | The folder a found program is in. When it is off the PATH sites get, the site's processes (install, build, release command, start) get it on their PATH |

How each kind is checked: an extension against the database's server (`pg_available_extensions`: the managed build's extension files), then extension packs (none yet: "No Windows build is available for Postgres <major> yet", with Use another server), and as `ready` when the site's `DATABASE_URL` points at a server that isn't NextServer's; a service is `ready` when NextServer provides it to the site (its database, its Redis) or its address answers from this server (a TCP connect within 1.5 s), else `provide` (Postgres, Redis) or `another_server`; a program as `where.exe` would find it with the site's PATH, then the machine PATH, winget's links folder (`%ProgramFiles%\WinGet\Links`) and the catalog's install folders; a browser through a path setting (`PUPPETEER_EXECUTABLE_PATH`, `PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH`, `CHROME_PATH`, `CHROME_BIN`) or, for `puppeteer`, its own download; Node against installed and published releases; a `command` line against the commands NextServer runs (`ready` when the same or taken from the Dockerfile, else `provide` with Use Docker's command; `start` is shown for comparison only); `platform` lines and Linux-only packages are `cant_run`.

| Method and path | Body | Response |
|---|---|---|
| `GET /api/sites/{name}/requirements` | | Requirements |
| `POST /api/sites/{name}/requirements/check` | | Requirements. "Check again": also records found programs' folders for the site's PATH |
| `POST /api/sites/{name}/requirements/not-needed` | `{ "id": "package:cron", "notNeeded": true }` (`false` is Undo) | Requirements. 404 `not_found` for an ID the site doesn't have. Kept while the requirement is still found |
| `POST /api/sites/{name}/requirements/use-server` | `{ "id", "address", "setting": null }` | Requirements. Stores `address` as the site's setting (`setting`, else the line's `setting`, else the service's usual one such as `MONGODB_URI`; `DATABASE_URL` for an extension), with the usual pending restart or rebuild (section 5.6) |
| `POST /api/sites/{name}/requirements/use-command` | `{ "id": "command:build" }` | Requirements. Makes Docker's install or build command the site's (`config.installCommand`/`config.buildCommand`). 409 `invalid_state` for other lines |
| `POST /api/requirements/install` | `{ "id": "program:ffmpeg" }` | 202 RequirementInstall. Runs `winget install --id <id> --exact --silent --accept-package-agreements --accept-source-agreements --scope machine` in the service, for a catalog winget ID only (409 `invalid_state` otherwise, or when winget isn't found); a second call while that package installs returns the running one. Works before a site exists (Add site, import review) |
| `GET /api/requirements/installs` | | `{ "installs": [RequirementInstall] }`, newest first, this service run's |

Requirements: `{ "requirements": [line], "open": 2, "blocking": 0, "installs": [RequirementInstall] }`, lines ordered commands, platform and Linux-only packages, extensions and services, programs, the rest; `open` counts lines not `ready` or `not_needed`.

RequirementInstall: `{ "wingetId", "title", "command", "state": "running" | "done" | "failed", "output": "<last 64 KB>", "exitCode": 0, "message": "FFmpeg is installed. Check again.", "startedAt", "finishedAt" }`. The output is also written to the service log. The UI polls while one runs.

**Blocking.** A `cant_run` line blocks: `POST /api/sites` answers 422 `source_problem` with its message, and `POST /api/imports` (Docker and IIS) 409 `invalid_state`, unless its ID is in the body's `notNeeded` (a list of requirement IDs; they are stored acknowledged with the site; 400 `invalid_input` with `fields.notNeeded` for a malformed ID). The first deploy's log notes how many requirements are still open, and each later deploy notes newly found ones ("Note: newly found requirement: …").

## 6. Deploys

### 6.1 Deploy object

```json
{
  "id": "01JC…",
  "site": "shop",
  "number": 15,
  "trigger": "manual",
  "status": "running",
  "source": { "kind": "github", "url": "…", "branch": "main", "commit": { "sha": "…", "message": "…", "author": "…", "committedAt": "…" } },
  "releaseId": "01JC…",
  "rollbackOf": null,
  "queuePosition": null,
  "createdAt": "…", "startedAt": "…", "finishedAt": null, "durationMs": null,
  "steps": [
    { "name": "fetch",   "status": "succeeded", "startedAt": "…", "finishedAt": "…", "durationMs": 2310, "detail": null },
    { "name": "install", "status": "running",   "startedAt": "…", "finishedAt": null, "durationMs": null, "detail": "Downloading Node 22 (12 of 38 MB)" },
    { "name": "build",   "status": "pending",   "startedAt": null, "finishedAt": null, "durationMs": null, "detail": null }
  ],
  "error": null,
  "retry": null,
  "resumedFrom": null,
  "importId": null,
  "stall": null
}
```

| Field | Notes |
|---|---|
| `trigger` | `create` \| `manual` \| `redeploy` \| `rollback` \| `push` (an automatic deploy of a new commit on the tracked branch, or of a new matching tag, section 12.3) \| `import` (the first deploy of a site imported from Docker, section 15) \| `retry` ("Try again", section 6.2) |
| `source.tag` | GitHub deploys: the tag deployed (a site following tags, or a chosen tag), else `null` |
| `retry` | Set on the site's latest deploy when it `failed` or was `cancelled` (not a rollback): "Try again" is offered (`POST …/retry`). `{ "resumeStep": "release" \| "start" \| null }`: when the deploy failed after its build (at `release`, `start`, `health` or `swap`), its built release is kept and a retry resumes at `resumeStep` (`start` for a failed start, health check or swap) without fetching, installing or building again, unless something the build depends on changed since (then it builds again and its log says what changed). `null` builds again. Else `null` |
| `resumedFrom` | `{ "id", "number" }` of the deploy whose built release this one reused, else `null`. Its `fetch`, `install` and `build` steps (and `release` when it resumed at `start`) have status `skipped` with `detail` "Reused from deploy #14" |
| `importId` | The import (section 15.2) this deploy is part of: a deploy with trigger `import` while the site's import record is kept (also after it failed). `null` otherwise, and once the record is gone (Done with Docker) |
| `stall` | `null`, or `{ "since", "message", "lines", "spinner" }` while the new version is waiting for its health check and has shown no progress for 60 seconds: no output, or only spinner frames (braille and similar glyph frames, and lines redrawn with carriage returns; a spinner's digits, such as an elapsed-time counter, don't count as progress). `since` is when it last showed progress, `message` "The start has shown no progress for 60 s.", `lines` the last (up to 5) lines that were not spinner frames, `spinner` the spinner's text without its frames (or `null`). The deploy keeps waiting until the health timeout as before; `stall` is cleared when the check passes or the output moves on, and kept when the check then fails. The deploy log says it once |
| `status` | `queued` \| `running` \| `succeeded` \| `failed` \| `cancelled` |
| `source.commit` | Fetched commit (`github`): `sha` (40 hex), `message` (first line), `author` (name), `committedAt`. `null` for folders and until fetched. Its page on GitHub is `<source.url>/commit/<sha>`. A `push` deploy has the commit's `sha` from creation and the rest once fetched |
| `releaseId` | Release this deploy created or (for rollback) re-activated. `null` until `fetch` succeeds |
| `rollbackOf` | For `rollback`: `{ "releaseId", "number" }` of the target |
| `steps` | Only the steps that apply to this deploy, in order (below). All exist from creation as `pending` |
| `steps[].status` | `pending` \| `running` \| `succeeded` \| `failed` \| `cancelled` \| `skipped` (a resumed deploy reused that step's work) |
| `steps[].detail` | Optional one-line plain progress text the UI may show under the running step (tool downloads, queue waits, files copied from a folder, GitHub bytes and files fetched, health check attempts) |
| `error` | Set when `failed`: `{ "code", "step", "message", "output", "unreachable", "missingPath", "nativeBuild" }`. `message` is one plain sentence, e.g. "The build failed. The previous version is still running."; when the new version exited or failed its health check, it may add: (1) when `output` says the app could not reach a service, one sentence on that, e.g. "The app could not reach its database at 10.0.0.249:5432, the address in this site's DATABASE_URL setting. Nothing answered there." (a one-word host such as `db`, or a name that can't be looked up, adds that the address only works inside the project's own Docker setup); (2) when names the project lists with no value (not counting names hidden on the environment page or supplied by NextServer) appear as whole words in `output`, a sentence naming only those and pointing at the environment settings; listed names the output does not mention are never named. `output` is the last lines the new version printed before it stopped (both streams, oldest first, at most 20 lines and 4 KB; also in the deploy log), else `[]`. `unreachable` is `null` or the service of (1): `kind` (`database`, `redis` or `other`), `product` (`postgres`, `mysql`, `mongodb`, `redis` or `null`), `host`, `port` (`null` when neither the error nor a setting gave one), `setting` (the name of the site's setting whose URL points there, or `null`), `thisPc` (the host is this PC: localhost, loopback, its name or one of its addresses), `reason` (`refused`, `timeout`, `not_found` or `unknown`) and `dockerOnly`. Recognised: Node's `connect ECONNREFUSED/ETIMEDOUT/EHOSTUNREACH/ENETUNREACH host:port` (IPv6 with the port after the last colon) and its error objects, `getaddrinfo ENOTFOUND/EAI_AGAIN host`, Prisma's "Can't reach database server at", libpq's "connection to server at ... port ... failed" and "could not translate host name", Go's `dial tcp ... connect(ex):` and `lookup ... no such host`, and "Error N connecting to host:port". The site's settings (its own variables, else what NextServer supplies) are matched by host and port (a setting with a host name also by port alone, except web addresses); only their names, hosts and ports are used, never a value, password or whole URL. While the health check waits, a recognised cause is added to the health step's `detail` (and once to the deploy log); the wait is not shortened. `missingPath` is `null` or a path from a Linux or Docker setup that the build, the release command or the new version could not use: its output (the command's last 32 to 64 KB, or `output`) says `ENOENT`, `EACCES`, `EPERM` or "no such file or directory" (also "The system cannot find the path/file specified", "permission denied", "Access is denied", Python's `[Errno 1/2/13]`) for a path starting with `/data`, `/secrets`, `/var`, `/app`, `/tmp`, `/home`, `/mnt`, `/srv`, `/opt` or `/usr`, or for a Linux-style path (`/…`) one of the site's settings holds, or the project's example file gives for a name the site has no value for; the error may name that path, a folder above it, a file below it, or the drive path Node prints after resolving it (`C:\data`). Then `message` adds "The app tried to use the folder /data/assets, which is a path from a Linux or Docker setup and doesn't exist on this PC. Its ASSET_DIR setting can point at this site's storage folder instead." (without a setting: "If one of its settings holds that path, point it at this site's storage folder instead (shown under Environment variables)."). Fields: `path` (the setting's path when one matched, else the one in the output), `folder` (else a file: the last part has an extension and the name does not end with `_DIR`/`_DIRECTORY`/`_FOLDER`), `setting` (or `null`), `set` (the site has its own value for it: replacing it needs the user's confirmation), `value` (a path inside the storage folder for `setting`, by the environment form's "Use storage folder" rule, SPEC 8; `null` without `setting`). Only such Linux-style paths are ever returned, never another value. `nativeBuild` is `null` or, for an `install_failed` whose output shows node-gyp or prebuild-install failing to build native modules (`gyp ERR!`, or "No prebuilt binaries found" with node-gyp): `{ "packages", "nodeVersion", "tryNode", "noPython", "noVisualStudio" }`. `packages` are the packages the output names (npm's `path`, node-gyp's `cwd`, pnpm's "Running install script, failed"; the part after the last `node_modules`, `@scope/name` for scoped ones; may be `[]`); `nodeVersion` the Node the install ran with (the output's `target=` or `node@`, else the deploy's); `tryNode` the newest LTS major below it (the even major below, `null` under 18); `noPython`, `noVisualStudio` whether node-gyp said it found neither. `message` then adds, e.g., "The packages canvas and gl have to be compiled on this PC, because no ready-made build of them exists for Node 26. Choose Node 24 in the site's settings, or install Python and the Visual Studio Build Tools (with "Desktop development with C++") on this PC, then deploy again." The full output stays in the deploy log |

Steps by case:

| Case | Steps |
|---|---|
| `node`, `nextjs` | `fetch`, `install`, `build` (only if `buildCommand` set), `release` (only if `releaseCommand` set), `start`, `health`, `swap`, `drain`, `prune` |
| `static` | `fetch`, `install`, `build`, `swap`, `prune` |
| `static` served live from its folder (`config.liveFolder`) | `swap` only: the site is pointed at its source folder; nothing is copied |
| `rollback` (`node`, `nextjs`) | `start`, `health`, `swap`, `drain` |
| `rollback` (`static`) | `swap` |

The `fetch` step of a GitHub site (section 12.3) logs which way it fetched. The first deploy, and any deploy that can't use the last one's files, downloads GitHub's archive and says why, with the repo's size when known: "Downloading the whole repo, 2.4 GB (first deploy)." (other reasons: "the last deploy kept no file list", "the last deploy's folder is gone", "the last deploy came from another repo", "the repo's .gitattributes changed", "the repo uses export-subst", "the repo has file names that differ only in upper and lower case", "GitHub's file list of this commit is too long to read in one request", "GitHub's file list could not be read", "2,345 files changed", "312.0 MB of files changed", "GitHub's request limit is nearly used up", "a changed file could not be downloaded"), then "Fetched 13852 files (2.4 GB)."; its `detail` counts the bytes downloaded ("Downloaded 340.0 MB"). Later deploys fetch only what changed and log "Fetched 12 changed files (340.0 KB); reused 13,840 unchanged files from the last deploy."; the `detail` says "Fetched 5 of 12 changed files (120.0 KB), reused 13,840 unchanged". Before downloading anything the step checks the free space on the drive holding the sites folder against the repo's size (from GitHub's file list, else twice its size on GitHub) plus a tenth and 64 MB, and fails with `fetch_failed` and a sentence naming both numbers ("There isn't enough free space on drive D: for this repo: it needs about 2.7 GB and the drive has 1.1 GB free."). Only absurd repos are refused for their size: an archive over 20 GB, over 64 GB of files, or over 2,000,000 files.

A site with background processes (section 5.7) has one more step, `background`, between `swap` and `drain` (also in a rollback): it stops the old background processes, waits until they have exited, and starts the new ones (`detail` says which). If a new background process exits within 10 seconds of starting, the deploy still succeeds; its log says so and the site shows `warning`.

The deploy log leaves out install noise and says how much it hid in one line each: npm's "deprecated" warnings, npm's "old lockfile" block, and node-gyp's "find Python" block (dozens of lines per package), which becomes "node-gyp could not find Python (5 places checked)." Every other line, errors included, is kept.

`drain` lasts until the old release has no requests in flight, up to 30 seconds. The first deploy of a site has no `drain`. Portable Node and pnpm downloads happen inside `install` and are reported through its `detail`. Builds run one at a time across all sites: a waiting deploy is `queued` with `queuePosition`.

**Suggestions** (`error.suggestions`, SPEC section 21): what the failed step's output (install, build, release command: the command's output; start and health: the new version's last lines) says, by rule, at most 3, `[]` when no rule matches. Nothing is applied by itself; the raw log is unchanged. Each is `{ "code", "line", "message", "action", "setting", "address", "database", "extension", "program", "path", "command", "builtWith", "node" }` (unused fields `null`, `database` false); `line` is the log line that matched:

| `code` | When | `message` | `action` |
|---|---|---|---|
| `unreachable` | `ECONNREFUSED`, `ETIMEDOUT`, `ENOTFOUND` (and the driver wordings of `unreachable`) for a host and port (or host) that one of the site's URL settings holds, matched exactly | "The app couldn't reach `<address>` from `<setting>`." (`database`: the setting is a database URL) | `open_setting` (the Environment tab at `setting`) |
| `extension` | `extension "<x>" is not available`, `could not open extension control file ".../<x>.control"` | "The app needs the Postgres extension `<x>`, which its database server doesn't have." | `requirements` (the site's Requirements panel) |
| `program` | `'<x>' is not recognized as an internal or external command` | "The app runs `<x>`, which isn't installed on this server or isn't on the site's PATH." | `requirements` |
| `not_built` | `Cannot find module '<path>'` or `ENOENT … '<path>'` for a file inside a release folder (not in `node_modules`), at `release`, `start` or `health` | "The start expects `<path>`, which the build didn't make." plus "NextServer built with `` `<builtWith>` ``." or, when a Docker import recorded the Dockerfile's build command `command` and it differs, "Docker built with `` `<command>` ``; NextServer built with `` `<builtWith>` ``." | `use_docker_command` (sets the build command to `command`), else `build_settings` |
| `native_build` | The install's native-module failure (`nativeBuild`) | Which packages had to be compiled; `node` the version to try | `node_version` |

A site's `crash` and a process's `crash` (section 5.1) carry `suggestions` the same way, read from the process's last lines before it last exited (no `not_built` build-command comparison).

Deploy error codes: `fetch_failed`, `source_problem`, `tool_download_failed`, `install_failed`, `lockfile_mismatch`, `build_failed`, `release_failed`, `start_failed`, `health_failed`, `swap_failed`, `script_missing`, `interrupted` (service restarted mid-deploy).

**Checks before the build** (`script_missing`): right after `fetch`, before anything is installed or built, the release command and each background process are checked against the fetched code as in `commandChecks` (section 5.1): an automatic release command runs in the first folder that has its scripts (the app folder, then the top folder, then the one workspace package defining them; the log says so when that is not the app folder); a set folder, or a background process's folder, that lacks them fails the deploy at `fetch` with the sentence, such as "The release command runs `db:migrate`, which isn't a script in apps/web's package.json; it's defined in the top folder." or "The background process worker runs node apps/worker/src/main.ts, but there is no such file in apps/web (NextServer looked for apps/web/apps/worker/src/main.ts); it is in the top folder.", and `error.commandFix` is `{ "command": "release" \| "background", "process": "worker" \| null, "folder": "" }` when exactly one folder has what it needs (the deploy page offers "Run it in the top folder", which saves that folder, then "Deploy again"); else `null`. After Node is chosen (in `install`, before the install command), a release command or background process that runs a TypeScript file with plain `node` (following `pnpm --filter <package> run <script>` into that package) fails when the site's Node is older than 22.18 (23.6 on Node 23), which strip types by default: "The release command runs scripts/migrate.ts in packages/db with node, which needs Node 22.18 or later to run TypeScript files; this site uses Node 20.11.1. Choose Node 22.18 or later (24 is the current LTS) in the site's settings, then deploy again." Starting a background process whose `node <file>` is missing in its folder (build output that was not made, say) fails at once with the same kind of sentence instead of restarting.

**Release and shell commands on Windows**: a command line with shell syntax (`&&`, quotes, `%VAR%`) runs as `cmd.exe /d /s /c "<line>"`, the line passed exactly as typed between one pair of quotes (as Node does); quotes inside the line reach the programs unchanged. A failure before `swap` leaves the previous release serving; a failure in `drain` or `prune` is logged but the deploy still `succeeded`.

### 6.2 Endpoints

| Method and path | Returns |
|---|---|
| `GET /api/sites/{name}/deploys?limit=20&before=<number>` | `{ "deploys": [Deploy], "hasMore": bool }`, newest first. `limit` 1–100, default 20 |
| `GET /api/sites/{name}/deploys/{id}` | `Deploy` |
| `GET /api/sites/{name}/deploys/{id}/log` | `text/plain; charset=utf-8`, the whole deploy log. With `?download=1`: `Content-Disposition: attachment; filename="<name>-deploy-<number>.log"` |
| `GET /api/sites/{name}/deploys/{id}/stream` | SSE, section 9.3 |
| `POST /api/sites/{name}/deploys/{id}/retry` | "Try again": `{ "site": Site, "deploy": Deploy }` with a new deploy (trigger `retry`) of the same source (the same commit and tag; a folder site copies the folder again unless it resumes). It resumes after the build when `retry.resumeStep` is set and nothing the build depends on changed: the install and build commands, the app folder, the Node version and package manager, Older build tools, and the settings the build reads (every setting of a `static` site, `NEXT_PUBLIC_*` of a `nextjs` site, as for `pending` in section 5.6; NextServer's supplied settings count too). The release command, start command, health path, background processes and runtime settings do not count. 409 `invalid_state` unless the deploy is the site's latest and `failed` or `cancelled`; 409 `deploy_in_progress` while one runs. A kept release is deleted when a later deploy of the site starts without resuming it, and is never a rollback target |

## 7. Logs

Log line object: `{ "time": "…", "stream": "out" | "err" | "system", "process": null | "worker", "text": "…" }`. `system` lines come from NextServer itself ("Started on port 4012", "Exited with code 1. Restarting in 4 seconds."). `process` names the background process that wrote the line (or that a `system` line is about); `null` for the website and for lines about the whole site. `text` has no trailing newline and is at most 16 KB (longer lines are cut with `…`). ANSI colour codes are stripped.

Every app log endpoint except the download takes an optional `process` filter: `web` (lines whose `process` is `null`) or a background process name. Without it every line is returned.

| Method and path | Returns |
|---|---|
| `GET /api/sites/{name}/logs?tail=500&process=worker` | `{ "lines": [Line] }`, the last `tail` lines (1–5000, default 500) that pass the filter, oldest first |
| `GET /api/sites/{name}/logs?q=<text>&limit=500&process=worker` | `{ "lines": [Line], "truncated": bool }`: the newest `limit` (1–5000) lines whose `text` contains `q` (case-insensitive; the time and stream are not searched), across the current and rotated files, oldest first |
| `GET /api/sites/{name}/logs/download` | `text/plain`, attachment `"<name>-<yyyymmdd-hhmm>.log"`: all kept log files concatenated, oldest first, one line per entry as `<time> <stream> <text>`; a background process's lines as `<time> <stream>:<process> <text>` |
| `GET /api/sites/{name}/logs/stream?tail=500&process=worker` | SSE, section 9.2 |

On disk a background process's lines are tagged `out:<name>`, `err:<name>` and `sys:<name>`; the website's stay `out`, `err` and `sys`, so logs written before background processes existed read as website lines.

## 8. Environment variables

Values never appear in list responses.

### `GET /api/sites/{name}/env`

```json
{
  "vars": [
    { "key": "DATABASE_URL", "buildTime": false, "updatedAt": "…" },
    { "key": "NEXT_PUBLIC_SITE_URL", "buildTime": true, "updatedAt": "…" }
  ],
  "pending": null
}
```

Sorted by key. `buildTime` is true for keys whose change needs a rebuild (section 5.6). `pending` is the site's `pending`.

### `GET /api/sites/{name}/env/{key}`

→ `{ "key": "DATABASE_URL", "value": "postgres://…" }`. Reveals one value. 404 if missing.

### `PATCH /api/sites/{name}/env`

```json
{ "set": { "API_URL": "https://…", "NEXT_PUBLIC_SITE_URL": "https://shop.example.com" }, "delete": ["OLD_KEY"] }
```

Applied atomically. A key in both `set` and `delete` → 400. Response: the list object above plus `"rebuildKeys": ["NEXT_PUBLIC_SITE_URL"]`, the changed keys that need a rebuild. Setting a key to its current value is not a change. A key in `set` that was hidden (below) is no longer hidden.

### `PUT /api/sites/{name}/env/hidden`

`{ "names": ["GITHUB_CLIENT_ID", "SENTRY_DSN"] }` → the updated `Site`. Replaces the example-file names the environment page hides (`projectEnv` lines with `hidden: true`). Names that are not in the site's example files, that the site has a value for, or that NextServer supplies are dropped silently; the rest are stored in the site's metadata in file order. Stored names survive redeploys; a name that leaves the example files is dropped when a deploy reads them again, and a name given a value through `PATCH` or an import is dropped then. The deploy error sentence about settings with no value leaves hidden names out. Errors: 400 `invalid_input` when `names` is missing (`fields.names`) or a name is not valid (`fields["names.<i>"]`). Sends a `site` event.

### `POST /api/env/parse`

`{ "text": "<pasted .env contents>" }` → `{ "vars": [ { "key", "value" } ], "invalid": [ { "line": 7, "reason": "Missing “=”." } ] }`. Stores nothing. Used by the add-site form and the Environment tab's paste box, so there is one parser (in the backend). Rules:

- One `KEY=value` per line. Leading `export ` is ignored. Blank lines and lines starting with `#` are skipped.
- Unquoted values are trimmed, and ` #` starts a comment.
- `'single'` quotes: literal. `"double"` quotes: `\n`, `\r`, `\t`, `\"`, `\\` escapes, and may span lines.
- The last occurrence of a key wins. Keys must match `^[A-Za-z_][A-Za-z0-9_]*$`.

Importing into an existing site is `parse` followed by `PATCH` with `set`, so the user can review what changes before saving.

### `POST /api/sites/{name}/env/import-files`

`{ "overwrite": false }` (body optional) → copies the values of the site's real env files (the site's `envFiles`, read again from the folder now) into its variables. A name set in several files takes the value of the best file: production-named (`.env.production.local`, `.env.production`), then local (`.env.local`), then `.env`, then other names, then development-named (`.env.development.local`, `.env.development`, `.env.dev`); the app folder before the top within a rank. Names NextServer supplies (`NODE_ENV`, `PORT`, `HOSTNAME`, reserved names) and invalid names are skipped. Without `overwrite`, names the site already has keep their value.

Response: the list object above plus `"rebuildKeys"` (as for `PATCH`), `"imported": [ { "name", "file", "folder" } ]` (where each value came from; `folder` `null` = the top) and `"kept": ["NAME"]` (names left unchanged). Values are never returned or logged. Errors: 409 `invalid_state` for GitHub sites, 404 `not_found` when the folder has no env files with settings. Sets `pending` as a `PATCH` does and sends a `site` event.

## 9. Server-sent events

All streams: `Content-Type: text/event-stream`, a `: ping` comment every 15 seconds, no `id:` fields and no replay. On (re)connect the client reloads what it shows; the server sends nothing historical except where `tail` says so. A stream whose session expires closes; the next reconnect gets 401.

### 9.1 `GET /api/events`

The one stream for dashboard and site state.

| Event | Data | When |
|---|---|---|
| `hello` | `{ "version": "0.1.0" }` | First event on every connection |
| `site` | `Site` | Any change to a site except resource numbers: state, release, domains, config, pending, activeDeploy (including step changes), lastDeploy, crash |
| `site.deleted` | `{ "name": "shop" }` | Site removed |
| `stats` | `{ "sites": [ { "name", "memoryBytes", "cpuPercent", "processes": [ { "name", "memoryBytes", "cpuPercent" } ] } ] }` | Every 5 seconds, sites with a process only. The site's numbers are the website's (as `process`); `processes` has every running process, website (`web`) first |
| `deploy` | `Deploy` | Deploy created, any step or status change |
| `system` | System object (section 3) | Tool installed or removed, download progress (at most every 500 ms per download), port change |
| `postgres` | Postgres object (section 10.1) | Any change of the built-in database server, including progress (at most every 500 ms) |
| `database` | `{ "site": "shop", "database": Database \| null }` (section 10.2) | A site's database was created, dropped or detached, and after every size and connection refresh (about once a minute) |
| `cloudflare`, `public` | Section 11.3 | Cloudflare Tunnel changes |
| `redis` | `{ "site": "shop", "redis": Redis }` (section 10.4) | A site's Redis changed: state, download progress (at most every 500 ms), memory cap, and every memory and key measurement (about every 30 seconds while it runs) |
| `backup` | SiteBackups (section 10.3) | A site's backup state changed: a job queued, a step started, a result recorded, its settings, a sign-in or the backup password changed |
| `import`, `import.deleted` | Section 15.4 | An import from Docker changed, or its record was forgotten |
| `https` | Section 11a.4 | HTTPS on this server changed |

The server ends this stream when it could not deliver every event (the client fell behind, or the server's own event buffer overflowed). The client reconnects and reloads, as after any reconnect. Events can overtake the response to the request that caused them (a `stop` answers `stopping` after the `stopped` event was sent): clients must not let a response replace newer state from an event.

### 9.2 `GET /api/sites/{name}/logs/stream?tail=500`

| Event | Data |
|---|---|
| `lines` | `{ "lines": [Line] }`. The first event carries the last `tail` lines (0–5000, default 500); then new lines, batched at most every 100 ms and at most 1000 lines per event |
| `dropped` | `{ "count": 2345 }`. The client fell behind and lines were skipped; they are still in the log files |

### 9.3 `GET /api/sites/{name}/deploys/{id}/stream`

| Event | Data |
|---|---|
| `deploy` | `Deploy`. Sent first, and on every step or status change |
| `lines` | `{ "lines": [Line] }`, deploy log lines; the first batch is the whole log so far |
| `end` | `{}` after the deploy finishes and its log is flushed. The server then closes the stream; the client must not reconnect |

For a finished deploy, the stream sends `deploy`, the whole log as `lines`, and `end`.

## 10. PostgreSQL (Phase 2)

The built-in database server (SPEC section 9). One server per install; each site may have one database.

### 10.1 The server: `/api/postgres`

**Postgres object**

```json
{
  "state": "running",
  "version": "18.7.0",
  "port": 5433,
  "dataDir": "C:\\NextServer\\pgdata",
  "defaults": { "dataDir": "C:\\NextServer\\pgdata", "port": 5433 },
  "progress": null,
  "runtime": null,
  "error": null,
  "startedAt": "2026-11-14T08:00:04.000Z",
  "restarts": 0,
  "crash": null
}
```

| Field | Notes |
|---|---|
| `state` | Table below |
| `version` | The pinned PostgreSQL version once it is downloaded, else `null` |
| `port`, `dataDir` | The configured port and data folder; while `off` the values used last (or `null` if it was never enabled), so the form can offer them again |
| `defaults` | What the enable form proposes: `pgdata` under the NextServer folder and port 5433 |
| `progress` | While `installing`, `initializing`, `starting` or `moving`: `{ "step": "download" \| "verify" \| "extract" \| "init" \| "start" \| "move", "receivedBytes": 123, "totalBytes": 49797717 }`. Byte counts are `null` except during `download` (and `totalBytes` may be `null` when unknown) |
| `runtime` | While `runtime_missing`: `{ "downloadUrl": "https://aka.ms/vs/17/release/vc_redist.x64.exe", "missing": ["msvcp140.dll"] }`. NextServer never downloads or runs the installer itself |
| `error` | `null`, or `{ "code", "message" }` with one plain sentence: set while `failed`, and after a failed move (the server keeps running in the old folder) until the next enable, restart or move. Codes: `download_failed`, `runtime_missing`, `folder_not_usable`, `port_in_use`, `init_failed`, `start_failed`, `sign_in_failed`, `move_failed` |
| `startedAt` | When the running server started, else `null` |
| `restarts` | Automatic restarts since the last enable or user restart |
| `crash` | As for sites: `{ "exitCode", "at", "count", "retryAt" }` during restart backoff (`state` `starting`) and while `crashed` (`retryAt` `null`) |

| State | Meaning |
|---|---|
| `off` | Not enabled. The data folder, if any, is left as it was |
| `installing` | Downloading, checking and unpacking the server (once per version) |
| `runtime_missing` | The Microsoft Visual C++ runtime is not installed. The user installs it from `runtime.downloadUrl`, then enables again ("Check again") |
| `initializing` | Creating a new database cluster in the data folder (first enable only) |
| `starting` | Starting, or waiting to restart after a crash (`crash.retryAt` set) |
| `running` | Accepting connections on `localhost:<port>` only |
| `stopping` | Stopping (disable, restart, move, shutdown) |
| `crashed` | Five failures in two minutes; no more automatic restarts until the user acts (restart or enable) |
| `failed` | Enabling failed; `error` says why. Nothing keeps running |
| `moving` | Stopped while the data folder is moved (`progress.step` `move`) |

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/postgres` | | Postgres |
| `POST /api/postgres/enable` | `{ "dataDir": "D:\\pgdata", "port": 5433 }`, both optional (defaults, or the values of the last attempt) | 202 Postgres. Valid in `off`, `failed`, `runtime_missing`, `crashed`; else 409 `invalid_state` |
| `POST /api/postgres/disable` | | Postgres (`stopping`, then `off` by event). Valid in every state but `off` and `moving` |
| `POST /api/postgres/restart` | | Postgres. Valid in `running`, `starting`, `crashed` |
| `POST /api/postgres/move` | `{ "dataDir": "E:\\pgdata" }` | 202 Postgres (`moving`). Valid in `running` |

- **Enable** checks before answering: `dataDir` must be a full path on a local fixed disk (not a network, removable or virtual drive, not a drive root, not inside the Windows folder) and must be missing, empty, or hold a PostgreSQL 18 data folder (`invalid_input`, `fields.dataDir`); `port` 1024–65535, not the website or admin port, and free right now, checked with the same bind the website port uses (409 `port_in_use`, `fields.port`, naming the program when known). When both are wrong one 400 `invalid_input` carries both fields. The rest runs in the background and is reported with `postgres` events: download and SHA-256 check of the pinned build (skipped when installed), the runtime check, cluster creation (only when the folder is empty: `scram-sha-256` sign-in, UTF-8, `C` locale, a generated superuser password kept encrypted, `localhost` only), then start. An existing data folder made by NextServer is reused as it is; one whose superuser password NextServer does not have fails with `sign_in_failed`.
- The server starts with NextServer and stops cleanly before NextServer stops, after the sites.
- **Disable** stops the server. The data folder and every database stay as they are; sites keep their `DATABASE_URL` but cannot connect until it is enabled again (with the same folder).
- **Move** stops the server, copies the data folder to `dataDir` (same checks as enable, and the folder must be missing or empty), checks the copy, switches to it and starts. If anything fails the server starts again from the old folder and `error` is `move_failed`. The old folder is deleted only after the server answered from the new one.
- Not provided yet: minor-version updates and major upgrades (the version is pinned). Backups are section 10.3.

### 10.2 A site's database: `/api/sites/{name}/database`

**Database object**

```json
{
  "name": "shop",
  "role": "shop",
  "envKey": "DATABASE_URL",
  "sizeBytes": 8716288,
  "connections": 3,
  "measuredAt": "2026-11-14T09:30:00.000Z",
  "createdAt": "2026-11-14T09:00:00.000Z"
}
```

- `name` and `role`: the site name with `-` changed to `_` (`my-shop` → `my_shop`). A name PostgreSQL reserves or one starting with a digit gets the prefix `site__` (`postgres` → `site__postgres`, `1shop` → `site__1shop`).
- `sizeBytes`, `connections` and `measuredAt` are `null` until measured and while the server is not running; they are refreshed about once a minute (`database` events).

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/sites/{name}/database` | | `{ "database": Database \| null }` |
| `POST /api/sites/{name}/database` | `{ "envKey": "DATABASE_URL", "replace": false }` (both optional; default `DATABASE_URL`, `false`) | 201 `{ "database": Database }` |
| `GET /api/sites/{name}/database/connection` | | `{ "url": "postgres://shop:…@localhost:5433/shop" }` |
| `DELETE /api/sites/{name}/database` | `{ "confirm": "<database name>" }` | 204 |

- **Create** makes the database and a role of the same name with a generated password, removes everyone else's right to connect to it, keeps the password encrypted, and sets the site variable `envKey` to the connection string, exactly like `PATCH /env` (so the site gets `pending` restart, or rebuild for a static site). 409 `invalid_state` when the server is not `running` or the site already has a database. `envKey` must be a valid variable name and not reserved (`invalid_input`, `fields.envKey`). When the site already has its own value for `envKey`, the request is refused with 409 `variable_exists` (`fields.envKey`) and nothing changes, unless `replace` is `true`: then the value is overwritten by the connection string once the database exists (the user confirmed it in the UI; the old value is not returned, logged or kept). If a database of the same name was kept from a deleted site, it is reattached with a new password instead of created.
- **Connection** reveals the connection string for local tools. It is never logged.
- **Delete** (drop) needs `confirm` equal to the database name (`invalid_input`, `fields.confirm`). It closes open connections, drops the database and its role, and removes the site variable if it still holds the connection string. 409 `invalid_state` when the server is not `running`.

### 10.3 Backups: `/api/backups` and `/api/sites/{name}/backups`

Whole-site backups (SPEC section 9, "Backups"). One file per site per run holds everything needed to bring the site back: its database, its Redis data, its settings (encrypted with the backup password), its storage folder and its configuration. Backups run inside the service, one at a time overall and never two for the same site. Global defaults apply to every site unless it has its own settings.

**BackupSettings**

```json
{ "schedule": { "kind": "daily", "at": "03:00", "hours": null, "days": null }, "destination": "C:\\NextServer\\backups", "keep": 14 }
```

| Field | Notes |
|---|---|
| `schedule.kind` | `off`, `daily` (at `at`), `hours` (every `hours`, 1–168, real elapsed hours), `weekly` (on `days` at `at`) |
| `schedule.at` | `"HH:MM"`, the server's local time. On the day clocks go forward, a time that does not exist runs at the end of the jump; a time that occurs twice when they go back runs once, at the first |
| `schedule.days` | Weekdays, 0 Sunday to 6 Saturday |
| `destination` | A local folder (`D:\Backups`, a USB disk) or a network folder (`\\server\share\folder`). Mapped drive letters are refused (`invalid_input`, `fields.destination`): they belong to the signed-in user's session, which the service cannot see. Default: `backups\` under the NextServer folder |
| `keep` | 1–1000 backups per site (default 14). Older ones are deleted |

**Parts.** A backup holds some of these parts, named in `parts` arrays: `database` (the site's PostgreSQL database, `pg_dump` custom format), `redis` (a fresh snapshot of the site's Redis), `settings` (every environment variable of the site, encrypted with the backup password), `storage` (the site's storage folder, section 5.8, unless the site leaves it out), `site` (the site's configuration: type, source, root folder, commands, Node version, background processes, domains, health path, the legacy-OpenSSL and copy-every-file switches, the Redis memory cap; never a secret). `site` is in every backup.

**BackupPassword** `{ "set": true, "setAt": "2026-11-15T09:00:00.000Z", "minLength": 12 }`

**BackupRun** `{ "id", "kind", "status", "file", "destination", "sizeBytes", "durationMs", "startedAt", "finishedAt", "error", "parts", "warnings", "databaseState", "safetyFile", "partResults" }`

- `kind`: `scheduled`, `manual`, `safety` (taken just before a restore), `restore`. `status`: `running`, `succeeded`, `failed`.
- `error`: `null` or `{ "code", "message" }` with one plain sentence. Codes: `server_off` (the site has a database and the database server is off, crashed or starting), `dump_failed`, `check_failed`, `redis_failed` (the Redis snapshot could not be taken), `pack_failed` (the backup file could not be written on this PC), `not_found`, `sign_in_missing`, `sign_in_refused`, `sign_in_conflict` (this PC is connected to that server under another username), `no_permission`, `disk_full`, `copy_failed`, `network_failed`, `interrupted` (NextServer stopped during it), `no_database`, `site_busy` (a restore while the site is being deployed), `site_stop_failed`, `safety_backup_failed`, `restore_failed` (one or more parts failed; `partResults` says which), `file_not_usable`, `password_needed`, `wrong_password`.
- `parts`: a backup's parts (empty while running and for a restore: see `partResults`). `warnings`: plain sentences, for example "2 files in the storage folder couldn't be read, so they aren't in this backup." or "Settings aren't in this backup because no backup password is set.".
- Restore only: `partResults` `[{ "part", "status", "message" }]`, one per chosen part, `status` `restored`, `failed` or `skipped` (not done because an earlier step failed); `message` is one sentence or `null` (a storage restore names the folder the previous files were kept in). `databaseState` after a failed database part, `unchanged` or `missing`; `safetyFile` the safety backup taken first.

**SiteBackups**

```json
{
  "site": "shop",
  "settings": BackupSettings, "override": { "schedule": null, "destination": null, "keep": 5 },
  "includeStorage": true,
  "contents": { "database": "shop", "redis": true, "settings": 6, "storage": { "bytes": 1048576, "files": 12, "complete": true } },
  "empty": false,
  "passwordSet": true,
  "nextAt": "2026-11-15T03:00:00.000Z",
  "active": { "kind": "restore", "status": "running", "step": "storage", "file": "nextserver-shop-20261114T030000Z.nsbackup", "parts": ["database", "storage"], "startedAt": "…" },
  "lastSuccess": BackupRun, "failing": BackupRun,
  "network": { "server": "nas", "signedIn": true, "username": "backup" },
  "destinationError": null,
  "runs": [BackupRun]
}
```

- `settings` are the ones in force; `override` holds the site's own values (`null` = the default). `includeStorage` is the per-site switch for the storage folder (default `true`).
- `contents`: what the site has now: its database name or `null`, whether its Redis is on, how many settings it has, and the storage folder's size (counted for up to 3 seconds; `complete` false when cut short).
- `empty`: the site has no database, no Redis, no settings and no files in its storage folder. Such a site can be backed up (the file then holds `site` only), but the default schedule does not run for it; `nextAt` is `null` unless the site has its own schedule.
- `passwordSet`: whether a backup password is set (`settings` is left out of backups until it is).
- `nextAt`: the next scheduled run, `null` when off. It is computed from the schedule and the later of the last scheduled run, the site's creation, the last schedule change and the first start of this version (so upgrading does not back up every site at once); a slot missed while NextServer was not running is due at once and runs once.
- `active`: a job `queued` or `running`, with its `step` (backup: `redis`, `dump`, `settings`, `storage`, `pack`, `check`, `connect`, `copy`, `retention`; restore: `fetch`, `check`, `stop`, `safety`, `database`, `redis`, `settings`, `storage`, `site`, `start`) and, for a restore, the chosen `parts`.
- `failing`: the newest backup, when it failed (the dashboard shows these). `runs`: the 20 newest, newest first (50 are kept).
- `network`: set when the destination is a network folder; `signedIn` says whether a sign-in for that server is saved.

**BackupFile** `{ "name", "kind", "createdAt", "sizeBytes", "format", "parts", "warnings", "keyMatches" }`

- `format`: `site` (a `.nsbackup` file) or `database` (an older `.dump` backup of the site's database; `parts` is `["database"]`).
- `warnings`: how many warnings the backup recorded (skipped storage files, settings left out).
- `keyMatches`: `null` when the file has no settings; `true` when it was made with the backup password set now; `false` when it was made with an earlier one (a restore of its settings asks for that password).

**RestorePlan**

```json
{
  "file": "nextserver-shop-20261115T030000Z.nsbackup",
  "path": "C:\\NextServer\\backups\\nextserver-shop-20261115T030000Z.nsbackup",
  "createdAt": "2026-11-15T03:00:00.000Z",
  "site": "shop",
  "nextServerVersion": "0.1.0",
  "sizeBytes": 2101248,
  "parts": [
    { "part": "database", "sizeBytes": 81920, "files": null },
    { "part": "storage", "sizeBytes": 1048576, "files": 12 }
  ],
  "settings": { "state": "ready", "earlierPassword": false, "add": ["NEW_KEY"], "replace": ["API_KEY"], "unchanged": 4 },
  "siteChanges": [ { "field": "Build command", "from": "pnpm build", "to": "pnpm run build" } ],
  "warnings": ["2 files in the storage folder couldn't be read, so they aren't in this backup."],
  "source": { "kind": "folder", "location": "C:\\src\\shop", "available": true },
  "nameTaken": null
}
```

- `parts`: the parts in the file. `settings`: `null` when the file has no settings part; `state` is `ready` (opened with the backup password set now, or with the `password` sent), `password_needed` (no backup password is set here, or the file was made with an earlier one: `earlierPassword` true) or `wrong_password` (the `password` sent does not open it). `add` and `replace` are names only (values are never returned): names the site does not have, and names whose value would change; `unchanged` counts the rest. Settings the site has that the file does not are kept.
- `siteChanges`: what restoring `site` would change (labels and plain values; never a secret). The source is never changed by a restore into an existing site; a difference shows as a change with field "Source" and is listed for information only.
- `source`: the site's source in the file (`kind` `folder` or `github`; `location` the folder path or `owner/repo`); `available` says whether the folder exists on this PC (`null` for GitHub). `null` for an older `.dump` file.
- `nameTaken` (new-site plans only): whether a site of the file's name exists on this PC; `null` otherwise.

**Endpoints**

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/backups` | | `{ "settings": BackupSettings, "defaults": BackupSettings, "signins": [{ "server", "username" }], "password": BackupPassword, "sites": [SiteBackups] }` (5 runs each) |
| `PUT /api/backups/settings` | BackupSettings (all fields) | BackupSettings |
| `PUT /api/backups/password` | `{ "password": "…" }` | BackupPassword. Fewer than 12 characters: 400 `invalid_input` (`fields.password`) |
| `POST /api/backups/test` | `{ "destination": "\\\\nas\\backups" }` | `{ "ok": true, "error": null }` or `{ "ok": false, "error": { "code", "message" } }` |
| `PUT /api/backups/signins/{server}` | `{ "username": "backup", "password": "…" }` | `{ "server": "nas", "username": "backup" }` |
| `DELETE /api/backups/signins/{server}` | | 204 |
| `POST /api/backups/inspect` | `{ "path": "\\\\nas\\backups\\nextserver-shop-….nsbackup", "password": "…" }` (`password` optional) | RestorePlan for restoring the file as a new site |
| `POST /api/backups/restore-site` | `{ "path": "…", "name": "shop", "parts": ["database", "settings", "storage"], "password": "…" }` | 202 SiteBackups of the new site |
| `GET /api/sites/{name}/backups` | | SiteBackups |
| `PUT /api/sites/{name}/backups/settings` | `{ "schedule": …\|null, "destination": …\|null, "keep": …\|null, "includeStorage": true }` (`includeStorage` optional) | SiteBackups |
| `POST /api/sites/{name}/backups` | | 202 SiteBackups ("Back up now"; 409 `invalid_state` when a job of this site is waiting or running) |
| `GET /api/sites/{name}/backups/files` | | `{ "files": [BackupFile], "error": null \| { "code", "message" } }`, newest first |
| `POST /api/sites/{name}/backups/plan` | `{ "file": "<name>" }` or `{ "path": "<full path>" }`, `"password"` optional | RestorePlan. Changes nothing |
| `POST /api/sites/{name}/restore` | `{ "file": "<name>" \| "path": "<full path>", "parts": ["database", "redis", "settings", "storage", "site"], "password": "…", "confirm": "<site name>" }` | 202 SiteBackups |

- **A backup run**: the Redis snapshot (`BGSAVE`, waited for) and right after it `pg_dump` (custom format) into the local staging folder, `pg_restore --list` to check the dump, the settings encrypted with the backup password, the storage folder read file by file, then one file written in staging, completed and checksummed. Only then, for a network folder, a sign-in with the saved credentials, a copy under a temporary name that is flushed, renamed and read back against its SHA-256, retention, the disconnect, and the result recorded. The site keeps running. A run fails when a part the site has cannot be taken (`server_off`, `dump_failed`, `redis_failed`); unreadable storage files and links or junctions in the storage folder are left out and named in the file's manifest, with a warning on the run.
- **Files** are named `nextserver-<site>-<yyyyMMddTHHmmssZ>.nsbackup`: a zip (stored, not compressed again) holding `manifest.json` (format version, NextServer version, site, creation time, the parts with their sizes and SHA-256 checksums, every storage file with its checksum, skipped files, the PostgreSQL and Redis versions and a non-secret key identifier of the backup password), `database.dump`, `redis.rdb`, `settings.nxsx` (the secrets-export format of section 13, sealed with the backup password), `storage/…` and `site.json`. Only files matching that name whose manifest names this site are listed, restored or deleted by retention; older `nextserver-<database>-<…>.dump` backups of the site's database (with their `.json` sidecar) are listed, count towards `keep` and can be restored as before. Nothing else in the folder is touched.
- **The backup password** is set once (`PUT /api/backups/password`) and kept encrypted on this PC like every other secret; scheduled backups use it unattended. It is never returned, logged or written into a backup. A new password applies to new backups only; each backup records a salted fingerprint of the password it was made with, so a restore can tell that a file was made with an earlier one and asks for it (`password`). Until a password is set, backups run without `settings` and say so. A lost password cannot be recovered: the settings in backups made with it cannot be opened.
- **Sign-ins** are stored once per server, because Windows allows one username per server at a time. The password is kept encrypted and never returned or logged; `PUT` replaces it.
- **Test destination** runs inside the service (the signed-in user often has access the service lacks): sign in, create the folder if needed, write, read back and delete a small file, disconnect. A failure says plainly why (`not_found`, `sign_in_missing`, `sign_in_refused`, `sign_in_conflict`, `no_permission`, `disk_full`).
- **Restore** (`parts` chosen by the user; each must be in the file; `confirm` is the site's name): the file is fetched and every chosen part checked against the manifest first; a damaged or altered file is refused with `file_not_usable` and nothing changes. Settings need the backup password: when the stored one does not match the file, `password` must be the one it was made with (`password_needed`, `wrong_password`, `fields.password`). Deploys of the site are refused while the restore runs (409 `invalid_state`), and a restore is refused while a deploy is queued or running (`site_busy`). A safety backup of the chosen parts is taken, then each part in turn:
  - `database`: restored into a new database that replaces the old one only when complete (the role and password are kept, so `DATABASE_URL` stays valid). The site is stopped for it.
  - `redis`: Redis is stopped, its data replaced by the snapshot, and started again (Redis is turned on for the site if it was off). The site is stopped for it.
  - `settings`: names in the file are added or replaced; others the site has are kept. The site gets `pending` as for any settings change.
  - `storage`: the files are unpacked into a new folder beside the storage folder, the site is stopped, the storage folder is renamed `storage.before-restore-<yyyyMMddTHHmmssZ>` and the new one takes its place. Nothing is merged; the previous files stay in that folder (named in `partResults`) until the user deletes it.
  - `site`: the configuration is applied as a settings change (pending restart or rebuild); the source is not changed.

  The site is stopped only for the parts that need it, and started again if it was running. A part that fails leaves that part as it was (a database whose swap failed halfway is `missing`, and the message names the safety backup) and is reported in `partResults`; the other parts still run.
- **Restore a site from a backup file** (another PC): `inspect` reads a file anywhere the service can reach (a full path to a `.nsbackup` file in a local or network folder; a network folder needs a saved sign-in) and returns its plan. `restore-site` creates a site named `name` (editable; 409 `name_taken` when a site of that name exists) from the file's `site` part without deploying it, then restores the chosen parts into it (a database is created for the site first when `database` is chosen; Redis is turned on when `redis` is chosen). The new site is left stopped: the next step is to deploy it. When its source is a local folder that does not exist on this PC, the site's page says so and the user changes the source in the site's settings before deploying. The Server Actions key is made anew.

### 10.4 A site's Redis: `/api/sites/{name}/redis`

A Redis server for one site (SPEC section 9a): its own `redis-server` process, port on 127.0.0.1, generated password, folder `sites\<site>\redis` and memory cap. The site gets `REDIS_URL=redis://default:<password>@127.0.0.1:<port>/0` in its environment at every start of its code (install, build, release command, website, background processes), the way NextServer supplies `NODE_ENV`: it is not a stored variable, a `REDIS_URL` variable the site has wins (`ownUrl`), and it is never exported. The password is never part of any response, event or log.

**Redis object**

```json
{
  "state": "running",
  "version": "8.10.3",
  "port": 6380,
  "maxMemoryBytes": 268435456,
  "usedMemoryBytes": 1204224,
  "keys": 42,
  "measuredAt": "2026-11-15T09:30:00.000Z",
  "full": false,
  "envKey": "REDIS_URL",
  "ownUrl": false,
  "dataKept": false,
  "needed": true,
  "reason": "bullmq",
  "progress": null,
  "error": null,
  "startedAt": "2026-11-15T09:00:00.000Z",
  "restarts": 0,
  "crash": null,
  "createdAt": "2026-11-15T09:00:00.000Z"
}
```

| Field | Notes |
|---|---|
| `state` | Table below |
| `version` | The pinned Redis version once downloaded (the running server's own, while it runs), else `null` |
| `port` | While on: the server's port on 127.0.0.1, picked from 6380–6479, never one another site's Redis has, nor the sites, admin or database port, nor a site port. `null` while off |
| `maxMemoryBytes` | The memory cap (default 256 MB). Redis keeps its data in memory; when it is full, writes fail (`noeviction`: nothing is thrown away silently) |
| `usedMemoryBytes`, `keys`, `measuredAt` | Measured while `running` (`keys` is database 0, the one `REDIS_URL` names), about every 30 seconds; `null` otherwise |
| `full` | `usedMemoryBytes` is 90 % of the cap or more. The UI says plainly that writes fail when it is full |
| `envKey` | Always `REDIS_URL` |
| `ownUrl` | The site has its own `REDIS_URL` variable; it wins, so the site does not use this server |
| `dataKept` | Off, with data kept by an earlier "turn off, keep data"; turning on again uses it (same password; the same port when still free) |
| `needed`, `reason` | As `needsRedis` and `redisReason` in section 4 |
| `progress` | While `installing`: `{ "step": "download" \| "verify" \| "extract", "receivedBytes", "totalBytes" }` (byte counts only during `download`) |
| `error` | `null`, or `{ "code", "message" }`: `download_failed`, `start_failed` (with `crashed`), `no_free_port` |
| `startedAt`, `restarts`, `crash` | As for the database server (section 10.1) |

| State | Meaning |
|---|---|
| `off` | Not turned on (`dataKept` says whether earlier data is kept) |
| `stopped` | On, but not running because the site is stopped; it starts with the site |
| `installing` | Downloading and checking the pinned build (once per version) |
| `starting` | Starting, or waiting to restart after a crash (`crash.retryAt` set) |
| `running` | Accepting connections on `127.0.0.1:<port>` with the password only |
| `stopping` | Stopping (it saves its data first) |
| `crashed` | Five failures in two minutes; no more automatic restarts until the user restarts it |
| `failed` | The download failed; `error` says why |

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/sites/{name}/redis` | | Redis |
| `POST /api/sites/{name}/redis` | `{ "maxMemoryMB": 256 }` (optional, 16–65536) | 202 Redis. 409 `invalid_state` when it is already on or the site is `static` |
| `PATCH /api/sites/{name}/redis` | `{ "maxMemoryMB": 512 }` | Redis. Applies at once to a running server. 409 `invalid_state` when it was never turned on |
| `DELETE /api/sites/{name}/redis` | `{ "keepData": true }` (required) | Redis (`off`). 409 `invalid_state` when already off (deleting kept data of an `off` Redis is allowed) |
| `POST /api/sites/{name}/redis/restart` | | Redis. Clears `crash` and `restarts`. 409 `invalid_state` when off |

- **Turn on** makes a port and a password (kept encrypted), or uses those of kept data, then in the background downloads the pinned build if needed (SHA-256 checked), writes `redis.conf` and `users.acl` (the password's SHA-256 only) and starts the server: append-only file with `appendfsync everysec` plus snapshots, `protected-mode`, `CONFIG SET` of protected settings, `DEBUG` and `MODULE` refused. In service mode it runs in the site's own worker service as `NT SERVICE\NextServer-site-<site>`. A running website gets `pending` restart (reason `redis`).
- **Running**: the server starts before any of the site's code (install, build, release command, website, background processes) and the code waits for it (up to 60 seconds); it keeps running across deploys and restarts of the website, stops after the site stops (and when NextServer stops, after the sites), and after a crash restarts with backoff (five failures in two minutes: `crashed`). If another program holds its port at a start, it moves to a new port, the website and background processes restart with the new `REDIS_URL`, and the app log says so in one line. Its own output goes to `logs\<site>\redis.log`.
- **Turn off** stops the server (it saves first). `keepData: true` keeps `sites\<site>\redis` and its port and password for a later turn on; `false` deletes them. A running website gets `pending` restart.
- **Delete site** stops the site's Redis after its processes and before its Windows account is removed; the data goes with the site folder.
- Not included in backups yet (SPEC section 9a).

## 11. Cloudflare Tunnel (Phase 2)

Putting sites on the internet through one Cloudflare Tunnel (SPEC section 10). The tunnel sends every hostname to the local sites port; the proxy routes by `Host`. Per site, NextServer only creates DNS records.

### 11.1 The connection: `/api/cloudflare`

**Cloudflare object**

```json
{
  "state": "connected",
  "method": "signin",
  "version": "2026.11.0",
  "pinnedVersion": "2026.11.0",
  "updateAvailable": false,
  "tunnel": { "id": "6f1c0e9a-…", "name": "nextserver-office-pc-1a2b" },
  "domains": [{ "name": "example.com", "addedAt": "2026-11-15T09:00:00.000Z" }],
  "target": "http://127.0.0.1:80",
  "progress": null,
  "signIn": null,
  "connections": 4,
  "connectedAt": "2026-11-15T09:00:05.000Z",
  "restarts": 0,
  "crash": null,
  "error": null,
  "records": [{ "hostname": "www.example.com", "site": "shop", "domain": "example.com" }],
  "leftovers": []
}
```

| Field | Notes |
|---|---|
| `state` | Table below |
| `method` | `signin` (browser sign-in), `token` (pasted API token) or `null` when not connected |
| `version` | The `cloudflared` version in use (installed), else `null`. `pinnedVersion` is the one this NextServer build ships with; `updateAvailable` is `true` when a tunnel is set up and the two differ |
| `tunnel` | The one tunnel NextServer created, `null` before it exists |
| `domains` | Connected domains (Cloudflare zones). Each browser sign-in adds one; a token connects every zone it can read in the tunnel's account |
| `target` | Where the tunnel sends every request: the local sites port. Follows `PATCH /api/settings` `proxyPort` |
| `progress` | While `installing`: `{ "step": "download" \| "verify" \| "extract", "receivedBytes", "totalBytes" }` as for Postgres |
| `signIn` | While a browser sign-in runs: `{ "url": "https://dash.cloudflare.com/argotunnel?…" \| null, "startedAt", "expiresAt", "adding": false, "domain": null, "site": null, "hostname": null }`. `url` is `null` for the first second or two. `adding` is `true` when a domain is being added to a working tunnel (`state` then stays as it is). `domain` is the domain the user must pick (connecting it again); `site` and `hostname` are set when the sign-in was started from a site's hostname. The link can be opened on any device; it expires at `expiresAt` (about 10 minutes) |
| `connections` | Edge connections reported by `cloudflared`'s readiness endpoint while it runs, else `null` |
| `connectedAt` | When the tunnel last became connected, else `null` |
| `restarts`, `crash` | As for Postgres (section 10.1) |
| `error` | `null`, or a Problem (below). Codes: `download_failed`, `signin_expired`, `signin_failed`, `other_account`, `wrong_zone`, `create_failed`, `start_failed`, `update_failed` |
| `records` | DNS records NextServer created (section 11.2) |
| `leftovers` | Things NextServer could not remove at Cloudflare: `{ "kind": "record" \| "tunnel", "name": "old.example.com", "site": "shop" \| null, "dashboardUrl": "https://dash.cloudflare.com/…" }`. They stay listed until dismissed |

**Problem** (`error` here and in PublicHost): `{ "code": "signin_refused", "message": "Cloudflare refused NextServer's sign-in for example.com. Connect example.com again in Settings, Internet.", "details": "cloudflared tunnel route dns: … code: 10000, reason: Authentication error" | null, "action": "reconnect" | "settings" | null, "domain": "example.com" | null }`. `message` is one plain sentence; `details` is Cloudflare's or cloudflared's own text for a "Details" disclosure (never a token or certificate); `action` `reconnect` means "start a browser sign-in for `domain`" (`POST /api/cloudflare/connect` with `{ "domain" }`), `settings` means "open Settings, Internet".

| State | Meaning |
|---|---|
| `off` | Not connected (manual mode) |
| `installing` | Downloading and checking `cloudflared` |
| `signing_in` | Waiting for the browser sign-in (`signIn` set) |
| `creating` | Creating the tunnel at Cloudflare |
| `starting` | Starting `cloudflared`, or waiting to restart after a crash (`crash.retryAt` set) |
| `connected` | `cloudflared` reports at least one edge connection |
| `reconnecting` | Was connected; `cloudflared` runs but reports no connection |
| `crashed` | Five failures in two minutes; no more automatic restarts until the user restarts |
| `failed` | Connecting failed; `error` says why. Nothing keeps running |

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/cloudflare` | | Cloudflare |
| `POST /api/cloudflare/connect` | `{ "domain"?, "site"?, "hostname"? }` (all optional) | 202 Cloudflare. Starts a browser sign-in (downloads `cloudflared` first when needed). Valid in `off`, `failed` and `signing_in` (starts again with a new link), and with a sign-in tunnel in `connected`, `reconnecting`, `starting` or `crashed` (adds a domain). 409 `invalid_state` otherwise, with a token tunnel, and when `hostname` is already under a connected domain. `domain`: the domain the user must pick (connecting it again); another pick ends with `wrong_zone` and changes nothing. `site` + `hostname` (both or neither, else 400 `invalid_input` `fields.hostname`; 404 when the hostname is not one of the site's domains): when the sign-in has connected a domain that covers the hostname, it is made public without another request; otherwise the hostname's PublicHost carries `error` "You connected <zone>, but <hostname> is under a different domain." |
| `GET /api/cloudflare/diagnostics` | | Check connection (read-only; can take several seconds): `{ "checkedAt", "method", "state", "version", "tunnelId", "tunnelAccountId", "connections", "token": Check \| null, "domains": [{ "name", "zoneId", "certZoneId", "certAccountId", "zoneAccountId", "zoneStatus", "signedInAt", "certIssuedAt", "certExpiresAt", "sameAccount": Check, "readZone": Check, "listRecords": Check, "editRecords": Check, "seesTunnel": Check }], "logFile", "text" }`. A Check is `{ "result": "yes" \| "no" \| "unknown" \| "skipped", "detail": "…" \| null }`. Each domain is asked about with its own credential (the sign-in certificate's token, or the API token); `editRecords` posts a record Cloudflare must refuse, so nothing changes; `seesTunnel` runs `cloudflared tunnel list --id` with the certificate (token: the API). Account and zone IDs show their first 6 characters (`3b8f1d…`). `text` is the whole report as plain text for support; no token, certificate or password is in it |
| `POST /api/cloudflare/connect/cancel` | | Cloudflare. Ends the sign-in in progress |
| `POST /api/cloudflare/token` | `{ "token": "…" }` | 202 Cloudflare. Valid in `off` and `failed`. The token is checked before anything is saved |
| `POST /api/cloudflare/restart` | | Cloudflare. Valid with a tunnel in `connected`, `reconnecting`, `starting`, `crashed`, `failed` |
| `POST /api/cloudflare/update` | | 202 Cloudflare. Stops the client, installs `pinnedVersion`, starts it again. 409 `invalid_state` without `updateAvailable` |
| `POST /api/cloudflare/disconnect` | | `{ "cloudflare": Cloudflare, "removed": ["www.example.com"], "left": [Leftover], "tunnelDeleted": true }`. 409 `invalid_state` in `off` |
| `DELETE /api/cloudflare/leftovers/{name}` | | 204. Forgets a leftover (the user removed it in Cloudflare) |
| `GET /api/cloudflare/routes` | | Routes (below). Read-only; reads every record of each connected domain, so it can take a few seconds. 409 `invalid_state` when no tunnel is set up |

**Routes** ("Names on this tunnel" in Settings, Internet; SPEC section 16). The tunnel is locally managed (one catch-all rule), so Cloudflare's dashboard cannot show its routes; this is where they are seen.

```json
{
  "checkedAt": "2026-11-19T09:00:00.000Z",
  "tunnel": { "id": "6f1c0e9a-…", "name": "nextserver-office-pc-1a2b" },
  "names": [
    { "hostname": "www.example.com", "domain": "example.com", "site": "shop", "createdByNextServer": true, "missing": false },
    { "hostname": "old.example.com", "domain": "example.com", "site": null, "createdByNextServer": false, "missing": false }
  ],
  "elsewhere": [
    { "hostname": "*.example.com", "domain": "example.com", "type": "CNAME", "content": "0b5e….cfargotunnel.com", "wildcard": true,
      "tunnel": { "id": "0b5e…", "name": "ARO-01 Server", "service": "http://localhost:3000" } }
  ],
  "unreadable": [{ "domain": "example.org", "message": "NextServer couldn't read the DNS records of example.org." }]
}
```

- `names`: every record whose content is this tunnel (`<tunnel id>.cfargotunnel.com`), whether NextServer created it or not, sorted by name. `site` is the site that has the name, `null` when none does (visitors get NextServer's 404 page). `missing` marks a record NextServer created that Cloudflare no longer has; "Route again" is `POST /api/sites/{site}/public/{hostname}`, which creates it again.
- `elsewhere`: wildcard records (any type) and CNAMEs to other tunnels. `tunnel` is set for a CNAME to another tunnel: its `name` (Cloudflare's tunnel API, the tunnel's account) and, for a remotely-managed tunnel, the `service` of its first ingress rule that matches the name; either is `null` when it could not be read.
- `unreadable`: domains whose records the credential could not list (common with browser sign-in); NextServer's own records in them are still listed in `names`, without `missing`.

- **Browser sign-in** runs `cloudflared tunnel login` with its home folder inside NextServer's data folder and no way to open a browser; the link from its output is returned in `signIn.url` (the UI shows it as a link and a QR code). Nothing is opened on the server. When the certificate appears NextServer reads the zone and account from it, asks Cloudflare about that zone with the certificate's token, keeps it encrypted, deletes the file, and creates the tunnel (first domain only). It fails with `other_account` when Cloudflare says the zone is in another account than the certificate names, or the domain is in another account than the tunnel (one tunnel lives in one account); with `wrong_zone` when `domain` was asked for and another was picked. An expired link ends with `signin_expired` (`state` back to `off`, or unchanged when adding a domain).
- **Token**: needs Cloudflare Tunnel: Edit, DNS: Edit and Zone: Read. Before saving, the token must be active, see at least one zone, be allowed to edit that zone's DNS records, and create the tunnel. A refusal is 400 `invalid_input` with `fields.token` saying which permission is missing; Cloudflare unreachable is 502 `cloudflare_error`. The token is kept encrypted and never returned.
- **The tunnel** has one catch-all rule to `target`, rewritten when the sites port changes. `cloudflared` runs as a supervised child, starts with NextServer and stops before it; in service mode it runs in the worker service `NextServer-tunnel` under its own account.
- **Disconnect** stops `cloudflared`, removes every record in `records` (a failure leaves it in `left` and `leftovers` with a link to the domain's DNS page), deletes the tunnel at Cloudflare (a failure adds a `tunnel` leftover), and deletes every local certificate, token and tunnel credential. A browser sign-in also left an API token in the user's Cloudflare profile (My Profile, API Tokens), which NextServer cannot delete.
- **Update**: `cloudflared` never updates itself. A newer NextServer build may pin a newer version; it is applied only on request.

### 11.2 Public hostnames: `/api/sites/{name}/public`

**PublicHost**

```json
{
  "hostname": "www.example.com",
  "domain": "example.com",
  "state": "public",
  "existing": null,
  "confirm": null,
  "createdAt": "2026-11-15T09:10:00.000Z",
  "checkedAt": "2026-11-15T09:10:04.000Z",
  "error": null,
  "httpsSettingsUrl": "https://dash.cloudflare.com/3b8f…/example.com/ssl-tls/edge-certificates",
  "httpsTip": true,
  "coveredBy": null,
  "liveTip": false
}
```

`coveredBy` (state `available` only, else `null`): what answers for the name at Cloudflare right now, read (never changed) with the credential NextServer uses to list the domain's records: the exact record for the name, otherwise the closest wildcard that covers it (`*.<parent>`, walking up to the domain). `null` when nothing does or the records could not be read.

```json
{
  "name": "*.example.com",
  "wildcard": true,
  "type": "CNAME",
  "content": "0b5e7c1a-….cfargotunnel.com",
  "proxied": true,
  "thisTunnel": false,
  "tunnel": { "id": "0b5e7c1a-…", "name": "ARO-01 Server", "service": "http://localhost:3000" }
}
```

`thisTunnel` is `true` for a CNAME to NextServer's own tunnel that NextServer did not create. `tunnel` is set for a CNAME to another tunnel: `name` from Cloudflare's tunnel API (same account), `service` from a remotely-managed tunnel's configuration (the first rule whose hostname, wildcards included, matches the name; rules with a path are skipped); either is `null` when the read failed. It is read when `GET /api/sites/{name}/public` is asked and cached for one minute; events carry the last answer. The UI says, for example, "Right now `*.example.com` sends this name to tunnel ARO-01 Server (http://localhost:3000)."

`liveTip` is `true` once the name passed its check for the first time since its record was made or since a failed check (until NextServer restarts); the UI shows "Live. Other devices can take up to a minute to see the change. …" once.

`error` is a Problem (section 11.1). `httpsSettingsUrl` is the zone's SSL/TLS page in Cloudflare's dashboard while NextServer has a record for the name, else `null`; `httpsTip` is `true` on the zone's first such hostname (the UI shows the "Always Use HTTPS" tip there once). NextServer never changes that zone setting: neither credential it holds is documented to have Zone Settings: Edit.

| State | Meaning |
|---|---|
| `none` | Not under a connected domain, or Cloudflare is not connected. The UI offers "Connect a Cloudflare domain" (`POST /api/cloudflare/connect` with `site` and `hostname`). `error` is set when such a sign-in ended without making it public |
| `available` | Under a connected domain (`domain`); "Route through Cloudflare" creates its record. The UI says "Not routed: works only for requests that reach this PC", with the `coveredBy` line |
| `conflict` | A DNS record already exists for this name. `existing` lists them (`[{ "type": "A", "content": "203.0.113.7", "proxied": false }]`; empty when Cloudflare did not say what it is); `confirm` must be sent back to replace them |
| `creating` | Creating the record |
| `checking` | Record created; checking that the name answers through the tunnel |
| `public` | Record created and NextServer itself answered through Cloudflare (`checkedAt`). The UI says "Live through Cloudflare" |
| `unreachable` | Record created but NextServer did not answer through Cloudflare; `error` says why: `tunnel_down` (Cloudflare answered 530: "Cloudflare reached this name, but the tunnel isn't connected."), `other_server` (502, error 1033 or another Cloudflare error page: "This name reaches a different server, not NextServer."), `not_nextserver` (an answer without NextServer's identity reply: "Something other than NextServer answered for this name."), `deep_subdomain` (TLS handshake or certificate failure on a hostname two or more levels under the zone, outside Cloudflare's free Universal SSL), `tls_error` (TLS handshake or certificate failure on an apex or first-level subdomain), or `unreachable` (no answer, or the name does not resolve yet). `details` has the HTTP status, Cloudflare's error code and Ray ID, or the TLS/network error. "Check again" re-runs the check |
| `removing` | Removing the record |
| `failed` | Creating the record failed; `error` says why (codes `record_failed`, `signin_refused`, `other_account`, `zone_inactive`, `rate_limited`, `network`, `tunnel_gone`) |

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/sites/{name}/public` | | `{ "hostnames": [PublicHost] }`, one per site domain in the site's order |
| `POST /api/sites/{name}/public/{hostname}` | `{ "confirm": "…" }` (optional) | 202 PublicHost (`checking`), or 200 PublicHost (`conflict` or `failed`). 404 when the hostname is not one of the site's domains; 409 `invalid_state` in `none` ("<hostname> isn't under a domain connected to Cloudflare yet.") or when NextServer already made it public and its record is still at Cloudflare (a record NextServer made that is gone is created again: "Route again") |
| `DELETE /api/sites/{name}/public/{hostname}` | | PublicHost (`available`). Removes only a record NextServer created; a failed removal becomes a leftover (section 11.1). In `failed`, `conflict`, or `none` with an `error`, it dismisses that state instead |
| `POST /api/sites/{name}/public/{hostname}/check` | | 202 PublicHost (`checking`). Valid in `public` and `unreachable` |

- **Route through Cloudflare** (the UI's name; formerly "Make public"; "Remove from Cloudflare" is `DELETE`) creates one proxied CNAME to the tunnel. NextServer never looks the name up in DNS before creating it (a failed lookup can be cached for up to 30 minutes). If any record exists for the name it answers `conflict` and changes nothing; sending `confirm` replaces exactly the records listed (a different set answers `conflict` again). With browser sign-in, a cheap check runs first (the domain's recorded account against the tunnel's, then the zone read with its certificate token), and the record is created through the API with that token when it can list the zone's records; `cloudflared tunnel route dns` is the fallback. After an authentication error from `route dns`, `cloudflared tunnel list --id` with the same certificate decides between `signin_refused`, `other_account` and `tunnel_gone`.
- **Addresses.** A site has no "primary URL" field; `localUrl` (`http://<name>.localhost[:port]`) is unchanged. The UI shows a hostname in `records` as `https://<hostname>` (no port), and any other domain as `http://<hostname>[:port]` labelled "On this PC".
- **The check** runs only after the record exists: it asks Cloudflare's public resolver over HTTPS (not the PC's resolver), then fetches `https://<hostname>/.well-known/nextserver-check/<token>` from the address it got, and passes only when the body is NextServer's reply for that token. It retries for about 90 seconds; the last failure is `error` (codes above).
- **Identity reply.** The sites port answers `GET /.well-known/nextserver-check/<token>` itself, for any host, when `<token>` is one NextServer issued in the last five minutes (32 random bytes, hex, held in memory): 200 `text/plain` with the hex HMAC-SHA256 of the token under a random key that never leaves the process. Any other token, and any other method, falls through to the site as before, so no site path is taken over.
- **Changing a site's domains** (UI): when a save adds a name under a connected domain, the save confirmation shows "Route <new> through Cloudflare" per new name, ticked when the save also removes a name NextServer routed; removed routed names are listed as "<old> stops working on the internet". Ticked names are sent to `POST /api/sites/{name}/public/{hostname}` right after the save. Removing a name still removes NextServer's record for it (below).
- NextServer remembers each record it created (record ID, hostname, domain, site). Removing a domain from a site or deleting the site removes that site's records; nothing else in the zone is ever changed. With a token the record is deleted through the API; with browser sign-in through the sign-in's own token (which Cloudflare does not document), and when that fails the record becomes a leftover.

### 11.3 Events

| Event | Data | When |
|---|---|---|
| `cloudflare` | Cloudflare | Any change of the connection, including progress (at most every 500 ms) and the sign-in link |
| `public` | `{ "site": "shop", "hostnames": [PublicHost] }` | Any change of a site's public hostnames |

## 11a. HTTPS on this server

NextServer serves HTTPS itself for names reached through the organisation's own DNS (SPEC section 17), with or without the Cloudflare tunnel. One listener (off by default) serves the same routing as the sites port over TLS 1.2 and later, with HTTP/2. Each site domain has its own certificate source; a name with no certificate fails the TLS handshake (there is no default certificate). No endpoint ever returns a private key, a PFX password or the EAB HMAC key.

### 11a.1 The listener: `/api/https`

**HTTPS object**

```json
{
  "enabled": true,
  "port": 443,
  "address": "10.0.0.5",
  "addresses": ["10.0.0.5", "10.0.0.6"],
  "listening": true,
  "problem": null,
  "firewall": { "state": "added", "message": null },
  "acme": { "ca": "Let's Encrypt", "email": null, "directoryUrl": null, "staging": false, "trustedRoot": null, "eabKeyId": null, "eabSet": false },
  "domains": [DomainHTTPS],
  "sites": [{ "name": "shop", "redirect": true }],
  "alerts": [{ "site": "shop", "hostname": "shop.example.com", "code": "expiring", "message": "The certificate for shop.example.com expires on 2026-12-01 and no newer one was found in the Windows certificate store.", "expiresAt": "2026-12-01T00:00:00.000Z" }]
}
```

| Field | Notes |
|---|---|
| `enabled` | HTTPS on this server is on |
| `port` | The HTTPS port (default 443). Never equal to the sites port |
| `address` | The one IP address of this server the listener binds, or `null` for all addresses (so IIS can keep other addresses during a migration) |
| `addresses` | This server's IP addresses (not loopback or link-local), the choices for `address` |
| `listening` | The port is bound. `false` while off, or while on with the port taken since a restart (NextServer retries every minute) |
| `problem` | While on and not listening: `{ "code": "in_use" \| "not_allowed" \| "failed", "message", "heldBy": "nginx.exe" \| "Windows (IIS or another system service)" \| null, "iisSites": ["Default Web Site"], "sslBindings": ["0.0.0.0:443"] }`. `message` names the holder and what to do, e.g. "Port 443 is used by IIS site Default Web Site. Remove its HTTPS binding in IIS Manager, or give NextServer its own IP address." For the System process (PID 4, the Windows HTTP service) NextServer reads the IIS sites bound to the port from `applicationHost.config` and the HTTP.sys certificate bindings from `netsh http show sslcert`. `null` otherwise |
| `firewall` | Windows Firewall inbound rules "NextServer HTTPS" (the HTTPS port, limited to `address` when set) and "NextServer HTTP" (the sites port), both for `nextserver.exe` only. `state`: `off`, `added` or `failed` (`message` says what to do, e.g. in console mode without administrator rights). Added when HTTPS is turned on (and refreshed when a port changes), removed when it is turned off and by uninstall |
| `acme` | Automatic certificates' settings (section 11a.3). `ca` is the name shown in status lines: "Let's Encrypt", "Let's Encrypt staging", or the directory's host name |
| `domains` | Every site domain, by site name then the site's domain order |
| `sites` | Every site's "Redirect HTTP to HTTPS" switch (on unless turned off) |
| `alerts` | Certificates in use that expire within 21 days with no replacement found (`expiring`), have expired (`expired`), can't be found or used (`missing`), or could not be obtained (`failed`). The dashboard and the site page show them. An alert never stops a site |

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/https` | | HTTPS |
| `PATCH /api/https` | Any of `{ "enabled", "port", "address", "acme": { … } }` | HTTPS. `address` `null` or `""` means all addresses; absent leaves it. Turning on, or a new `port` or `address` while on, binds the port first: when it is taken, 409 `port_in_use` with the `message` described under `problem` (also in `fields.port`), and nothing changes. 400 `invalid_input`: `port` outside 1–65535 or equal to the sites port, `address` not one of `addresses`, or an `acme` field (`fields["acme.email"]` …). Turning off closes the listener (requests in flight finish) and removes the firewall rules |
| `GET /api/https/store-certificates?hostname=shop.example.com` | | `{ "hostname", "certificates": [Certificate] }`: the certificates in Local Computer, Personal (`LocalMachine\My`) that are valid now, have a private key and cover the name (a wildcard covers one label), newest first. 409 `invalid_state` when the store can't be read |

**Certificate**: `{ "thumbprint": "3A5F…" (SHA-1, upper-case hex, as Windows shows it), "subject": "CN=shop.example.com,O=Contoso", "issuer": "CN=Contoso Issuing CA,DC=contoso,DC=local", "notBefore", "notAfter", "names": ["shop.example.com"], "friendlyName": "…" | null }`.

### 11a.2 A site's domains: `/api/sites/{name}/https`

**DomainHTTPS**

```json
{
  "site": "shop",
  "hostname": "shop.example.com",
  "source": "store",
  "followRenewals": true,
  "certificate": Certificate,
  "renewsAt": null,
  "state": "ok",
  "line": "HTTPS: Windows certificate store (CN=shop.example.com, issued by Contoso Issuing CA), expires 2027-03-03",
  "problem": null
}
```

| Source | Meaning |
|---|---|
| `none` | No HTTPS for this name (the default) |
| `store` | A certificate in `LocalMachine\My`, used where it is through Windows CNG, so non-exportable keys work. With `followRenewals` (default on) the store is read again every hour and the newest valid certificate with the same subject and issuer covering the name replaces it (an enterprise CA's auto-enrolment renewal; a `https` site event is recorded). The chain Windows builds from the machine stores is sent, without the root |
| `file` | An uploaded PFX (with its password) or PEM certificate (with its chain) and key, kept encrypted with the secrets key. It is in the secrets export (section 13) |
| `acme` | Automatic (section 11a.3) |

| State | Meaning |
|---|---|
| `none` | Source `none` |
| `ok` | A valid certificate is in use |
| `pending` | Automatic: getting the first certificate |
| `expiring` | In use; expires within 21 days and no replacement was found (an alert) |
| `expired` | In use but expired (an alert) |
| `missing` | The chosen certificate is gone from the store or can't be used (an alert); the name fails the handshake |
| `failed` | Automatic: the CA could not be reached or refused (an alert); `problem` has its reason |

`line` is the one status line the UI shows under the domain: "HTTPS: Windows certificate store (CN=…, issued by …), expires 2027-03-03", "HTTPS: certificate file (…), expires …", "HTTPS: automatic (Let's Encrypt), renews around 2027-01-12", "HTTPS: automatic (Let's Encrypt), getting a certificate…", "HTTPS: none", or the problem. `renewsAt` (automatic only) is when renewal is due (a third of the lifetime before expiry). Dates in `line` are the server's local date.

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/sites/{name}/https` | | `{ "site", "redirect", "enabled", "listening", "port", "domains": [DomainHTTPS], "alerts": [Alert] }` for the site |
| `PATCH /api/sites/{name}/https` | `{ "redirect": false }` | Same object. "Redirect HTTP to HTTPS" for every domain of the site |
| `PUT /api/sites/{name}/https/{hostname}` | Below | DomainHTTPS. 404 when the hostname is not one of the site's domains |

PUT bodies:

- `{ "source": "none" }`
- `{ "source": "store", "thumbprint": "3A5F…", "followRenewals": true }` (`followRenewals` defaults to `true`). The certificate must be in the store, valid now, have a private key NextServer can open, and cover the name; otherwise 400 `invalid_input` `fields.thumbprint` saying which ("This certificate is for www.contoso.com, not shop.example.com.").
- `{ "source": "file", "pfx": "<base64>", "password": "…" }` or `{ "source": "file", "certificatePem": "-----BEGIN CERTIFICATE-----…", "keyPem": "-----BEGIN PRIVATE KEY-----…" }`. A `data:…;base64,` prefix on `pfx` is accepted. 400 `invalid_input`: `fields.password` "The password is wrong.", `fields.pfx` for a file that can't be read, a certificate for other names, expired or not yet valid; `fields.keyPem` for a missing, encrypted or mismatched key. RSA, ECDSA and Ed25519 keys.
- `{ "source": "acme" }`. 400 for an IP address or a name without a dot.

A domain removed from its site loses its HTTPS setting; deleting a site removes its settings.

**HTTP to HTTPS.** On the sites port, a request for a domain that has a certificate in use, whose site has `redirect` on, gets 308 to `https://<hostname>[:<port>]<path and query>` while the HTTPS listener listens. Requests from loopback addresses (the Cloudflare tunnel, a browser on this PC) and `/.well-known/acme-challenge/` are never redirected. HSTS is not sent.

### 11a.3 Automatic certificates (ACME)

Through `certmagic`, for exactly the names whose source is `acme` (never on demand). Let's Encrypt by default; HTTP-01 is answered on the sites port and TLS-ALPN-01 on the HTTPS port, so the name must reach this server from the CA on port 80 or 443. Certificates and the ACME account are kept under `data\certs` and renewed in the background a third of their lifetime before expiry.

`PATCH /api/https` `acme` (all optional; `""` clears):

| Field | Notes |
|---|---|
| `email` | Contact address given to the CA |
| `directoryUrl` | Another ACME directory (an internal CA such as smallstep `step-ca`), `https://` only. `null`/`""`: Let's Encrypt |
| `staging` | Use Let's Encrypt's staging directory (test certificates) |
| `trustedRoot` | A PEM root certificate to trust when talking to `directoryUrl`, besides the system's roots. Returned as its subject |
| `eabKeyId`, `eabHmac` | External account binding, both or neither. `eabHmac` (base64url, as the CA shows it) is kept encrypted and never returned; `eabSet` says one is saved |

A settings change restarts certificate management for every automatic name.

### 11a.4 Events

| Event | Data | When |
|---|---|---|
| `https` | HTTPS | Any change: settings, listener, firewall, a domain's source or certificate (including renewals found in the store and automatic certificates obtained or failing), redirect switches, and after site or domain changes |

## 12. GitHub (Phase 3)

Reading code from GitHub, including private repositories (SPEC section 7). NextServer signs in through a GitHub App registered by the publisher (device flow: the user types a short code on GitHub; no secret is embedded), or with a pasted fine-grained personal access token. Tokens are kept encrypted (SPEC section 8) and never returned, logged or sent in an event.

### 12.1 The connection: `/api/github`

**GitHub object**

```json
{
  "state": "connected",
  "method": "app",
  "account": { "login": "ana", "name": "Ana Lima" },
  "connectedAt": "2026-11-15T09:00:00.000Z",
  "signIn": null,
  "installations": [
    { "id": 182003660, "account": "ana", "accountType": "User", "selection": "selected",
      "manageUrl": "https://github.com/settings/installations/182003660", "suspended": false }
  ],
  "repoCount": 3,
  "reposCheckedAt": "2026-11-15T09:00:02.000Z",
  "reposLoading": false,
  "installUrl": "https://github.com/apps/windows-easy-next-server/installations/new",
  "rateLimit": { "limited": false, "resetAt": null, "remaining": 4987, "limit": 5000 },
  "error": null
}
```

| Field | Notes |
|---|---|
| `state` | `off` \| `signing_in` \| `connected` \| `needs_signin` (table below) |
| `method` | `app` (device sign-in), `token` (personal access token) or `null` |
| `account` | The GitHub account signed in (`name` may be `null`), else `null` |
| `signIn` | While `signing_in`: `{ "userCode": "WDJB-MJHT", "verificationUri": "https://github.com/login/device", "startedAt", "expiresAt", "intervalMs" }`. The user opens the page (on any device; the UI shows a QR code of the page, since GitHub has no link that carries the code) and types the code before `expiresAt` (about 15 minutes) |
| `installations` | App sign-in only: the accounts and organisations the app is installed on. `selection` is `all` or `selected` (repos); `manageUrl` opens GitHub's page to add or remove repos. `[]` when installed nowhere, and for a token |
| `repoCount` | How many repositories NextServer may read; `null` until listed. With `0`, the UI shows "Choose your repos" linking to `installUrl` |
| `reposCheckedAt`, `reposLoading` | When the list was last read; `true` while it is being read |
| `installUrl` | The app's page for installing it on accounts and choosing repos |
| `rateLimit` | GitHub's request limit as last seen (`remaining` and `limit` are `null` until a request). `limited` is `true` until `resetAt`; automatic deploys pause meanwhile |
| `error` | `null` or `{ "code", "message", "url" }`. Codes: `code_expired` (the code was not entered in time), `declined` (the user cancelled on GitHub), `app_misconfigured` (a publisher problem: GitHub refused the app), `signin_failed`, `needs_signin`, `list_failed` (listing repositories failed), `sso_required` (`url` is GitHub's single sign-on page for the organisation) |

| State | Meaning |
|---|---|
| `off` | Not connected. Public repositories still work (section 12.3) |
| `signing_in` | Waiting for the code to be entered on GitHub (`signIn` set). NextServer checks at GitHub's interval and slows down when GitHub asks |
| `connected` | Signed in. App tokens last 8 hours and are renewed automatically |
| `needs_signin` | GitHub stopped accepting the saved sign-in (renewal refused, about 6 months unused, the app was removed, or the token was revoked). Nothing is retried; automatic deploys pause; sites keep running. `error.code` is `needs_signin` |

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/github` | | GitHub |
| `POST /api/github/connect` | | 202 GitHub (`signing_in`). Starts the device sign-in; while one runs, starts again with a new code ("Start again"). Valid in `off`, `signing_in` and `needs_signin`; 409 `invalid_state` when `connected`. 502 `github_error` when GitHub can't be reached or refuses the app |
| `POST /api/github/connect/cancel` | | GitHub. Ends the sign-in in progress |
| `POST /api/github/token` | `{ "token": "github_pat_…" }` | GitHub (`connected`, `method` `token`). A fine-grained personal access token with Contents: read and Metadata: read. Checked before saving (`GET /user`, then the repository list); a refused token is 400 `invalid_input` with `fields.token`. 409 `invalid_state` when connected |
| `POST /api/github/refresh` | | GitHub. Lists installations and repositories again ("Refresh list"). 409 when not connected |
| `POST /api/github/disconnect` | | GitHub (`off`). Forgets the tokens and lists. GitHub keeps the app's authorisation and installations until removed there. Sites from GitHub keep their current release; their `autoDeploy.state` becomes `paused`. 409 when `off` |
| `GET /api/github/repos` | | `{ "repos": [Repo] }`, sorted by full name. Read again when older than 10 minutes. 409 `invalid_state` when not connected |
| `GET /api/github/repos/{owner}/{repo}/branches` | | `{ "defaultBranch": "main", "branches": ["main", "develop"] }`, the default first. Works without a connection for public repositories. 404 when the repo does not exist or may not be read |
| `GET /api/github/repos/{owner}/{repo}/tags?pattern=v*` | | `{ "pattern": "v*", "tags": [{ "name": "v1.2.0", "sha": "<40 hex>", "committedAt": "…" }] }`, the tags matching `pattern` (default `*`), newest first (section 12.4). Works without a connection for public repositories. 400 `invalid_input` (`fields.pattern`) for a pattern that isn't a glob |

Repo: `{ "owner": "acme", "name": "shop", "fullName": "acme/shop", "url": "https://github.com/acme/shop", "private": true, "defaultBranch": "main", "pushedAt": "…" }`.

Organisation repositories missing from the list have two usual causes: the app is not installed on the organisation (an owner must install or approve it at `installUrl`), or the organisation uses single sign-on and the user has no active session for it (`error.code` `sso_required`, with GitHub's link when GitHub sends one).

### 12.2 Events

| Event | Data | When |
|---|---|---|
| `github` | GitHub | Any change of the connection, the lists or the rate limit |

### 12.3 GitHub sources, fetching and automatic deploys

- **Source**: `{ "kind": "github", "url": "https://github.com/<owner>/<repo>", "branch": "main" | null, "tagPattern": "v*" | null }` (`tagPattern`: section 12.4). The add-site form picks the repo from `GET /api/github/repos` and the branch from `…/branches` (default preselected), or the user types a URL. Inspection (`POST /api/inspect`) reads the branch head's file list and the few files detection needs, without downloading the repo (section 4); only when that can't answer does it download the archive into a temporary folder, removed afterwards. It needs no deploy.
- **Fetching** first lists the exact commit's files (`GET /repos/{o}/{r}/git/trees/{sha}?recursive=1`, one request, reused from inspection while it is still in memory) to check the drive's free space (section 6). The first deploy then downloads GitHub's archive of the commit (`GET /repos/{o}/{r}/tarball/{sha}`), following GitHub's redirect to its download host without the sign-in header. Each GitHub release keeps that file list (path, git blob SHA, mode, size; a symlink's target) next to its folder (`<release folder>.tree`, gzip JSON, typically well under 1 MB; deleted with the release). A later deploy compares the new commit's list with the current release's: a file whose blob SHA the current release had is copied from the current release folder (a local copy, never a hard link: GitHub releases are writable, so sharing a file would let one release's build change another's), and the others are downloaded one by one (`GET …/git/blobs/{sha}`, raw, eight at a time, with the same sign-in renewal and request-limit handling as inspection); deleted files are simply not there, renamed ones are copied from their old path. Every file, copied or downloaded, is checked against its blob SHA as it is written, so a file the last build changed in place (or deleted) is downloaded again, never taken from the build's copy, and the result holds exactly the files and bytes the archive would: `.gitattributes` `export-ignore` is applied as `git archive` applies it (patterns from every `.gitattributes`, deeper files and later lines winning, a folder left out with everything in it), symlinks are skipped and reported, names Windows can't use are skipped and reported. The whole archive is downloaded instead (the log says why, section 6) when there is no usable list, GitHub's list is truncated, `.gitattributes` changed or uses `export-subst`, two paths differ only in case, more than 2,000 files or 200 MB changed (counted again after the copy check), GitHub's request limit left is within 100 of the files to download, or any download fails. A list is kept after an archive download only when the archive held exactly the files NextServer's reading of `.gitattributes` expected. Repositories with Git submodules or Git LFS are refused (`source_problem`). Without a connection, public repositories are read anonymously (GitHub allows 60 requests an hour per address); a private one is "not found" with a hint to connect GitHub. With a connection, a public repository the app was not given is read anonymously too.
- **Automatic deploys** (`config.autoDeploy`): every 60 seconds NextServer asks GitHub for the branch head with the last answer's ETag; an unchanged branch answers "not modified", which does not count against the limit. A new head starts a deploy (trigger `push`) of exactly that commit. While a deploy of the site is queued or running nothing else starts; when it ends the branch is checked again at once, so of several commits pushed meanwhile only the newest is deployed. A commit whose deploy failed is not tried again until the branch moves (Deploy latest still works). Checks need a connection: they pause while GitHub is not connected, needs a new sign-in or is rate limited, and back off after errors (doubling, up to 30 minutes). Local-folder sites deploy manually only.
- **Deploy latest** fetches the branch head now (a site following tags: the newest matching tag); **Redeploy** rebuilds the current release's commit.
- A failed automatic deploy sets the site's `alert` until a deploy succeeds; the previous release keeps serving.

### 12.4 Following tags

A GitHub site can follow tags instead of its branch: `source.tagPattern` (section 5.2) is a glob matched against whole tag names (`*` any characters except `/`, `?` one character, `[…]` a class; Go's `path.Match`), such as `v*` or `release-*`.

- **Watching**: with automatic deploys on, every 60 seconds NextServer asks `GET /repos/{o}/{r}/git/matching-refs/tags/<prefix>` (the pattern up to its first wildcard) with the last answer's ETag. An unchanged tag list answers "not modified", which costs no rate limit. When the list changed, each matching tag's commit and date is looked up once (`GET /repos/{o}/{r}/commits/<tag>`, which follows annotated tags) and remembered while NextServer runs, so only new tags cost requests; at most 30 tags are looked up per answer, the highest by name.
- **Newest** is by the tagged commit's date; tags on commits of the same date are ordered by name, semver-aware (a leading `v` ignored, numbers by value: `v1.10.0` above `v1.9.0`; a release above its pre-releases: `1.0.0` above `1.0.0-rc.2`).
- A newest tag whose commit is not the one auto-deploy last acted on starts a deploy (trigger `push`, `source.tag` set) of exactly that commit; the same rules as for branches apply (one at a time, newest wins, a failed tag is not retried until a newer one appears). A tag that doesn't match, and pushes to the branch, deploy nothing. `autoDeploy.head` is the newest matching tag's commit and `autoDeploy.tag` its name.
- **Deploy latest** deploys the newest matching tag; `{ "tag": "…" }` deploys a chosen one (section 5.4). Settings and Add site show the matching tags newest first from `GET /api/github/repos/{owner}/{repo}/tags` as the pattern is typed.
- Inspection of a site following tags still reads its branch (`source.branch`).

## 13. Secrets export and import (Phase 3)

Moving to another PC: one file holding every site's variables and the component secrets that are valid elsewhere, encrypted with a passphrase the user types (argon2id key, AES-256-GCM, versioned header). The passphrase is never stored and cannot be recovered. The file is built in memory and sent to the browser; it is never written to the server's disk, and its contents are never logged.

**Included**: every site's environment variables (by site name); a GitHub personal access token; a Cloudflare API token; network sign-ins for backup shares; uploaded HTTPS certificates with their keys (section 11a; certificates in the Windows certificate store and automatic ones are not). **Left out**: a GitHub app sign-in (its tokens change at every renewal, so a copy would stop working on one PC or the other), Cloudflare browser sign-in certificates and the tunnel's credentials (they belong to this PC's tunnel), the managed database's connection variable while it still holds the value NextServer set, database passwords (they belong to this PC's database server), the admin password, the secrets key, and the per-site Server Actions keys (made anew).

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/secrets/export` | | `{ "sites": 3, "variables": 14, "includes": ["GitHub token", "Network sign-in for \\\\nas"], "excludes": ["GitHub app sign-in (sign in again on the new PC)", …], "minPassphrase": 12 }` |
| `POST /api/secrets/export` | `{ "passphrase": "…" }` | 200 `application/octet-stream`, `Content-Disposition: attachment; filename="nextserver-secrets-20261115.nxsecrets"`. A passphrase under `minPassphrase` characters is 400 `invalid_input` (`fields.passphrase`) |
| `POST /api/secrets/import/preview` | `{ "file": "<base64>", "passphrase": "…" }` | Preview. Changes nothing |
| `POST /api/secrets/import` | same | Preview with `"applied": true`, after applying it |

`file` is the file's bytes in standard base64 (a `data:…;base64,` prefix is accepted); the request may be up to 48 MB. Errors: a wrong passphrase is 400 `invalid_input` with `fields.passphrase` "The passphrase is wrong."; a file that is not an export or was altered has `fields.file` "This file is not a NextServer secrets export, or it is damaged."; one made by a newer NextServer has `fields.file` saying so.

**Preview**

```json
{
  "createdAt": "2026-11-15T09:00:00.000Z",
  "sites": [
    { "name": "shop", "exists": true, "add": ["NEW_KEY"], "overwrite": ["API_KEY"], "unchanged": ["SITE_URL"], "skip": [] },
    { "name": "blog", "exists": false, "add": [], "overwrite": [], "unchanged": [], "skip": ["CMS_TOKEN"] }
  ],
  "items": [
    { "kind": "github_token", "name": "GitHub token", "action": "add", "reason": null },
    { "kind": "network_signin", "name": "\\\\nas", "action": "overwrite", "reason": null }
  ],
  "applied": false
}
```

- `sites[]`: per site in the file, which variable names would be added, overwritten (different value) or left as they are. A site that does not exist on this PC is skipped (`exists: false`, its names in `skip`): create the site, then import again. Values are never returned.
- `items[]`: `kind` `github_token` (connects GitHub with it when GitHub is not connected), `cloudflare_token` (connects Cloudflare with it, which creates a tunnel, when Cloudflare is off), `network_signin` (saved for that server), `https_certificate` (an uploaded HTTPS certificate with its key, `name` its hostname, set as that domain's `file` source; skipped when the site or domain does not exist on this PC). `action` is `add`, `overwrite`, `unchanged` or `skip` (`reason` says why, e.g. "GitHub is already connected on this PC."); after an import, one that could not be applied is `failed` with a `reason`.
- Imported variables mark sites `pending` as any variable change does (section 5.6).

## 14. Later phases

To keep later work additive:

- New source kinds join `source.kind`.
- New site sub-resources live under `/api/sites/{name}/…`.
- New global areas live at `/api/<area>` (Phase 2: `/api/cloudflare`, `/api/postgres`, `/api/backups`; Phase 3: `/api/github`, `/api/secrets`; Phase 4: `/api/docker`, `/api/imports`; HTTPS on this server: `/api/https`) and add events to `/api/events`.
- New import states, steps, actions and error codes (section 15) are added to their lists; clients show unknown ones generically and offer only the `actions` an import lists.
- New deploy triggers and tool names are added to the enums; clients show unknown values generically.

## 15. Import from Docker (Phase 4)

Moving a Docker Compose site on this PC into NextServer (SPEC section 14). NextServer reads Docker's engine on the same PC, makes an import plan per compose project, rebuilds the site from its source with its settings, database and files, and later switches the domain over. In Docker it only ever stops and starts containers and changes their restart policy, all at Switch over and all undone by Switch back; it never deletes anything there. No endpoint runs a command of the caller's choosing in a container: the only commands are NextServer's own (`postgres --version`, three fixed read-only `psql` queries, `pg_dump`).

Plans, imports and their events never hold a setting value, a password or a Git remote's credentials: settings are named, never shown. Values are read again from the live containers by each job that needs them and kept in memory only.

### 15.1 Docker and the plan: `/api/docker`

**DockerStatus**

```json
{ "state": "running", "message": null, "version": "29.5.2", "apiVersion": "1.54", "overview": Overview }
```

| Field | Notes |
|---|---|
| `state` | `running`; `not_running` (Docker Desktop is not running: it runs only while someone is signed in to Windows), `not_answering` (it may be starting), `access_denied`, `too_old`, `error` (anything else), `unavailable` (this NextServer has no Docker support). Docker not running is a normal answer, not an error |
| `message` | `null` while `running`, else one plain sentence for the user, e.g. "Docker isn't running on this PC. Start Docker Desktop (it runs only while someone is signed in to Windows) and try again." |
| `version`, `apiVersion` | Docker's engine version and the API version NextServer uses; `null` unless `running` |
| `overview` | `null` unless `running`. `{ "projects": [ProjectSummary], "standalone": [ContainerSummary] }` |

ProjectSummary: `{ "project", "containers": [ContainerSummary], "running", "verdict", "reason", "web" }`. `verdict` is `importable`, `needs_repo` (the code was not found; the review asks for the GitHub repo) or `cannot_import`; `reason` is one sentence; `web` is the service that would become the site (left out when none). The overview runs no command in a container, so the database verdict appears only in the plan. ContainerSummary: `{ "id", "name", "service", "image", "state", "status", "restartPolicy", "ports": ["0.0.0.0:8080->3000/tcp"] }` (`service` and `restartPolicy` left out when unknown). `standalone` are containers no compose project started; they are listed but can't be imported.

**Plan** (the scan's plan, stored with an import). Unlike the rest of this API, empty optional fields inside a Plan are left out rather than `null`; lists are always present.

| Field | Notes |
|---|---|
| `project`, `verdict`, `reason` | As in ProjectSummary |
| `name` | Suggested site name (the project name made valid); see `nameTaken` |
| `source` | `{ "kind": "github" \| "folder" \| "", "repo": "owner/repo", "branch", "commit", "rootDir", "path", "from": "git_clone" \| "git_url" \| "build_folder", "buildFolder", "reason" }`. `kind` `""` means not found (`missing` has `repo`); `branch` is left out on a detached HEAD (`missing` has `branch`). Each service is read from the compose files its own containers recorded (their `com.docker.compose.project.working_dir` and `config_files` labels; a service's running container's when they differ), and its relative build folder resolves against that project folder, never another service's. When the project's containers recorded different project folders (a Git worktree beside the main checkout, say), `attention` has a `project_folders` entry naming each folder with its services, and the website's code comes from the web service's folder. The root of a Git worktree is the worktree's folder (the one holding the `.git` file), its commit is the worktree's own `HEAD`, and its remotes come from the shared repo |
| `detect` | What inspecting the build folder found: `{ "type", "rootDir", "packageManager", "nodeVersion", "nodeVersionFrom", "dockerfile", "installCommand", "buildCommand", "startCommand", "outputDir", "redis", "problems": [{ "code", "blocking", "message" }] }`; left out when the code was not found. `nodeVersionFrom` is `nvmrc` or `engines` (the project pins it; same precedence as `POST /api/inspect`), `dockerfile` (the project pins nothing, so the major version of the web service's Dockerfile's `node:<tag>` image is used: the Dockerfile is the service's `dockerfile:` setting resolved against its build folder, else `Dockerfile` there; the last stage's image, followed through stage names and `ARG` defaults, else the first `node:` stage; a tag without a number such as `lts` gives none; `dockerfile` is then that file's path, and the import sets the site's `config.nodeVersion` to it) or `default` (the newest LTS) |
| `detect.installCommandFrom`, `detect.buildCommandFrom`, `detect.detectedInstallCommand`, `detect.detectedBuildCommand`, `detect.dockerStart` | Commands follow the project's own recipe (SPEC section 21). When the web service's Dockerfile installs and builds with `RUN` steps (of the stages that make the final image: `npm ci`, `pnpm install`, then `pnpm build`, `pnpm --filter … build`, `npm run …`, `npx …`, `node …`; split on `&&`, `cd` followed) whose working folder (`WORKDIR`, mapped onto the source through the Dockerfile's copies) is where NextServer runs those commands (the workspace top, else the app folder), they are `installCommand`/`buildCommand` and the matching `…From` is `"dockerfile"`; `detected…Command` is what detection chose, when different (shown under Advanced), and the import sets the site's commands to Docker's. A step elsewhere keeps the detected command and adds attention `dockerfile_commands`. `buildCommandFrom` is `"package.json"` when the build is the workspace top's own script (section 4). `dockerStart` is the image's `ENTRYPOINT` and `CMD`, for comparison. `dockerfile` is then the file read |
| `requirements` | What this app needs (section 5.9), from the build folder, its Dockerfile and compose files and the web container's settings (setting names only: no addresses or values), checked against this server. A `cant_run` line blocks the import unless its ID is in the Import body's `notNeeded` |
| `web`, `background`, `release` | Service: `{ "service", "container", "containerId", "image", "state", "restartPolicy", "ports", "command", "commandFrom": "compose" \| "image" \| "container", "replicas", "folder", "folderFrom", "folderNote" }`. `web` becomes the website, `background` the site's background processes (their `command`), `release` the release command (an exited service with restart `no`). `webAlternatives` names other services that could be the website. `folder` (background and release, full scans) is where the command will run, relative to the top of the source (`""` the top): `folderFrom` `working_dir` (the container's working folder, `WorkingDir` of the container else its image, mapped onto the source through the web service's Dockerfile's `WORKDIR` and `COPY`/`ADD` lines without `--from`, used when that folder exists and the command's scripts and `node` files are there), `scripts` (else the app folder, the top folder or the one workspace package whose `package.json` defines the scripts it runs), `files` (the folder where the file it runs with `node` is) or `app` (the app folder). `folderNote` is the review's line ("Runs in packages/db, where these scripts are defined.", "Runs in the top folder, where apps/worker/src/main.ts is."). A command whose scripts no single folder defines, or whose `node` file is only in another folder it can't use, is listed under `attention` (`command_folder`). The import stores `folder` as the background process's folder and, unless it is `app`, as the release command's `config.releaseFolder` |
| `settings` | `[{ "name", "decision": "kept" \| "replaced" \| "dropped" \| "attention", "replace": "database" \| "redis" \| "storage_path" \| "database_user" \| "database_password" \| "database_name" \| "database_port", "form": "url" \| "host_port" \| "host" \| "path" \| "value", "volume", "subPath", "reason", "message" }]`, names only. `replaced` settings get NextServer's own value in the same form: the database's connection string, `127.0.0.1:<port>` or `127.0.0.1`; the site's Redis URL; the path in the storage folder. The `database_*` kinds (form `value`) are a connection given in separate settings: the managed database's role, password, database name and port. They are the companions of a host setting naming the database container (`PGHOST`: `PGUSER`, `PGPASSWORD`, `PGDATABASE`, `PGPORT`; `<PREFIX>_HOST` or `<PREFIX>HOST`: the same prefix with `USER`/`USERNAME`, `PASSWORD`/`PASS`, `NAME`/`DB`/`DATABASE`, `PORT`, in any case), `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB` and `POSTGRES_PORT` when the app sets them, and any password setting holding the database container's password. Other settings of such a family that look like a user, password, name or port are kept with `reason` `database_setting` and listed under `attention`. Without a postgres URL, the database is found through such a host setting. **Databases reached by address** (SPEC section 20): a postgres URL, or a host or host:port setting with a database's name (`PGHOST`, or containing `DB`, `DATABASE` or `POSTGRES`, or starting `PG`), whose host is not a container name is matched against the containers' published ports: the host port must equal the setting's port (the URL's or host:port's, else a host setting's port setting, else 5432), and the address must be one of this PC's own addresses on any network interface, `localhost` or another loopback address, `host.docker.internal`, or the address the port is bound to. A match to a Postgres container is planned and copied like any other database (`shared` when it belongs to another project), and the setting is `replaced` in its own form (`127.0.0.1:<port>` for `100.10.0.248:5432`) |
| `domains` | `[{ "host", "from": "traefik" \| "traefik-v1" \| "caddy" \| "virtual-host", "key", "path" }]` from routing labels; often empty, and then the review asks |
| `database` | `{ "container", "containerId", "project", "service", "image", "setting", "host", "name", "user", "settingUser", "shared", "serverVersion", "serverMajor", "managedMajor", "sizeBytes", "extensions", "missingExtensions", "verdict": "ok" \| "cannot_import" \| "check_failed", "reason" }`, left out when the site uses no PostgreSQL. `cannot_import` (a newer major version, an extension the managed build lacks) makes the plan `cannot_import`; `check_failed` can only be imported without the database. `shared`: a container outside the project uses it, so Switch over leaves it running. `publishedPort` is set when the setting names the database by address rather than by container name (below); `host` is then `host:port` |
| `databaseAddress` | `{ "setting", "address", "form": "url" \| "host_port" \| "host", "container", "parts", "message" }`, left out when `database` is set or no setting names a server by address. A postgres setting whose host is an address (an IP address, `localhost`, `host.docker.internal` or another host name) that no Postgres container on this PC publishes: `address` is `host:port`, `container` the container that publishes that port when it isn't PostgreSQL, `parts` a host setting's user, password, database name and port settings (name to `database_*` kind), `message` the review's sentence ("DATABASE_URL points at 100.10.0.248:5432, which isn't a container on this PC. NextServer can't copy that database."). The setting is `kept`; the review offers to keep the address (the default) or set up an empty database (`emptyDatabase` in the Import body) |
| `redis` | `{ "container", "containerId", "project", "service", "settings", "shared" }`, left out when none. Its data is not copied: the site's built-in Redis is turned on empty |
| `volumes` | `[{ "name", "containerId", "service", "destination", "sizeBytes" (-1 when unknown), "copy" (the default: a known size under 1 GB), "settings" }]`: the named volumes mounted into the web service, the background services and the release command's service (a secrets volume only the migrate service writes is offered too). A setting of the web service whose value is a path inside one of them, including a `*_FILE` setting such as `APP_SECRETS_FILE=/secrets/app-secrets.json`, is `replaced` (`storage_path`) and points into the storage folder's copy of that volume (`storage\app-secrets\app-secrets.json`), so the file comes along when the volume is copied. Only a file outside every such volume (Docker secrets in `/run/secrets`, a bind mount, the image's own files) is `attention` (`secret_file`) |
| `stop` | The containers Switch over stops: `[{ "container", "containerId", "service", "role": "web" \| "background" \| "database" \| "redis", "state", "restartPolicy" }]` |
| `attention` | What is not carried over: `[{ "kind", "service", "setting", "message" }]` |
| `missing` | Choices the review must ask for: `repo`, `branch` |
| `containers`, `fingerprint` | The containers the plan was made from and their fingerprint (container IDs, image IDs and setting names). An import is refused with `docker_changed` when they no longer match |

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/docker` | | DockerStatus |
| `POST /api/docker/plan` | `{ "project": "shop" }` | `{ "plan": Plan, "nameTaken": false, "import": ImportSummary \| null, "github": GitHubAccess \| null }`. Runs the database checks in the database container (a few seconds). `nameTaken`: a site named `plan.name` exists. `import`: this project's import NextServer keeps, if any. `github`: the access check of the plan's GitHub source (below); `null` unless `source.kind` is `github`. 400 `invalid_input` (`fields.project`) without a project; 404 when Docker has no container of that project; 502 `docker_error` when Docker can't be reached |
| `POST /api/docker/github` | `{ "repo": "acme/shop", "branch": "main" \| null, "commit": "<40 hex>" \| null }` | GitHubAccess. The same check again, for the review's "Check again" and after "Connect GitHub" (`repo` accepts a `https://github.com/` link). 400 `invalid_input` (`fields.repo`, `fields.branch`, `fields.commit`) |

**GitHubAccess** (whether the import can deploy from the repo and watch it). Checked with the GitHub connection (section 12) at plan time, without downloading anything: a repository lookup, a branch probe (when the branch is known), when the Docker site's commit is not the branch head one comparison, and when the code can be fetched the branch head's file list (for `repoSize`). Without a connection the lookup is anonymous. While GitHub's request limit is reached nothing is asked (`error`).

```json
{ "state": "ok", "message": null, "installUrl": null, "canDeploy": true, "repo": "acme/shop", "branch": "main",
  "branchHead": "def5678…", "localCommit": "abc1234…", "relation": "local_behind" }
```

| Field | Notes |
|---|---|
| `state` | `ok` (signed in and the repo can be read), `not_signed_in` (GitHub not connected, or it needs a new sign-in), `no_access` (signed in, but the repo is not among those NextServer may read: a private repo not chosen for the app, or one the token can't read; it may also have been renamed or deleted), `not_found` (the repo is gone: its account's installation has every repo), `branch_missing` (the repo can be read but the branch no longer exists on GitHub; `message` is "The branch X no longer exists on GitHub."; the review offers the repo's branches, `defaultBranch` first, and the folder), `error` (GitHub couldn't be asked: network, request limit, single sign-on) |
| `message` | One plain sentence, `null` when `ok` |
| `installUrl` | `no_access` with an app sign-in: where to choose the repos (the installation's page on the repo's account, else the app's install page). Else `null` |
| `canDeploy` | The code can be fetched now: `ok`, or a public repo while not signed in (`not_signed_in`: the import deploys it; automatic deploys wait for a sign-in) |
| `repo`, `branch`, `localCommit` | What was checked: the plan's `source.repo`, `source.branch` (`null` on a detached HEAD) and `source.commit` |
| `branchHead` | The branch's head commit; `null` when the branch is not known or can't be read |
| `defaultBranch` | The repo's default branch once the repo could be read (`ok`, `branch_missing`, a public repo while `not_signed_in`), else `null` |
| `repoSize` | Like inspection's `repoSize` (section 4), for `branchHead`, from one file-list request (nothing downloaded): set when `canDeploy` and `branchHead` is known, else `null`. The review shows its `warning` quietly under the GitHub check; it never blocks |
| `relation` | `localCommit` against `branchHead`: `same`, `local_behind` (the branch has newer commits), `local_ahead_or_different` (the folder's commit is not in the branch: unpushed, or on another branch; changes not pushed are not deployed from GitHub), `unknown`. An import from GitHub always deploys `branchHead` |

### 15.2 Imports: `/api/imports`

**Import**

```json
{
  "id": "3",
  "kind": "docker",
  "project": "shop",
  "site": "shop",
  "state": "importing",
  "step": "database",
  "steps": [
    { "name": "check", "label": "Check the Docker site", "status": "done", "message": null },
    { "name": "site", "label": "Create the site", "status": "done", "message": null },
    { "name": "database", "label": "Copy the database", "status": "running", "message": null },
    { "name": "redis", "label": "Turn on Redis", "status": "pending", "message": null },
    { "name": "volumes", "label": "Copy the files", "status": "pending", "message": null },
    { "name": "deploy", "label": "Build and start", "status": "pending", "message": null, "deployId": null }
  ],
  "error": null,
  "plan": Plan,
  "choices": { "name": "shop", "repo": null, "branch": null, "tagPattern": null, "volumes": {}, "withoutDatabase": false, "domains": ["shop.example.com"] },
  "switch": null,
  "skipped": [],
  "previous": [],
  "actions": [],
  "createdAt": "2026-11-16T09:00:00.000Z",
  "updatedAt": "2026-11-16T09:00:04.000Z"
}
```

| Field | Notes |
|---|---|
| `kind` | `docker`, or `iis` for an import from IIS (section 15a; its `plan` is `null` and its plan is in `iis`) |
| `state` | Section 15.3 |
| `step` | The step running, or the one the job stopped at; `null` when no job runs and none failed |
| `steps` | The current job's steps in order (import: `check`, `site`, `database`, `redis`, `volumes`, `deploy`; Switch over: `check`, `stop_app`, `database`, `volumes`, `stop_data`, `restart_policy`, `port`, `domains`, `reach`; Switch back: `domains`, `restart_policy`, `start`). `status` is `pending`, `running`, `done`, `skipped` or `failed`; `message` is one sentence or `null` (why a step was skipped, how many files were left out, where earlier files were kept). `deployId` is set on the import's `deploy` step once its deploy is queued (that deploy's `id`, section 6: its steps, `deploy` events and `/stream` show the build live) and kept after it ends; `null` on every other step and until then. Try again clears it when the step starts again |
| `error` | `null`, or `{ "code", "message", "step" }` when a job stopped. Codes: `changed` (the Docker site changed since the review: remove the import and review again), `interrupted` (NextServer stopped during the step), `docker` (Docker could not be reached or refused), `port_busy`, `step_failed` (`message` says why), `deploy_failed` (the import's deploy ran and failed; its log has the details), `github` (at `check`: the GitHub repo can't be read) |
| `plan` | The plan as reviewed (section 15.1) |
| `choices` | What the import was made with. `source` is `github` or `folder`. `repo` and `branch` are `null` unless the plan was missing them or the review chose another branch (`branch`, below). `tagPattern` is `null` (the site follows the branch, the default) or the pattern the site follows instead (section 12.4; the review offers it when `GET /api/github/repos/{owner}/{repo}/tags` lists tags). `domains` are attached at Switch over. The deploy step's Try again retries that deploy (section 6.2): when it failed after its build, it resumes without building again (the progress page reads the deploy's `retry.resumeStep` and says "Try again from Release") |
| `switch` | `null`, or what Switch over changed, kept until Switch back has undone it: `{ "containers": [{ "id", "name", "role", "restartPolicy" (the original, restored by Switch back), "wasRunning", "stopped", "policyChanged", "ports" (host ports it published) }], "domains" (attached by Switch over), "dns": [{ "hostname", "originalTarget", "repointed", "restored", "wildcard" }], "hints": ["Point www.example.com at this PC: …"], "checks": [ImportNameCheck], "warning": false }`. `hints` are the DNS or proxy changes the user makes by hand. A `dns` entry with `wildcard` (such as `"*.example.com"`, else `null`) is a name that had no record of its own: Switch over created NextServer's record for it (`repointed` true, `originalTarget` the wildcard's content) and Switch back deletes that record; the wildcard itself is never changed. `checks` are the last checks of the domains under a connected Cloudflare domain (section 15.3, `reach`), and `warning` is `true` when one of them did not reach NextServer |
| `skipped` | Volume entries that were not copied, as `"<volume>: <path in the archive>"` (links, devices, absolute paths, `..`, names Windows can't hold; at most 50) |
| `previous` | Folders where the storage folder's earlier files were moved when Switch over copied the volumes again; they stay until the user deletes them |
| `actions` | What the import offers now; the UI shows only these: `retry` ("Try again"), `remove` ("Remove this import"), `switch_over`, `switch_back`, `done` ("Done with Docker"), `check` ("Check again": in `switched` when `switch.checks` is not empty) |

**ImportNameCheck**: `{ "hostname": "www.example.com", "ok": false, "code": "other_server", "message": "This name reaches a different server, not NextServer.", "details": "HTTP 502, Ray ID …", "checkedAt": "…" }`. `code`, `message` and `details` are `null` when `ok`. Codes as a public hostname's check (section 11.2): `tunnel_down`, `other_server`, `not_nextserver`, or `unreachable` (no answer yet).

**ImportSummary** (the site object's `import`, section 5.1, and the plan's `import`): `{ "id", "kind", "state", "step", "error", "actions", "stops" }`, `stops` naming the containers Switch over stops as `"<container> (<role>)"` (for `kind` `iis`: `"PM2 app shop (PM2 of svc-web)"` and `"IIS site Shop"`).

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/imports` | | `{ "imports": [Import] }`, oldest first |
| `POST /api/imports` | Import body | 202 Import (`importing`) |
| `GET /api/imports/{id}` | | Import |
| `POST /api/imports/{id}/switch-over` | `{ "confirm": "<site name>" }` | 202 Import (`switching`). Valid in `imported` and `switch_back_failed` |
| `POST /api/imports/{id}/switch-back` | | 202 Import (`switching_back`). Valid in `switched`, `switch_failed`, `port_busy` |
| `POST /api/imports/{id}/retry` | | 202 Import. "Try again": resumes the job that stopped, at the step it stopped on. Valid in `import_failed` (unless `error.code` is `changed`), `switch_failed`, `port_busy`, `switch_back_failed` |
| `POST /api/imports/{id}/check` | | 200 Import. "Check again": checks each domain under a connected Cloudflare domain once more (once each, in parallel; the request waits, up to about 20 seconds) and replaces `switch.checks`. Valid in `switched` when at least one domain is under a connected domain; the state does not change |
| `POST /api/imports/{id}/done` | | 204. "Done with Docker": forgets the record. Valid in `switched`. Nothing in Docker or NextServer changes; no container is ever deleted |
| `DELETE /api/imports/{id}` | `{ "confirm": "<site name>" }` | 204. "Remove this import": deletes the site the import made (if it made one) and that site's database, then the record. Docker is not touched. Valid in `import_failed` and `imported` |

Anything not valid in the import's state, or while its job runs, is 409 `invalid_state`. A `confirm` that is missing or not the site's name is 400 `invalid_input` (`fields.confirm`). An unknown `id` is 404 `not_found`. The mutating routes need the session and CSRF token like every other (section 1).

**Import body**

```json
{ "project": "shop", "fingerprint": "v1:…", "name": "shop", "source": "github", "repo": null, "branch": null, "tagPattern": null, "volumes": { "shop_uploads": true }, "withoutDatabase": false, "domains": ["shop.example.com"] }
```

- `project` and `fingerprint` (the reviewed plan's) are required. The project is scanned again; a different fingerprint is 409 `docker_changed` and nothing is recorded.
- `name`: the site's name (section 1). 409 `name_taken` when a site, or another import, has it.
- `source`: `github` or `folder` (else `fields.source`).
  - Plan source `github`: either. Left out, it is `github` when GitHub can deploy the repo now (`canDeploy` above, checked again); otherwise 400 `invalid_input` with `fields.source` (GitHub's sentence): the request must choose. `folder` needs a build folder on this PC (`source.path` of a `git_clone`; not a Git build URL) and imports it like a folder site (copied out at each deploy, with the same copy rules), keeping the repo and branch on the site as `suggestedRepo` (section 5.1) to link later. With `folder` a missing branch is optional (it only goes with the suggested link).
  - Plan source `folder`: `folder` (left out: `folder`; `github` is `fields.source`).
  - Plan source not found (`missing` has `repo`): `github` (left out: `github`; `folder` is `fields.source`).
- `repo` (`owner/repo`; a `https://github.com/` prefix is accepted) is required when the plan's `missing` has `repo`, and `branch` when it has `branch` (`fields.repo`, `fields.branch`); otherwise `repo` is ignored.
- `branch` with a plan source `github` replaces the plan's branch (the clone's branch may be gone from GitHub): the import deploys and watches it, or with `folder` it goes with the suggested link. Without one, when GitHub says the plan's branch no longer exists (`branch_missing`): `github` (or no source) is 400 `invalid_input` with `fields.branch` ("The branch X no longer exists on GitHub. Choose another branch."), and `folder` takes the repo's default branch for the suggested link. A suggested link never names a branch known to be missing.
- `volumes`: per volume name, whether to copy it; others keep the plan's `copy`. An unknown name is `invalid_input` (`fields["volumes.<name>"]`).
- `withoutDatabase`: required `true` when the plan's database verdict is `check_failed` (`fields.withoutDatabase` gives the reason). With a database to copy, the built-in database server must be running (409 `invalid_state`).
- `notNeeded` (optional): requirement IDs marked Not needed on the review (section 5.9); a `cant_run` requirement not listed refuses the import with 409 `invalid_state`. The site keeps them acknowledged. Also for `kind: "iis"`.
- `emptyDatabase` (default `false`): only with a plan `databaseAddress` (else `fields.emptyDatabase`): set up an empty database instead of keeping the address. The built-in database server must be running (409 `invalid_state`). `choices.emptyDatabase` records it.
- `domains`: the site's domains, attached at Switch over (left out: the plan's). Same rules as a site's domains (`fields["domains.<i>"]`, 409 `domain_taken`).
- A plan with verdict `cannot_import` is 409 `invalid_state` with its reason; a project that already has an import is 409 `invalid_state`.

**The import job** (the Docker site keeps running throughout; nothing in Docker changes):

1. `check`: the containers are read again and must match the plan (else `changed`, before anything is made); the kept settings' values and the database password are read from them. With a GitHub source the repo's access is checked again (as GitHubAccess); when the code can't be fetched (`canDeploy` false: signed out, the repo no longer chosen, gone, or GitHub unreachable) the job stops here with `error.code` `github` and GitHub's sentence, before anything is made. Try again checks again.
2. `site`: the site is created from the plan without deploying: the source (the GitHub repo and branch, or the build folder as a folder site, as `source` chose; from the folder, a clone's GitHub repo and branch become the site's `suggestedRepo`), the site type and commands from inspection, the release command, a background process per background service (named after the service, its command from compose or the image), and the settings: kept ones with their values, `storage_path` ones as paths in the storage folder. Domains are not attached yet. Inspecting a GitHub source here is not bound by the preview's 15 seconds (up to 10 minutes, ended with the job); while it runs the step's `message` says what it is doing (`Checking the repo on GitHub…`, then `Downloading the repo to check it (N MB)…` when the repo has to be downloaded).
3. `database`: the site's database is created (its connection string goes into the setting the database was found from when that held a URL, else into `DATABASE_URL`, or `NEXTSERVER_DATABASE_URL` when the app has a `DATABASE_URL` of its own) and the other `replaced` database settings get it in their form, the `database_*` ones its role, password, database name and port (kept encrypted like every setting, never in the import or an event); then `pg_dump --format=custom` runs in the database container and streams into `data\backup-staging`, is checked with `pg_restore --list` and restored with the backup restore (a new database, swapped in when complete). The staged file is always deleted. Skipped without a database or with `withoutDatabase`. With `emptyDatabase` (a `databaseAddress` plan), the site's database is created empty instead: its connection string goes into the address setting when that is a URL, else into `DATABASE_URL` (or `NEXTSERVER_DATABASE_URL`), a host setting gets `127.0.0.1` or `127.0.0.1:<port>` and its `parts` the role, password, name and port; nothing is copied. Without it the step is skipped and the setting keeps the address.
4. `redis`: the site's Redis is turned on (empty) and `replaced` Redis settings other than `REDIS_URL` (which NextServer supplies) point at it. Skipped without Redis.
5. `volumes`: each chosen volume is read from its container (`GET /archive`) into its own folder in the site's storage folder, named after the volume without the `<project>_` prefix (`shop_uploads` → `storage\uploads`). Only folders and regular files are written; everything else is listed in `skipped`.
6. `deploy`: a deploy with trigger `import`. When it succeeds the import is `imported` and the site serves on its local address.

Deploys of the site are refused (409 `invalid_state`) while steps 3 to 5 run. A failed step stops the job and keeps what was made: Try again resumes at that step; Remove this import deletes the half-made site.

### 15.3 States, Switch over and Switch back

| State | Meaning | Actions |
|---|---|---|
| `importing` | The import job runs | |
| `import_failed` | It stopped at `step`; `error` says why | `retry` (not after `changed`), `remove` |
| `imported` | The site runs on its local address beside the Docker site | `switch_over`, `remove` |
| `switching` | Switch over runs | |
| `port_busy` | Switch over stopped at `port`: the sites port was still taken 30 seconds after the containers stopped (Docker Desktop holds it for a few seconds) | `retry`, `switch_back` |
| `switch_failed` | Switch over stopped at `step` | `retry`, `switch_back` |
| `switched` | NextServer serves the site; Docker's containers are stopped. `switch.warning` marks a domain that did not reach NextServer | `switch_back`, `done`, `check` (when `switch.checks` is not empty) |
| `switching_back` | Switch back runs | |
| `switch_back_failed` | Switch back stopped at `step` | `retry`, `switch_over` |

After a successful Switch back the import is `imported` again and its `switch` is `null`. "Done with Docker" and "Remove this import" delete the record (`import.deleted`). When NextServer stops during a job, the next start shows the import as `import_failed`, `switch_failed` or `switch_back_failed` with `error.code` `interrupted` and the step; nothing is retried on its own. Every step can run again, so Try again resumes and the other direction reverses.

**Switch over** (`confirm` is the site's name; the UI lists the containers in `plan.stop` first):

1. `check`: the containers must still match the plan (`changed` otherwise); the database password is read.
2. `stop_app`: each web and background container's restart policy, whether it ran and the host ports it published are recorded (once), then it is stopped.
3. `database`, `volumes`: the site is stopped, the database is copied again into the site's database (as in the import: restored into a new database, then swapped) and the chosen volumes again into the storage folder (each folder's earlier files are moved to `sites\<site>\import-previous-<time>\` and listed in `previous`), then the site starts again.
4. `stop_data`: the database and Redis containers in `plan.stop` are recorded and stopped. A shared one is not in it and keeps running.
5. `restart_policy`: each stopped container's restart policy becomes `no`, so Docker Desktop can't start it again after a reboot.
6. `port`: when a stopped container published the sites port, NextServer tries to bind it every second for up to 30 seconds; still taken → `port_busy` ("Docker Desktop is still holding port 80 …"). Skipped otherwise.
7. `domains`: the import's domains are attached to the site. When a domain's DNS record is one CNAME to another Cloudflare tunnel (`<id>.cfargotunnel.com`, not NextServer's) in a domain NextServer is connected to, its target is recorded and the record is replaced with NextServer's own (as Make public after confirming the replacement, section 11.2). When a domain under a connected domain has no record of its own and a wildcard record (`*.<parent>`, the closest one up to the zone, section 11.2 `coveredBy`) that does not already send it to NextServer's tunnel covers it, the wildcard is recorded (`dns[].wildcard`) and NextServer creates a record for the name on its tunnel (as Route through Cloudflare); the wildcard is never changed. For every other domain `switch.hints` says the one change to make.
8. `reach`: each domain under a connected Cloudflare domain is checked as in section 11.2 (the identity path fetched through Cloudflare), every 5 seconds for up to 60 seconds until it reaches NextServer. The results are `switch.checks`. A domain that does not reach NextServer does not fail Switch over: the import is `switched` with `switch.warning` true, the step's `message` names the domain and the reason, and the site page offers Check again (`POST /api/imports/{id}/check`) and Switch back. Skipped when no domain is under a connected domain.

**Switch back** (the UI says that anything written to the NextServer site since Switch over is not copied back):

1. `domains`: each repointed DNS record is put back to its original target (NextServer's record is removed first); for a `dns` entry with `wildcard` only NextServer's record is removed, so the wildcard answers again. Then the domains Switch over attached are detached.
2. `restart_policy`: each container's recorded restart policy is restored.
3. `start`: the containers that were running are started, database and Redis first. A container that publishes the sites port NextServer now listens on is not started: the step fails with "The Docker container … needs port 80, which NextServer's sites now use. Change NextServer's sites port in Settings, then try again."

The NextServer site and its data stay as they are.

### 15.4 Events

| Event | Data | When |
|---|---|---|
| `import` | Import | An import was started, a step started or ended, or a job stopped or finished |
| `import.deleted` | `{ "id": "3" }` | Done with Docker, Remove this import, or the site of an import that changed nothing in Docker was deleted |

A `site` event follows every change of a site's `import`.

### 15.5 Copy the database from Docker again

For a site imported from Docker whose app can't reach its database (SPEC section 20). Both need the site's import record: after "Done with Docker" they are 404 `not_found`, and the deploy page doesn't offer them.

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/sites/{name}/docker-database` | | `{ "database": Database \| null, "address": DatabaseAddress \| null }`. The import's compose project is scanned again (by container name, then by published port as in section 15.1) and the database checks run in the container found. `database` is that plan's `database` (the copy is offered when its `verdict` is `ok`), `address` its `databaseAddress`. 404 without an import record; 502 `docker_error` when Docker can't be reached |
| `POST /api/sites/{name}/docker-database/copy` | | The same object, after the copy. "Copy the database from Docker": the import's database step again, while the request waits: the site's database is created if it has none (its connection string goes into the setting the database was found from when that held a URL, else `DATABASE_URL`), the other `replaced` database settings point at it, and the data is copied and restored as in the import. The import record's plan then holds the database (so Switch over copies it again and stops it unless shared), and `withoutDatabase` and `emptyDatabase` are cleared. Deploys wait for it. 409 `invalid_state` when no Postgres container matches (`address.message`), its check failed, a job of the import runs, or the built-in database server is off; 409 `docker_changed` when the web container is not the imported one |

## 15a. Import from IIS

Moving sites from an IIS server, where IIS terminates HTTPS with certificates in Local Computer, Personal and reverse-proxies (URL Rewrite and Application Request Routing) to Node apps run by PM2, or serves a static folder, to NextServer on the same server (SPEC section 18). It follows Import from Docker (section 15): a read-only plan, an import that changes nothing in IIS or PM2, then Switch over, Switch back and "Done with IIS". Imports from IIS are records of the same kind as Docker's (`kind` `iis`), with the same states, actions and routes (sections 15.2 and 15.3).

Plans, imports and events never hold a setting value: settings are named, never shown. Values are read again from the PM2 app's `dump.pm2` by the import job and kept in memory only.

### 15a.1 IIS and the plan: `/api/iis`

What is read (nothing is changed): `%windir%\System32\inetsrv\config\applicationHost.config` (sites, applications, physical paths, bindings with `certificateHash` and `certificateStoreName`, `serverAutoStart`, and `<location path="<site>">` rewrite rules), each site's root `web.config` (URL Rewrite rules, following a rules `configSource` file in the same folder; handlers; `system.web`), and PM2: each `C:\Users\<user>\.pm2\dump.pm2` and the one in the machine environment's `PM2_HOME`.

**IISStatus**

```json
{ "state": "ok", "message": null, "sites": [IISSite], "pm2": [PM2Home], "problems": [] }
```

| Field | Notes |
|---|---|
| `state` | `ok`; `not_installed` (no IIS on this server: `message` says so and the import screen offers nothing else), `error` (`applicationHost.config` can't be read; `message` says why), `unavailable` (this NextServer has no IIS import) |
| `sites` | One IISSite per IIS site, in `applicationHost.config` order |
| `pm2` | The PM2 homes found: `{ "path", "user", "profile", "machine", "apps": ["shop"], "command": { "path": "C:\\Users\\svc-web\\AppData\\Roaming\\npm\\pm2.cmd", "how": "npm global folder of svc-web (…)" } \| null, "problem" }`. `command` is how Switch over runs pm2 for that home: the `prefix` in the user's `.npmrc`, else the user's npm global folder (`<profile>\AppData\Roaming\npm\pm2.cmd`), else `pm2.cmd` on the machine PATH; `problem` says it wasn't found |
| `problems` | `dump.pm2` files that could not be read |

**IISSite**: `{ "plan": Plan, "nameTaken": false, "import": ImportSummary | null }`. `nameTaken`: a site named `plan.name` exists. `import`: this IIS site's import NextServer keeps, if any.

**Plan** (an IIS site's plan, stored with its import; like the Docker plan, empty optional fields are left out and lists are always present):

| Field | Notes |
|---|---|
| `site`, `siteId` | The IIS site's name and id |
| `name` | Suggested site name (the IIS site's name made valid) |
| `kind` | `node` (a URL Rewrite rule rewrites to `http://localhost:<port>` or `127.0.0.1`, and a PM2 app serves that port), `static` (no such rule; files in the physical path), or `unsupported` with `reason`: a rewrite to another server, a local port no PM2 app serves ("It forwards to port 4000, which java.exe (process 4242) uses, not PM2."), iisnode, ASP.NET Core, classic ASP.NET (`system.web` in `web.config`, `.aspx`/`.asmx`/`.ashx`/`.svc`/`Global.asax`, or `bin` with DLLs), PHP, classic ASP, an empty or unreadable folder |
| `serverAutoStart`, `physicalPath` | As in IIS (`physicalPath` with `%VARIABLES%` expanded) |
| `bindings` | The site's http and https bindings: `{ "protocol", "ip" (left out for all addresses), "port", "host", "sni", "thumbprint", "store" }` |
| `domains` | The bindings' host names, in order. `anyName` notes bindings with no host name ("Answers any name on port 8443 at 10.0.0.6."): the review asks for the names |
| `upstream` | `{ "rule", "url", "host", "port", "local" }`: the first Rewrite rule whose action is an `http(s)://host[:port]` URL (not a server variable such as `{HTTP_HOST}`) |
| `pm2` | The PM2 app serving the upstream port: `{ "name", "id", "home": { "path", "user", "profile", "machine" }, "cwd", "script", "command" (interpreter, script and arguments, shown beside the detected start command), "status" (as PM2 saved it), "matchedBy", "pm2": { "path", "how" } }`. `matchedBy`: `env` (its `PORT` setting), `args` (a `-p`/`--port` argument), `listener` (the process listening on the port, from the TCP table, has the app's script, else its folder, in its command line). Among several, an app saved `online` wins |
| `source` | `{ "path", "repo", "branch", "commit" }`: the folder the site is made from (the PM2 app's `pm_cwd`, or the physical path), as a folder site. `repo` (`owner/name`) and `branch` when the folder is the top of a Git clone of a GitHub repo: the site's `suggestedRepo` ("Link <repo> for automatic deploys", section 5.1) |
| `detect` | What inspecting the folder found, as on Add site: `{ "type", "rootDir", "packageManager", "nodeVersion", "installCommand", "buildCommand", "startCommand", "outputDir", "problems" }`; `buildCommandFrom` and `detectedBuildCommand` as on Add site (`buildCommandFrom`, `packageBuildCommand`) |
| `requirements` | What this app needs, from the folder (section 5.9), checked against this server; a `cant_run` line blocks the import unless its ID is in `notNeeded` |
| `settings` | The PM2 app's environment by name: `{ "name", "decision": "kept" \| "dropped", "reason", "secret" }`. Dropped (`reason`): `port` (`PORT`: NextServer assigns ports), `pm2` (PM2's own: `PM2_*`, `npm_*`, `pm_id`, `unique_id`, `NODE_APP_INSTANCE`, …), `windows` (set by Windows for the user who started PM2: `PATH`, `APPDATA`, `USERPROFILE`, `COMPUTERNAME`, …), `nextserver` (`NODE_ENV`, `HOSTNAME`, reserved names), `machine` (equal to this server's own environment: the service's with the machine variables from the registry), `invalid`. `secret` marks names that look like a password or key |
| `envFiles` | Real `.env` files in the folder: `{ "file", "folder", "names" }`; the review offers them as Add site does (`importEnvFiles` below) |
| `https` | `{ "port", "address" }` (`address` left out for all addresses): HTTPS on this server (section 11a) is turned on with the first HTTPS binding's port and address at Switch over. Other HTTPS bindings on another port or address are listed under `attention` |
| `certificates` | Each HTTPS binding's certificate: `{ "hostname" (left out for a binding with no host name: it is used for the typed names it covers), "thumbprint", "store", "subject", "issuer", "notAfter", "names", "found", "problem" }`. `found`: in Local Computer, Personal, valid now, with a private key. A certificate in another store (`WebHosting`) or the central certificate store is a `problem` |
| `ports` | What Switch over waits for: `{ "protocol": "https", "port", "address" }`, and `{ "protocol": "http", "port" }` (the sites port) when an HTTP binding of the site is on NextServer's sites port |
| `conflicts` | Other IIS sites bound to one of `ports` (the same port at an overlapping address; the sites port at any address, since NextServer's sites port listens on all): `{ "site", "port", "address", "bindings": ["https *:443:"], "importing" }`. Switch over can't free that port while they run: import them too (`importing` marks those with an import), or use another IP address |
| `attention` | `[{ "kind", "message" }]`: applications other than `/` (not imported), plain HTTP on another port than the sites port, other HTTPS bindings, certificate problems, pm2 not found, a PM2 app saved as stopped or in cluster mode, a static folder that holds a Node project |
| `fingerprint` | What the plan was made from (bindings, folder, rewrite target, PM2 app and its setting names). An import is refused with `iis_changed` when it differs |

| Method and path | Body | Returns |
|---|---|---|
| `GET /api/iis` | | IISStatus. Inspects each site's folder (a few seconds with many sites) |
| `POST /api/iis/plan` | `{ "site": "Shop" }` | IISSite. 400 `invalid_input` (`fields.site`) without a site; 404 when IIS has no such site; 409 `invalid_state` when IIS isn't installed |

### 15a.2 Imports from IIS

Started with `POST /api/imports` and `"kind": "iis"`:

```json
{ "kind": "iis", "site": "Shop", "fingerprint": "v1:…", "name": "shop", "domains": ["shop.example.com"], "importEnvFiles": true }
```

- `site` and `fingerprint` (the reviewed plan's) are required; the site is planned again and a different fingerprint is 409 `iis_changed`. A plan of kind `unsupported` is 409 `invalid_state` with its reason; an IIS site that already has an import is 409 `invalid_state`.
- `name`: the site's name (409 `name_taken` when a site or another import has it). `domains`: attached at Switch over (left out: the plan's), with the rules of a site's domains. `importEnvFiles` (default `false`): copy the values of the folder's `.env` files too (the PM2 app's settings win).
- Other Import body fields are ignored.

The Import object (section 15.2) has `kind` `iis`, `project` the IIS site's name, `plan` `null` and `iis` the Plan. `choices.importEnvFiles` records the choice. `switch.iis` says what Switch over changed: `{ "pm2": { "name", "home", "wasOnline", "stopped" }, "site": { "name", "serverAutoStart", "state", "autoStartChanged", "stopped" } (as recorded before the change), "https": { "wasEnabled", "port", "address", "changed" }, "certificates": ["shop.example.com"] }`; `switch.containers`, `dns` and `hints` are empty.

**The import job** (IIS and PM2 keep serving; nothing in them changes; no command runs):

1. `check_iis`: the site is planned again and must match the plan (`changed` otherwise, before anything is made); the kept settings' values are read from `dump.pm2`. The step's message names domains without a usable certificate.
2. `site`: the site is created from the folder (a folder site: copied at each deploy) with the kept settings (and the `.env` files' when chosen), the type and commands from inspection, and the clone's GitHub repo as `suggestedRepo`. No domains.
3. `deploy`: as for Docker. The site serves on `http://<name>.localhost` only.

**Switch over** (steps `check_iis`, `stop_pm2`, `stop_iis`, `ports`, `domains`, `reach`; each change is recorded before it is made):

1. `check_iis`: the IIS site still exists.
2. `stop_pm2`: whether the app runs is recorded (`pm2 jlist`, else its saved status), then `pm2 stop <name>` and `pm2 save`, run as `cmd.exe /d /s /c "<pm2.cmd>" "stop" "<name>"` with that home's `PM2_HOME` and, for a user's home, that user's `USERPROFILE`, `APPDATA` and `LOCALAPPDATA`. Skipped for a static site. A name with characters other than letters, digits, space and `._@:+-` is refused (stop it by hand).
3. `stop_iis`: `serverAutoStart` (from `applicationHost.config`) and the state (`appcmd list site /site.name:<site> /text:state`) are recorded, then `appcmd set site /site.name:<site> /serverAutoStart:false` and `appcmd stop site /site.name:<site>` (not when it was stopped already), so its bindings are released and it stays stopped after a reboot.
4. `ports`: HTTPS on this server is turned on at the plan's `https` port and address (its settings before are recorded), retrying every second for up to 30 seconds; when the sites port is one of the site's HTTP bindings' ports, the proxy takes it the same way. Still taken → `port_busy` with section 17's message naming the holder ("Port 443 is used by IIS site Default Web Site. …"), offering Try again or Switch back. When HTTPS on this server already listens on another port or address, the step fails (`step_failed`) rather than moving it.
5. `domains`: the import's domains are attached, and each gets its certificate as a Windows certificate store source with Follow renewals (section 11a.2): its binding's, else a binding with no host name whose certificate covers it. A name without one is named in the step's message (choose one on the site's HTTPS settings).
6. `reach`: each domain is checked at this server's own address with the identity path of section 11.2: over HTTPS at the HTTPS listener's address and port when it has a certificate, else over the sites port, every 5 seconds for up to 60 seconds. The results are `switch.checks`; a name that fails leaves the import `switched` with `switch.warning`, and Check again (`POST /api/imports/{id}/check`) checks once more. The certificate is not verified; the HMAC answer is the proof, and a name without a certificate fails the handshake.

**Switch back** (steps `domains`, `https`, `start_iis`, `start_pm2`): the domains Switch over attached are detached (they lose their HTTPS settings); HTTPS on this server's recorded settings are restored when Switch over changed them, unless another switched import from IIS uses it; the IIS site is started when it was running (`appcmd start site`) and `serverAutoStart` restored; when the PM2 app ran, `pm2 restart <name>` and `pm2 save`. An IIS site with an HTTP binding on the port NextServer's sites now use is not started: the step fails with "The IIS site … needs port 80, which NextServer's sites now use. Change NextServer's sites port in Settings, then try again."

**Done with IIS** (`POST /api/imports/{id}/done`) forgets the record; nothing in IIS or PM2 is deleted. **Remove this import** (`DELETE`) deletes the site before Switch over. Both as in section 15.3.
