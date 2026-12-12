// In-browser implementation of docs/api.md for `pnpm dev`. Never shipped:
// main.tsx only imports it behind the __MOCK__ build flag.
//
// URL switches (first load only): ?mock=setup (first run), ?mock=login,
// ?mock=empty (signed in, no sites), ?mock=port80 (port 80 is taken by
// Windows, so the sites port isn't listening). Any 8+ character password
// works. Ports 80 (in port80 mode) and 8080 count as taken by another
// program.
//
// ?pg=off|enabling|runtime|failed|crashed|movefail sets the built-in
// database server's starting state (default: running, and "shop" has a
// database). Data folders starting with E:\ or containing "fail" fail to
// move; port 5432 is taken; "nodownload" in the folder fails the download.
//
// ?bk=none|healthy|failed|network|restoring|restorefailed sets shop's
// backups (see the Backups section below). No backup password is set at
// first; the seeded files' settings open with "correct horse battery".
//
// ?cf=off|signin|connected|reconnecting|failed|crashed|conflict|leftover|update|token
// sets Cloudflare Tunnel's state (default connected; see the Cloudflare
// section below).
//
// Redis: crm runs one, billing's is nearly full, shop uses its own
// REDIS_URL. A source whose name has "queue" or "redis" uses Redis (the
// add-site form offers one), and its deploy fails asking for REDIS_URL
// while Redis is off.
//
// ?gh=off|signin|connected|norepos|needs|ratelimited|token|sso|expired sets
// the GitHub connection (default connected; off with ?mock=setup or empty).
// A started sign-in completes by itself after about 8 seconds. See the
// GitHub section below, and the Secrets section for export and import.
//
// ?dk=running|not_running|not_answering|access_denied|too_old|error|unavailable|empty
// sets Docker's state (default running) and ?imp=…|none seeds the site
// "notes" with an import from Docker in that state (default imported).
// ?ghaccess=ok|no_access|not_found|branch_missing|error and ?ghrel=same|
// local_behind|local_ahead_or_different|unknown set the review's GitHub check
// of the projects storefront and wiki (combine with ?gh=off for
// not_signed_in); branch_missing puts storefront's clone on the branch
// codex/complete-edition-art, which is gone from GitHub. The recipes project
// takes Node 20 from its Dockerfile; with ?pg=off its review offers "Turn on
// the database server". An import's "Build and start" shows its deploy's own
// steps. A site whose name contains "native" fails its install compiling
// native modules (error.nativeBuild). See the Import from Docker section
// below.
//
// ?deploy=release_fails|script_missing and ?tags=on|none: Try again from
// Release, the release command's folder and tag following (see "Commands,
// Try again and tags" near the end). ?imp=release_failed: the import's
// deploy failed at its release command, so Try again resumes it.

import { setTransport, type EventSourceLike } from "../api/transport";
import { installHttpsMock } from "./https";
import { blockedBy, decorateIISPlan, decorateInspection, decoratePlan, installRequirementsMock } from "./requirements";
import type {
  EnvHint,
  EnvLine,
  ProjectEnv,
  BackupActive,
  BackupContents,
  BackupFile,
  BackupOverride,
  BackupPart,
  BackupProblem,
  BackupRun,
  BackupSettings,
  BackupStep,
  PartResult,
  RestorePlan,
  SiteBackups,
  AutoDeploy,
  Cloudflare,
  GitHub,
  GitHubRepo,
  GitHubAccess,
  GitHubTag,
  CommandCheck,
  ImportSource,
  ImportPreview,
  ExistingRecord,
  PublicHost,
  PublicHostState,
  CloudflareProblem,
  CloudflareDiagnostics,
  CloudflareRoutes,
  CoveredBy,
  Deploy,
  Suggestion,
  DeployStep,
  DeploySummary,
  Download,
  Database,
  Inspection,
  RepoSize,
  LogLine,
  Postgres,
  PostgresStep,
  ProxyState,
  Redis,
  Release,
  Settings,
  Site,
  SiteConfig,
  SiteProcess,
  StatsEvent,
  BackgroundCandidate,
  BackgroundProcessConfig,
  SourceInput,
  StepName,
  SystemInfo,
  Tool,
  WorkspaceApp,
  DockerContainer,
  DockerPlanResponse,
  DockerProject,
  DockerStatus,
  Import,
  IISPlan,
  IISSite,
  IISStatus,
  PM2Command,
  PM2Home,
  ImportNameCheck,
  ImportStep,
  ImportSummary,
  Plan,
  PlanService,
  PlanStop,
} from "../api/types";
import { exampleVars } from "../lib/projectEnv";
import { isPathSetting, storagePathFor } from "../lib/storagePath";
import {
  DAY,
  HOUR,
  MIN,
  ago,
  commit,
  crashLog,
  deployLogFor,
  err,
  history,
  mixedHistory,
  newId,
  workerCrashLog,
  workerLine,
  nextConfig,
  nodeConfig,
  out,
  pastDeploy,
  randomSha,
  release,
  requestLine,
  staticConfig,
  stepsFor,
  sys,
} from "./seed";

// ---- State --------------------------------------------------------------

const mode = new URLSearchParams(location.search).get("mock");
// ?pg=off|enabling|runtime|failed|crashed|movefail picks the built-in database's state; default running.
let pgScenario: string | null = new URLSearchParams(location.search).get("pg");
const csrf = Math.random().toString(36).slice(2);

const db = {
  password: mode === "setup" ? null : "password",
  authed: mode !== "setup" && mode !== "login",
  settings: { proxyPort: 80, adminPort: 7080, logs: { maxFileMB: 10, keepFiles: 5 } } as Omit<Settings, "proxy">,
  proxyListening: mode !== "port80",
  tools: [] as Tool[],
  downloads: [] as Download[],
  sites: new Map<string, Site>(),
  deploys: new Map<string, Deploy[]>(), // newest first
  releases: new Map<string, Release[]>(), // newest first
  env: new Map<string, Map<string, { value: string; updatedAt: string }>>(),
  /** Example-file names hidden on the environment page (PUT /env/hidden). */
  envHidden: new Map<string, Set<string>>(),
  logs: new Map<string, LogLine[]>(),
  deployLogs: new Map<string, LogLine[]>(),
  queue: [] as string[], // deploy ids waiting
  running: null as string | null,
  startedAt: ago(3 * DAY + 4 * HOUR),
};

/** Each site's Redis (section 10.4), by site; a site without one has no entry. */
const redisDb = new Map<string, Redis>();

function summary(d: Deploy): DeploySummary {
  return {
    id: d.id,
    number: d.number,
    status: d.status,
    trigger: d.trigger,
    step: d.steps.find((s) => s.status === "running")?.name ?? null,
    failedStep: d.steps.find((s) => s.status === "failed")?.name ?? null,
    queuePosition: d.queuePosition,
    startedAt: d.startedAt,
    finishedAt: d.finishedAt,
  };
}

function localUrl(name: string) {
  return `http://${name}.localhost${db.settings.proxyPort === 80 ? "" : `:${db.settings.proxyPort}`}`;
}

function seed() {
  db.tools = [
    { name: "node", version: "22.12.0", sizeBytes: 98_566_144, usedBy: [] },
    { name: "node", version: "20.18.1", sizeBytes: 91_226_112, usedBy: [] },
    { name: "pnpm", version: "10.4.1", sizeBytes: 61_865_984, usedBy: [] },
  ];
  if (mode === "setup" || mode === "empty") {
    db.tools = [];
    return;
  }

  const mk = (s: Partial<Site> & Pick<Site, "name" | "type" | "source" | "config">): Site => ({
    state: "running",
    stateChangedAt: ago(2 * DAY),
    serving: true,
    localUrl: localUrl(s.name),
    workspace: false,
    domains: [],
    release: null,
    process: null,
    crash: null,
    activeDeploy: null,
    lastDeploy: null,
    pending: null,
    processes: [],
    warning: null,
    autoDeploy: null,
    alert: null,
    projectEnv: null,
    envFiles: [],
    redis: { state: "off", needed: false, reason: null, ownUrl: false, full: false },
    import: null,
    suggestedRepo: null,
    createdAt: ago(40 * DAY),
    ...s,
  });

  const add = (site: Site, deploys: Deploy[], env: Record<string, string>, logs: LogLine[]) => {
    db.sites.set(site.name, site);
    db.deploys.set(site.name, deploys);
    const rels = deploys.filter((d) => d.status === "succeeded" && d.trigger !== "rollback").slice(0, 4).map(release);
    db.releases.set(site.name, rels);
    const ok = deploys.find((d) => d.status === "succeeded");
    if (ok && !site.release) site.release = rels.find((r) => r.id === ok.releaseId) ?? rels[0] ?? null;
    // shop's build makes a standalone server (output: "standalone").
    if (site.name === "shop" && site.release) site.release = { ...site.release, standaloneBuilt: true };
    const finished = deploys.find((d) => d.status !== "running" && d.status !== "queued");
    if (finished) site.lastDeploy = summary(finished);
    db.env.set(site.name, new Map(Object.entries(env).map(([k, v]) => [k, { value: v, updatedAt: ago(5 * DAY) }])));
    db.logs.set(site.name, logs);
  };

  // shop: healthy Next.js site on a domain, chatty logs.
  {
    const s = mk({
      name: "shop",
      type: "nextjs",
      source: { kind: "github", url: "https://github.com/acme/shop", branch: "main" },
      config: nextConfig({ releaseCommand: "pnpm db:migrate" }),
      domains: ["shop.example.com", "www.shop.example.com"],
      process: { pid: 11234, port: 4012, startedAt: ago(3 * DAY + 4 * HOUR), memoryBytes: 187_695_104, cpuPercent: 1.4, restarts: 0 },
    });
    const ds = [
      pastDeploy(s, 14, { status: "succeeded", trigger: "push", msAgo: 3 * DAY + 4 * HOUR, commit: commit("Add size guide to product pages", 3 * DAY + 5 * HOUR) }),
      pastDeploy(s, 13, { status: "succeeded", trigger: "push", msAgo: 6 * DAY, commit: commit("Fix cart total rounding", 6 * DAY + HOUR, "Sam Lee") }),
      pastDeploy(s, 12, { status: "failed", trigger: "push", msAgo: 6 * DAY + 2 * HOUR, commit: commit("Upgrade to Next 16", 6 * DAY + 3 * HOUR, "Sam Lee"), failAt: "build" }),
      pastDeploy(s, 11, { status: "succeeded", msAgo: 11 * DAY, commit: commit("New hero image", 11 * DAY + HOUR) }),
      pastDeploy(s, 10, { status: "succeeded", msAgo: 19 * DAY, commit: commit("Holiday banner", 19 * DAY + HOUR) }),
    ];
    add(
      s,
      ds,
      {
        DATABASE_URL: "postgres://shop:s3cr3t@localhost:5433/shop",
        STRIPE_SECRET_KEY: "sk_test_51Nf…",
        NEXT_PUBLIC_SITE_URL: "https://shop.example.com",
        AUTH_SECRET: "q3Jk9v0mXo2bL8wZ1yT4hP6sR5uN7cD0eF2gH4iJ6kA=",
        SMTP_HOST: "smtp.postmarkapp.com",
        SMTP_USER: "orders@example.com",
        SMTP_PASSWORD: "pm-7f3a…",
        REDIS_URL: "redis://localhost:6379",
        S3_BUCKET: "acme-shop-uploads",
        LEGACY_API_TOKEN: "tok_2b9…",
      },
      history(1400, 3 * HOUR),
    );
    s.projectEnv = projectEnvFrom(".env.production.example", SHOP_EXAMPLE, [{ file: ".env.example", text: SHOP_DEV_EXAMPLE }]);
    db.envHidden.set(s.name, new Set(["GITHUB_CLIENT_ID", "GITHUB_CLIENT_SECRET", "ALGOLIA_APP_ID", "ALGOLIA_ADMIN_KEY", "NEXT_PUBLIC_ALGOLIA_SEARCH_KEY"]));
    for (const l of exampleVars(s.projectEnv)) l.asked = l.name === "STRIPE_WEBHOOK_SECRET" || l.name === "ALGOLIA_ADMIN_KEY";
    // Uses Redis, but through its own REDIS_URL (Redis here is off).
    s.redis = { ...s.redis, needed: true, reason: "ioredis" };
    syncProjectEnv(s);
  }

  // blog: a deploy in progress while the old version keeps serving.
  {
    const s = mk({
      name: "blog",
      type: "nextjs",
      source: { kind: "folder", path: "C:\\Sites\\blog" },
      config: nextConfig({ installCommand: "npm ci", buildCommand: "npm run build" }),
      state: "deploying",
      process: { pid: 9920, port: 4020, startedAt: ago(26 * HOUR), memoryBytes: 142_118_912, cpuPercent: 0.6, restarts: 0 },
    });
    const ds = [
      pastDeploy(s, 8, { status: "succeeded", msAgo: 26 * HOUR, commit: null }),
      pastDeploy(s, 7, { status: "succeeded", msAgo: 9 * DAY, commit: null }),
    ];
    add(s, ds, { NEXT_PUBLIC_GA_ID: "G-4XK2L9" }, history(300, 26 * HOUR));
    queueDeploy(s, "manual", 9, true);
  }

  // docs: static site.
  {
    const s = mk({
      name: "docs",
      type: "static",
      source: { kind: "github", url: "https://github.com/acme/docs", branch: "main" },
      config: staticConfig(),
      domains: ["docs.example.com"],
    });
    const ds = [pastDeploy(s, 31, { status: "succeeded", msAgo: 2 * HOUR, commit: commit("Document the export button", 2 * HOUR + 10 * MIN, "Priya N.") })];
    add(s, ds, {}, []);
  }

  // api: crashed after five attempts.
  {
    const s = mk({
      name: "api",
      type: "node",
      source: { kind: "github", url: "https://github.com/acme/api", branch: "main" },
      config: nodeConfig(),
      state: "crashed",
      stateChangedAt: ago(3 * MIN),
      serving: false,
      crash: { exitCode: 1, at: ago(3 * MIN), count: 5, retryAt: null },
      domains: ["api.example.com"],
    });
    const ds = [
      pastDeploy(s, 4, { status: "succeeded", msAgo: 40 * MIN, commit: commit("Read config from environment", 45 * MIN, "Sam Lee") }),
      pastDeploy(s, 3, { status: "succeeded", msAgo: 8 * DAY, commit: commit("Rate limit search", 8 * DAY + HOUR, "Sam Lee") }),
    ];
    add(s, ds, { PORT_HINT: "unused" }, [...history(200, 2 * HOUR), ...crashLog()]);
  }

  // landing: an app of a Turborepo workspace; running, but the last update failed at build.
  {
    const s = mk({
      name: "landing",
      type: "nextjs",
      source: { kind: "github", url: "https://github.com/acme/landing", branch: "main" },
      workspace: true,
      config: nextConfig({ rootDir: "apps/web", buildCommand: "pnpm exec turbo run build --filter=@acme/web... --env-mode=loose" }),
      domains: ["example.com"],
      process: { pid: 7712, port: 4044, startedAt: ago(9 * DAY), memoryBytes: 121_634_816, cpuPercent: 0.2, restarts: 1 },
    });
    const ds = [
      pastDeploy(s, 6, {
        status: "failed",
        trigger: "push",
        msAgo: 25 * MIN,
        commit: commit("Pricing page redesign", 30 * MIN),
        failAt: "build",
        errorMessage: "The build failed. The previous version is still running.",
      }),
      pastDeploy(s, 5, { status: "succeeded", msAgo: 9 * DAY, commit: commit("Update testimonials", 9 * DAY + HOUR) }),
      pastDeploy(s, 4, { status: "succeeded", msAgo: 14 * DAY, commit: commit("Launch", 14 * DAY + HOUR) }),
    ];
    add(s, ds, { NEXT_PUBLIC_PLAN_PRICE: "29" }, history(500, 9 * HOUR));
    const failed = ds[0]!;
    // An automatic deploy of a pushed commit failed: the dashboard and site page say so.
    s.alert = { code: "auto_deploy_failed", deployId: failed.id, number: failed.number, step: "build", message: failed.error!.message, commit: failed.source.commit, at: failed.finishedAt! };
    db.deployLogs.set(failed.id, [
      ...deployLines(s, "fetch"),
      ...deployLines(s, "install"),
      out("$ pnpm exec turbo run build --filter=@acme/web... --env-mode=loose"),
      out("@acme/web:build:    ▲ Next.js 16.1.2"),
      out("   Creating an optimized production build ..."),
      err("Failed to compile."),
      err("./app/pricing/page.tsx:42:17"),
      err("Type error: Property 'yearly' does not exist on type 'Plan'."),
      err("  40 |   return ("),
      err("  41 |     <PriceCard"),
      err("> 42 |       price={plan.yearly}"),
      err("     |                 ^"),
      sys("Build exited with code 1."),
    ]);
  }

  // crm: a workspace site with a website and two healthy background processes.
  {
    const s = mk({
      name: "crm",
      type: "nextjs",
      source: { kind: "github", url: "https://github.com/acme/crm", branch: "main" },
      workspace: true,
      config: nextConfig({
        rootDir: "apps/web",
        buildCommand: "pnpm exec turbo run build --filter=@acme/web... --filter=@acme/worker... --filter=@acme/scheduler... --env-mode=loose",
        backgroundProcesses: [
          { name: "worker", folder: "apps/worker", command: "pnpm start" },
          { name: "scheduler", folder: "apps/scheduler", command: "pnpm start" },
        ],
      }),
      domains: ["crm.example.com"],
      process: { pid: 8120, port: 4060, startedAt: ago(2 * DAY + 3 * HOUR), memoryBytes: 164_626_432, cpuPercent: 0.9, restarts: 0 },
    });
    s.processes = [
      bgProcess("worker", { pid: 8188, startedAt: ago(2 * DAY + 3 * HOUR), memoryBytes: 92_274_688, cpuPercent: 0.4 }),
      bgProcess("scheduler", { pid: 8204, startedAt: ago(2 * DAY + 3 * HOUR), memoryBytes: 61_865_984, cpuPercent: 0.1 }),
    ];
    const ds = [
      pastDeploy(s, 22, { status: "succeeded", msAgo: 2 * DAY + 3 * HOUR, commit: commit("Send a welcome email after sign-up", 2 * DAY + 4 * HOUR) }),
      pastDeploy(s, 21, { status: "succeeded", msAgo: 5 * DAY, commit: commit("Contact import from CSV", 5 * DAY + HOUR, "Sam Lee") }),
    ];
    add(s, ds, { DATABASE_URL: "postgres://crm:s3cr3t@localhost:5433/crm" }, mixedHistory(900, 4 * HOUR, ["worker", "scheduler"]));
    // Its worker uses BullMQ through NextServer's Redis.
    s.redis.needed = true;
    s.redis.reason = "bullmq";
    redisOn(s, { usedMemoryBytes: 3_407_872, keys: 1284, startedAt: ago(2 * DAY + 3 * HOUR) });
  }

  // billing: the website runs, but its worker kept crashing.
  {
    const s = mk({
      name: "billing",
      type: "nextjs",
      source: { kind: "github", url: "https://github.com/acme/billing", branch: "main" },
      workspace: true,
      config: nextConfig({
        rootDir: "apps/web",
        buildCommand: "pnpm exec turbo run build --filter=@acme/web... --filter=@acme/worker... --env-mode=loose",
        backgroundProcesses: [{ name: "worker", folder: "apps/worker", command: "pnpm start" }],
      }),
      domains: ["billing.example.com"],
      process: { pid: 6630, port: 4071, startedAt: ago(7 * HOUR), memoryBytes: 151_519_232, cpuPercent: 0.7, restarts: 0 },
      warning: { code: "background_crashed", process: "worker", message: "It crashed 5 times in 2 minutes, so NextServer stopped restarting it." },
    });
    s.processes = [
      bgProcess("worker", {
        state: "crashed",
        restarts: 4,
        lastError: "Error: connect ECONNREFUSED 127.0.0.1:5432",
        crash: {
          exitCode: 1,
          at: ago(6 * MIN),
          count: 5,
          retryAt: null,
          suggestions: [
            suggestion({
              code: "unreachable",
              line: "Error: connect ECONNREFUSED 127.0.0.1:5432",
              message: "The app couldn't reach 127.0.0.1:5432 from DATABASE_URL.",
              action: "open_setting",
              setting: "DATABASE_URL",
              address: "127.0.0.1:5432",
              database: true,
            }),
          ],
        },
      }),
    ];
    const ds = [pastDeploy(s, 9, { status: "succeeded", msAgo: 7 * HOUR, commit: commit("Retry failed card payments", 7 * HOUR + 20 * MIN) })];
    add(s, ds, { DATABASE_URL: "postgres://billing:s3cr3t@localhost:5432/billing" }, [...mixedHistory(500, 7 * HOUR, ["worker"]), ...workerCrashLog("worker")]);
    // Its Redis is nearly full (64 MB cap).
    s.redis.needed = true;
    s.redis.reason = "bullmq";
    redisOn(s, { maxMemoryBytes: 64 << 20, usedMemoryBytes: 61_865_984, keys: 48_210, startedAt: ago(7 * HOUR) });
  }

  // inventory: its DATABASE_URL points at a Postgres server this PC can't
  // reach (it lived in Docker on the developer's PC); the update waited and
  // failed. The deploy page offers a NextServer database instead.
  {
    const s = mk({
      name: "inventory",
      type: "nextjs",
      source: { kind: "folder", path: "C:\\Sites\\inventory" },
      config: nextConfig({ installCommand: "npm ci", buildCommand: "npm run build" }),
      process: { pid: 5120, port: 4090, startedAt: ago(5 * DAY), memoryBytes: 133_169_152, cpuPercent: 0.3, restarts: 0 },
    });
    const ds = [
      pastDeploy(s, 3, { status: "failed", msAgo: 12 * MIN, commit: null, failAt: "health", errorCode: "health_failed" }),
      pastDeploy(s, 2, { status: "succeeded", msAgo: 5 * DAY, commit: null }),
    ];
    add(s, ds, { DATABASE_URL: "postgresql://inventory:hunter2@10.0.0.249:5432/inventory", AUTH_SECRET: "c2VjcmV0LXNlY3JldC1zZWNyZXQ=" }, history(200, 5 * DAY));
    s.projectEnv = projectEnvFrom(".env.example", INVENTORY_EXAMPLE);
    syncProjectEnv(s);
    failUnreachable(s, ds[0]!);
  }

  // jobs: a queue worker site whose own REDIS_URL names the Docker service
  // "redis"; NextServer's Redis is off.
  {
    const s = mk({
      name: "jobs",
      type: "node",
      source: { kind: "github", url: "https://github.com/acme/jobs", branch: "main" },
      config: nodeConfig(),
      process: { pid: 5304, port: 4095, startedAt: ago(3 * DAY), memoryBytes: 88_604_672, cpuPercent: 0.2, restarts: 0 },
    });
    const ds = [
      pastDeploy(s, 5, { status: "failed", msAgo: 40 * MIN, commit: commit("Move queue settings to env", 45 * MIN), failAt: "health", errorCode: "health_failed" }),
      pastDeploy(s, 4, { status: "succeeded", msAgo: 3 * DAY, commit: commit("Retry failed jobs", 3 * DAY + HOUR) }),
    ];
    add(s, ds, { REDIS_URL: "redis://redis:6379/0" }, history(150, 3 * DAY));
    s.redis.needed = true;
    s.redis.reason = "bullmq";
    syncProjectEnv(s);
    failUnreachable(s, ds[0]!);
  }

  // clips: a Docker Compose project. Its release command writes the
  // generated secrets file to /secrets/app-secrets.json (the example
  // file's value), which doesn't exist here; the deploy page offers the
  // storage folder. Its own CLIP_TMP_DIR is a Docker path too.
  {
    const s = mk({
      name: "clips",
      type: "node",
      source: { kind: "folder", path: "C:\\Sites\\clips" },
      config: nodeConfig({ releaseCommand: "node scripts/init-secrets.mjs" }),
      process: { pid: 6012, port: 4100, startedAt: ago(2 * DAY), memoryBytes: 112_459_776, cpuPercent: 0.4, restarts: 0 },
    });
    const ds = [
      pastDeploy(s, 2, { status: "failed", msAgo: 25 * MIN, commit: null, failAt: "release", errorCode: "release_failed" }),
      pastDeploy(s, 1, { status: "succeeded", msAgo: 2 * DAY, commit: null }),
    ];
    add(s, ds, { DATABASE_URL: "postgres://clips:s3cr3t@localhost:5433/clips", CLIP_TMP_DIR: "/data/clips-tmp" }, history(120, 2 * DAY));
    s.projectEnv = projectEnvFrom(".env.example", CLIPS_EXAMPLE);
    syncProjectEnv(s);
    failMissingPath(s, ds[0]!);
    storageDb.set(s.name, { bytes: 0, files: 0 });
  }

  // portfolio: stopped by the user.
  {
    const s = mk({
      name: "portfolio",
      type: "static",
      source: { kind: "folder", path: "D:\\Projects\\portfolio" },
      config: staticConfig({ installCommand: "npm ci", buildCommand: "npm run build" }),
      state: "stopped",
      serving: false,
      stateChangedAt: ago(12 * DAY),
    });
    add(s, [pastDeploy(s, 3, { status: "succeeded", msAgo: 30 * DAY, commit: null })], {}, []);
  }

  // GitHub sites deploy on push, except crm (turned off by the user).
  for (const s of db.sites.values()) s.config.autoDeploy = s.source.kind === "github" && s.name !== "crm";
  autoCheckFailed.add("docs");

  // Which sites use which tools.
  for (const s of db.sites.values()) {
    syncProcesses(s);
    const node = db.tools.find((t) => t.name === "node" && t.version.startsWith(s.config.nodeVersion));
    node?.usedBy.push(s.name);
    if (s.config.installCommand.startsWith("pnpm")) db.tools.find((t) => t.name === "pnpm")?.usedBy.push(s.name);
  }
}

/** A background process entry of `processes`. */
function bgProcess(name: string, over: Partial<SiteProcess> = {}): SiteProcess {
  return {
    name,
    kind: "background",
    state: "running",
    pid: 10000 + Math.floor(Math.random() * 9000),
    startedAt: new Date().toISOString(),
    restarts: 0,
    memoryBytes: 70_000_000 + Math.floor(Math.random() * 30_000_000),
    cpuPercent: 0.3,
    lastError: null,
    crash: null,
    ...over,
  };
}

const stoppedBg = (p: SiteProcess): SiteProcess => ({ ...p, state: "stopped", pid: null, startedAt: null, memoryBytes: null, cpuPercent: null });

/** Rebuilds the website entry of `processes` from `process`/`state`, keeping the background entries. */
function syncProcesses(site: Site): Site {
  site.autoDeploy = autoDeployOf(site);
  if (site.type === "static") {
    site.processes = [];
    return site;
  }
  const bg = site.processes.filter((p) => p.kind === "background");
  const st = site.state === "deploying" ? (site.process ? "running" : "stopped") : site.state;
  const pr = site.process;
  const web: SiteProcess = {
    name: "web",
    kind: "web",
    state: st,
    pid: pr?.pid ?? null,
    startedAt: pr?.startedAt ?? null,
    restarts: pr?.restarts ?? 0,
    memoryBytes: pr?.memoryBytes ?? null,
    cpuPercent: pr?.cpuPercent ?? null,
    lastError: null,
    crash: site.crash,
  };
  site.processes = [web, ...bg];
  return site;
}

/** Starts every background process again (a site start, restart or deploy). */
function startBackground(site: Site) {
  const now = new Date().toISOString();
  site.processes = site.processes.map((p) => (p.kind === "background" ? bgProcess(p.name, { startedAt: now, lastError: p.lastError }) : p));
  if (site.warning) site.warning = null;
  for (const p of site.config.backgroundProcesses) appendLog(site.name, [sys("Started.", 0, p.name)]);
}

function deployLines(site: Site, step: StepName): LogLine[] {
  return [sys(`Step ${stepTitle(site, step)} started.`), ...deployLogFor(step, site).map((t) => out(t))];
}

/** The step's name in the deploy log ("Step build started."), as the server writes it. */
function stepTitle(site: Pick<Site, "source">, step: string): string {
  return step === "fetch" && site.source.kind === "folder" ? "copy files" : step;
}

/** A suggestion from the log (docs/api.md 6.1), with the fields a rule doesn't use left null. */
function suggestion(s: Pick<Suggestion, "code" | "line" | "message" | "action"> & Partial<Suggestion>): Suggestion {
  return { setting: null, address: null, database: false, extension: null, program: null, path: null, command: null, builtWith: null, node: null, ...s };
}

// ---- Event bus ----------------------------------------------------------

type Listener = (ev: MessageEvent<string>) => void;

class MockEventSource implements EventSourceLike {
  readyState = 0;
  onopen: ((ev: Event) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  private listeners = new Map<string, Set<Listener>>();
  readonly path: string;
  readonly query: URLSearchParams;

  constructor(url: string) {
    const u = new URL(url, location.origin);
    this.path = u.pathname;
    this.query = u.searchParams;
    window.setTimeout(() => this.connect(), 60);
  }

  private connect() {
    if (this.readyState === 2) return;
    if (!db.authed) {
      this.readyState = 2;
      this.onerror?.(new Event("error"));
      return;
    }
    this.readyState = 1;
    streams.add(this);
    this.onopen?.(new Event("open"));
    onStreamOpen(this);
  }

  addEventListener(type: string, fn: Listener) {
    let set = this.listeners.get(type);
    if (!set) this.listeners.set(type, (set = new Set()));
    set.add(fn);
  }

  send(type: string, data: unknown) {
    if (this.readyState !== 1) return;
    const ev = new MessageEvent(type, { data: JSON.stringify(data) });
    this.listeners.get(type)?.forEach((fn) => fn(ev));
  }

  close() {
    this.readyState = 2;
    streams.delete(this);
  }
}

const streams = new Set<MockEventSource>();
const clone = <T,>(v: T): T => structuredClone(v);

function emit(path: string, type: string, data: unknown) {
  for (const s of streams) if (s.path === path) s.send(type, clone(data));
}

const emitSite = (s: Site) => {
  // Redis shows "stopped" while its site is.
  const v = redisView(s);
  s.redis = { ...s.redis, state: v.state, ownUrl: v.ownUrl, full: v.full };
  emit("/api/events", "site", syncProcesses(s));
};
const emitDeploy = (d: Deploy) => {
  emit("/api/events", "deploy", d);
  emit(`/api/sites/${d.site}/deploys/${d.id}/stream`, "deploy", d);
};
const SYSTEM_HOLDER = "Windows (IIS or another system service)";
const portHolder = (p: number) => (p === 8080 ? "another program" : mode === "port80" && p === 80 ? SYSTEM_HOLDER : null);

function proxyState(): ProxyState {
  const port = db.settings.proxyPort;
  if (db.proxyListening) return { port, listening: true, reason: null, heldBy: null, suggestedPort: null };
  let suggestedPort: number | null = null;
  for (let p = 8080; p < 8100 && suggestedPort === null; p++) {
    if (p !== port && p !== db.settings.adminPort && !portHolder(p)) suggestedPort = p;
  }
  const h = portHolder(port);
  return { port, listening: false, reason: "in_use", heldBy: h === "another program" ? null : h, suggestedPort };
}

const settingsOut = (): Settings => ({ ...db.settings, proxy: proxyState() });

const systemInfo = (): SystemInfo => ({
  version: "0.1.0",
  startedAt: db.startedAt,
  proxyPort: db.settings.proxyPort,
  proxy: proxyState(),
  adminPort: db.settings.adminPort,
  tools: db.tools,
  downloads: db.downloads,
});

function onStreamOpen(s: MockEventSource) {
  const m = s.path.match(/^\/api\/sites\/([^/]+)\/(logs\/stream|deploys\/([^/]+)\/stream)$/);
  if (s.path === "/api/events") {
    s.send("hello", { version: "0.1.0" });
    return;
  }
  if (!m) return;
  const name = decodeURIComponent(m[1]!);
  if (m[3]) {
    const id = decodeURIComponent(m[3]);
    const d = db.deploys.get(name)?.find((x) => x.id === id);
    if (!d) return s.close();
    s.send("deploy", clone(d));
    s.send("lines", { lines: db.deployLogs.get(id) ?? [] });
    if (d.status !== "running" && d.status !== "queued") {
      s.send("end", {});
      s.close();
    }
  } else {
    const tail = Math.min(5000, Number(s.query.get("tail") ?? 500));
    const lines = byProcess(db.logs.get(name) ?? [], s.query.get("process"));
    s.send("lines", { lines: lines.slice(-tail) });
  }
}

/** The `?process=` filter: "web" is the website's lines (process null), else one background process. */
function byProcess(lines: LogLine[], process: string | null): LogLine[] {
  if (!process) return lines;
  return lines.filter((l) => (process === "web" ? !l.process : l.process === process));
}

function appendLog(site: string, lines: LogLine[]) {
  const all = db.logs.get(site) ?? [];
  all.push(...lines);
  if (all.length > 20000) all.splice(0, all.length - 20000);
  db.logs.set(site, all);
  for (const s of streams) {
    if (s.path !== `/api/sites/${site}/logs/stream`) continue;
    const shown = byProcess(lines, s.query.get("process"));
    if (shown.length) s.send("lines", { lines: clone(shown) });
  }
}

function appendDeployLog(d: Deploy, lines: LogLine[]) {
  const all = db.deployLogs.get(d.id) ?? [];
  all.push(...lines);
  db.deployLogs.set(d.id, all);
  emit(`/api/sites/${d.site}/deploys/${d.id}/stream`, "lines", { lines });
}

// ---- Simulation ---------------------------------------------------------

const wait = (ms: number) => new Promise<void>((r) => window.setTimeout(r, ms));
const stepTime: Record<StepName, number> = { fetch: 1800, install: 4200, build: 6500, release: 1500, start: 1600, health: 2000, swap: 500, background: 2200, drain: 1800, prune: 600 };
const shouldFail = (site: Site) => site.name === "landing" || site.name.includes("fail");

// ---- Services the app can't reach (docs/api.md 6.1 error.unreachable) ----
//
// A site whose own DATABASE_URL or REDIS_URL points anywhere but this PC
// can't reach it: its health check waits, then fails, as the server reports
// it. inventory (a LAN address that timed out) and jobs (the Docker name
// "redis") start that way; setting up a database or using NextServer's
// Redis from the deploy page fixes them.

const INVENTORY_EXAMPLE = `DATABASE_URL=postgresql://postgres:postgres@db:5432/inventory
AUTH_SECRET=
# Optional
TUNNEL_TOKEN=
APP_URL=http://localhost:3000
ENABLE_DEV_ROUTES=false
ASSET_STORAGE=local
ASSET_DIR=./uploads
`;

const LOCAL_HOSTS = new Set(["localhost", "127.0.0.1", "::1"]);

/** Host and port of a URL setting (never the rest of it). */
function urlHostPort(v: string | undefined, defPort: number): { host: string; port: number } | null {
  const m = v?.match(/^[a-z][a-z0-9+.-]*:\/\/(?:.*@)?(\[[^\]]+\]|[^:/?#@]+)(?::(\d+))?/i);
  if (!m) return null;
  return { host: m[1]!.replace(/^\[|\]$/g, ""), port: m[2] ? Number(m[2]) : defPort };
}

/** What the app prints and what the server makes of it, or null when the site's settings are reachable. */
function mockUnreachable(site: Site): { output: string[]; u: NonNullable<Deploy["error"]>["unreachable"] & object; message: string } | null {
  const env = db.env.get(site.name);
  const dbUrl = urlHostPort(env?.get("DATABASE_URL")?.value, 5432);
  const redisUrl = urlHostPort(env?.get("REDIS_URL")?.value, 6379);
  const target = dbUrl && !LOCAL_HOSTS.has(dbUrl.host) ? { ...dbUrl, kind: "database" as const, setting: "DATABASE_URL" } : redisUrl && !LOCAL_HOSTS.has(redisUrl.host) ? { ...redisUrl, kind: "redis" as const, setting: "REDIS_URL" } : null;
  if (!target) return null;
  const docker = !target.host.includes(".") && !target.host.includes(":");
  const addr = `${target.host}:${target.port}`;
  const output = docker
    ? [`Error: getaddrinfo ENOTFOUND ${target.host}`, "    at GetAddrInfoReqWrap.onlookupall [as oncomplete] (node:dns:120:26) {", "  errno: -3008,", `  code: 'ENOTFOUND', syscall: 'getaddrinfo', hostname: '${target.host}'`, "}"]
    : [
        "    [errors]: [",
        `      Error: connect ETIMEDOUT fe80::fad1:8ecd:8a89:4123:${target.port}`,
        `          ... code: 'ETIMEDOUT', syscall: 'connect', address: 'fe80::fad1:8ecd:8a89:4123', port: ${target.port}`,
        `      Error: connect ETIMEDOUT ${addr}`,
        `          ... code: 'ETIMEDOUT', syscall: 'connect', address: '${target.host}', port: ${target.port}`,
        "    ]",
      ];
  const what = target.kind === "database" ? "its database" : "its Redis server";
  const message =
    `The app could not reach ${what} at ${addr}, the address in this site's ${target.setting} setting.` +
    (docker ? ` The name ${target.host} only works inside the project's own Docker setup, which doesn't run here.` : " Nothing answered there.");
  return {
    output,
    message,
    u: {
      kind: target.kind,
      product: target.kind === "database" ? "postgres" : "redis",
      host: target.host,
      port: target.port,
      setting: target.setting,
      thisPc: false,
      reason: docker ? "not_found" : "timeout",
      dockerOnly: docker,
    },
  };
}

/** The suggestion the server reads from such output: the line naming the setting's host and port. */
function unreachableSuggestions(r: NonNullable<ReturnType<typeof mockUnreachable>>): Suggestion[] {
  const u = r.u;
  const addr = `${u.host}:${u.port}`;
  const line = r.output.find((l) => l.includes(addr) || (l.includes("ENOTFOUND") && l.includes(u.host)));
  if (!line || !u.setting) return [];
  return [
    suggestion({
      code: "unreachable",
      line: line.trim(),
      message: `The app couldn't reach ${addr} from ${u.setting}.`,
      action: "open_setting",
      setting: u.setting,
      address: addr,
      database: u.kind === "database",
    }),
  ];
}

const SUGGEST_SCENARIOS = ["stall", "notbuilt", "program", "extension"];

/** ?deploy=stall|notbuilt|program|extension at the health check. */
async function failWithSuggestion(site: Site, d: Deploy, step: DeployStep, scenario: string) {
  const rel = `C:\\NextServer\\sites\\${site.name}\\releases\\8c1e2a4`;
  appendDeployLog(d, [sys("Started process 7712 on port 4093.")]);
  let output: string[];
  let message = "The app exited with code 1 before it answered.";
  let suggestions: Suggestion[] = [];
  if (scenario === "stall") {
    // A migration tool hiding its error behind a spinner.
    const lines = ["[migrate] drizzle-kit migrate", "Reading config file 'drizzle.config.ts'", "Using 'postgres' driver for database querying"];
    appendDeployLog(d, lines.map((t) => out(t)));
    await wait(2500);
    if (isCancelled(d)) return;
    d.stall = { since: new Date(Date.now() - 60_000).toISOString(), message: "The start has shown no progress for 60 s.", lines, spinner: "Applying migrations..." };
    step.detail = "Waiting for / to answer (attempt 60, not answering yet)";
    appendDeployLog(d, [sys("The start has shown no progress for 60 s. Still waiting for it to answer.")]);
    publish(site, d);
    await wait(9000);
    if (isCancelled(d)) return;
    output = [...lines, "⠼ Applying migrations..."];
    message = "The app did not answer / with a success within 1m0s (last: not answering yet).";
  } else if (scenario === "notbuilt") {
    const line = `Error: Cannot find module '${rel}\\apps\\server\\dist\\index.js'`;
    output = ["node:internal/modules/cjs/loader:1228", "  throw err;", "  ^", "", line, "    at Module._resolveFilename (node:internal/modules/cjs/loader:1225:15)", "  code: 'MODULE_NOT_FOUND',", "  requireStack: []"];
    const ours = site.config.buildCommand ?? "";
    // From an import whose Dockerfile built more than NextServer did (the import
    // records Docker's command once SPEC 21's recipe reading lands).
    const docker = site.import ? "pnpm build" : null;
    suggestions = [
      suggestion({
        code: "not_built",
        line,
        message:
          "The start expects apps/server/dist/index.js, which the build didn't make." +
          (docker ? ` Docker built with \`${docker}\`; NextServer built with \`${ours || "no build command"}\`.` : ours ? ` NextServer built with \`${ours}\`.` : " NextServer ran no build command."),
        action: docker ? "use_docker_command" : "build_settings",
        path: "apps/server/dist/index.js",
        command: docker,
        builtWith: ours || null,
      }),
    ];
  } else if (scenario === "program") {
    const line = "'ffmpeg' is not recognized as an internal or external command,";
    output = ["> thumbs@1.0.0 start", "> node server.js", "Checking ffmpeg…", line, "operable program or batch file.", "Error: ffmpeg exited with code 1"];
    suggestions = [suggestion({ code: "program", line, message: "The app runs ffmpeg, which isn't installed on this server or isn't on the site's PATH.", action: "requirements", program: "ffmpeg" })];
  } else {
    const line = 'PostgresError: extension "timescaledb" is not available';
    output = ["> node dist/migrate.js", "Applying 0003_metrics.sql", line, "    at ErrorResponse (node_modules/postgres/cjs/src/connection.js:790:26)", "  severity: 'ERROR',", "  code: '0A000'"];
    suggestions = [
      suggestion({ code: "extension", line, message: "The app needs the Postgres extension timescaledb, which its database server doesn't have.", action: "requirements", extension: "timescaledb" }),
    ];
  }
  appendDeployLog(d, [sys(message.replace(/\.$/, ".")), ...output.map((t) => (t.startsWith("[") || t.startsWith(">") ? out(t) : err(t)))]);
  finishStep(step, "failed");
  d.status = "failed";
  d.error = { code: "health_failed", step: "health", message: message + (site.release ? " The previous version is still running." : ""), output, suggestions };
  finishDeploy(site, d);
}

/** Marks d as failed at the health check because the app can't reach a service (seeded and live deploys). */
function failUnreachable(site: Site, d: Deploy): boolean {
  const r = mockUnreachable(site);
  if (!r) return false;
  const live = d.status === "running";
  const step = d.steps.find((s) => s.name === "health");
  if (step) step.detail = null;
  d.status = "failed";
  d.error = {
    code: "health_failed",
    step: "health",
    message: `The app did not answer / with a success within 1m0s (last: not answering yet). ${r.message}${site.release ? " The previous version is still running." : ""}`,
    output: r.output,
    unreachable: r.u,
    suggestions: unreachableSuggestions(r),
  };
  const lines = [sys("The last lines the new version printed:"), ...r.output.map((t) => err(t)), sys(r.message)];
  if (live) appendDeployLog(d, lines);
  else db.deployLogs.set(d.id, [...(["fetch", "install", "build"] as StepName[]).flatMap((n) => deployLines(site, n)), sys("Started process 6120 on port 4091."), ...lines]);
  return true;
}

// ---- Paths from a Linux or Docker setup (docs/api.md 6.1 error.missingPath) ----
//
// A setting whose value (or, with no value, whose example) is a path under
// /data, /secrets and the like: the release command (or the build, without
// one) fails with ENOENT on it. "Use storage folder" on the deploy page or
// in the environment form fixes it.

const CLIPS_EXAMPLE = `# Written by the release command on first deploy
APP_SECRETS_FILE=/secrets/app-secrets.json

# Uploaded images and video thumbnails
ASSET_DIR=/data/assets
# Scratch space for clip rendering
CLIP_TMP_DIR=/data/clips-tmp

DATABASE_URL=postgres://clips:clips@db:5432/clips
PUBLIC_URL=http://localhost:3000
`;

const LINUX_ROOTS = new Set(["data", "secrets", "var", "app", "tmp", "home", "mnt", "srv", "opt", "usr"]);

/** Size of each site's storage folder (GET /storage); a site without an entry has an empty one. */
const storageDb = new Map<string, { bytes: number; files: number }>([
  ["shop", { bytes: 734_003_200, files: 4_812 }],
  ["blog", { bytes: 18_350_080, files: 212 }],
]);
const storagePath = (site: string) => `C:\\NextServer\\sites\\${site}\\storage`;

function mockMissingPath(site: Site): { output: string[]; mp: NonNullable<Deploy["error"]>["missingPath"] & object; message: string } | null {
  const env = db.env.get(site.name);
  for (const l of exampleVars(site.projectEnv)) {
    if (!isPathSetting(l.name, l.example)) continue;
    const own = env?.get(l.name)?.value;
    const value = own ?? l.example;
    const first = value.split("/")[1] ?? "";
    if (!value.startsWith("/") || !LINUX_ROOTS.has(first.toLowerCase())) continue;
    const base = value.split("/").pop() ?? "";
    const folder = !/.\../.test(base) || /_(DIR|DIRECTORY|FOLDER)$/i.test(l.name);
    const message = `The app tried to use the ${folder ? "folder" : "file"} ${value}, which is a path from a Linux or Docker setup and doesn't exist on this PC. Its ${l.name} setting can point at this site's storage folder instead.`;
    const syscall = folder ? "mkdir" : "open";
    return {
      output: [
        `Error: ENOENT: no such file or directory, ${syscall} '${value}'`,
        `    at Object.${syscall}Sync (node:fs:${folder ? 1372 : 573}:${folder ? 26 : 18})`,
        `    at writeSecrets (file:///scripts/init-secrets.mjs:14:3) {`,
        `  errno: -4058, code: 'ENOENT', syscall: '${syscall}', path: '${value}'`,
        "}",
      ],
      message,
      mp: { path: value, folder, setting: l.name, set: own !== undefined, value: storagePathFor(storagePath(site.name), l.name, value) },
    };
  }
  return null;
}

/** Marks d as failed at the release command (or build) on a Docker path (seeded and live deploys). */
function failMissingPath(site: Site, d: Deploy): boolean {
  const r = mockMissingPath(site);
  if (!r) return false;
  const stepName: StepName = site.config.releaseCommand ? "release" : "build";
  const live = d.status === "running";
  d.status = "failed";
  const first = stepName === "release" ? "The release command failed." : "The build failed.";
  d.error = { code: `${stepName}_failed`, step: stepName, message: `${first} ${r.message}${site.release ? " The previous version is still running." : ""}`, output: [], missingPath: r.mp };
  const lines = [...r.output.map((t) => err(t)), sys(`${stepName === "release" ? site.config.releaseCommand : site.config.buildCommand} exited with code 1.`), sys(r.message)];
  if (live) appendDeployLog(d, lines);
  else {
    const before: StepName[] = ["fetch", "install", ...(stepName === "release" && site.config.buildCommand ? (["build"] as StepName[]) : [])];
    db.deployLogs.set(d.id, [...before.flatMap((n) => deployLines(site, n)), sys(`Running: ${stepName === "release" ? site.config.releaseCommand : site.config.buildCommand}`), ...lines]);
  }
  return true;
}

function queueDeploy(site: Site, trigger: string, number?: number, startMidway = false, rollbackTo?: Release): Deploy {
  const list = db.deploys.get(site.name) ?? [];
  const n = number ?? (list[0]?.number ?? 0) + 1;
  const names = stepsFor(site, trigger, !site.release);
  const isGit = site.source.kind === "github";
  const d: Deploy = {
    id: newId("dep"),
    site: site.name,
    number: n,
    trigger,
    status: "queued",
    source: {
      ...site.source,
      commit:
        trigger === "rollback"
          ? rollbackTo?.commit ?? null
          : trigger === "redeploy"
            ? site.release?.commit ?? null
            : isGit
              ? commit(site.name === "landing" ? "Fix pricing type error" : "Update copy on the home page", 2 * MIN)
              : null,
    } as Deploy["source"],
    releaseId: trigger === "rollback" ? rollbackTo!.id : trigger === "redeploy" ? null : null,
    rollbackOf: rollbackTo ? { releaseId: rollbackTo.id, number: rollbackTo.number } : null,
    queuePosition: null,
    createdAt: new Date().toISOString(),
    startedAt: null,
    finishedAt: null,
    durationMs: null,
    steps: names.map((name): DeployStep => ({ name, status: "pending", startedAt: null, finishedAt: null, durationMs: null, detail: null })),
    error: null,
  };
  if (startMidway) {
    // Seeded deploy: already past the first step.
    const t = Date.now() - 2600;
    d.status = "running";
    d.startedAt = new Date(t).toISOString();
    d.steps[0] = { ...d.steps[0]!, status: "succeeded", startedAt: d.startedAt, finishedAt: new Date(t + 2100).toISOString(), durationMs: 2100 };
    db.deployLogs.set(d.id, deployLines(site, "fetch"));
  }
  list.unshift(d);
  db.deploys.set(site.name, list);
  prevState.set(d.id, site.state === "deploying" ? (site.release ? "running" : "stopped") : site.state);
  site.state = "deploying";
  site.stateChangedAt = new Date().toISOString();
  site.activeDeploy = summary(d);
  db.queue.push(d.id);
  updateQueuePositions();
  window.setTimeout(pump, startMidway ? 0 : 400);
  return d;
}

const prevState = new Map<string, Site["state"]>();

function updateQueuePositions() {
  db.queue.forEach((id, i) => {
    const d = findDeploy(id);
    if (!d) return;
    const pos = db.running ? i + 1 : i;
    d.queuePosition = d.status === "queued" ? pos || null : null;
  });
}

function findDeploy(id: string): Deploy | undefined {
  for (const list of db.deploys.values()) {
    const d = list.find((x) => x.id === id);
    if (d) return d;
  }
  return undefined;
}

function pump() {
  if (db.running) return;
  const id = db.queue.shift();
  if (!id) return;
  const d = findDeploy(id);
  if (!d || d.status === "cancelled") return pump();
  db.running = id;
  updateQueuePositions();
  void run(d).finally(() => {
    db.running = null;
    updateQueuePositions();
    pump();
  });
}

function publish(site: Site, d: Deploy) {
  site.activeDeploy = d.status === "running" || d.status === "queued" ? summary(d) : null;
  emitDeploy(d);
  emitSite(site);
}

const isCancelled = (d: Deploy) => d.status === "cancelled";

async function run(d: Deploy) {
  const site = db.sites.get(d.site);
  if (!site) return;
  if (d.status === "queued") {
    d.status = "running";
    d.startedAt = new Date().toISOString();
  }
  d.queuePosition = null;
  publish(site, d);

  for (const step of d.steps) {
    if (step.status !== "pending") continue;
    if (isCancelled(d)) return;
    step.status = "running";
    step.startedAt = new Date().toISOString();
    appendDeployLog(d, [sys(`Step ${stepTitle(site, step.name)} started.`)]);
    publish(site, d);

    const lines = deployLogFor(step.name, site);
    const copying = step.name === "fetch" && site.source.kind === "folder";
    const total = (copying ? 6000 : stepTime[step.name]) * (0.8 + Math.random() * 0.4);

    if (step.name === "install") await maybeDownloadNode(site, d, step);
    if (step.name === "background") {
      step.detail = `Restarting ${site.config.backgroundProcesses.map((p) => p.name).join(", ")}`;
      publish(site, d);
    }

    // ?deploy=script_missing: the release command's scripts are in the top folder, not where it is set to run.
    if (step.name === "fetch" && deployScenario === "script_missing" && site.config.releaseCommand && !site.config.releaseFolder && d.trigger !== "rollback" && !failedReleaseOnce.has("sm:" + site.name)) {
      failedReleaseOnce.add("sm:" + site.name);
      await wait(800);
      const message = `The release command runs \`db:migrate\`, which isn't a script in apps/web's package.json; it's defined in the top folder.`;
      appendDeployLog(d, [sys(message)]);
      finishStep(step, "failed");
      d.status = "failed";
      d.error = { code: "script_missing", step: "fetch", message: message + (site.release ? " The previous version is still running." : ""), output: [],
        commandFix: { command: "release", process: null, folder: "" } };
      finishDeploy(site, d);
      return;
    }
    // ?deploy=release_fails: a db: release command fails once; Try again resumes at the release step.
    if (step.name === "release" && deployScenario === "release_fails" && /db:/.test(site.config.releaseCommand ?? "") && !failedReleaseOnce.has(site.name)) {
      failedReleaseOnce.add(site.name);
      await wait(900);
      appendDeployLog(d, [err("Error: connect ECONNREFUSED 127.0.0.1:5432"), sys(`${site.config.releaseCommand} exited with code 1.`)]);
      finishStep(step, "failed");
      d.status = "failed";
      d.error = { code: "release_failed", step: "release", message: "The release command failed." + (site.release ? " The previous version is still running." : ""), output: [] };
      finishDeploy(site, d);
      return;
    }
    const failHere = step.name === "build" && shouldFail(site) && d.trigger !== "rollback";
    if (copying) {
      if (!(await simulateCopy(site, d, step, lines, total))) return;
    } else {
      const shown = failHere ? lines.slice(0, 3) : lines;
      for (const text of shown) {
        await wait(total / (shown.length + 1));
        if (isCancelled(d)) return;
        appendDeployLog(d, [out(text)]);
      }
      await wait(total / (shown.length + 1));
      if (isCancelled(d)) return;
    }

    // A site whose name has "native": npm can't compile gl and canvas for this Node.
    if (step.name === "install" && /native/.test(site.name) && d.trigger !== "rollback") {
      const tryNode = "24";
      const message = `The packages canvas and gl have to be compiled on this PC, because no ready-made build of them exists for Node 26. Choose Node ${tryNode} in the site's settings, or install Python and the Visual Studio Build Tools (with "Desktop development with C++") on this PC, then deploy again.`;
      appendDeployLog(d, [
        err("npm error code 1"),
        err("npm error path C:\\NextServer\\sites\\" + site.name + "\\releases\\1\\node_modules\\gl"),
        err("npm error command C:\\WINDOWS\\system32\\cmd.exe /d /s /c prebuild-install || node-gyp rebuild"),
        err("npm error prebuild-install warn install No prebuilt binaries found (target=26.13.1 runtime=node arch=x64 libc= platform=win32)"),
        err("npm error gyp ERR! configure error"),
        err("npm error gyp ERR! stack Error: Could not find any Python installation to use"),
        err("npm error path C:\\NextServer\\sites\\" + site.name + "\\releases\\1\\node_modules\\canvas"),
        err("npm error gyp ERR! not ok"),
        sys("node-gyp could not find Python (5 places checked)."),
        sys(message),
      ]);
      finishStep(step, "failed");
      d.status = "failed";
      d.error = {
        code: "install_failed",
        step: "install",
        message: `Installing the dependencies failed. ${message}${site.release ? " The previous version is still running." : ""}`,
        output: [],
        nativeBuild: { packages: ["gl", "canvas"], nodeVersion: "26.13.1", tryNode, noPython: true, noVisualStudio: false },
      };
      finishDeploy(site, d);
      return;
    }

    if (failHere) {
      appendDeployLog(d, [
        err("Failed to compile."),
        err("./app/pricing/page.tsx:42:17"),
        err("Type error: Property 'yearly' does not exist on type 'Plan'."),
        sys("Build exited with code 1."),
      ]);
      finishStep(step, "failed");
      d.status = "failed";
      d.error = {
        code: "build_failed",
        step: "build",
        message: site.release ? "The build failed. The previous version is still running." : "The build failed, so the site couldn't start.",
        output: [],
      };
      finishDeploy(site, d);
      return;
    }

    // A Docker path in a setting: the release command (or the build) fails on it.
    if (step.name === (site.config.releaseCommand ? "release" : "build") && d.trigger !== "rollback" && failMissingPath(site, d)) {
      finishStep(step, "failed");
      finishDeploy(site, d);
      return;
    }

    // ?deploy=stall|notbuilt|program|extension: a start that shows no progress, or a failure the log
    // explains (SPEC section 21), once per site; Try again then succeeds.
    if (step.name === "health" && site.type !== "static" && d.trigger !== "rollback" && SUGGEST_SCENARIOS.includes(deployScenario ?? "") && !failedReleaseOnce.has("sg:" + site.name)) {
      failedReleaseOnce.add("sg:" + site.name);
      await failWithSuggestion(site, d, step, deployScenario!);
      return;
    }

    // A service the app can't reach: it keeps retrying, the wait shows why, then the check gives up.
    if (step.name === "health" && site.type !== "static" && d.trigger !== "rollback") {
      const r = mockUnreachable(site);
      if (r) {
        step.detail = `Waiting for / to answer (attempt 5, not answering yet). ${r.message}`;
        appendDeployLog(d, [sys(`While waiting: ${r.message}`)]);
        publish(site, d);
        await wait(4000);
        if (isCancelled(d)) return;
        failUnreachable(site, d);
        finishStep(step, "failed");
        finishDeploy(site, d);
        return;
      }
    }

    // A project that uses Redis stops at once without REDIS_URL.
    if (step.name === "health" && site.redis.needed && site.redis.state === "off" && !site.redis.ownUrl && d.trigger !== "rollback") {
      const output = ["▲ Next.js 16.4.6", "Error: REDIS_URL is not set. The job queue needs a Redis server.", "    at createQueue (lib/queue.ts:8:11)"];
      appendDeployLog(d, [sys("The new version exited with code 1 before it answered."), ...output.map((t) => err(t))]);
      finishStep(step, "failed");
      d.status = "failed";
      d.error = {
        code: "health_failed",
        step: "health",
        message: site.release ? "The new version exited with code 1 before it answered. The previous version is still running." : "The app exited with code 1 before it answered.",
        output,
      };
      finishDeploy(site, d);
      return;
    }
    if (step.name === "swap") swapIn(site, d);
    if (step.name === "background") startBackground(site);
    finishStep(step, "succeeded");
    publish(site, d);
  }

  d.status = "succeeded";
  finishDeploy(site, d);
}

async function maybeDownloadNode(site: Site, d: Deploy, step: DeployStep) {
  const major = site.config.nodeVersion.split(".")[0]!;
  if (db.tools.some((t) => t.name === "node" && t.version.startsWith(major + "."))) return;
  const version = `${major}.11.1`;
  const total = 39_845_888;
  const dl: Download = { name: "node", version, receivedBytes: 0, totalBytes: total, state: "downloading" };
  db.downloads.push(dl);
  for (let i = 1; i <= 10; i++) {
    await wait(350);
    dl.receivedBytes = Math.round((total * i) / 10);
    step.detail = `Downloading Node ${major} (${Math.round(dl.receivedBytes / 1048576)} of ${Math.round(total / 1048576)} MB)`;
    publish(site, d);
    emit("/api/events", "system", systemInfo());
  }
  dl.state = "verifying";
  step.detail = `Checking Node ${major}`;
  publish(site, d);
  emit("/api/events", "system", systemInfo());
  await wait(500);
  db.downloads = db.downloads.filter((x) => x !== dl);
  db.tools.push({ name: "node", version, sizeBytes: 101_711_872, usedBy: [site.name] });
  step.detail = null;
  appendDeployLog(d, [sys(`Installed Node ${version}.`)]);
  publish(site, d);
  emit("/api/events", "system", systemInfo());
}

// A folder copy as the server reports it: the step detail updates every
// second, the log gets a "Copied …" line only after 5 s and then every 30 s,
// then the summary line. Returns false if the deploy was cancelled.
async function simulateCopy(site: Site, d: Deploy, step: DeployStep, lines: string[], total: number): Promise<boolean> {
  const summary = lines[lines.length - 1] ?? "";
  const [, filesText = "1000", mbText = "20"] = /^Copied ([\d,]+) files \(([\d.]+) MB\)/.exec(summary) ?? [];
  const files = Number(filesText.replace(/,/g, ""));
  const mb = Number(mbText);
  appendDeployLog(d, [out(lines[0] ?? "")]);
  let nextLog = 5000;
  for (let t = 1000; t < total; t += 1000) {
    await wait(1000);
    if (isCancelled(d)) return false;
    const f = t / total;
    const line = `Copied ${Math.round(files * f).toLocaleString("en-US")} files (${(mb * f).toFixed(1)} MB)`;
    step.detail = line;
    publish(site, d);
    if (t >= nextLog) {
      appendDeployLog(d, [out(line + ".")]);
      while (nextLog <= t) nextLog += 30000;
    }
  }
  await wait(total % 1000);
  if (isCancelled(d)) return false;
  appendDeployLog(d, [out(summary)]);
  step.detail = null;
  publish(site, d);
  return true;
}

function finishStep(step: DeployStep, status: "succeeded" | "failed") {
  step.status = status;
  step.finishedAt = new Date().toISOString();
  step.durationMs = new Date(step.finishedAt).getTime() - new Date(step.startedAt!).getTime();
  step.detail = null;
}

function swapIn(site: Site, d: Deploy) {
  let rel: Release;
  if (d.trigger === "rollback") {
    rel = db.releases.get(site.name)!.find((r) => r.id === d.releaseId)!;
  } else {
    rel = { id: newId("rel"), number: d.number, commit: d.source.commit, createdAt: new Date().toISOString() };
    if (site.release?.standaloneBuilt) rel.standaloneBuilt = true;
    d.releaseId = rel.id;
    const rels = db.releases.get(site.name) ?? [];
    rels.unshift(rel);
    db.releases.set(site.name, rels.slice(0, 4));
  }
  site.release = rel;
  site.serving = true;
  site.crash = null;
  site.pending = null;
  if (site.type !== "static") {
    site.process = {
      pid: 10000 + Math.floor(Math.random() * 9000),
      port: 4100 + Math.floor(Math.random() * 99),
      startedAt: new Date().toISOString(),
      memoryBytes: 120_000_000 + Math.floor(Math.random() * 60_000_000),
      cpuPercent: 3.2,
      restarts: 0,
    };
    appendLog(site.name, [sys(`Version ${rel.number} is live on port ${site.process.port}.`)]);
  }
}

function finishDeploy(site: Site, d: Deploy) {
  if (site.source.kind === "github" && site.source.tagPattern && !(d.source as { tag?: string | null }).tag && d.status === "succeeded") {
    (d.source as { tag?: string | null }).tag = mockTags(site.source.url, site.source.tagPattern)[0]?.name ?? null;
  }
  markRetry(site);
  withChecks(site);
  d.finishedAt = new Date().toISOString();
  d.durationMs = new Date(d.finishedAt).getTime() - new Date(d.startedAt ?? d.createdAt).getTime();
  site.lastDeploy = summary(d);
  site.activeDeploy = null;
  if (d.status === "succeeded") site.alert = null;
  else if (d.status === "failed" && d.trigger === "push")
    site.alert = { code: "auto_deploy_failed", deployId: d.id, number: d.number, step: d.error?.step ?? null, message: d.error?.message ?? "The deploy failed.", commit: d.source.commit, at: d.finishedAt };
  if (d.status === "succeeded") {
    site.state = "running";
  } else {
    const prev = prevState.get(d.id) ?? "stopped";
    site.state = prev === "deploying" ? "stopped" : prev;
    if (!site.release) site.state = "stopped";
  }
  site.stateChangedAt = d.finishedAt;
  emitDeploy(d);
  emitSite(site);
  emit(`/api/sites/${d.site}/deploys/${d.id}/stream`, "end", {});
  for (const s of [...streams]) if (s.path === `/api/sites/${d.site}/deploys/${d.id}/stream`) s.close();
}

function setState(site: Site, state: Site["state"]) {
  site.state = state;
  site.stateChangedAt = new Date().toISOString();
  emitSite(site);
}

async function startSite(site: Site) {
  setState(site, "starting");
  site.crash = null;
  await wait(1400);
  const env = db.env.get(site.name);
  if (site.name === "api" && !env?.has("DATABASE_URL")) {
    // Still misconfigured: crash again right away.
    appendLog(site.name, [sys("Started on port 4031"), err("Error: DATABASE_URL is not set"), sys("Exited with code 1. Crashed 5 times in 2 minutes, so it won't be restarted.")]);
    site.crash = { exitCode: 1, at: new Date().toISOString(), count: 5, retryAt: null };
    site.process = null;
    site.serving = false;
    setState(site, "crashed");
    return;
  }
  if (site.type !== "static") {
    site.process = { pid: 10000 + Math.floor(Math.random() * 9000), port: 4000 + Math.floor(Math.random() * 99), startedAt: new Date().toISOString(), memoryBytes: 98_000_000, cpuPercent: 4.1, restarts: 0 };
    appendLog(site.name, [sys(`Started on port ${site.process.port}`)]);
    startBackground(site);
  }
  site.serving = true;
  if (site.pending?.action === "restart") site.pending = null;
  setState(site, "running");
}

async function stopSite(site: Site) {
  if (site.state === "crashed") {
    site.crash = null;
    setState(site, "stopped");
    return;
  }
  setState(site, "stopping");
  site.serving = false;
  await wait(1000);
  site.process = null;
  site.processes = site.processes.map((p) => (p.kind === "background" ? stoppedBg(p) : p));
  site.warning = null;
  if (site.type !== "static") appendLog(site.name, [sys("Stopped.")]);
  if (site.pending?.action === "restart") site.pending = null;
  setState(site, "stopped");
}

// Live output and resource numbers.
window.setInterval(() => {
  for (const s of db.sites.values()) {
    if (!s.process || s.type === "static") continue;
    const rate = s.name === "shop" ? 3 : Math.random() < 0.3 ? 1 : 0;
    const lines: LogLine[] = [];
    for (let i = 0; i < rate; i++) lines.push(requestLine());
    // Now and then, a burst to show the view copes with heavy output.
    if (s.name === "shop" && Math.random() < 0.04) for (let i = 0; i < 400; i++) lines.push(requestLine());
    for (const p of s.processes) {
      if (p.kind !== "background" || p.state !== "running") continue;
      if (Math.random() < 0.35) lines.push(p.name === "scheduler" ? out("tick: queued 3 reminder emails", 0, p.name) : workerLine(Date.now(), p.name));
    }
    if (lines.length) appendLog(s.name, lines);
  }
}, 450);

window.setInterval(() => {
  const sites: StatsEvent["sites"] = [];
  for (const s of db.sites.values()) {
    if (!s.process) continue;
    s.process.memoryBytes = Math.max(60_000_000, s.process.memoryBytes + Math.round((Math.random() - 0.48) * 4_000_000));
    s.process.cpuPercent = Math.max(0, Math.min(100, +(s.process.cpuPercent * 0.6 + Math.random() * (s.name === "shop" ? 4 : 1.2)).toFixed(1)));
    syncProcesses(s);
    const processes: { name: string; memoryBytes: number; cpuPercent: number }[] = [];
    for (const p of s.processes) {
      if (p.state !== "running" || p.memoryBytes === null) continue;
      if (p.kind === "background") {
        p.memoryBytes = Math.max(40_000_000, p.memoryBytes + Math.round((Math.random() - 0.48) * 2_000_000));
        p.cpuPercent = +(Math.random() * 0.8).toFixed(1);
      }
      processes.push({ name: p.name, memoryBytes: p.memoryBytes, cpuPercent: p.cpuPercent ?? 0 });
    }
    sites.push({ name: s.name, memoryBytes: s.process.memoryBytes, cpuPercent: s.process.cpuPercent, processes });
  }
  emit("/api/events", "stats", { sites });
}, 5000);

// ---- HTTP ---------------------------------------------------------------

class HttpError {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly message: string,
    readonly fields: Record<string, string> | null = null,
  ) {}
}

const fail = (status: number, code: string, message: string, fields: Record<string, string> | null = null): never => {
  throw new HttpError(status, code, message, fields);
};

function getSite(name: string): Site {
  const s = db.sites.get(name) ?? fail(404, "not_found", "There's no site with that name.");
  return syncProcesses(s);
}

const NAME_RE = /^[a-z]([a-z0-9-]*[a-z0-9])?$/;
const KEY_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;
const DOMAIN_RE = /^(?=.{1,253}$)([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$/;

// ?reposize=one|nested|spread|loose|small picks the size GitHub sources report
// (Add site's check, the Docker review's GitHub check): over 1 GB with most
// of it in tools/, in assets/video/, spread over three folders, or in loose
// files at the top; small (the default) has no note. The sentences are the
// ones the server writes (internal/source/tree.go).
const repoSizeScenario = new URLSearchParams(location.search).get("reposize") ?? "small";

function mockRepoSize(): RepoSize {
  const GB = 1024 ** 3;
  const MB = 1024 ** 2;
  const text = (n: number) => (n >= GB ? `${(n / GB).toFixed(1)} GB` : `${(n / MB).toFixed(1)} MB`);
  const tail = " The first deploy downloads all of it; later deploys download only the files that changed.";
  const tip = (folder: string | null) =>
    folder
      ? ` To leave a folder out of downloads, add "${folder}/** export-ignore" to the repo's .gitattributes.`
      : " To leave files out of downloads, mark them export-ignore in the repo's .gitattributes.";
  const make = (bytes: number, files: number, folders: { folder: string; bytes: number }[]): RepoSize => {
    let lead = `This repo is ${text(bytes)} on GitHub`;
    const f = folders.map((x) => `${x.folder}/ (${text(x.bytes)})`);
    if (f.length === 1) lead += `, mostly ${f[0]}`;
    else if (f.length === 2) lead += `, mostly in ${f[0]} and ${f[1]}`;
    else if (f.length === 3) lead += `, mostly in ${f[0]}, ${f[1]} and ${f[2]}`;
    return { bytes, files, folders, warning: `${lead}.${tail}${tip(folders[0]?.folder ?? null)}` };
  };
  switch (repoSizeScenario) {
    case "one":
      return make(2.4 * GB, 13852, [{ folder: "tools", bytes: 1.9 * GB }]);
    case "nested":
      return make(1.9 * GB, 4210, [{ folder: "assets/video", bytes: 1.8 * GB }]);
    case "spread":
      return make(2.0 * GB, 9120, [
        { folder: "media", bytes: 500 * MB },
        { folder: "fixtures", bytes: 450 * MB },
        { folder: "data", bytes: 400 * MB },
      ]);
    case "loose":
      return make(1.5 * GB, 214, []);
  }
  return { bytes: 38 * MB, files: 812, folders: [], warning: null };
}

function inspect(source: SourceInput, rootDir: string | null): Inspection {
  const out = inspectBase(source, rootDir);
  const hint = (source.kind === "folder" ? source.path : source.url).toLowerCase();
  return decorateInspection({ ...out, repoSize: source.kind === "github" && !out.problems.some((p) => p.blocking) ? mockRepoSize() : null }, hint);
}

function inspectBase(source: SourceInput, rootDir: string | null): Inspection {
  let src: Inspection["source"];
  let hint: string;
  if (source.kind === "folder") {
    if (!/^([a-z]:\\|\\\\)/i.test(source.path)) fail(400, "invalid_input", "Use a full folder path.", { "source.path": "Use a full folder path, like C:\\Sites\\blog." });
    src = { kind: "folder", path: source.path, commit: null };
    hint = source.path.toLowerCase();
  } else {
    const m = /^https:\/\/github\.com\/([^/]+)\/([^/]+)$/.exec(source.url);
    if (!m) fail(400, "invalid_input", "That isn't a GitHub repo link.", { "source.url": "That isn't a GitHub repo link." });
    src = { kind: "github", url: source.url, branch: source.branch ?? "main", commit: commit("Latest commit on main", 3 * HOUR) };
    hint = source.url.toLowerCase();
  }
  const problems: Inspection["problems"] = [];
  if (/missing|nothere|private/.test(hint))
    problems.push({ code: "not_found", blocking: true, message: source.kind === "folder" ? "There's no folder at that path." : "That repo doesn't exist or isn't public." });
  if (/submodule/.test(hint)) problems.push({ code: "submodules", blocking: true, message: "This repo uses Git submodules, which NextServer can't fetch." });
  if (/yarn/.test(hint)) problems.push({ code: "yarn_not_supported", blocking: true, message: "This project uses Yarn. NextServer supports pnpm and npm." });
  if (/old-lock/.test(hint)) problems.push({ code: "lockfile_mismatch", blocking: false, message: "The lockfile was made with a different pnpm version, so installs may fail." });

  // A Turborepo workspace: "C:\Sites\monorepo" or any path or link with
  // "monorepo", "turbo" or "workspace". Two website apps, a worker that is
  // suggested for the background, and three packages that are not.
  // "workspace-one" has a single website app.
  if (/monorepo|turbo|workspace/.test(hint)) {
    const all: WorkspaceApp[] = [
      { name: "@acme/web", folder: "apps/web", type: "nextjs", website: true },
      { name: "@acme/admin", folder: "apps/admin", type: "nextjs", website: true },
      { name: "@acme/worker", folder: "apps/worker", type: "node", website: false },
      { name: "loadtest", folder: "apps/loadtest", type: "node", website: false },
      { name: "sim", folder: "apps/sim", type: "node", website: false },
      { name: "@acme/pipeline", folder: "packages/pipeline", type: "node", website: false },
    ];
    const apps = /workspace-one/.test(hint) ? all.filter((a) => a.folder !== "apps/admin") : all;
    const app = apps.find((a) => a.folder === rootDir) ?? apps[0]!;
    const background: BackgroundCandidate[] = apps
      .filter((a) => !a.website && a.folder !== app.folder)
      .map((a) => ({ name: a.name, folder: a.folder, process: a.folder.split("/").pop()!.toLowerCase(), suggested: a.folder === "apps/worker" }));
    const cfg = app.type === "node" ? nodeConfig({ startCommand: "node dist/index.js" }) : nextConfig();
    return {
      source: src,
      type: app.type,
      packageManager: "pnpm",
      packageManagerVersion: "11.10.0",
      nodeVersion: "22",
      nodeVersionFrom: "engines",
      rootDir: app.folder,
      installCommand: "pnpm install --frozen-lockfile",
      buildCommand: `pnpm exec turbo run build --filter=${app.name}... --env-mode=loose`,
      startCommand: cfg.startCommand,
      outputDir: null,
      healthPath: cfg.healthPath,
      envKeys: app.type === "nextjs" ? ["DATABASE_URL"] : [],
      envHints: app.type === "nextjs" ? [envHint("DATABASE_URL", "Connection string of the Postgres database.", "postgres://localhost:5432/app")] : [],
      envFiles: src.kind === "folder" ? [{ file: ".env", folder: null, names: 4 }] : [],
      problems,
      workspace: { turbo: true, apps, background },
      // The worker uses BullMQ.
      needsRedis: background.length > 0,
      redisReason: background.length > 0 ? "bullmq" : null,
    };
  }

  const type: Inspection["type"] = /static|vite|docs|react|portfolio/.test(hint) ? "static" : /api|server|express|worker/.test(hint) ? "node" : "nextjs";
  const pm = /npm/.test(hint) ? "npm" : "pnpm";
  const cfg = type === "static" ? staticConfig() : type === "node" ? nodeConfig() : nextConfig();
  const redis = type !== "static" && /queue|redis/.test(hint);
  return {
    needsRedis: redis,
    redisReason: redis ? "bullmq" : null,
    workspace: null,
    source: src,
    type,
    packageManager: pm,
    packageManagerVersion: pm === "pnpm" ? "10.4.1" : null,
    nodeVersion: /node24|new/.test(hint) ? "24" : "22",
    nodeVersionFrom: "nvmrc",
    rootDir,
    installCommand: pm === "npm" ? "npm ci" : cfg.installCommand,
    buildCommand: pm === "npm" && cfg.buildCommand ? "npm run build" : cfg.buildCommand,
    startCommand: cfg.startCommand,
    outputDir: cfg.outputDir,
    healthPath: cfg.healthPath,
    envKeys: [...(type === "nextjs" ? ["DATABASE_URL", "NEXT_PUBLIC_SITE_URL"] : type === "node" ? ["DATABASE_URL"] : []), ...(redis ? ["REDIS_URL"] : [])],
    envHints: [
      ...(type === "nextjs"
        ? [envHint("DATABASE_URL", "Connection string of the Postgres database.", "postgres://localhost:5432/app"), envHint("NEXT_PUBLIC_SITE_URL", "Public address of the site.", "https://example.com")]
        : type === "node"
          ? [envHint("DATABASE_URL", "Connection string of the Postgres database.", "postgres://localhost:5432/app")]
          : []),
      ...(redis ? [envHint("REDIS_URL", "Redis for the job queue.", "redis://localhost:6379")] : []),
    ],
    envFiles: src.kind === "folder" && /env/.test(hint) ? [{ file: ".env.local", folder: null, names: 3 }] : [],
    problems,
  };
}

function envHint(name: string, description: string, example: string): EnvHint {
  return { name, description, example };
}

// ---- Example files (docs/api.md 5.1 "projectEnv") ------------------------

/** The shop's production example: header, decorated sections, a comment inside a run, trailing comments, a footer. */
const SHOP_EXAMPLE = `# ============================================================
#  Acme Shop: production settings
#  Copy to .env.production and fill in. Never commit real values.
# ============================================================

# --- App ---
NODE_ENV=production
PORT=3000
NEXT_PUBLIC_SITE_URL=https://shop.example.com
NEXT_PUBLIC_SITE_NAME="Acme Shop"
LOG_LEVEL=info # debug, info, warn or error

# --- Database ---
# Postgres 15 or newer. The pool size is per process, so keep
# it low when background workers run next to the website.
DATABASE_URL=postgres://user:password@localhost:5432/shop
DATABASE_POOL_SIZE=10
# Read replica for reports (optional).
DATABASE_REPLICA_URL=

# --- Auth ---
# 32 random bytes as base64. Changing it signs everyone out.
AUTH_SECRET=
AUTH_URL=https://shop.example.com
AUTH_TRUST_HOST=true
# Google sign-in
GOOGLE_CLIENT_ID=
GOOGLE_CLIENT_SECRET=
# GitHub sign-in (staff only)
GITHUB_CLIENT_ID=
GITHUB_CLIENT_SECRET=

# --- Payments (Stripe) ---
# Use test keys (sk_test_...) everywhere except production.
STRIPE_SECRET_KEY=sk_live_...
NEXT_PUBLIC_STRIPE_PUBLISHABLE_KEY=pk_live_...
STRIPE_WEBHOOK_SECRET=whsec_... # Stripe dashboard, Developers, Webhooks
STRIPE_TAX_ENABLED=false

# --- Email ---
# SMTP for order confirmations and sign-in links.
SMTP_HOST=smtp.postmarkapp.com
SMTP_PORT=587
SMTP_USER=
SMTP_PASSWORD=
EMAIL_FROM="Acme Shop <orders@example.com>"
# EMAIL_BCC=archive@example.com

# --- Storage ---
S3_BUCKET=acme-shop-uploads
S3_REGION=eu-central-1
S3_ACCESS_KEY_ID=
S3_SECRET_ACCESS_KEY=
S3_ENDPOINT= # leave empty for AWS; set it for R2 or MinIO
NEXT_PUBLIC_CDN_URL=https://cdn.example.com

# --- Cache and queues ---
REDIS_URL=redis://localhost:6379
QUEUE_CONCURRENCY=5

# --- Search ---
ALGOLIA_APP_ID=
ALGOLIA_ADMIN_KEY=
NEXT_PUBLIC_ALGOLIA_SEARCH_KEY=

# --- Analytics and errors ---
NEXT_PUBLIC_POSTHOG_KEY=
NEXT_PUBLIC_POSTHOG_HOST=https://eu.i.posthog.com
SENTRY_DSN=
SENTRY_AUTH_TOKEN= # only needed to upload source maps during the build

# --- Feature flags ---
FEATURE_GIFT_CARDS=false
FEATURE_REVIEWS=true

# ------------------------------------------------------------
# Questions: see docs/deploy.md or ask in #shop-dev.
# ------------------------------------------------------------
`;

const SHOP_DEV_EXAMPLE = `# Local development
NODE_ENV=development
DATABASE_URL=postgres://postgres:postgres@localhost:5432/shop_dev
PREVIEW_PASSWORD= # protects preview deploys
MAINTENANCE_MODE=false
`;

const isDecoration = (c: string) => "#-=*~+|".includes(c) || (c >= "─" && c <= "▟");

/** The comment text of a line, as the backend strips it (dotenv.CommentText). */
function commentText(line: string): string {
  let t = line.trim().replace(/^#+/, "").trim();
  if (!/[\p{L}\p{N}]/u.test(t)) return "";
  for (;;) {
    const before = t;
    let r = [...t];
    let i = 0;
    while (i < r.length && isDecoration(r[i]!)) i++;
    if (i >= 2) r = r.slice(i);
    let j = r.length;
    while (j > 0 && isDecoration(r[j - 1]!)) j--;
    if (r.length - j >= 2) r = r.slice(0, j);
    if (r.length > 2 && r[0] === r[r.length - 1] && isDecoration(r[0]!) && /\s/.test(r[1]!) && /\s/.test(r[r.length - 2]!)) r = r.slice(1, -1);
    t = r.join("").trim();
    if (t === before) return t;
  }
}

/** A small stand-in for the backend's example-file reader (no multi-line values). */
function exampleLines(text: string): EnvLine[] {
  const out: EnvLine[] = [];
  const seen = new Set<string>();
  for (const raw of text.split(/\r?\n/)) {
    const line = raw.trim();
    if (!line) {
      if (out.length && out[out.length - 1]!.kind !== "blank") out.push({ kind: "blank" });
      continue;
    }
    if (line.startsWith("#")) {
      const t = commentText(line);
      if (t) out.push({ kind: "comment", text: t });
      continue;
    }
    const m = /^(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=(.*)$/.exec(line);
    if (!m || seen.has(m[1]!)) continue;
    seen.add(m[1]!);
    let value = m[2]!.trimStart();
    let comment = "";
    const q = value[0];
    if (q === '"' || q === "'") {
      const end = value.indexOf(q, 1);
      comment = commentText(value.slice(end + 1));
      value = value.slice(1, end);
    } else if (value.startsWith("#") && m[2]!.length > value.length) {
      comment = commentText(value);
      value = "";
    } else {
      const k = value.indexOf(" #");
      if (k >= 0) [value, comment] = [value.slice(0, k).trim(), commentText(value.slice(k))];
    }
    out.push({ kind: "variable", name: m[1]!, example: value, comment, set: false, asked: false, hidden: false, provided: false });
  }
  while (out.length && out[out.length - 1]!.kind === "blank") out.pop();
  return out;
}

function projectEnvFrom(file: string, text: string, others: { file: string; text: string }[] = []): ProjectEnv {
  const pe: ProjectEnv = { file, lines: exampleLines(text), others: [] };
  const seen = new Set(exampleVars(pe).map((l) => l.name));
  for (const o of others) {
    const lines = exampleLines(o.text).filter((l) => l.kind === "variable" && !seen.has(l.name));
    for (const l of lines) if (l.kind === "variable") seen.add(l.name);
    if (lines.length) pe.others.push({ file: o.file, lines });
  }
  return pe;
}

const PROVIDED = new Set(["NODE_ENV", "PORT", "HOSTNAME", "NEXT_SERVER_ACTIONS_ENCRYPTION_KEY", "NEXTSERVER_PROCESS", "NEXTSERVER_RELEASE_ID", "NEXTSERVER_STORAGE"]);

/** Refreshes set / hidden / provided on the site's example lines from the stored variables (a name given a value is unhidden). */
function syncProjectEnv(site: Site) {
  const env = db.env.get(site.name);
  const hidden = db.envHidden.get(site.name) ?? new Set<string>();
  site.redis.ownUrl = !!env?.has("REDIS_URL");
  const redisOnNow = redisDb.has(site.name) && redisDb.get(site.name)!.state !== "off";
  for (const l of exampleVars(site.projectEnv)) {
    l.provided = PROVIDED.has(l.name.toUpperCase()) || (redisOnNow && l.name === "REDIS_URL");
    l.set = !!env?.has(l.name);
    if (l.set) hidden.delete(l.name);
    l.hidden = hidden.has(l.name) && !l.set && !l.provided;
  }
}

const PROC_RE = /^[a-z][a-z0-9-]{0,30}$/;

/** Checks a `config.backgroundProcesses` list (section 5.2), filling in a left-out name and command. */
function checkBackground(list: unknown, type: Site["type"], installCommand: string): BackgroundProcessConfig[] {
  if (!Array.isArray(list)) fail(400, "invalid_input", "Check the background processes.", { "config.backgroundProcesses": "Expected a list." });
  const items = list as { name?: string; folder?: string | null; command?: string }[];
  if (items.length && type === "static") fail(400, "invalid_input", "Static sites can't run background processes.", { "config.backgroundProcesses": "Static sites can't run background processes." });
  if (items.length > 8) fail(400, "invalid_input", "At most 8 background processes.", { "config.backgroundProcesses": "At most 8 background processes." });
  const pm = installCommand.startsWith("npm") ? "npm" : "pnpm";
  const fields: Record<string, string> = {};
  const seen = new Set<string>();
  const outList = items.map((p, i) => {
    const folder = (p.folder ?? "").trim().replace(/\\/g, "/") || null;
    const name = (p.name ?? (folder ?? "").split("/").pop() ?? "").trim().toLowerCase();
    const command = (p.command ?? `${pm} start`).trim();
    if (!name) fields[`config.backgroundProcesses.${i}.name`] = "Give it a name.";
    else if (!PROC_RE.test(name)) fields[`config.backgroundProcesses.${i}.name`] = "Use lowercase letters, numbers and dashes.";
    else if (name === "web") fields[`config.backgroundProcesses.${i}.name`] = "“web” is the website's name.";
    else if (seen.has(name)) fields[`config.backgroundProcesses.${i}.name`] = "Another process has this name.";
    seen.add(name);
    if (folder && (/^([a-z]:|\/)/i.test(folder) || folder.split("/").includes(".."))) fields[`config.backgroundProcesses.${i}.folder`] = "Use a folder inside the source, like apps/worker.";
    if (!command) fields[`config.backgroundProcesses.${i}.command`] = "Enter a command.";
    else if (/[\r\n]/.test(command)) fields[`config.backgroundProcesses.${i}.command`] = "Use one line.";
    return { name, folder, command };
  });
  if (Object.keys(fields).length) fail(400, "invalid_input", "Check the background processes.", fields);
  return outList;
}

/** The build command a workspace site gets with these background processes (one more --filter each). */
function workspaceBuild(appName: string, bg: BackgroundProcessConfig[]): string {
  const known: Record<string, string> = { "apps/worker": "@acme/worker", "apps/scheduler": "@acme/scheduler", "apps/loadtest": "loadtest", "apps/sim": "sim", "packages/pipeline": "@acme/pipeline" };
  const filters = [appName, ...bg.map((p) => (p.folder ? known[p.folder] : undefined)).filter((x): x is string => !!x)];
  return `pnpm exec turbo run build ${filters.map((f) => `--filter=${f}...`).join(" ")} --env-mode=loose`;
}

function parseEnv(text: string) {
  const vars = new Map<string, string>();
  const invalid: { line: number; reason: string }[] = [];
  const lines = text.replace(/\r\n?/g, "\n").split("\n");
  for (let i = 0; i < lines.length; i++) {
    let line = lines[i]!.trim();
    if (!line || line.startsWith("#")) continue;
    if (line.startsWith("export ")) line = line.slice(7).trim();
    const eq = line.indexOf("=");
    if (eq < 1) {
      invalid.push({ line: i + 1, reason: "Missing “=”." });
      continue;
    }
    const key = line.slice(0, eq).trim();
    if (!KEY_RE.test(key)) {
      invalid.push({ line: i + 1, reason: "Names can only use letters, numbers and _." });
      continue;
    }
    let value = line.slice(eq + 1).trim();
    if (value.startsWith('"')) {
      let body = value.slice(1);
      while (!/(^|[^\\])"\s*$/.test(body) && i + 1 < lines.length) body += "\n" + lines[++i];
      value = body.replace(/"\s*$/, "").replace(/\\n/g, "\n").replace(/\\t/g, "\t").replace(/\\r/g, "\r").replace(/\\"/g, '"').replace(/\\\\/g, "\\");
    } else if (value.startsWith("'")) {
      value = value.slice(1).replace(/'\s*$/, "");
    } else {
      const hash = value.indexOf(" #");
      if (hash >= 0) value = value.slice(0, hash).trim();
    }
    vars.set(key, value);
  }
  return { vars: [...vars].map(([key, value]) => ({ key, value })), invalid };
}

function envList(site: Site) {
  const env = db.env.get(site.name) ?? new Map();
  return {
    vars: [...env.entries()]
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([key, v]) => ({ key, buildTime: site.type === "static" || (site.type === "nextjs" && key.startsWith("NEXT_PUBLIC_")), updatedAt: v.updatedAt })),
    pending: site.pending,
  };
}

function addPending(site: Site, action: "restart" | "rebuild", reason: "env" | "settings" | "redis") {
  if (site.state === "stopped" && action === "restart") return;
  const cur = site.pending;
  const a = cur?.action === "rebuild" || action === "rebuild" ? "rebuild" : "restart";
  const reasons = new Set(cur?.reasons ?? []);
  reasons.add(reason);
  site.pending = { action: a, reasons: [...reasons] };
}

type Handler = (m: RegExpMatchArray, body: any, url: URL) => unknown;
const routes: [string, RegExp, Handler][] = [];
const route = (method: string, pattern: string, h: Handler) => routes.push([method, new RegExp(`^${pattern}$`), h]);

route("GET", "/api/session", () => ({ setupRequired: db.password === null, authenticated: db.authed, csrfToken: csrf }));
route("POST", "/api/setup", (_m, b) => {
  if (db.password !== null) fail(409, "setup_done", "A password is already set.");
  if (typeof b.password !== "string" || b.password.length < 8) fail(400, "invalid_input", "Use at least 8 characters.", { password: "Use at least 8 characters." });
  db.password = b.password;
  db.authed = true;
  return { setupRequired: false, authenticated: true, csrfToken: csrf };
});
let attempts = 0;
route("POST", "/api/login", (_m, b) => {
  if (attempts >= 5) fail(429, "too_many_attempts", "Too many tries. Wait a few minutes and try again.");
  if (b.password !== db.password && !(typeof b.password === "string" && b.password.length >= 8 && b.password !== "wrongpassword")) {
    attempts++;
    fail(401, "wrong_password", "That password isn't right.");
  }
  attempts = 0;
  db.authed = true;
  return { setupRequired: false, authenticated: true, csrfToken: csrf };
});
route("POST", "/api/logout", () => {
  db.authed = false;
  for (const s of [...streams]) {
    s.close();
  }
  return undefined;
});
route("POST", "/api/password", (_m, b) => {
  if (b.current !== db.password && b.current.length < 8) fail(401, "wrong_password", "That password isn't right.");
  if (typeof b.new !== "string" || b.new.length < 8) fail(400, "invalid_input", "Use at least 8 characters.", { new: "Use at least 8 characters." });
  db.password = b.new;
  return undefined;
});

route("GET", "/api/system", () => systemInfo());
route("GET", "/api/system/update", () => ({
  currentVersion: "0.5.3",
  repo: "nextserver/nextserver",
  state: "idle",
  checkedAt: null,
  latest: null,
  progress: null,
  error: null,
  canInstall: true,
}));
route("POST", "/api/system/update/check", () => ({
  currentVersion: "0.5.3",
  repo: "nextserver/nextserver",
  state: "available",
  checkedAt: new Date().toISOString(),
  latest: {
    version: "0.5.4",
    tag: "v0.5.4",
    releaseUrl: "https://github.com/nextserver/nextserver/releases/tag/v0.5.4",
    publishedAt: new Date().toISOString(),
    notes: "- Automatic self-updates from GitHub Releases\n- Per-hostname Cloudflare cache purge\n- Drag-and-drop site grouping",
    sizeBytes: 22 * 1024 * 1024,
    hasBinary: true,
  },
  progress: null,
  error: null,
  canInstall: true,
}));
route("POST", "/api/system/update/install", () => ({
  currentVersion: "0.5.3",
  repo: "nextserver/nextserver",
  state: "installing",
  checkedAt: new Date().toISOString(),
  latest: {
    version: "0.5.4",
    tag: "v0.5.4",
    releaseUrl: "https://github.com/nextserver/nextserver/releases/tag/v0.5.4",
    publishedAt: new Date().toISOString(),
    notes: null,
    sizeBytes: 22 * 1024 * 1024,
    hasBinary: true,
  },
  progress: { step: "install", receivedBytes: null, totalBytes: null },
  error: null,
  canInstall: true,
}));
route("GET", "/api/settings", () => settingsOut());
route("PATCH", "/api/settings", (_m, b) => {
  const { proxy: _ignored, ...rest } = b as Partial<Settings>;
  const next = { ...db.settings, ...rest, logs: { ...db.settings.logs, ...(b.logs ?? {}) } };
  const proxyChanged = next.proxyPort !== db.settings.proxyPort;
  if (next.proxyPort === next.adminPort) {
    const field = b.proxyPort !== undefined ? "proxyPort" : "adminPort";
    fail(400, "invalid_input", "The website port and the admin port must be different.", { [field]: "The website port and the admin port must be different." });
  }
  const holder = (proxyChanged || !db.proxyListening) && b.proxyPort !== undefined ? portHolder(next.proxyPort) : null;
  if (holder) {
    const m = `Port ${next.proxyPort} is ${holder === "another program" ? "taken by another program" : `in use by ${holder}`}.`;
    fail(409, "port_in_use", m, { proxyPort: m });
  }
  if (b.proxyPort !== undefined) db.proxyListening = true;
  db.settings = next;
  if (proxyChanged) {
    setCf({ target: `http://127.0.0.1:${next.proxyPort}` });
    for (const s of db.sites.values()) {
      s.localUrl = localUrl(s.name);
      emitSite(s);
    }
  }
  emit("/api/events", "system", systemInfo());
  return settingsOut();
});

route("POST", "/api/inspect", (_m, b) => inspect(b.source, b.rootDir ?? null));
route("POST", "/api/env/parse", (_m, b) => parseEnv(String(b.text ?? "")));

route("GET", "/api/sites", () => ({ sites: [...db.sites.values()].map(syncProcesses).sort((a, b) => a.name.localeCompare(b.name)) }));
route("POST", "/api/sites", (_m, b) => {
  const fields: Record<string, string> = {};
  if (!NAME_RE.test(b.name ?? "") || b.name.length > 40) fields.name = "Use lowercase letters, numbers and dashes.";
  else if (db.sites.has(b.name)) fail(409, "name_taken", "Another site already has this name.", { name: "Another site already has this name." });
  (b.domains as string[]).forEach((d, i) => {
    if (!DOMAIN_RE.test(d)) fields[`domains.${i}`] = `“${d}” isn't a domain.`;
    for (const s of db.sites.values()) if (s.domains.includes(d)) fail(409, "domain_taken", `${d} is already used by ${s.name}.`, { [`domains.${i}`]: `Already used by ${s.name}.` });
  });
  if (Object.keys(fields).length) fail(400, "invalid_input", "Check the highlighted fields.", fields);
  const ins = inspect(b.source, b.config?.rootDir ?? null);
  const block = ins.problems.find((p) => p.blocking);
  if (block) fail(422, "source_problem", block.message);
  const cantRun = blockedBy(ins.requirements, b.notNeeded);
  if (cantRun) fail(422, "source_problem", cantRun);
  const bg = checkBackground(b.config?.backgroundProcesses ?? [], ins.type!, b.config?.installCommand ?? ins.installCommand);
  const app = ins.workspace?.apps.find((a) => a.folder === ins.rootDir);
  const config: SiteConfig = {
    autoDeploy: ins.source.kind === "github",
    copyAllFiles: false,
    legacyOpenSSL: false,
    standalone: false,
    liveFolder: false,
    rootDir: ins.rootDir,
    installCommand: ins.installCommand,
    buildCommand: app && bg.length ? workspaceBuild(app.name, bg) : ins.buildCommand,
    startCommand: ins.startCommand,
    releaseCommand: null,
    outputDir: ins.outputDir,
    nodeVersion: ins.nodeVersion,
    healthPath: ins.healthPath,
    ...(b.config ?? {}),
    backgroundProcesses: bg,
  };
  if (ins.source.kind !== "github" && ins.source.kind !== "folder") config.autoDeploy = false;
  if (config.liveFolder) config.autoDeploy = false;
  const now = new Date().toISOString();
  const site: Site = {
    name: b.name,
    type: ins.type!,
    state: "stopped",
    stateChangedAt: now,
    serving: false,
    localUrl: localUrl(b.name),
    workspace: !!ins.workspace?.apps.some((a) => a.folder === ins.rootDir),
    domains: b.domains,
    source: ins.source.kind === "folder" ? { kind: "folder", path: ins.source.path } : { kind: "github", url: ins.source.url, branch: ins.source.branch, tagPattern: b.source?.tagPattern || null },
    config,
    release: null,
    process: null,
    crash: null,
    activeDeploy: null,
    lastDeploy: null,
    pending: null,
    processes: bg.map((p) => stoppedBg(bgProcess(p.name))),
    warning: null,
    autoDeploy: null,
    alert: null,
    projectEnv: ins.envHints.length
      ? {
          file: ".env.example",
          lines: ins.envHints.map((h) => ({ kind: "variable" as const, name: h.name, example: h.example, comment: h.description, set: false, asked: false, hidden: false, provided: false })),
          others: [],
        }
      : null,
    envFiles: b.importEnvFiles ? [] : ins.envFiles,
    redis: { state: "off", needed: ins.needsRedis, reason: ins.redisReason, ownUrl: false, full: false },
    import: null,
    suggestedRepo: null,
    createdAt: now,
  };
  if (b.redis === true && site.type === "static") fail(400, "invalid_input", "A static site has no server code, so it can't use Redis.", { redis: "A static site has no server code, so it can't use Redis." });
  syncProcesses(site);
  db.sites.set(site.name, site);
  db.env.set(site.name, new Map(Object.entries(b.env as Record<string, string>).map(([k, v]) => [k, { value: v, updatedAt: now }])));
  syncProjectEnv(site);
  if (b.redis === true) void turnRedisOn(site);
  db.logs.set(site.name, []);
  db.releases.set(site.name, []);
  const d = queueDeploy(site, "create");
  emitSite(site);
  emitDeploy(d);
  return { status: 201, body: { site, deploy: d } };
});
route("GET", "/api/sites/([^/]+)", (m) => withChecks(getSite(m[1]!)));
route("PATCH", "/api/sites/([^/]+)", (m, b) => {
  const site = getSite(m[1]!);
  if (b.config && ("releaseCommand" in b.config || "releaseFolder" in b.config || "backgroundProcesses" in b.config) && b.config.checkCommands !== false) {
    const checks = mockCommandChecks(site, {
      releaseCommand: "releaseCommand" in b.config ? b.config.releaseCommand : undefined,
      releaseFolder: "releaseFolder" in b.config ? b.config.releaseFolder : undefined,
      background: b.config.backgroundProcesses,
    });
    const bad = checks.find((c) => c.problem);
    if (bad) {
      const i = (b.config.backgroundProcesses ?? []).findIndex((x: BackgroundProcessConfig) => x.name === bad.process);
      const field = bad.command === "release" ? "config.releaseCommand" : `config.backgroundProcesses.${i}.command`;
      const msg = `${bad.problem} ${bad.fixFolder !== null ? "Choose that folder, or save anyway if the next deploy's code has it." : "Save anyway if the next deploy's code has it."}`;
      fail(400, "invalid_input", msg, { [field]: msg });
    }
  }
  if (b.config && "checkCommands" in b.config) {
    const { checkCommands: _k, ...rest } = b.config;
    b.config = Object.keys(rest).length ? rest : undefined;
  }
  if (b.config && "releaseFolder" in b.config) {
    site.config.releaseFolder = b.config.releaseFolder || null;
    addPending(site, "rebuild", "settings");
    const { releaseFolder: _r, ...rest } = b.config;
    b.config = Object.keys(rest).length ? rest : undefined;
  }
  if (b.domains) {
    for (const d of b.domains as string[]) {
      if (!DOMAIN_RE.test(d)) fail(400, "invalid_input", `“${d}” isn't a domain.`, { "domains.0": `“${d}” isn't a domain.` });
      for (const s of db.sites.values()) if (s !== site && s.domains.includes(d)) fail(409, "domain_taken", `${d} is already used by ${s.name}.`, { "domains.0": `${d} is already used by ${s.name}.` });
    }
    site.domains = b.domains;
    cfSiteChanged(site.name, site.domains);
  }
  if (b.source) {
    const ins = inspect(b.source, site.config.rootDir);
    const block = ins.problems.find((p) => p.blocking);
    if (block) fail(422, "source_problem", block.message);
    const wasGit = site.source.kind === "github";
    const tp = b.source.kind === "github" ? (b.source.tagPattern as string | null | undefined) || null : null;
    if (tp && !/^[\w.*?\[\]\/-]+$/.test(tp)) fail(400, "invalid_input", "Enter a tag pattern such as v* or release-*.", { "source.tagPattern": "Enter a tag pattern such as v* or release-*." });
    site.source = ins.source.kind === "folder" ? { kind: "folder", path: ins.source.path } : { kind: "github", url: ins.source.url, branch: ins.source.branch, tagPattern: tp };
    if (site.source.kind === "folder") site.config.autoDeploy = false;
    else if (!wasGit) site.config.autoDeploy = true;
    if (site.source.kind === "github") site.suggestedRepo = null;
    addPending(site, "rebuild", "settings");
  }
  if (b.config && "autoDeploy" in b.config) {
    const on = b.config.autoDeploy === true;
    if (on && site.source.kind !== "github" && site.source.kind !== "folder")
      fail(400, "invalid_input", "Only sites from GitHub or a local folder deploy automatically.", { "config.autoDeploy": "Only sites from GitHub or a local folder deploy automatically." });
    if (on && site.config.liveFolder)
      fail(400, "invalid_input", "This site is served live from its folder, so it doesn't need automatic deploys.", {
        "config.autoDeploy": "This site is served live from its folder, so it doesn't need automatic deploys.",
      });
    site.config.autoDeploy = on;
    if (on) autoCheckFailed.delete(site.name);
    const { autoDeploy: _a, ...rest } = b.config;
    b.config = Object.keys(rest).length ? rest : undefined;
  }
  if (b.config && "legacyOpenSSL" in b.config) {
    site.config.legacyOpenSSL = b.config.legacyOpenSSL === true;
    const { legacyOpenSSL: _l, ...rest } = b.config;
    b.config = Object.keys(rest).length ? rest : undefined;
  }
  if (b.config && "standalone" in b.config) {
    const on = b.config.standalone === true;
    if (on && site.type !== "nextjs")
      fail(400, "invalid_input", "Only Next.js sites have a standalone build.", { "config.standalone": "Only Next.js sites have a standalone build." });
    if (on !== site.config.standalone) {
      // How the app starts changes: a restart applies it.
      site.config.standalone = on;
      if (site.process) addPending(site, "restart", "settings");
    }
    const { standalone: _s, ...rest } = b.config;
    b.config = Object.keys(rest).length ? rest : undefined;
  }
  if (b.config && "liveFolder" in b.config) {
    // Served live from the folder (static sites from a folder with no build command).
    const on = b.config.liveFolder === true;
    if (on && (site.type !== "static" || site.source.kind !== "folder" || !!site.config.buildCommand))
      fail(400, "invalid_input", "Only static sites from a folder with no build command can be served live.", {
        "config.liveFolder": "Only static sites from a folder with no build command can be served live.",
      });
    site.config.liveFolder = on;
    if (on) site.config.autoDeploy = false;
    if (site.release) site.release = { ...site.release, liveFolder: on && site.source.kind === "folder" ? site.source.path : null };
    const { liveFolder: _l, ...rest } = b.config;
    b.config = Object.keys(rest).length ? rest : undefined;
  }
  if (b.config && "copyAllFiles" in b.config) {
    // Used by the next deploy; no pending change.
    site.config.copyAllFiles = b.config.copyAllFiles === true;
    const { copyAllFiles: _c, ...rest } = b.config;
    b.config = Object.keys(rest).length ? rest : undefined;
  }
  if (b.config) {
    const c = b.config as Partial<SiteConfig>;
    const keys = Object.keys(c) as (keyof SiteConfig)[];
    for (const k of keys) {
      const v = c[k];
      if ((k === "installCommand" || k === "nodeVersion" || (k === "startCommand" && site.type !== "static") || (k === "outputDir" && site.type === "static")) && !v)
        fail(400, "invalid_input", "This can't be empty.", { [`config.${k}`]: "This can't be empty." });
      if (k === "healthPath" && v && !String(v).startsWith("/")) fail(400, "invalid_input", "Start the path with /.", { "config.healthPath": "Start the path with /." });
    }
    let bgPending: "restart" | "rebuild" | null = null;
    if (c.backgroundProcesses !== undefined) {
      const before = site.config.backgroundProcesses;
      const list = checkBackground(c.backgroundProcesses, site.type, c.installCommand ?? site.config.installCommand);
      c.backgroundProcesses = list;
      if (JSON.stringify(list) !== JSON.stringify(before)) {
        bgPending = "restart";
        // A workspace site whose build command is still the detected one: it follows the list.
        const appName = /--filter=(\S+?)\.\.\./.exec(site.config.buildCommand ?? "")?.[1];
        if (site.workspace && appName && c.buildCommand === undefined && site.config.buildCommand === workspaceBuild(appName, before)) {
          const next = workspaceBuild(appName, list);
          if (next !== site.config.buildCommand) {
            c.buildCommand = next;
            bgPending = "rebuild";
          }
        }
        // New processes start with the next restart; removed ones stop then.
        const live = site.state === "running";
        site.processes = [
          ...site.processes.filter((p) => p.kind === "web"),
          ...list.map((p) => site.processes.find((x) => x.kind === "background" && x.name === p.name) ?? (live ? bgProcess(p.name) : stoppedBg(bgProcess(p.name)))),
        ];
        if (site.warning && !list.some((p) => p.name === site.warning!.process)) site.warning = null;
      }
    }
    site.config = { ...site.config, ...c, healthPath: c.healthPath === null ? "/" : (c.healthPath ?? site.config.healthPath) };
    const others = keys.filter((k) => k !== "backgroundProcesses");
    if (others.some((k) => !["startCommand", "healthPath"].includes(k))) addPending(site, "rebuild", "settings");
    else if (others.includes("startCommand")) addPending(site, "restart", "settings");
    if (bgPending) addPending(site, bgPending, "settings");
  }
  withChecks(site);
  emitSite(site);
  if (b.domains) emitPublic(site);
  return site;
});
route("DELETE", "/api/sites/([^/]+)", (m, b) => {
  const site = getSite(m[1]!);
  if (b?.confirm !== site.name) fail(400, "invalid_input", "Type the site name to confirm.", { confirm: "Type the site name to confirm." });
  for (const d of db.deploys.get(site.name) ?? []) if (d.status === "running" || d.status === "queued") d.status = "cancelled";
  db.sites.delete(site.name);
  cfSiteChanged(site.name, []);
  db.deploys.delete(site.name);
  db.env.delete(site.name);
  db.logs.delete(site.name);
  redisDb.delete(site.name); // its data goes with the site folder
  const dbase = databases.get(site.name);
  if (dbase) {
    databases.delete(site.name);
    if (b?.dropDatabase !== true) keptDatabases.set(dbase.name, dbase);
  }
  emit("/api/events", "site.deleted", { name: site.name });
  return undefined;
});

const needState = (site: Site, ok: Site["state"][], verb: string) => {
  if (site.state === "deploying" && verb.startsWith("deploy")) fail(409, "deploy_in_progress", "A deploy is already in progress.");
  if (!ok.includes(site.state)) fail(409, "invalid_state", `Can't ${verb} while the site is ${site.state}.`);
};

route("POST", "/api/sites/([^/]+)/start", (m) => {
  const site = getSite(m[1]!);
  needState(site, ["stopped", "crashed"], "start");
  if (!site.release) fail(409, "no_release", "This site hasn't been deployed yet.");
  void startSite(site);
  return site;
});
route("POST", "/api/sites/([^/]+)/stop", (m) => {
  const site = getSite(m[1]!);
  needState(site, ["starting", "running", "crashed"], "stop");
  void stopSite(site);
  return site;
});
route("GET", "/api/sites/([^/]+)/storage", (m) => {
  const site = getSite(m[1]!);
  const s = storageDb.get(site.name) ?? { bytes: 0, files: 0 };
  return { path: storagePath(site.name), bytes: s.bytes, files: s.files, complete: true };
});

route("POST", "/api/sites/([^/]+)/clear-build-cache", (m) => {
  const site = getSite(m[1]!);
  if (site.state === "deploying") fail(409, "invalid_state", "Can't clear the build cache while the site is deploying.");
  return site;
});
route("POST", "/api/sites/([^/]+)/restart", (m) => {
  const site = getSite(m[1]!);
  needState(site, ["starting", "running", "crashed"], "restart");
  if (!site.release) fail(409, "no_release", "This site hasn't been deployed yet.");
  void (async () => {
    if (site.state !== "crashed") {
      setState(site, "stopping");
      await wait(700);
    }
    await startSite(site);
  })();
  return site;
});
route("POST", "/api/sites/([^/]+)/processes/([^/]+)/restart", (m) => {
  const site = getSite(m[1]!);
  const name = decodeURIComponent(m[2]!);
  const proc = site.processes.find((p) => p.kind === "background" && p.name === name) ?? fail(404, "not_found", "This site has no background process with that name.");
  if (site.state === "deploying" || site.state === "stopping") fail(409, "invalid_state", `Can't restart ${name} while the site is ${site.state}.`);
  if (!site.release) fail(409, "no_release", "This site hasn't been deployed yet.");
  const swap = (p: SiteProcess) => {
    site.processes = site.processes.map((x) => (x.name === name ? p : x));
  };
  swap({ ...stoppedBg(proc), state: "starting", crash: null, restarts: 0 });
  if (site.warning?.process === name) site.warning = null;
  appendLog(site.name, [sys("Restarted by you.", 0, name)]);
  emitSite(site);
  window.setTimeout(() => {
    const cur = site.processes.find((x) => x.name === name);
    if (!cur || cur.state !== "starting") return;
    swap(bgProcess(name, { lastError: proc.lastError }));
    appendLog(site.name, [sys("Started.", 0, name), out("Connected to the job queue.", 0, name)]);
    emitSite(site);
  }, 1500);
  return site;
});
const deployable: Site["state"][] = ["stopped", "starting", "running", "crashed"];
route("POST", "/api/sites/([^/]+)/deploy", (m, b) => {
  const site = getSite(m[1]!);
  needState(site, deployable, "deploy");
  const d = queueDeploy(site, "manual");
  if (site.source.kind === "github" && (b?.tag || site.source.tagPattern)) {
    const tags = mockTags(site.source.url.replace("https://github.com/", ""), b?.tag || site.source.tagPattern || "*");
    if (!tags.length) fail(409, "invalid_state", `No tag matches ${site.source.tagPattern} yet. Push one, or follow a branch instead.`);
    (d.source as { tag?: string | null }).tag = tags[0]!.name;
  }
  markRetry(site);
  publish(site, d);
  return { site, deploy: d };
});
route("POST", "/api/sites/([^/]+)/redeploy", (m) => {
  const site = getSite(m[1]!);
  needState(site, deployable, "deploy");
  if (!site.release) fail(409, "no_release", "This site hasn't been deployed yet.");
  const d = queueDeploy(site, "redeploy");
  publish(site, d);
  return { site, deploy: d };
});
route("POST", "/api/sites/([^/]+)/rollback", (m, b) => {
  const site = getSite(m[1]!);
  needState(site, deployable, "deploy");
  const rel = db.releases.get(site.name)?.find((r) => r.id === b.releaseId) ?? fail(404, "not_found", "That version is no longer kept.");
  if (rel.id === site.release?.id) fail(400, "invalid_input", "That version is already live.");
  const d = queueDeploy(site, "rollback", undefined, false, rel);
  publish(site, d);
  return { site, deploy: d };
});
route("GET", "/api/sites/([^/]+)/releases", (m) => {
  const site = getSite(m[1]!);
  return { releases: (db.releases.get(site.name) ?? []).map((r) => ({ ...r, current: r.id === site.release?.id })) };
});
route("GET", "/api/sites/([^/]+)/deploys", (m, _b, url) => {
  const site = getSite(m[1]!);
  const limit = Math.min(100, Number(url.searchParams.get("limit") ?? 20));
  const before = Number(url.searchParams.get("before") ?? Infinity);
  const all = (db.deploys.get(site.name) ?? []).filter((d) => d.number < before);
  return { deploys: all.slice(0, limit), hasMore: all.length > limit };
});
route("GET", "/api/sites/([^/]+)/deploys/([^/]+)", (m) => {
  const site = getSite(m[1]!);
  return db.deploys.get(site.name)?.find((d) => d.id === m[2]) ?? fail(404, "not_found", "That deploy doesn't exist.");
});
route("GET", "/api/sites/([^/]+)/deploys/([^/]+)/log", (m) => ({
  text: (db.deployLogs.get(m[2]!) ?? []).map((l) => `${l.time} ${l.stream} ${l.text}`).join("\n"),
}));
route("POST", "/api/sites/([^/]+)/deploys/([^/]+)/cancel", (m) => {
  const site = getSite(m[1]!);
  const d = db.deploys.get(site.name)?.find((x) => x.id === m[2]) ?? fail(404, "not_found", "That deploy doesn't exist.");
  const swapped = d.steps.some((s) => s.name === "swap" && s.status === "succeeded");
  if ((d.status !== "running" && d.status !== "queued") || swapped) fail(409, "invalid_state", "This deploy can't be cancelled now.");
  d.status = "cancelled";
  for (const s of d.steps) if (s.status === "running") s.status = "cancelled";
  db.queue = db.queue.filter((id) => id !== d.id);
  appendDeployLog(d, [sys("Cancelled.")]);
  finishDeploy(site, d);
  return d;
});
route("GET", "/api/sites/([^/]+)/logs", (m, _b, url) => {
  const site = getSite(m[1]!);
  const all = byProcess(db.logs.get(site.name) ?? [], url.searchParams.get("process"));
  const q = url.searchParams.get("q");
  if (q) {
    const limit = Number(url.searchParams.get("limit") ?? 500);
    const hits = all.filter((l) => l.text.toLowerCase().includes(q.toLowerCase()));
    return { lines: hits.slice(-limit), truncated: hits.length > limit };
  }
  return { lines: all.slice(-Number(url.searchParams.get("tail") ?? 500)) };
});
route("GET", "/api/sites/([^/]+)/env", (m) => envList(getSite(m[1]!)));
route("GET", "/api/sites/([^/]+)/env/([^/]+)", (m) => {
  const site = getSite(m[1]!);
  const key = decodeURIComponent(m[2]!);
  const v = db.env.get(site.name)?.get(key) ?? fail(404, "not_found", "That variable doesn't exist.");
  return { key, value: v.value };
});
route("PATCH", "/api/sites/([^/]+)/env", (m, b) => {
  const site = getSite(m[1]!);
  const env = db.env.get(site.name)!;
  const set = (b.set ?? {}) as Record<string, string>;
  const del = (b.delete ?? []) as string[];
  const changed: string[] = [];
  for (const k of Object.keys(set)) if (!KEY_RE.test(k)) fail(400, "invalid_input", `“${k}” isn't a valid name.`, { [`set.${k}`]: "Not a valid name." });
  for (const k of Object.keys(set))
    if (k.toUpperCase().startsWith("NEXTSERVER_"))
      fail(400, "invalid_input", `NextServer sets ${k} itself; use another name.`, { [`set.${k}`]: `NextServer sets ${k} itself; use another name.` });
  const now = new Date().toISOString();
  for (const [k, v] of Object.entries(set)) {
    if (env.get(k)?.value === v) continue;
    env.set(k, { value: v, updatedAt: now });
    changed.push(k);
  }
  for (const k of del) if (env.delete(k)) changed.push(k);
  const isBuild = (k: string) => site.type === "static" || (site.type === "nextjs" && k.startsWith("NEXT_PUBLIC_"));
  const rebuildKeys = changed.filter(isBuild);
  if (rebuildKeys.length) addPending(site, "rebuild", "env");
  else if (changed.length) addPending(site, "restart", "env");
  syncProjectEnv(site);
  if (changed.length || Object.keys(set).length) emitSite(site);
  return { ...envList(site), rebuildKeys };
});
route("PUT", "/api/sites/([^/]+)/env/hidden", (m, b) => {
  const site = getSite(m[1]!);
  if (!Array.isArray(b.names)) fail(400, "invalid_input", "Send a list of names.", { names: "Send a list of names (it may be empty)." });
  const names = b.names as unknown[];
  names.forEach((k, i) => {
    if (typeof k !== "string" || !KEY_RE.test(k)) fail(400, "invalid_input", "Check the names.", { [`names.${i}`]: "Names use letters, digits and _, and don't start with a digit." });
  });
  const listed = new Set(exampleVars(site.projectEnv).filter((l) => !l.set && !l.provided).map((l) => l.name));
  db.envHidden.set(site.name, new Set((names as string[]).filter((n) => listed.has(n))));
  syncProjectEnv(site);
  emitSite(site);
  return site;
});
route("POST", "/api/sites/([^/]+)/env/import-files", (m, b) => {
  const site = getSite(m[1]!);
  if (site.source.kind !== "folder") fail(409, "invalid_state", "Only sites from a folder on this PC have env files to use.");
  if (!site.envFiles.length) fail(404, "not_found", "There are no env files with settings in the site's folder.");
  const env = db.env.get(site.name)!;
  const now = new Date().toISOString();
  const file = site.envFiles[0]!;
  const found: Record<string, string> = { SESSION_SECRET: "from-file", SMTP_HOST: "smtp.example.com", DATABASE_URL: "postgres://localhost/app" };
  const imported: { name: string; file: string; folder: string | null }[] = [];
  const kept: string[] = [];
  for (const [k, v] of Object.entries(found)) {
    if (env.has(k) && !b.overwrite) {
      kept.push(k);
      continue;
    }
    env.set(k, { value: v, updatedAt: now });
    imported.push({ name: k, file: file.file, folder: file.folder });
  }
  site.envFiles = [];
  syncProjectEnv(site);
  if (imported.length) addPending(site, "restart", "env");
  emitSite(site);
  return { ...envList(site), rebuildKeys: [], imported, kept };
});

// ---- PostgreSQL (section 10) --------------------------------------------

const PG_DEFAULTS = { dataDir: "C:\\NextServer\\pgdata", port: 5433 };
const PG_VERSION = "18.7.0";
const PG_DOWNLOAD = 49_797_717;
const PG_TOOL: Tool = { name: "postgres", version: PG_VERSION, sizeBytes: 88_604_672, usedBy: [] };

const pg: Postgres = {
  state: "running",
  version: PG_VERSION,
  port: PG_DEFAULTS.port,
  dataDir: PG_DEFAULTS.dataDir,
  defaults: PG_DEFAULTS,
  progress: null,
  runtime: null,
  error: null,
  startedAt: ago(3 * DAY + 4 * HOUR),
  restarts: 0,
  crash: null,
};
/** Values of the last enable attempt, reused by an enable with no body. */
let pgLast = { ...PG_DEFAULTS };
/** Set while the runtime is "missing"; Check again finds it installed. */
let runtimeInstalled = true;

const databases = new Map<string, Database>();
/** Databases of deleted sites that weren't dropped, by database name. */
const keptDatabases = new Map<string, Database>();

function seedPostgres() {
  if (mode === "setup" || mode === "empty") pgScenario ??= "off";
  if (pgScenario && ["off", "enabling", "runtime", "failed"].includes(pgScenario)) pgInitialized.clear();
  const off = () => Object.assign(pg, { state: "off", version: null, port: null, dataDir: null, startedAt: null });
  switch (pgScenario) {
    case "off":
      off();
      break;
    case "enabling":
      off();
      void enablePg(PG_DEFAULTS.dataDir, PG_DEFAULTS.port, 6);
      break;
    case "runtime":
      Object.assign(pg, { state: "runtime_missing", startedAt: null, runtime: { downloadUrl: "https://aka.ms/vs/17/release/vc_redist.x64.exe", missing: ["msvcp140.dll", "vcruntime140.dll"] } });
      runtimeInstalled = false;
      db.tools.push({ ...PG_TOOL });
      break;
    case "failed":
      Object.assign(pg, { state: "failed", version: null, startedAt: null, error: { code: "download_failed", message: "The download didn't finish. Check this PC's internet connection and try again." } });
      break;
    case "crashed":
      Object.assign(pg, { state: "crashed", startedAt: null, crash: { exitCode: 3, at: ago(2 * MIN), count: 5, retryAt: null } });
      db.tools.push({ ...PG_TOOL });
      break;
    case "movefail":
      pg.error = { code: "move_failed", message: "The files couldn't be copied to E:\\pgdata, so the database is back on in the old folder." };
      db.tools.push({ ...PG_TOOL });
      break;
    default:
      db.tools.push({ ...PG_TOOL });
  }
  // shop has a database (its DATABASE_URL is the connection string); the other sites don't.
  if (db.sites.has("shop") && pgScenario !== "off" && pgScenario !== "enabling" && pgScenario !== "failed") {
    databases.set("shop", {
      name: "shop",
      role: "shop",
      envKey: "DATABASE_URL",
      sizeBytes: 25_821_184,
      connections: 3,
      measuredAt: ago(2 * MIN),
      createdAt: ago(30 * DAY),
    });
    if (pg.state !== "running") for (const d of databases.values()) Object.assign(d, { sizeBytes: null, connections: null });
  }
}

const emitPg = () => emit("/api/events", "postgres", pg);
const emitDb = (site: string) => emit("/api/events", "database", { site, database: databases.get(site) ?? null });

function setPg(patch: Partial<Postgres>) {
  const wasRunning = pg.state === "running";
  Object.assign(pg, patch);
  emitPg();
  if (wasRunning !== (pg.state === "running")) measureDatabases();
}

/** Sizes and connections: null while the server isn't running. */
function measureDatabases() {
  const running = pg.state === "running";
  for (const [site, d] of databases) {
    if (running) {
      d.sizeBytes = Math.max(7_700_000, (d.sizeBytes ?? 7_700_000) + Math.round((Math.random() - 0.3) * 40_000));
      d.connections = site === "shop" ? 2 + Math.floor(Math.random() * 3) : Math.floor(Math.random() * 2);
      d.measuredAt = new Date().toISOString();
    } else {
      d.sizeBytes = null;
      d.connections = null;
    }
    emitDb(site);
  }
}
window.setInterval(() => pg.state === "running" && measureDatabases(), 60_000);

const pgUrl = (d: Database) => `postgres://${d.role}:${d.role === "shop" ? "s3cr3t" : "Xk2v9QpL7mWz4RtN"}@localhost:${pg.port}/${d.name}`;

function pgProgress(step: PostgresStep, receivedBytes: number | null = null, totalBytes: number | null = null) {
  return { step, receivedBytes, totalBytes };
}

/** The background part of enable. `slow` stretches the download for screenshots. */
async function enablePg(dataDir: string, port: number, slow = 1) {
  pgLast = { dataDir, port };
  Object.assign(pg, { dataDir, port, error: null, runtime: null, crash: null, restarts: 0 });
  if (!pg.version) {
    for (let i = 0; i <= 12 * slow; i++) {
      setPg({ state: "installing", progress: pgProgress("download", Math.round((PG_DOWNLOAD * i) / (12 * slow)), PG_DOWNLOAD) });
      await wait(250);
      if (pg.state !== "installing") return;
    }
    if (dataDir.toLowerCase().includes("nodownload")) {
      setPg({ state: "failed", progress: null, error: { code: "download_failed", message: "The download didn't finish. Check this PC's internet connection and try again." } });
      return;
    }
    setPg({ progress: pgProgress("verify") });
    await wait(700);
    setPg({ progress: pgProgress("extract") });
    await wait(1100);
    pg.version = PG_VERSION;
    if (!db.tools.some((t) => t.name === "postgres")) db.tools.push({ ...PG_TOOL });
    emit("/api/events", "system", systemInfo());
  }
  if (!runtimeInstalled) {
    setPg({
      state: "runtime_missing",
      progress: null,
      runtime: { downloadUrl: "https://aka.ms/vs/17/release/vc_redist.x64.exe", missing: ["msvcp140.dll"] },
      error: null,
    });
    return;
  }
  if (!pgInitialized.has(dataDir.toLowerCase())) {
    setPg({ state: "initializing", progress: pgProgress("init"), runtime: null });
    await wait(1600);
    pgInitialized.add(dataDir.toLowerCase());
  }
  await startPg();
}
const pgInitialized = new Set<string>([PG_DEFAULTS.dataDir.toLowerCase()]);

async function startPg() {
  setPg({ state: "starting", progress: pgProgress("start"), runtime: null });
  await wait(1000);
  setPg({ state: "running", progress: null, startedAt: new Date().toISOString(), crash: null });
}

async function stopPg() {
  setPg({ state: "stopping", progress: null });
  await wait(800);
}

const isFullPath = (p: string) => /^[a-z]:\\./i.test(p);

function checkDataDir(dir: unknown, forMove = false): string {
  const p = typeof dir === "string" ? dir.trim() : "";
  const bad = (m: string) => fail(400, "invalid_input", m, { dataDir: m });
  if (/^\\\\/.test(p)) bad("Use a folder on this PC's own disk, not a network folder.");
  if (/^[a-z]:\\?$/i.test(p)) bad("Use a folder, not the whole drive.");
  if (!isFullPath(p)) bad("Use a full folder path, like D:\\NextServer\\pgdata.");
  if (/^[a-z]:\\windows(\\|$)/i.test(p)) bad("Use a folder outside the Windows folder.");
  if (forMove && /notempty/i.test(p)) bad("This folder isn't empty. Pick an empty or new folder.");
  return p;
}

route("GET", "/api/postgres", () => pg);
route("POST", "/api/postgres/enable", (_m, b) => {
  if (!["off", "failed", "runtime_missing", "crashed"].includes(pg.state)) fail(409, "invalid_state", "The database server is already on.");
  const body = (b ?? {}) as { dataDir?: string; port?: number };
  const fields: Record<string, string> = {};
  let dataDir = pgLast.dataDir;
  if (body.dataDir !== undefined) {
    try {
      dataDir = checkDataDir(body.dataDir);
    } catch (e) {
      if (!(e instanceof HttpError) || !e.fields) throw e;
      Object.assign(fields, e.fields);
    }
  }
  const port = body.port ?? pgLast.port;
  if (!Number.isInteger(port) || port < 1024 || port > 65535) fields.port = "Use a number from 1024 to 65535.";
  else if (port === db.settings.proxyPort || port === db.settings.adminPort) fields.port = "NextServer already uses this port. Pick another one.";
  if (Object.keys(fields).length) fail(400, "invalid_input", "Check the highlighted fields.", fields);
  if (port === 5432) fail(409, "port_in_use", "Port 5432 is in use by postgres.exe.", { port: "Port 5432 is in use by postgres.exe. Pick another one, like 5433." });
  if (pg.state === "runtime_missing") runtimeInstalled = true; // the user installed it in the meantime
  if (pg.state === "crashed") {
    pg.crash = null;
    void startPg();
    return { status: 202, body: pg };
  }
  const p = { dataDir, port };
  // Report the first step before answering, as the server does.
  Object.assign(pg, { state: pg.version ? (pgInitialized.has(dataDir.toLowerCase()) ? "starting" : "initializing") : "installing", error: null, dataDir, port });
  pg.progress = pg.state === "installing" ? pgProgress("download", 0, PG_DOWNLOAD) : pgProgress(pg.state === "starting" ? "start" : "init");
  void enablePg(p.dataDir, p.port);
  return { status: 202, body: pg };
});
route("POST", "/api/postgres/disable", () => {
  if (pg.state === "off" || pg.state === "moving") fail(409, "invalid_state", "The database server can't be turned off right now.");
  void (async () => {
    await stopPg();
    setPg({ state: "off", startedAt: null, crash: null, error: null, runtime: null, progress: null });
  })();
  pg.state = "stopping";
  return pg;
});
route("POST", "/api/postgres/restart", () => {
  if (!["running", "starting", "crashed"].includes(pg.state)) fail(409, "invalid_state", "The database server isn't on.");
  void (async () => {
    pg.error = null;
    if (pg.state !== "crashed") await stopPg();
    pg.restarts = 0;
    await startPg();
  })();
  return pg;
});
route("POST", "/api/postgres/move", (_m, b) => {
  if (pg.state !== "running") fail(409, "invalid_state", "The database server has to be running to move it.");
  const target = checkDataDir(b?.dataDir, true);
  if (target.toLowerCase() === pg.dataDir?.toLowerCase()) fail(400, "invalid_input", "That's the folder it's in now.", { dataDir: "That's the folder it's in now." });
  const from = pg.dataDir!;
  void (async () => {
    await stopPg();
    setPg({ state: "moving", progress: pgProgress("move") });
    await wait(3200);
    const failed = /^e:\\/i.test(target) || /fail/i.test(target);
    if (failed) {
      pg.dataDir = from;
      await startPg();
      setPg({ error: { code: "move_failed", message: `The files couldn't be copied to ${target}, so the database is back on in the old folder.` } });
      return;
    }
    pg.dataDir = target;
    pgInitialized.add(target.toLowerCase());
    pgLast = { dataDir: target, port: pg.port! };
    await startPg();
  })();
  pg.error = null;
  pg.state = "stopping";
  return { status: 202, body: pg };
});

const RESERVED_DB = new Set(["postgres", "template0", "template1", "public", "user", "select", "table"]);
const dbNameFor = (site: string) => {
  const n = site.replace(/-/g, "_");
  return RESERVED_DB.has(n) || /^[0-9]/.test(n) ? `site__${n}` : n;
};
const RESERVED_KEYS = new Set(["PORT", "NODE_ENV", "PATH", "HOSTNAME"]);

route("GET", "/api/sites/([^/]+)/database", (m) => {
  const site = getSite(m[1]!);
  return { database: databases.get(site.name) ?? null };
});
route("POST", "/api/sites/([^/]+)/database", (m, b) => {
  const site = getSite(m[1]!);
  if (pg.state !== "running") fail(409, "invalid_state", "Turn on the built-in database in Settings first.");
  if (databases.has(site.name)) fail(409, "invalid_state", "This site already has a database.");
  const envKey = (b?.envKey ?? "DATABASE_URL") as string;
  const env = db.env.get(site.name) ?? new Map();
  const bad = (msg: string) => fail(400, "invalid_input", msg, { envKey: msg });
  if (!KEY_RE.test(envKey)) bad("Use letters, numbers and _ only, not starting with a number.");
  if (RESERVED_KEYS.has(envKey.toUpperCase())) bad(`${envKey} is set by NextServer. Pick another name.`);
  if (env.has(envKey) && b?.replace !== true) {
    const msg = `This site already has its own ${envKey} setting. Replace it with the new database's address, or choose another name.`;
    fail(409, "variable_exists", msg, { envKey: msg });
  }
  const name = dbNameFor(site.name);
  const now = new Date().toISOString();
  const kept = keptDatabases.get(name);
  keptDatabases.delete(name);
  const d: Database = kept
    ? { ...kept, envKey, connections: 0, measuredAt: now }
    : { name, role: name, envKey, sizeBytes: 7_741_955, connections: 0, measuredAt: now, createdAt: now };
  databases.set(site.name, d);
  env.set(envKey, { value: pgUrl(d), updatedAt: now });
  db.env.set(site.name, env);
  addPending(site, site.type === "static" ? "rebuild" : "restart", "env");
  emitSite(site);
  emitDb(site.name);
  return { status: 201, body: { database: d } };
});
route("GET", "/api/sites/([^/]+)/database/connection", (m) => {
  const site = getSite(m[1]!);
  const d = databases.get(site.name) ?? fail(404, "not_found", "This site has no database.");
  return { url: pgUrl(d) };
});
route("DELETE", "/api/sites/([^/]+)/database", (m, b) => {
  const site = getSite(m[1]!);
  const d = databases.get(site.name) ?? fail(404, "not_found", "This site has no database.");
  if (b?.confirm !== d.name) fail(400, "invalid_input", "Type the database name to confirm.", { confirm: "Type the database name to confirm." });
  if (pg.state !== "running") fail(409, "invalid_state", "The database server has to be running to delete a database.");
  databases.delete(site.name);
  bkState.delete(site.name);
  const env = db.env.get(site.name);
  if (env?.get(d.envKey)?.value === pgUrl(d)) {
    env.delete(d.envKey);
    addPending(site, site.type === "static" ? "rebuild" : "restart", "env");
    emitSite(site);
  }
  emitDb(site.name);
  return undefined;
});

// ---- PostgreSQL versions and extension packs (section 10.5) -------------
// The default server is `pg` above (major 18); a second version, 17, runs
// beside it with one database of its own. shop has PostGIS and was moved
// from 17, whose old copy is still there.

type MockServer = { major: number; version: string; state: Postgres["state"]; port: number; dataDir: string; startedAt: string | null; diskBytes: number; memoryBytes: number; preload: string[]; packs: string[] };
const PG_AVAILABLE = [
  { major: 17, version: "17.12.0" },
  { major: 16, version: "16.16.0" },
  { major: 15, version: "15.20.0" },
];
const pgOthers = new Map<number, MockServer>([
  [17, { major: 17, version: "17.12.0", state: "running", port: 5434, dataDir: "C:\\NextServer\\data\\postgres\\17", startedAt: ago(3 * DAY), diskBytes: 61_865_984, memoryBytes: 168_402_944, preload: [], packs: [] }],
]);
/** Database name -> its server (not listed: the default server) and packs. */
const dbServer = new Map<string, number>([["analytics", 17]]);
const dbPacks = new Map<string, string[]>([["shop", ["postgis-3.7.0-pg18"]]]);
const pgDefaultPacks = new Set<string>(["postgis-3.7.0-pg18"]);
const pgDefaultPreload = new Set<string>();
const otherDatabases: Database[] = [
  { name: "analytics", role: "analytics", envKey: "DATABASE_URL", sizeBytes: 48_234_496, connections: 1, measuredAt: ago(2 * MIN), createdAt: ago(40 * DAY) },
];
let oldCopies: { name: string; server: number; movedTo: number; site: string | null; movedAt: string }[] = [
  { name: "shop", server: 17, movedTo: 18, site: "shop", movedAt: ago(5 * DAY) },
];

const MOCK_PACKS = [
  {
    id: "postgis-3.7.0-pg18", name: "PostGIS", extension: "postgis",
    extensions: ["postgis", "postgis_raster", "postgis_topology", "postgis_sfcgal", "postgis_tiger_geocoder", "address_standardizer", "address_standardizer_data_us"],
    version: "3.7.0", major: 18, sizeBytes: 83_739_256, preload: false, source: "download.osgeo.org",
    license: { name: "GNU GPL 2.0 or later", url: "https://git.osgeo.org/gitea/postgis/postgis/src/branch/master/LICENSE.TXT", summary: "PostGIS is free software under the GNU General Public License, version 2 or later. The bundled libraries keep their own licences: GEOS and SFCGAL (LGPL), PROJ and GDAL (MIT)." },
  },
  {
    id: "timescaledb-2.32.1-pg18", name: "TimescaleDB", extension: "timescaledb", extensions: ["timescaledb"],
    version: "2.32.1", major: 18, sizeBytes: 9_874_412, preload: true, source: "github.com",
    license: { name: "Apache 2.0 and the Timescale License", url: "https://github.com/timescale/timescaledb/blob/main/tsl/LICENSE-TIMESCALE", summary: "The core of TimescaleDB is under the Apache License 2.0. Its community features (compression, continuous aggregates and others, in timescaledb-tsl) are under the Timescale License, not PostgreSQL's: free to use, but you may not offer TimescaleDB itself as a hosted database service." },
  },
];

const serverOfDb = (name: string) => dbServer.get(name) ?? 18;
const sitesOnServer = (major: number) => [...databases.entries()].filter(([, d]) => serverOfDb(d.name) === major).map(([site]) => site).sort();

function defaultServerOut() {
  const dbs = [...databases.values()].filter((d) => serverOfDb(d.name) === 18);
  return {
    ...pg, major: 18, default: true, service: "NextServer-postgres",
    diskBytes: pg.dataDir ? 214_958_080 : null, memoryBytes: pg.state === "running" ? 231_002_112 : null,
    connections: pg.state === "running" ? dbs.reduce((n, d) => n + (d.connections ?? 0), 0) : null,
    databases: dbs.length, packs: [...pgDefaultPacks],
  };
}
function otherServerOut(s: MockServer) {
  const running = s.state === "running";
  const dbs = otherDatabases.filter((d) => serverOfDb(d.name) === s.major).length + [...databases.values()].filter((d) => serverOfDb(d.name) === s.major).length;
  return {
    state: s.state, version: s.state === "installing" ? null : s.version, port: s.port, dataDir: s.dataDir, defaults: { dataDir: s.dataDir, port: s.port },
    progress: s.state === "installing" ? pgProgress("download", 18_000_000, 49_403_508) : null, runtime: null, error: null,
    startedAt: running ? s.startedAt : null, restarts: 0, crash: null,
    major: s.major, default: false, service: `NextServer-postgres-${s.major}`,
    diskBytes: s.diskBytes, memoryBytes: running ? s.memoryBytes : null, connections: running ? 1 : null, databases: dbs, packs: s.packs,
  };
}
const emitServer = (major: number) => {
  const s = pgOthers.get(major);
  emit("/api/events", "postgres_server", s ? otherServerOut(s) : defaultServerOut());
};
const dbRowOut = (d: Database, site: string | null) => ({ ...d, server: serverOfDb(d.name), packs: dbPacks.get(d.name) ?? [], site });

route("GET", "/api/postgres/servers", () => {
  const servers = [];
  if (pg.state !== "off" || pg.dataDir) servers.push(defaultServerOut());
  for (const s of [...pgOthers.values()].sort((a, b) => b.major - a.major)) servers.push(otherServerOut(s));
  return { servers, available: pg.state === "off" && !pg.dataDir ? [] : PG_AVAILABLE.filter((v) => !pgOthers.has(v.major)) };
});
route("POST", "/api/postgres/servers", (_m, b) => {
  const major = Number(b?.major);
  const v = PG_AVAILABLE.find((x) => x.major === major) ?? fail(400, "invalid_input", "NextServer doesn't offer that version.", { major: "NextServer doesn't offer that version." });
  if (pgOthers.has(major)) fail(409, "invalid_state", `PostgreSQL ${major} is already installed.`);
  const port = 5434 + [...pgOthers.keys()].length;
  const s: MockServer = { major, version: v.version, state: "installing", port, dataDir: `C:\\NextServer\\data\\postgres\\${major}`, startedAt: null, diskBytes: 0, memoryBytes: 152_000_000, preload: [], packs: [] };
  pgOthers.set(major, s);
  void (async () => {
    await wait(2500);
    s.state = "initializing";
    emitServer(major);
    await wait(1200);
    Object.assign(s, { state: "running", startedAt: new Date().toISOString(), diskBytes: 39_845_888 });
    emitServer(major);
  })();
  return { status: 202, body: otherServerOut(s) };
});
route("POST", "/api/postgres/servers/(\\d+)/(start|stop|restart)", (m) => {
  const major = Number(m[1]);
  const action = m[2]!;
  if (major === 18) {
    if (action === "stop") {
      void (async () => {
        await stopPg();
        setPg({ state: "off", startedAt: null, progress: null });
        emitServer(18);
      })();
      pg.state = "stopping";
    } else {
      void (async () => {
        if (action === "restart") await stopPg();
        await startPg();
        emitServer(18);
      })();
      pg.state = action === "restart" ? "stopping" : "starting";
    }
    return defaultServerOut();
  }
  const s = pgOthers.get(major) ?? fail(404, "not_found", `PostgreSQL ${major} isn't installed.`);
  s.state = action === "stop" ? "stopping" : "starting";
  void (async () => {
    await wait(900);
    Object.assign(s, action === "stop" ? { state: "off", startedAt: null } : { state: "running", startedAt: new Date().toISOString() });
    emitServer(major);
  })();
  return { status: action === "start" ? 202 : 200, body: otherServerOut(s) };
});
route("DELETE", "/api/postgres/servers/(\\d+)", (m) => {
  const major = Number(m[1]);
  if (major === 18) fail(409, "invalid_state", "The default database server can't be removed. Turn it off instead.");
  if (otherDatabases.some((d) => serverOfDb(d.name) === major) || [...databases.values()].some((d) => serverOfDb(d.name) === major))
    fail(409, "invalid_state", `PostgreSQL ${major} still has databases. Move or delete them first.`);
  pgOthers.delete(major);
  return undefined;
});
route("GET", "/api/postgres/databases", () => ({
  databases: [...[...databases.entries()].map(([site, d]) => dbRowOut(d, site)), ...otherDatabases.map((d) => dbRowOut(d, null))].sort((a, b) => a.name.localeCompare(b.name)),
  oldCopies,
}));
function findDb(name: string): [Database, string | null] {
  for (const [site, d] of databases) if (d.name === name) return [d, site];
  const o = otherDatabases.find((d) => d.name === name);
  return o ? [o, null] : fail(404, "not_found", "There's no database with that name.");
}
route("POST", "/api/postgres/databases/([^/]+)/move", (m, b) => {
  const [d, site] = findDb(decodeURIComponent(m[1]!));
  const to = Number(b?.major);
  const from = serverOfDb(d.name);
  if (to === from) fail(400, "invalid_input", `The database is already on PostgreSQL ${to}.`, { major: `The database is already on PostgreSQL ${to}.` });
  const target = to === 18 ? { state: pg.state } : pgOthers.get(to);
  if (!target) fail(404, "not_found", `PostgreSQL ${to} isn't installed.`);
  if (target!.state !== "running") fail(409, "invalid_state", `Start PostgreSQL ${to} first.`);
  if (oldCopies.some((o) => o.server === to && o.name === d.name)) fail(409, "invalid_state", `PostgreSQL ${to} still has the old copy of ${d.name}. Delete it first.`);
  const packs = dbPacks.get(d.name) ?? [];
  const missing = packs.map((id) => MOCK_PACKS.find((p) => p.id === id)!).find((p) => p && !MOCK_PACKS.some((q) => q.extension === p.extension && q.major === to));
  if (missing) fail(409, "pack_missing", `The ${missing.name} pack isn't available for PostgreSQL ${to}; it is for PostgreSQL ${missing.major}. Nothing was changed.`);
  if (d.name === "analytics" && to < from) fail(409, "move_failed", `PostgreSQL ${to} couldn't take this database: syntax error at or near ")". It probably uses something PostgreSQL ${to} doesn't have. Nothing was changed.`);
  dbServer.set(d.name, to);
  oldCopies = [...oldCopies.filter((o) => !(o.server === from && o.name === d.name)), { name: d.name, server: from, movedTo: to, site, movedAt: new Date().toISOString() }];
  if (site) {
    const s = getSite(site);
    const env = db.env.get(site);
    const port = to === 18 ? pg.port : pgOthers.get(to)!.port;
    env?.set(d.envKey, { value: `postgres://${d.role}:Xk2v9QpL7mWz4RtN@localhost:${port}/${d.name}`, updatedAt: new Date().toISOString() });
    addPending(s, s.type === "static" ? "rebuild" : "restart", "env");
    emitSite(s);
    emitDb(site);
  }
  emitServer(from);
  emitServer(to);
  return { database: dbRowOut(d, site), from, to, site };
});
route("DELETE", "/api/postgres/old-databases/(\\d+)/([^/]+)", (m, b) => {
  const major = Number(m[1]);
  const name = decodeURIComponent(m[2]!);
  if (!oldCopies.some((o) => o.server === major && o.name === name)) fail(404, "not_found", "There's no old copy of that database.");
  if (b?.confirm !== name) fail(400, "invalid_input", "Type the database's name to confirm.", { confirm: "Type the database's name to confirm." });
  oldCopies = oldCopies.filter((o) => !(o.server === major && o.name === name));
  return undefined;
});
route("GET", "/api/postgres/packs", (_m, _b, url) => {
  const major = Number(url.searchParams.get("major") ?? 0);
  return { packs: MOCK_PACKS.filter((p) => !major || p.major === major) };
});
function packFor(dbName: string, pack: string) {
  const major = serverOfDb(dbName);
  const p = MOCK_PACKS.find((x) => x.id === pack) ?? MOCK_PACKS.find((x) => x.major === major && x.extensions.includes(pack));
  if (!p) {
    const other = MOCK_PACKS.find((x) => x.extensions.includes(pack));
    fail(409, "pack_missing", other
      ? `No Windows build of ${pack} is available for PostgreSQL ${major} yet. There is one for PostgreSQL ${other.major}: move the database to that version first.`
      : `No Windows build of ${pack} is available for PostgreSQL ${major} yet.`);
  }
  if (p!.major !== major) fail(409, "pack_missing", `The ${p!.name} pack ${p!.version} is for PostgreSQL ${p!.major}; this database is on PostgreSQL ${major}.`);
  return p!;
}
route("GET", "/api/postgres/databases/([^/]+)/packs/([^/]+)/plan", (m) => {
  const [d] = findDb(decodeURIComponent(m[1]!));
  const p = packFor(d.name, decodeURIComponent(m[2]!));
  const major = serverOfDb(d.name);
  const preload = major === 18 ? pgDefaultPreload : new Set(pgOthers.get(major)?.preload ?? []);
  const restartNeeded = p.preload && !preload.has(p.extension);
  return { pack: p, database: d.name, server: major, restartNeeded, sites: restartNeeded ? sitesOnServer(major) : [], installed: (dbPacks.get(d.name) ?? []).includes(p.id) };
});
route("POST", "/api/postgres/databases/([^/]+)/packs", async (m, b) => {
  const [d, site] = findDb(decodeURIComponent(m[1]!));
  const p = packFor(d.name, String(b?.pack ?? ""));
  const major = serverOfDb(d.name);
  if (p.preload && !pgDefaultPreload.has(p.extension)) {
    if (b?.confirmRestart !== true) {
      const sites = sitesOnServer(major);
      fail(409, "restart_required", `${p.name} must load when PostgreSQL ${major} starts, so the server restarts${sites.length ? ` and these sites lose their database for a moment: ${sites.join(", ")}` : ""}.`);
    }
    pgDefaultPreload.add(p.extension);
    await wait(1500);
  }
  await wait(1200);
  dbPacks.set(d.name, [...new Set([...(dbPacks.get(d.name) ?? []), p.id])].sort());
  pgDefaultPacks.add(p.id);
  emitServer(major);
  if (site) emitDb(site);
  return { ...d, server: major, packs: dbPacks.get(d.name) };
});

// ---- Redis (section 10.4) ------------------------------------------------
//
// A site's Redis turns on with a short download (the first time) and start;
// it is "stopped" while its site is. crm runs one, billing's is nearly full,
// shop uses its own REDIS_URL. A folder or repo whose name has "queue" or
// "redis" uses Redis; its first deploy fails at the health check, asking for
// REDIS_URL, unless Redis is on.

function redisView(site: Site): Redis {
  const r = redisDb.get(site.name);
  const base: Redis = r ?? {
    state: "off", version: null, port: null, maxMemoryBytes: 256 << 20, usedMemoryBytes: null, keys: null, measuredAt: null, full: false,
    envKey: "REDIS_URL", ownUrl: false, dataKept: false, needed: false, reason: null, progress: null, error: null, startedAt: null, restarts: 0,
    crash: null, createdAt: null,
  };
  const live = base.state === "running";
  const full = live && base.usedMemoryBytes !== null && base.usedMemoryBytes * 100 >= base.maxMemoryBytes * 90;
  const state = base.state === "running" && (site.state === "stopped" || site.state === "crashed") && !site.process ? "stopped" : base.state;
  return { ...base, state, full: full && state === "running", needed: site.redis.needed, reason: site.redis.reason, ownUrl: !!db.env.get(site.name)?.has("REDIS_URL") };
}

/** Keeps the site's summary and example lines in step with its Redis, and tells the UI. */
function syncRedis(site: Site, emitNow = true) {
  const v = redisView(site);
  site.redis = { state: v.state, needed: site.redis.needed, reason: site.redis.reason, ownUrl: v.ownUrl, full: v.full };
  syncProjectEnv(site);
  if (emitNow) {
    emit("/api/events", "redis", { site: site.name, redis: v });
    emitSite(site);
  }
}

function redisOn(site: Site, over: Partial<Redis> = {}) {
  const kept = redisDb.get(site.name);
  const used = [...redisDb.values()].map((r) => r.port);
  let port = kept?.port ?? 6380;
  while (!kept?.port && used.includes(port)) port++;
  redisDb.set(site.name, {
    state: "running", version: "8.10.3", port, maxMemoryBytes: kept?.maxMemoryBytes ?? 256 << 20, usedMemoryBytes: kept?.usedMemoryBytes ?? 1_204_224,
    keys: kept?.keys ?? 0, measuredAt: new Date().toISOString(), full: false, envKey: "REDIS_URL", ownUrl: false, dataKept: false, needed: false,
    reason: null, progress: null, error: null, startedAt: new Date().toISOString(), restarts: 0, crash: null, createdAt: kept?.createdAt ?? new Date().toISOString(),
    ...over,
  });
  syncRedis(site, false);
}

/** Turns Redis on the way the server does: download once, start, then running. */
async function turnRedisOn(site: Site) {
  const first = !db.tools.some((t) => t.name === "redis");
  redisOn(site, { state: first ? "installing" : "starting", startedAt: null, measuredAt: null });
  const r = redisDb.get(site.name)!;
  if (first) {
    const total = 14_036_243;
    for (let i = 1; i <= 6; i++) {
      await wait(300);
      if (redisDb.get(site.name) !== r) return;
      r.progress = { step: "download", receivedBytes: Math.round((total * i) / 6), totalBytes: total };
      syncRedis(site);
    }
    r.progress = null;
    db.tools.push({ name: "redis", version: "8.10.3", sizeBytes: 19_506_176, usedBy: [site.name] });
    emit("/api/events", "system", systemInfo());
  }
  r.state = "starting";
  syncRedis(site);
  await wait(700);
  if (redisDb.get(site.name) !== r) return;
  Object.assign(r, { state: "running", startedAt: new Date().toISOString(), measuredAt: new Date().toISOString() });
  syncRedis(site);
}

route("GET", "/api/sites/([^/]+)/redis", (m) => redisView(getSite(m[1]!)));
route("POST", "/api/sites/([^/]+)/redis", (m, b) => {
  const site = getSite(m[1]!);
  if (site.type === "static") fail(409, "invalid_state", "A static site has no server code, so it can't use Redis.");
  const cur = redisDb.get(site.name);
  if (cur && cur.state !== "off") fail(409, "invalid_state", "Redis is already on for this site.");
  const mb = b?.maxMemoryMB as number | undefined;
  if (mb !== undefined && (mb < 16 || mb > 65536)) fail(400, "invalid_input", "Use a size from 16 to 65536 MB.", { maxMemoryMB: "Use a size from 16 to 65536 MB." });
  if (mb) redisDb.set(site.name, { ...(cur ?? redisView(site)), maxMemoryBytes: mb << 20 });
  void turnRedisOn(site);
  if (site.process) addPending(site, "restart", "redis");
  syncRedis(site);
  return { status: 202, body: redisView(site) };
});
route("PATCH", "/api/sites/([^/]+)/redis", (m, b) => {
  const site = getSite(m[1]!);
  const r = redisDb.get(site.name) ?? fail(409, "invalid_state", "Turn on Redis first.");
  const mb = b?.maxMemoryMB as number | undefined;
  if (!mb || mb < 16 || mb > 65536) fail(400, "invalid_input", "Use a size from 16 to 65536 MB.", { maxMemoryMB: "Use a size from 16 to 65536 MB." });
  r.maxMemoryBytes = mb! << 20;
  syncRedis(site);
  return redisView(site);
});
route("DELETE", "/api/sites/([^/]+)/redis", (m, b) => {
  const site = getSite(m[1]!);
  if (typeof b?.keepData !== "boolean") fail(400, "invalid_input", "Say whether to keep the data.", { keepData: "Say whether to keep the data." });
  const r = redisDb.get(site.name);
  if (!r || (r.state === "off" && b.keepData)) fail(409, "invalid_state", "Redis is already off for this site.");
  if (b.keepData) Object.assign(r!, { state: "off", port: null, startedAt: null, measuredAt: null, dataKept: true, progress: null, error: null, crash: null });
  else redisDb.delete(site.name);
  if (site.process) addPending(site, "restart", "redis");
  syncRedis(site);
  return redisView(site);
});
route("POST", "/api/sites/([^/]+)/redis/restart", (m) => {
  const site = getSite(m[1]!);
  const r = redisDb.get(site.name);
  if (!r || r.state === "off") fail(409, "invalid_state", "Turn on Redis first.");
  Object.assign(r!, { state: "starting", crash: null, restarts: 0, error: null });
  syncRedis(site);
  window.setTimeout(() => {
    if (redisDb.get(site.name) !== r) return;
    Object.assign(r!, { state: "running", startedAt: new Date().toISOString() });
    syncRedis(site);
  }, 900);
  return redisView(site);
});

// ---- Backups (section 10.3) ---------------------------------------------
//
// Whole-site backups. No backup password is set at first, so new backups
// leave the settings out (and say so). shop has backups of both formats:
// the two newest without settings (one with a storage warning), three
// older ones whose settings were made with an earlier password, and two
// older .dump database backups. crm has two; blog none; docs and
// portfolio are "empty" sites.
//
// The right password for a file's settings is the password it was made
// with: the seeded files were made with "correct horse battery"; new
// backups use whatever password is set when they run.
//
// Restore a site from a file: any path ending in .nsbackup works. A file
// of a site on this PC is read as it is; any other
// nextserver-<name>-<stamp>.nsbackup is read as a backup from another PC
// (its source folder isn't on this PC). A path containing "missing" isn't
// found; network folders need a saved sign-in. Restoring the database
// part fails while the built-in database server is off.
//
// ?bk=none|healthy|failed|network|restoring|restorefailed picks shop's
// story (default healthy). "network": the default folder is \\nas\backups
// with no sign-in saved. "restorefailed": the last restore of shop failed
// halfway and its database is missing. Test folder: paths containing
// "missing" aren't found, Z: is a mapped drive, a server named "refuse"
// refuses the sign-in.

const bkScenario = new URLSearchParams(location.search).get("bk") ?? "healthy";
const BK_DEFAULTS: BackupSettings = { schedule: { kind: "daily", at: "03:00", hours: null, days: null }, destination: "C:\\NextServer\\backups", keep: 14 };
let bkSettings: BackupSettings = structuredClone(BK_DEFAULTS);
const signins = new Map<string, string>();
const EARLIER_PASSWORD = "correct horse battery";
/** The backup password set on this PC (the mock keeps it to tell which files it opens). */
let bkPassword: { value: string; setAt: string } | null = null;

/** What a backup file holds besides its listing: enough to plan and restore it. */
interface MockFile extends BackupFile {
  site: string;
  /** The password its settings were sealed with; null without settings. */
  key: string | null;
  settings: Record<string, string>;
  storage: { bytes: number; files: number };
  config: { type: Site["type"]; source: Site["source"]; config: SiteConfig; domains: string[] };
  warningLines: string[];
  /** Not on this PC: a backup from another PC's site. */
  foreign?: boolean;
}

interface BkState {
  override: BackupOverride;
  includeStorage: boolean;
  runs: BackupRun[]; // newest first
  files: MockFile[]; // newest first
  active: BackupActive | null;
}
const bkState = new Map<string, BkState>();
let bkRunId = 100;

function bk(site: string): BkState {
  let s = bkState.get(site);
  if (!s) {
    s = { override: { schedule: null, destination: null, keep: null }, includeStorage: true, runs: [], files: [], active: null };
    bkState.set(site, s);
  }
  return s;
}

const serverOf = (p: string) => /^(?:\\\\|\/\/)([^\\/]+)[\\/][^\\/]/.exec(p.trim())?.[1]?.toLowerCase() ?? null;
const stamp = (d: Date) => d.toISOString().replace(/[-:]/g, "").replace(/\.\d+Z$/, "Z");
const bkName = (site: string, at: Date) => `nextserver-${site}-${stamp(at)}.nsbackup`;
const NO_PASSWORD_WARNING = "Settings aren't in this backup because no backup password is set.";

function effective(site: string): BackupSettings {
  const o = bk(site).override;
  return { schedule: o.schedule ?? bkSettings.schedule, destination: o.destination ?? bkSettings.destination, keep: o.keep ?? bkSettings.keep };
}

function nextSlot(s: BackupSettings["schedule"]): string | null {
  if (s.kind === "off") return null;
  const now = new Date();
  if (s.kind === "hours") return new Date(now.getTime() + (s.hours ?? 6) * HOUR - 17 * MIN).toISOString();
  const [h, m] = (s.at ?? "03:00").split(":").map(Number);
  for (let i = 0; i < 9; i++) {
    const d = new Date(now.getFullYear(), now.getMonth(), now.getDate() + i, h, m);
    if (d > now && (s.kind === "daily" || s.days?.includes(d.getDay()))) return d.toISOString();
  }
  return null;
}

function contentsOf(site: Site): BackupContents {
  const st = storageDb.get(site.name) ?? { bytes: 0, files: 0 };
  return {
    database: databases.get(site.name)?.name ?? null,
    redis: site.redis.state !== "off",
    settings: db.env.get(site.name)?.size ?? 0,
    // shop's folder is big: counting stops after 3 seconds.
    storage: { ...st, complete: site.name !== "shop" },
  };
}

function siteBackups(name: string, runs = 20): SiteBackups {
  const site = getSite(name);
  const s = bk(name);
  const settings = effective(name);
  const server = serverOf(settings.destination);
  const backupsOnly = s.runs.filter((r) => r.kind === "scheduled" || r.kind === "manual");
  const contents = contentsOf(site);
  const empty = !contents.database && !contents.redis && contents.settings === 0 && contents.storage.files === 0;
  return {
    site: name,
    settings,
    override: s.override,
    includeStorage: s.includeStorage,
    contents,
    empty,
    passwordSet: !!bkPassword,
    nextAt: empty && !s.override.schedule ? null : nextSlot(settings.schedule),
    active: s.active,
    lastSuccess: backupsOnly.find((r) => r.status === "succeeded") ?? null,
    failing: backupsOnly[0]?.status === "failed" ? backupsOnly[0] : null,
    network: server ? { server, signedIn: signins.has(server), username: signins.get(server) ?? null } : null,
    destinationError: null,
    runs: s.runs.slice(0, runs),
  };
}

const emitBk = (site: string) => db.sites.has(site) && emit("/api/events", "backup", siteBackups(site));
const emitAllBk = () => db.sites.forEach((_s, name) => emitBk(name));

function snapshot(site: Site): MockFile["config"] {
  return clone({ type: site.type, source: site.source, config: site.config, domains: site.domains });
}

/** Makes a backup of what the site has now (as a run and a file). */
function takeBackup(site: Site, kind: BackupRun["kind"], at: Date, durationMs: number, opts: { parts?: BackupPart[]; settingsFrom?: string | null; warnings?: string[] } = {}): BackupRun {
  const s = bk(site.name);
  const c = contentsOf(site);
  const env = db.env.get(site.name) ?? new Map();
  const key = opts.settingsFrom !== undefined ? opts.settingsFrom : bkPassword?.value ?? null;
  const warnings = [...(opts.warnings ?? [])];
  let parts: BackupPart[] = opts.parts ?? [
    ...(c.database ? ["database" as const] : []),
    ...(c.redis ? ["redis" as const] : []),
    ...(c.settings > 0 && key ? ["settings" as const] : []),
    ...(s.includeStorage && c.storage.files > 0 ? ["storage" as const] : []),
    "site" as const,
  ];
  if (!opts.parts && c.settings > 0 && !key) warnings.unshift(NO_PASSWORD_WARNING);
  if (!parts.includes("site")) parts = [...parts, "site"];
  const dbSize = databases.get(site.name)?.sizeBytes ?? 8_000_000;
  const size =
    (parts.includes("database") ? Math.round(dbSize * 0.31) : 0) +
    (parts.includes("redis") ? redisDb.get(site.name)?.usedMemoryBytes ?? 400_000 : 0) +
    (parts.includes("storage") ? c.storage.bytes : 0) +
    (parts.includes("settings") ? 2_048 : 0) +
    1_536 +
    Math.round(Math.random() * 40_000);
  const file = bkName(site.name, at);
  const run: BackupRun = {
    id: String(++bkRunId),
    kind,
    status: "succeeded",
    file,
    destination: effective(site.name).destination,
    sizeBytes: size,
    durationMs,
    startedAt: at.toISOString(),
    finishedAt: new Date(at.getTime() + durationMs).toISOString(),
    error: null,
    parts,
    warnings,
    databaseState: null,
    safetyFile: null,
    partResults: null,
  };
  s.runs.unshift(run);
  s.files.unshift({
    name: file,
    kind,
    createdAt: at.toISOString(),
    sizeBytes: size,
    format: "site",
    parts,
    warnings: warnings.length,
    keyMatches: null,
    site: site.name,
    key: parts.includes("settings") ? key : null,
    settings: parts.includes("settings") ? Object.fromEntries([...env].map(([k, v]) => [k, v.value])) : {},
    storage: parts.includes("storage") ? { bytes: c.storage.bytes, files: c.storage.files } : { bytes: 0, files: 0 },
    config: snapshot(site),
    warningLines: warnings,
  });
  s.files.sort((a, b) => b.createdAt.localeCompare(a.createdAt));
  s.files = s.files.slice(0, effective(site.name).keep);
  return run;
}

function failedRun(site: string, kind: BackupRun["kind"], at: Date, durationMs: number, error: BackupProblem, extra: Partial<BackupRun> = {}): BackupRun {
  const run: BackupRun = {
    id: String(++bkRunId),
    kind,
    status: "failed",
    file: null,
    destination: effective(site).destination,
    sizeBytes: null,
    durationMs,
    startedAt: at.toISOString(),
    finishedAt: new Date(at.getTime() + durationMs).toISOString(),
    error,
    parts: [],
    warnings: [],
    databaseState: null,
    safetyFile: null,
    partResults: null,
    ...extra,
  };
  bk(site).runs.unshift(run);
  return run;
}

/** A file as listed: keyMatches follows the password set now. */
const listed = (f: MockFile): BackupFile => ({
  name: f.name,
  kind: f.kind,
  createdAt: f.createdAt,
  sizeBytes: f.sizeBytes,
  format: f.format,
  parts: f.parts,
  warnings: f.warnings,
  keyMatches: f.key === null ? null : f.key === bkPassword?.value,
});

function seedBackups() {
  if (mode === "setup" || mode === "empty") return;
  const today3 = new Date();
  today3.setHours(3, 0, 0, 0);
  if (today3.getTime() > Date.now()) today3.setDate(today3.getDate() - 1);

  // crm: Redis and one setting; no password, so settings are left out.
  const crm = db.sites.get("crm");
  if (crm) for (let i = 1; i >= 0; i--) takeBackup(crm, "scheduled", new Date(today3.getTime() - i * DAY), 1_400 + Math.round(Math.random() * 400));

  const shop = db.sites.get("shop");
  if (!shop || bkScenario === "none") return;
  if (bkScenario === "network") {
    bkSettings = { ...bkSettings, destination: "\\\\nas\\backups" };
    failedRun("shop", "scheduled", new Date(Date.now() - 9 * HOUR), 900, { code: "sign_in_missing", message: "Save the network sign-in for nas first." });
    return;
  }
  // Two older .dump backups of the database, from before whole-site backups.
  for (const i of [9, 8]) {
    const at = new Date(today3.getTime() - i * DAY);
    const size = 7_900_000 + Math.round(Math.random() * 300_000);
    bk("shop").files.push({
      name: `nextserver-shop-${stamp(at)}.dump`, kind: "scheduled", createdAt: at.toISOString(), sizeBytes: size, format: "database", parts: ["database"],
      warnings: 0, keyMatches: null, site: "shop", key: null, settings: {}, storage: { bytes: 0, files: 0 }, config: snapshot(shop), warningLines: [],
    });
  }
  // Three made with an earlier password; their configuration and settings differ a little from today's.
  for (const i of [4, 3, 2]) {
    takeBackup(shop, "scheduled", new Date(today3.getTime() - i * DAY), 38_000 + Math.round(Math.random() * 6000), { settingsFrom: EARLIER_PASSWORD });
    const f = bk("shop").files[0]!;
    f.config.config = { ...f.config.config, buildCommand: "pnpm run build", nodeVersion: "20" };
    f.config.domains = ["shop.example.com"];
    f.settings = { ...f.settings, SENTRY_DSN: "https://…@sentry.io/42", STRIPE_SECRET_KEY: "sk_test_old…" };
    delete f.settings.LEGACY_API_TOKEN;
  }
  // The two newest: no settings (no password here); yesterday's skipped two storage files.
  takeBackup(shop, "scheduled", new Date(today3.getTime() - DAY), 41_000, { warnings: ["2 files in the storage folder couldn't be read, so they aren't in this backup."] });
  if (bkScenario === "failed") {
    failedRun("shop", "scheduled", today3, 41_200, { code: "disk_full", message: "There isn't enough free space in C:\\NextServer\\backups." });
  } else {
    takeBackup(shop, "scheduled", today3, 39_400);
  }
  bk("shop").files.sort((a, b) => b.createdAt.localeCompare(a.createdAt));
  if (bkScenario === "restoring") {
    void runRestore(shop, bk("shop").files[2]!, ["database", "storage"], 9000);
  }
  if (bkScenario === "restorefailed") {
    const at = new Date(Date.now() - 40 * MIN);
    const safety = takeBackup(shop, "safety", at, 30_000, { parts: ["database", "storage", "site"] });
    const from = bk("shop").files.find((f) => f.format === "site" && f.kind === "scheduled")!;
    failedRun("shop", "restore", new Date(at.getTime() + 30_000), 52_000, { code: "restore_failed", message: "The restore didn't finish: the database couldn't be restored." }, {
      file: from.name,
      databaseState: "missing",
      safetyFile: safety.file,
      partResults: [
        { part: "database", status: "failed", message: `The new database couldn't replace the old one, so the site has no database now. Restore the safety backup ${safety.file} to bring it back.` },
        { part: "storage", status: "skipped", message: null },
      ],
    });
  }
}

/** Every file the service can see: each site's, plus ones from another PC found by path. */
function findFile(path: string): MockFile | null {
  const base = path.split(/[\\/]/).pop() ?? "";
  for (const s of bkState.values()) {
    const f = s.files.find((x) => x.name === base);
    if (f) return f;
  }
  return null;
}

/** Reads a file by its full path the way the service would; files of other PCs are made up from their name. */
function fileAtPath(raw: unknown, field = "path"): MockFile {
  const p = typeof raw === "string" ? raw.trim() : "";
  const bad = (m: string): never => fail(400, "invalid_input", m, { [field]: m });
  if (!p) bad("Enter the full path of a backup file.");
  if (!/^[a-z]:\\/i.test(p) && !serverOf(p)) bad("Use a full path, like D:\\Backups\\nextserver-shop-20261115T030000Z.nsbackup.");
  const server = serverOf(p);
  if (server && !signins.has(server)) bad(`Save the network sign-in for ${server} in Settings → Backups first.`);
  if (/missing/i.test(p)) bad(`NextServer can't find ${p}.`);
  const known = findFile(p);
  if (known) return known;
  const m = /nextserver-([a-z][a-z0-9-]*)-(\d{8}T\d{6}Z)\.nsbackup$/i.exec(p);
  if (!m) bad("This isn't a NextServer backup file. Choose a .nsbackup file.");
  const site = m![1]!.toLowerCase();
  const t = m![2]!;
  const at = new Date(`${t.slice(0, 4)}-${t.slice(4, 6)}-${t.slice(6, 8)}T${t.slice(9, 11)}:${t.slice(11, 13)}:${t.slice(13, 15)}Z`);
  return {
    name: p.split(/[\\/]/).pop()!,
    kind: "scheduled",
    createdAt: Number.isNaN(at.getTime()) ? ago(DAY) : at.toISOString(),
    sizeBytes: 64_331_776,
    format: "site",
    parts: ["database", "redis", "settings", "storage", "site"],
    warnings: 0,
    keyMatches: false,
    site,
    key: EARLIER_PASSWORD,
    settings: { DATABASE_URL: `postgres://${site}:x@localhost:5433/${site}`, SMTP_HOST: "smtp.postmarkapp.com", SMTP_PASSWORD: "pm-…", NEXT_PUBLIC_SITE_URL: `https://${site}.example.com` },
    storage: { bytes: 41_943_040, files: 318 },
    config: { type: "nextjs", source: { kind: "folder", path: `C:\\Sites\\${site}` }, config: nextConfig({ installCommand: "npm ci", buildCommand: "npm run build" }), domains: [`${site}.example.com`] },
    warningLines: [],
    foreign: true,
  };
}

function settingsState(f: MockFile, password: unknown): RestorePlan["settings"] {
  if (!f.parts.includes("settings")) return null;
  const pw = typeof password === "string" && password ? password : null;
  const state: RestorePlanSettingsState = pw ? (pw === f.key ? "ready" : "wrong_password") : bkPassword?.value === f.key ? "ready" : "password_needed";
  return { state, earlierPassword: !!bkPassword && bkPassword.value !== f.key, add: [], replace: [], unchanged: 0 };
}
type RestorePlanSettingsState = NonNullable<RestorePlan["settings"]>["state"];

const configFields: [string, (c: MockFile["config"]) => string][] = [
  ["Build command", (c) => c.config.buildCommand ?? ""],
  ["Start command", (c) => c.config.startCommand ?? ""],
  ["Install command", (c) => c.config.installCommand],
  ["Node version", (c) => c.config.nodeVersion],
  ["Health check path", (c) => c.config.healthPath],
  ["Domains", (c) => c.domains.join(", ")],
  ["Source", (c) => (c.source.kind === "folder" ? c.source.path : `${c.source.url} (${c.source.branch})`)],
];

function planFor(f: MockFile, into: Site | null, password: unknown): RestorePlan {
  const settings = settingsState(f, password);
  if (settings?.state === "ready") {
    const env = into ? db.env.get(into.name) ?? new Map<string, { value: string }>() : new Map<string, { value: string }>();
    for (const [k, v] of Object.entries(f.settings)) {
      if (!env.has(k)) settings.add.push(k);
      else if (env.get(k)!.value !== v) settings.replace.push(k);
      else settings.unchanged++;
    }
  }
  const now = into ? snapshot(into) : null;
  const siteChanges = now ? configFields.map(([field, get]) => ({ field, from: get(now), to: get(f.config) })).filter((c) => c.from !== c.to) : [];
  const sizeOf = (p: BackupPart) =>
    p === "storage" ? f.storage.bytes : p === "database" ? (f.format === "database" ? f.sizeBytes : 8_004_608) : p === "redis" ? 1_204_224 : p === "settings" ? 2_048 : 1_536;
  const dir = effective(f.site).destination;
  return {
    file: f.name,
    path: f.foreign ? f.name : `${dir}${dir.endsWith("\\") ? "" : "\\"}${f.name}`,
    createdAt: f.createdAt,
    site: f.site,
    nextServerVersion: f.format === "site" ? "0.1.0" : null,
    sizeBytes: f.sizeBytes,
    parts: f.parts.map((p) => ({ part: p, sizeBytes: sizeOf(p), files: p === "storage" ? f.storage.files : null })),
    settings,
    siteChanges,
    warnings: f.warningLines,
    source: f.format === "database" ? null : { kind: f.config.source.kind, location: f.config.source.kind === "folder" ? f.config.source.path : f.config.source.url.replace("https://github.com/", ""), available: f.config.source.kind === "github" ? null : !f.foreign },
    nameTaken: into ? null : db.sites.has(f.site),
  };
}

/** The chosen parts, checked against the file and the password. */
function checkParts(f: MockFile, parts: unknown, password: unknown): BackupPart[] {
  const list = Array.isArray(parts) ? (parts as BackupPart[]) : [];
  if (!list.length) fail(400, "invalid_input", "Choose at least one part to restore.", { parts: "Choose at least one part to restore." });
  for (const p of list) if (!f.parts.includes(p)) fail(400, "invalid_input", "This backup doesn't have all the parts you chose.", { parts: "This backup doesn't have all the parts you chose." });
  if (list.includes("settings")) {
    const s = settingsState(f, password)!;
    if (s.state === "password_needed") fail(400, "password_needed", "Enter the password this backup was made with.", { password: "Enter the password this backup was made with." });
    if (s.state === "wrong_password") fail(400, "wrong_password", "That password doesn't open this backup's settings.", { password: "That password doesn't open this backup's settings." });
  }
  return partOrderMock.filter((p) => list.includes(p));
}
const partOrderMock: BackupPart[] = ["database", "redis", "settings", "storage", "site"];

async function runBackup(site: Site, kind: "manual" | "scheduled") {
  const s = bk(site.name);
  const t0 = Date.now();
  const c = contentsOf(site);
  const server = serverOf(effective(site.name).destination);
  const steps: BackupStep[] = [
    ...(c.redis ? ["redis" as const] : []),
    ...(c.database ? ["dump" as const] : []),
    ...(c.settings > 0 && bkPassword ? ["settings" as const] : []),
    ...(s.includeStorage && c.storage.files > 0 ? ["storage" as const] : []),
    "pack",
    "check",
    ...(server ? ["connect" as const] : []),
    "copy",
    "retention",
  ];
  s.active = { kind, status: "running", step: null, file: null, startedAt: new Date().toISOString() };
  for (const step of steps) {
    s.active = { ...s.active, step };
    emitBk(site.name);
    await wait(step === "storage" && c.storage.bytes > 100_000_000 ? 1600 : 650);
    const stop = (error: BackupProblem) => {
      s.active = null;
      failedRun(site.name, kind, new Date(t0), Date.now() - t0, error);
      emitBk(site.name);
    };
    if (step === "dump" && pg.state !== "running") return stop({ code: "server_off", message: "The built-in database server isn't running, so the database couldn't be saved." });
    if (step === "connect" && server && !signins.has(server)) return stop({ code: "sign_in_missing", message: `Save the network sign-in for ${server} first.` });
  }
  s.active = null;
  takeBackup(site, kind, new Date(t0), Date.now() - t0);
  emitBk(site.name);
}

async function runRestore(site: Site, f: MockFile, parts: BackupPart[], stepMs = 900) {
  const s = bk(site.name);
  const t0 = Date.now();
  const wasRunning = site.state === "running" || site.state === "starting";
  const needsStop = parts.some((p) => p === "database" || p === "redis" || p === "storage");
  s.active = { kind: "restore", status: "running", step: null, file: f.name, parts, startedAt: new Date().toISOString() };
  const steps: BackupStep[] = ["fetch", "check", ...(needsStop && wasRunning ? ["stop" as const] : []), "safety", ...parts, ...(needsStop && wasRunning ? ["start" as const] : [])];
  let safety: BackupRun | null = null;
  const results: PartResult[] = [];
  let databaseState: BackupRun["databaseState"] = null;
  for (const step of steps) {
    s.active = { ...s.active, step };
    emitBk(site.name);
    if (step === "stop") void stopSite(site);
    await wait(stepMs);
    if (step === "safety") safety = takeBackup(site, "safety", new Date(), stepMs, { parts: parts.filter((p) => p !== "settings" || bkPassword) });
    if (!partOrderMock.includes(step as BackupPart)) {
      if (step === "start" && site.state === "stopped" && site.release) void startSite(site);
      continue;
    }
    const part = step as BackupPart;
    if (part === "database" && pg.state !== "running") {
      results.push({ part, status: "failed", message: "The built-in database server isn't running, so the database wasn't changed." });
      databaseState = "unchanged";
      continue;
    }
    if (part === "settings") {
      const env = db.env.get(site.name) ?? new Map();
      const now = new Date().toISOString();
      for (const [k, v] of Object.entries(f.settings)) env.set(k, { value: v, updatedAt: now });
      db.env.set(site.name, env);
      addPending(site, site.type === "static" ? "rebuild" : "restart", "env");
      emitSite(site);
    }
    if (part === "storage") {
      storageDb.set(site.name, { ...f.storage });
      results.push({ part, status: "restored", message: `The previous files are in ${storagePath(site.name)}.before-restore-${stamp(new Date(t0))}.` });
      continue;
    }
    if (part === "redis" && site.redis.state === "off") {
      redisOn(site);
      syncRedis(site);
    }
    if (part === "site") {
      site.config = { ...f.config.config, autoDeploy: site.config.autoDeploy };
      site.domains = f.config.domains;
      addPending(site, "rebuild", "settings");
      emitSite(site);
    }
    results.push({ part, status: "restored", message: null });
  }
  s.active = null;
  const failedPart = results.find((r) => r.status === "failed");
  const run: BackupRun = {
    id: String(++bkRunId),
    kind: "restore",
    status: failedPart ? "failed" : "succeeded",
    file: f.name,
    destination: effective(site.name).destination,
    sizeBytes: null,
    durationMs: Date.now() - t0,
    startedAt: new Date(t0).toISOString(),
    finishedAt: new Date().toISOString(),
    error: failedPart ? { code: "restore_failed", message: `The restore didn't finish: the ${failedPart.part === "storage" ? "storage folder" : failedPart.part} couldn't be restored.` } : null,
    parts: [],
    warnings: [],
    databaseState,
    safetyFile: safety?.file ?? null,
    partResults: results,
  };
  s.runs.unshift(run);
  emitBk(site.name);
}

function checkSchedule(s: unknown, fields: Record<string, string>) {
  const v = (s ?? {}) as BackupSettings["schedule"];
  if (!["off", "daily", "hours", "weekly"].includes(v.kind)) fields["schedule.kind"] = "Choose off, daily, every few hours or weekly.";
  if ((v.kind === "daily" || v.kind === "weekly") && !/^([01]?\d|2[0-3]):[0-5]\d$/.test(v.at ?? "")) fields["schedule.at"] = "Use a time like 03:00.";
  if (v.kind === "hours" && (!Number.isInteger(v.hours) || v.hours! < 1 || v.hours! > 168)) fields["schedule.hours"] = "Use a number of hours from 1 to 168.";
  if (v.kind === "weekly" && !v.days?.length) fields["schedule.days"] = "Choose at least one day.";
}

function checkDest(d: unknown, fields: Record<string, string>): string {
  const p = typeof d === "string" ? d.trim() : "";
  if (!p) fields.destination = "Enter a folder.";
  else if (/^z:/i.test(p)) fields.destination = "Z: is a mapped network drive, which the NextServer service can't see. Use its network path instead, like \\\\server\\folder.";
  else if (!/^[a-z]:\\/i.test(p) && !serverOf(p)) fields.destination = "Use a full folder path, like D:\\Backups, or a network folder like \\\\server\\folder.";
  return p;
}

function checkKeep(k: unknown, fields: Record<string, string>) {
  if (!Number.isInteger(k) || (k as number) < 1 || (k as number) > 1000) fields.keep = "Keep from 1 to 1000 backups.";
}

const fieldsFail = (fields: Record<string, string>) => {
  const keys = Object.keys(fields);
  if (keys.length) fail(400, "invalid_input", keys.length === 1 ? fields[keys[0]!]! : "Check the highlighted fields.", fields);
};

const passwordOut = () => ({ set: !!bkPassword, setAt: bkPassword?.setAt ?? null, minLength: 12 });

route("GET", "/api/backups", () => ({
  settings: bkSettings,
  defaults: BK_DEFAULTS,
  signins: [...signins].map(([server, username]) => ({ server, username })),
  password: passwordOut(),
  sites: [...db.sites.keys()].sort().map((n) => siteBackups(n, 5)),
}));
route("PUT", "/api/backups/settings", (_m, b) => {
  const fields: Record<string, string> = {};
  checkSchedule(b?.schedule, fields);
  const destination = checkDest(b?.destination, fields);
  checkKeep(b?.keep, fields);
  fieldsFail(fields);
  bkSettings = { schedule: b.schedule, destination, keep: b.keep };
  emitAllBk();
  return bkSettings;
});
route("PUT", "/api/backups/password", (_m, b) => {
  const p = typeof b?.password === "string" ? b.password : "";
  if (p.length < 12) fail(400, "invalid_input", "Use at least 12 characters.", { password: "Use at least 12 characters." });
  bkPassword = { value: p, setAt: new Date().toISOString() };
  emitAllBk();
  return passwordOut();
});
route("POST", "/api/backups/test", async (_m, b) => {
  const fields: Record<string, string> = {};
  const p = checkDest(b?.destination, fields);
  if (fields.destination) return { ok: false, error: { code: "not_found", message: fields.destination } };
  await wait(900);
  const server = serverOf(p);
  if (/missing/i.test(p)) return { ok: false, error: { code: "not_found", message: server ? `Server ${server} was found, but it has no shared folder with that name.` : `NextServer can't find ${p}.` } };
  if (server === "refuse") return { ok: false, error: { code: "sign_in_refused", message: "Unknown username or wrong password for refuse. Repeated tries may lock the account." } };
  if (server && !signins.has(server)) return { ok: false, error: { code: "sign_in_missing", message: `Save the network sign-in for ${server} first.` } };
  return { ok: true, error: null };
});
route("PUT", "/api/backups/signins/([^/]+)", (m, b) => {
  const server = m[1]!.toLowerCase();
  const fields: Record<string, string> = {};
  if (typeof b?.username !== "string" || !b.username.trim()) fields.username = "Enter the username.";
  if (typeof b?.password !== "string" || !b.password) fields.password = "Enter the password.";
  fieldsFail(fields);
  signins.set(server, b.username.trim());
  emitAllBk();
  return { server, username: b.username.trim() };
});
route("DELETE", "/api/backups/signins/([^/]+)", (m) => {
  const server = m[1]!.toLowerCase();
  if (!signins.delete(server)) fail(404, "not_found", "There's no saved sign-in for that server.");
  emitAllBk();
  return undefined;
});
route("POST", "/api/backups/inspect", async (_m, b) => {
  await wait(500);
  return planFor(fileAtPath(b?.path), null, b?.password);
});
route("POST", "/api/backups/restore-site", async (_m, b) => {
  const f = fileAtPath(b?.path);
  const name = typeof b?.name === "string" ? b.name.trim() : "";
  if (!NAME_RE.test(name) || name.length > 40) fail(400, "invalid_input", "Use lowercase letters, numbers and dashes.", { name: "Use lowercase letters, numbers and dashes." });
  if (db.sites.has(name)) fail(409, "name_taken", "A site with this name already exists.", { name: "A site with this name already exists." });
  if (f.format !== "site") fail(400, "invalid_input", "An older database backup can't make a new site. Choose a .nsbackup file.", { path: "An older database backup can't make a new site. Choose a .nsbackup file." });
  const parts = checkParts(f, b?.parts, b?.password);
  if (!parts.includes("site")) fail(400, "invalid_input", "The site configuration is always restored for a new site.", { parts: "The site configuration is always restored for a new site." });
  const now = new Date().toISOString();
  const site: Site = {
    name,
    type: f.config.type,
    state: "stopped",
    stateChangedAt: now,
    serving: false,
    localUrl: localUrl(name),
    workspace: false,
    domains: f.config.domains.filter((d) => ![...db.sites.values()].some((s) => s.domains.includes(d))),
    source: clone(f.config.source),
    config: { ...clone(f.config.config), autoDeploy: false },
    release: null,
    process: null,
    crash: null,
    activeDeploy: null,
    lastDeploy: null,
    pending: null,
    processes: [],
    warning: null,
    autoDeploy: null,
    alert: null,
    projectEnv: null,
    envFiles: [],
    redis: { state: "off", needed: false, reason: null, ownUrl: false, full: false },
    import: null,
    suggestedRepo: null,
    createdAt: now,
  };
  syncProcesses(site);
  db.sites.set(name, site);
  db.env.set(name, new Map());
  db.logs.set(name, []);
  db.deploys.set(name, []);
  db.releases.set(name, []);
  if (parts.includes("database")) {
    databases.set(name, { name: dbNameFor(name), role: dbNameFor(name), envKey: "DATABASE_URL", sizeBytes: 9_175_040, connections: 0, measuredAt: now, createdAt: now });
    db.env.get(name)!.set("DATABASE_URL", { value: `postgres://${dbNameFor(name)}:Xk2v9QpL7mWz4RtN@localhost:5433/${dbNameFor(name)}`, updatedAt: now });
    emitDb(name);
  }
  emitSite(site);
  void runRestore(site, f, parts, 700);
  return { status: 202, body: siteBackups(name) };
});
route("GET", "/api/sites/([^/]+)/backups", (m) => siteBackups(getSite(m[1]!).name));
route("PUT", "/api/sites/([^/]+)/backups/settings", (m, b) => {
  const site = getSite(m[1]!).name;
  const fields: Record<string, string> = {};
  if (b?.schedule) checkSchedule(b.schedule, fields);
  const destination = b?.destination == null ? null : checkDest(b.destination, fields);
  if (b?.keep != null) checkKeep(b.keep, fields);
  fieldsFail(fields);
  const s = bk(site);
  s.override = { schedule: b?.schedule ?? null, destination, keep: b?.keep ?? null };
  if (typeof b?.includeStorage === "boolean") s.includeStorage = b.includeStorage;
  emitBk(site);
  return siteBackups(site);
});
route("POST", "/api/sites/([^/]+)/backups", (m) => {
  const site = getSite(m[1]!);
  const s = bk(site.name);
  if (s.active) fail(409, "invalid_state", "A backup or restore of this site is already waiting or running.");
  s.active = { kind: "manual", status: "queued", step: null, file: null, startedAt: null };
  void runBackup(site, "manual");
  return { status: 202, body: siteBackups(site.name) };
});
route("GET", "/api/sites/([^/]+)/backups/files", async (m) => {
  const site = getSite(m[1]!).name;
  const d = siteBackups(site);
  await wait(250);
  if (d.network && !d.network.signedIn) return { files: [], error: { code: "sign_in_missing", message: `Save the network sign-in for ${d.network.server} first.` } };
  return { files: bk(site).files.map(listed), error: null };
});

/** The file a site restore names: one of its list, or a full path. */
function restoreFile(site: string, b: { file?: unknown; path?: unknown }): MockFile {
  if (typeof b?.file === "string") {
    return bk(site).files.find((f) => f.name === b.file) ?? fail(400, "invalid_input", "Choose one of this site's backups.", { file: "Choose one of this site's backups." });
  }
  return fileAtPath(b?.path);
}

route("POST", "/api/sites/([^/]+)/backups/plan", async (m, b) => {
  const site = getSite(m[1]!);
  const f = restoreFile(site.name, b);
  await wait(350);
  return planFor(f, site, b?.password);
});
route("POST", "/api/sites/([^/]+)/restore", (m, b) => {
  const site = getSite(m[1]!);
  if (b?.confirm !== site.name) fail(400, "invalid_input", "Type the site's name to confirm.", { confirm: "Type the site's name to confirm." });
  const f = restoreFile(site.name, b);
  const parts = checkParts(f, b?.parts, b?.password);
  if (bk(site.name).active) fail(409, "invalid_state", "A backup or restore of this site is already waiting or running.");
  if (site.state === "deploying" || site.activeDeploy) fail(409, "site_busy", "This site is being deployed. Restore it when the deploy has finished.");
  bk(site.name).active = { kind: "restore", status: "queued", step: null, file: f.name, parts, startedAt: null };
  void runRestore(site, f, parts, 900);
  return { status: 202, body: siteBackups(site.name) };
});
// ---- Cloudflare Tunnel (section 11) ---------------------------------------
//
// ?cf=off|signin|connected|reconnecting|failed|crashed|conflict|leftover|update|token
// sets the starting state (default connected; off in ?mock=setup/empty).
// Connect walks through download, sign-in (the link appears after a second
// and the sign-in completes by itself after 20 s), tunnel creation and
// start. A token containing "bad" lacks DNS: Edit. www.shop.example.com
// already has an A record, so making it public asks first; a hostname
// containing "slow" stays unreachable, one containing "elsewhere" reaches
// another server. *.example.com sends unrouted names to another tunnel
// ("ARO-01 Server"), as in the incident behind SPEC section 16.

const cfScenario = new URLSearchParams(location.search).get("cf") ?? (mode === "setup" || mode === "empty" ? "off" : "connected");
const CF_PINNED = "2026.11.0";
const CF_DOWNLOAD = 55_397_592;
const CF_TOOL: Tool = { name: "cloudflared", version: CF_PINNED, sizeBytes: CF_DOWNLOAD, usedBy: [] };
const CF_ACCOUNT = "3b8f1d0c9a7e4f2b6d5c1a0e9f8b7c6d";
const dnsPage = (zone: string) => `https://dash.cloudflare.com/${CF_ACCOUNT}/${zone}/dns/records`;
const fakeLoginUrl = () =>
  "https://dash.cloudflare.com/argotunnel?aud=&callback=https%3A%2F%2Flogin.cloudflareaccess.org%2F" +
  encodeURIComponent(btoa(String.fromCharCode(...crypto.getRandomValues(new Uint8Array(32))))) +
  "&redirect_uri=https%3A%2F%2Fdash.cloudflare.com%2Fargotunnel%2Fcallback";

const cf: Cloudflare = {
  state: "off",
  method: null,
  version: null,
  pinnedVersion: CF_PINNED,
  updateAvailable: false,
  tunnel: null,
  domains: [],
  target: "http://127.0.0.1:80",
  progress: null,
  signIn: null,
  connections: null,
  connectedAt: null,
  restarts: 0,
  crash: null,
  error: null,
  records: [],
  leftovers: [],
};

interface HostInfo {
  state: PublicHostState;
  createdAt: string | null;
  checkedAt: string | null;
  error: CloudflareProblem | null;
  existing: ExistingRecord[] | null;
  confirm: string | null;
  liveTip?: boolean;
}
/** Per hostname, what NextServer knows besides "available". */
const hostInfo = new Map<string, HostInfo>();
/** Records in Cloudflare that NextServer did not create. */
const foreignRecords = new Map<string, ExistingRecord[]>([["www.shop.example.com", [{ type: "A", content: "203.0.113.7", proxied: false }]]]);
/** Bumped to abandon a running sign-in or start. */
let cfRun = 0;
/** Wildcard records NextServer did not create (read-only "Right now …" lines). */
const ARO_ID = "0b5e7c1a-9d3f-4e2a-8b6c-1f2e3d4c5b6a";
const wildcardRecords: { name: string; type: string; content: string; tunnel: CoveredBy["tunnel"] }[] = [
  { name: "*.example.com", type: "CNAME", content: `${ARO_ID}.cfargotunnel.com`, tunnel: { id: ARO_ID, name: "ARO-01 Server", service: "http://localhost:3000" } },
];

/** What answers for an unrouted name: its own record, else the closest wildcard. */
function coveredBy(host: string, zone: string): CoveredBy | null {
  const own = foreignRecords.get(host)?.[0];
  if (own) return { name: host, wildcard: false, type: own.type ?? "A", content: own.content ?? "", proxied: !!own.proxied, thisTunnel: false, tunnel: null };
  for (let p = host.slice(host.indexOf(".") + 1); host.includes(".") && (p === zone || p.endsWith("." + zone)); p = p.slice(p.indexOf(".") + 1)) {
    const w = wildcardRecords.find((r) => r.name === "*." + p);
    if (w) return { name: w.name, wildcard: true, type: w.type, content: w.content, proxied: true, thisTunnel: false, tunnel: w.tunnel };
    if (p === zone) break;
  }
  return null;
}

const emitCf = () => emit("/api/events", "cloudflare", cf);
const problem = (code: string, message: string, more: Partial<CloudflareProblem> = {}): CloudflareProblem => ({ code, message, details: null, action: null, domain: null, ...more });
const sslPage = (zone: string) => `https://dash.cloudflare.com/${CF_ACCOUNT}/${zone}/ssl-tls/edge-certificates`;
function setCf(patch: Partial<Cloudflare>) {
  Object.assign(cf, patch);
  cf.updateAvailable = !!cf.tunnel && !!cf.version && cf.version !== cf.pinnedVersion;
  emitCf();
}

function zoneOf(host: string): string | null {
  if (!cf.method || !cf.tunnel) return null;
  let best: string | null = null;
  for (const d of cf.domains) if ((host === d.name || host.endsWith("." + d.name)) && (!best || d.name.length > best.length)) best = d.name;
  return best;
}

function hostOut(host: string): PublicHost {
  const domain = zoneOf(host);
  const info = hostInfo.get(host);
  const base: PublicHost = { hostname: host, domain, state: "none", existing: null, confirm: null, createdAt: null, checkedAt: null, error: null, httpsSettingsUrl: null, httpsTip: false, coveredBy: null, liveTip: false };
  if (!domain) return info?.state === "none" ? { ...base, error: info.error } : base;
  if (!info || info.state === "none") return { ...base, state: "available", coveredBy: coveredBy(host, domain) };
  const rec = cf.records.find((r) => r.hostname === host);
  if (rec) {
    // The zone's first public hostname carries the Always Use HTTPS tip.
    const first = cf.records.filter((r) => r.domain === rec.domain).sort((a, b) => (hostInfo.get(a.hostname)?.createdAt ?? "").localeCompare(hostInfo.get(b.hostname)?.createdAt ?? "") || a.hostname.localeCompare(b.hostname))[0];
    return { ...base, ...info, liveTip: info.state === "public" && !!info.liveTip, httpsSettingsUrl: sslPage(rec.domain), httpsTip: first?.hostname === host };
  }
  return { ...base, ...info, liveTip: false };
}

const publicOf = (site: Site) => site.domains.map(hostOut);
const emitPublic = (site: Site) => emit("/api/events", "public", { site: site.name, hostnames: publicOf(site) });
const emitAllPublic = () => db.sites.forEach(emitPublic);

function siteOfHost(host: string): Site | undefined {
  for (const s of db.sites.values()) if (s.domains.includes(host)) return s;
  return undefined;
}

function addRecord(host: string, site: string, state: PublicHostState = "public") {
  const domain = zoneOf(host);
  if (!domain) return;
  cf.records = cf.records.filter((r) => r.hostname !== host).concat({ hostname: host, site, domain });
  hostInfo.set(host, { state, createdAt: ago(5 * DAY), checkedAt: state === "public" ? ago(5 * DAY) : null, error: null, existing: null, confirm: null });
}

function setHost(host: string, info: Partial<HostInfo>) {
  const cur = hostInfo.get(host) ?? { state: "available", createdAt: null, checkedAt: null, error: null, existing: null, confirm: null };
  hostInfo.set(host, { ...cur, ...info });
  const s = siteOfHost(host);
  if (s) emitPublic(s);
}

function connectedState(over: Partial<Cloudflare> = {}) {
  const tool = db.tools.find((t) => t.name === "cloudflared");
  if (!tool) db.tools.push({ ...CF_TOOL, version: over.version ?? CF_PINNED });
  Object.assign(cf, {
    state: "connected",
    method: "signin",
    version: CF_PINNED,
    tunnel: { id: "6f1c0e9a-2b7d-4c3e-9a1f-8d2e5b4c7a60", name: "nextserver-office-pc-1a2b" },
    domains: [{ name: "example.com", addedAt: ago(5 * DAY) }],
    connections: 4,
    connectedAt: ago(3 * DAY + 4 * HOUR),
    ...over,
  });
  cf.updateAvailable = !!cf.version && cf.version !== cf.pinnedVersion;
}

function seedCloudflare() {
  cf.target = `http://127.0.0.1:${db.settings.proxyPort}`;
  switch (cfScenario) {
    case "off":
      return;
    case "signin": {
      db.tools.push({ ...CF_TOOL });
      const now = Date.now();
      Object.assign(cf, {
        state: "signing_in",
        version: CF_PINNED,
        signIn: { url: fakeLoginUrl(), startedAt: new Date(now - 19_000).toISOString(), expiresAt: new Date(now + 581_000).toISOString(), adding: false, domain: null, site: null, hostname: null },
      });
      return;
    }
    case "failed":
      db.tools.push({ ...CF_TOOL });
      Object.assign(cf, {
        state: "failed",
        version: CF_PINNED,
        error: problem("create_failed", "Cloudflare didn't create the tunnel. Try again.", { details: "cloudflared tunnel create: Failed to create tunnel: code: 1013, reason: Too many tunnels in this account" }),
      });
      return;
    case "reconnecting":
      connectedState({ state: "reconnecting", connections: 0 });
      break;
    case "crashed":
      connectedState({ state: "crashed", connections: null, connectedAt: null, crash: { exitCode: 1, at: ago(2 * MIN), count: 5, retryAt: null } });
      break;
    case "update":
      connectedState({ version: "2026.10.1" });
      break;
    case "token":
      connectedState({ method: "token", domains: [{ name: "example.com", addedAt: ago(5 * DAY) }, { name: "example.net", addedAt: ago(5 * DAY) }] });
      break;
    default:
      connectedState();
  }
  addRecord("shop.example.com", "shop");
  addRecord("example.com", "landing");
  addRecord("docs.example.com", "docs", "unreachable");
  hostInfo.get("docs.example.com")!.error = problem("unreachable", "It didn't answer yet. This can take a few minutes if you opened it before.");
  if (cfScenario === "refused") {
    // The sign-in's token was revoked in Cloudflare (?cf=refused).
    hostInfo.set("www.shop.example.com", {
      state: "failed", createdAt: null, checkedAt: null, existing: null, confirm: null,
      error: problem("signin_refused", "Cloudflare refused NextServer's sign-in for example.com. Connect example.com again in Settings, Internet.", {
        action: "reconnect", domain: "example.com",
        details: "cloudflared tunnel route dns: 2026-11-15T10:12:03Z ERR Failed to add route: code: 10000, reason: Authentication error\ncloudflared tunnel list with the sign-in of example.com: sees the tunnel",
      }),
    });
  }
  if (cfScenario === "other") {
    // A domain that isn't on this Cloudflare connection (?cf=other).
    const shop = db.sites.get("shop");
    if (shop && !shop.domains.includes("shop.example.net")) shop.domains.push("shop.example.net");
  }
  if (cfScenario === "conflict") {
    hostInfo.set("www.shop.example.com", { state: "conflict", createdAt: null, checkedAt: null, error: null, existing: foreignRecords.get("www.shop.example.com")!, confirm: "c-www-1" });
  }
  if (cfScenario === "leftover") {
    cf.leftovers = [{ kind: "record", name: "old-shop.example.com", site: null, dashboardUrl: dnsPage("example.com") }];
  }
}

interface SignInFor {
  domain?: string;
  site?: string;
  hostname?: string;
}

/** Which domain the mock's user picks in Cloudflare: the one asked for, the one covering the hostname, else the next example domain. */
function pickedZone(adding: boolean, want: SignInFor): string {
  if (want.domain) return want.domain;
  const h = want.hostname ?? "";
  for (const z of ["example.com", "example.org", "example.io"]) if (h === z || h.endsWith("." + z)) return z;
  if (!adding) return "example.com";
  return cf.domains.some((d) => d.name === "example.org") ? "example.io" : "example.org";
}

/** After a sign-in started from a hostname: make it public, or say the domain doesn't cover it. */
function afterHostSignIn(want: SignInFor, zone: string) {
  if (!want.hostname || !want.site) return;
  const host = want.hostname;
  if (host === zone || host.endsWith("." + zone)) {
    const site = db.sites.get(want.site);
    if (!site) return;
    cf.records = [...cf.records.filter((r) => r.hostname !== host), { hostname: host, site: site.name, domain: zone }];
    emitCf();
    hostInfo.set(host, { state: "checking", createdAt: new Date().toISOString(), checkedAt: null, error: null, existing: null, confirm: null });
    emitPublic(site);
    void checkHost(host);
    return;
  }
  setHost(host, { state: "none", error: problem("wrong_zone", `You connected ${zone}, but ${host} is under a different domain.`) });
}

/** Connect, start again, or add a domain: the background part. */
async function runSignIn(adding: boolean, want: SignInFor = {}) {
  const run = ++cfRun;
  const alive = () => run === cfRun;
  if (!cf.version) {
    for (let i = 0; i <= 10; i++) {
      setCf({ state: "installing", progress: { step: "download", receivedBytes: Math.round((CF_DOWNLOAD * i) / 10), totalBytes: CF_DOWNLOAD } });
      await wait(200);
      if (!alive()) return;
    }
    setCf({ progress: { step: "verify", receivedBytes: null, totalBytes: null } });
    await wait(500);
    db.tools.push({ ...CF_TOOL });
    emit("/api/events", "system", systemInfo());
    setCf({ version: CF_PINNED, progress: null });
  }
  const now = Date.now();
  setCf({
    state: adding ? cf.state : "signing_in",
    progress: null,
    error: null,
    signIn: {
      url: null, startedAt: new Date(now).toISOString(), expiresAt: new Date(now + 10 * MIN).toISOString(), adding,
      domain: want.domain ?? null, site: want.site ?? null, hostname: want.hostname ?? null,
    },
  });
  await wait(1200);
  if (!alive()) return;
  setCf({ signIn: { ...cf.signIn!, url: fakeLoginUrl() } });
  await wait(want.domain || want.hostname ? 8_000 : 20_000);
  if (!alive()) return;
  const zone = pickedZone(adding, want);
  if (adding) {
    // Connecting a domain again clears its failures.
    for (const [h, i] of hostInfo) if (i.state === "failed" && i.error?.domain === zone) hostInfo.delete(h);
    setCf({ signIn: null, error: null, domains: [...cf.domains.filter((d) => d.name !== zone), { name: zone, addedAt: new Date().toISOString() }] });
    emitAllPublic();
    afterHostSignIn(want, zone);
    return;
  }
  setCf({ state: "creating", signIn: null });
  await wait(1500);
  if (!alive()) return;
  setCf({ method: "signin", tunnel: { id: "6f1c0e9a-2b7d-4c3e-9a1f-8d2e5b4c7a60", name: "nextserver-office-pc-1a2b" }, domains: [{ name: zone, addedAt: new Date().toISOString() }] });
  await startCf(run);
  afterHostSignIn(want, zone);
}

async function startCf(run = ++cfRun) {
  setCf({ state: "starting", connections: null, crash: null, error: null });
  await wait(1500);
  if (run !== cfRun) return;
  setCf({ state: "connected", connections: 4, connectedAt: new Date().toISOString() });
  emitAllPublic();
}

route("GET", "/api/cloudflare", () => cf);
route("POST", "/api/cloudflare/connect", (_m, b) => {
  const want: SignInFor = { domain: b?.domain || undefined, site: b?.site || undefined, hostname: b?.hostname ? String(b.hostname).toLowerCase() : undefined };
  if (cf.method === "token" && want.hostname) fail(409, "invalid_state", `${want.hostname} isn't under a domain your Cloudflare API token can use. Give the token access to its domain, then disconnect and connect again with it.`);
  const adding = cf.method === "signin" && ["connected", "reconnecting", "starting", "crashed"].includes(cf.state);
  if (!adding && !["off", "failed", "signing_in"].includes(cf.state)) fail(409, "invalid_state", "Wait until Cloudflare has finished connecting.");
  if (want.hostname) hostInfo.delete(want.hostname);
  void runSignIn(adding, want);
  if (!adding) cf.state = cf.version ? "signing_in" : "installing";
  return { status: 202, body: cf };
});
route("GET", "/api/cloudflare/diagnostics", async () => {
  await wait(1500);
  const yes = { result: "yes" as const, detail: null };
  const signin = cf.method === "signin";
  const refused = cfScenario === "refused";
  const d: CloudflareDiagnostics = {
    checkedAt: new Date().toISOString(),
    method: cf.method,
    state: cf.state,
    version: cf.version,
    tunnelId: cf.tunnel?.id ?? null,
    tunnelAccountId: cf.tunnel ? "3b8f1d…" : null,
    connections: cf.connections,
    token: cf.method === "token" ? yes : null,
    domains: cf.domains.map((z) => ({
      name: z.name, zoneId: "8c41f2…", certZoneId: signin ? "8c41f2…" : null, certAccountId: signin ? "3b8f1d…" : null, zoneAccountId: refused ? null : "3b8f1d…",
      zoneStatus: refused ? null : "active", signedInAt: z.addedAt, certIssuedAt: null, certExpiresAt: null,
      sameAccount: yes,
      readZone: refused ? { result: "no", detail: "cloudflare API: HTTP 401, code 1000: Invalid API Token" } : yes,
      listRecords: refused ? { result: "no", detail: "cloudflare API: HTTP 401, code 1000: Invalid API Token" } : yes,
      editRecords: refused ? { result: "no", detail: "cloudflare API: HTTP 401, code 1000: Invalid API Token" } : yes,
      seesTunnel: refused ? { result: "unknown", detail: "Failed to list tunnels: code: 10000, reason: Authentication error" } : yes,
    })),
    logFile: "C:\\NextServer\\logs\\cloudflare\\tunnel.log",
    text: "",
  };
  const c = (x: { result: string; detail: string | null }) => (x.detail ? `${x.result} (${x.detail})` : x.result);
  const lines = [
    `NextServer Cloudflare check, ${d.checkedAt.slice(0, 19).replace("T", " ")} UTC`,
    `Connected with: ${d.method === "signin" ? "browser sign-in" : d.method === "token" ? "API token" : "—"}`,
    `Cloudflare client: ${d.version ?? "—"}`,
    d.tunnelId ? `Tunnel: ${d.tunnelId} (${cf.tunnel!.name})\nTunnel's account: ${d.tunnelAccountId}` : "Tunnel: none",
    `Connector: ${d.state}${d.connections !== null ? `, ${d.connections} connections` : ""}`,
    ...(d.token ? [`API token active: ${c(d.token)}`] : []),
    ...d.domains.flatMap((z) => [
      "",
      `Domain ${z.name}`,
      `  Zone ID: ${z.zoneId}`,
      ...(signin ? [`  Certificate's zone ID: ${z.certZoneId}`, `  Certificate's account: ${z.certAccountId}`, "  Certificate dates: not in the certificate (its token is valid until revoked)"] : []),
      `  Account Cloudflare says: ${z.zoneAccountId ?? "—"}`,
      `  Zone status: ${z.zoneStatus ?? "—"}`,
      `  Same account as the tunnel: ${c(z.sameAccount)}`,
      `  Can read the zone: ${c(z.readZone)}`,
      `  Can list DNS records: ${c(z.listRecords)}`,
      `  Can create DNS records: ${c(z.editRecords)}`,
      `  Can see the tunnel: ${c(z.seesTunnel)}`,
    ]),
    "",
    `Cloudflare client's log: ${d.logFile}`,
  ];
  d.text = lines.join("\n") + "\n";
  return d;
});
route("POST", "/api/cloudflare/connect/cancel", () => {
  if (!cf.signIn) fail(409, "invalid_state", "No sign-in is running.");
  cfRun++;
  setCf({ signIn: null, state: cf.signIn!.adding ? cf.state : "off" });
  return cf;
});
route("POST", "/api/cloudflare/token", (_m, b) => {
  if (!["off", "failed"].includes(cf.state)) fail(409, "invalid_state", "Disconnect first.");
  const token = String(b?.token ?? "").trim();
  if (token.length < 20) fail(400, "invalid_input", "This isn't a Cloudflare API token.", { token: "This isn't a Cloudflare API token." });
  if (token.includes("bad"))
    fail(400, "invalid_input", "This token can't edit DNS records.", { token: "This token can't edit DNS records. Give it DNS: Edit as well." });
  const run = ++cfRun;
  void (async () => {
    if (!cf.version) {
      db.tools.push({ ...CF_TOOL });
      setCf({ version: CF_PINNED });
    }
    await wait(1200);
    if (run !== cfRun) return;
    setCf({
      method: "token",
      tunnel: { id: "0e55bbc7-3e9e-43dc-9395-09f097b07454", name: "nextserver-office-pc-7c3d" },
      domains: [{ name: "example.com", addedAt: new Date().toISOString() }, { name: "example.net", addedAt: new Date().toISOString() }],
    });
    await startCf(run);
  })();
  cf.state = "creating";
  cf.error = null;
  return { status: 202, body: cf };
});
route("POST", "/api/cloudflare/restart", () => {
  if (!cf.tunnel || !["connected", "reconnecting", "starting", "crashed", "failed"].includes(cf.state)) fail(409, "invalid_state", "There's no tunnel to restart.");
  void startCf();
  cf.restarts = 0;
  cf.state = "starting";
  return cf;
});
route("POST", "/api/cloudflare/update", () => {
  if (!cf.updateAvailable) fail(409, "invalid_state", "The tunnel client is up to date.");
  const t = db.tools.find((x) => x.name === "cloudflared");
  if (t) t.version = CF_PINNED;
  emit("/api/events", "system", systemInfo());
  void (async () => {
    setCf({ state: "installing", progress: { step: "download", receivedBytes: 0, totalBytes: CF_DOWNLOAD } });
    await wait(1500);
    setCf({ version: CF_PINNED, progress: null });
    await startCf();
  })();
  return { status: 202, body: cf };
});
route("POST", "/api/cloudflare/disconnect", () => {
  if (cf.state === "off") fail(409, "invalid_state", "Cloudflare isn't connected.");
  cfRun++;
  const removed = cf.records.map((r) => r.hostname);
  for (const h of removed) hostInfo.delete(h);
  for (const [h, i] of hostInfo) if (i.state === "conflict" || i.state === "failed") hostInfo.delete(h);
  setCf({
    state: "off", method: null, tunnel: null, domains: [], records: [], signIn: null, connections: null, connectedAt: null,
    crash: null, error: null, restarts: 0, progress: null,
  });
  emitAllPublic();
  return { cloudflare: cf, removed, left: [], tunnelDeleted: true };
});
route("DELETE", "/api/cloudflare/leftovers/([^/]+)", (m) => {
  cf.leftovers = cf.leftovers.filter((l) => l.name !== m[1]);
  emitCf();
  return undefined;
});

function publicHost(m: RegExpMatchArray): [Site, string] {
  const site = getSite(m[1]!);
  const host = m[2]!.toLowerCase();
  if (!site.domains.includes(host)) fail(404, "not_found", "That isn't one of this site's domains.");
  return [site, host];
}

async function checkHost(host: string, first = true) {
  setHost(host, { state: "checking", error: null, liveTip: false });
  await wait(2500);
  if (!hostInfo.has(host)) return;
  if (host.includes("slow")) setHost(host, { state: "unreachable", error: problem("unreachable", "It doesn't answer yet. This can take a few minutes, longer if you opened it before it was public.") });
  else if (host.includes("elsewhere"))
    setHost(host, { state: "unreachable", error: problem("other_server", "This name reaches a different server, not NextServer.", { details: "HTTP 502, Cloudflare error 502, Ray ID 8a1b2c3d4e5f6789-AMS" }) });
  else setHost(host, { state: "public", checkedAt: new Date().toISOString(), liveTip: first });
}

route("GET", "/api/sites/([^/]+)/public", (m) => ({ hostnames: publicOf(getSite(m[1]!)) }));
route("GET", "/api/cloudflare/routes", async (): Promise<CloudflareRoutes> => {
  if (!cf.method || !cf.tunnel) fail(409, "invalid_state", "Cloudflare isn't connected.");
  await wait(400);
  const names: CloudflareRoutes["names"] = cf.records.map((r) => ({ hostname: r.hostname, domain: r.domain, site: r.site, createdByNextServer: true, missing: false }));
  // A record someone made by hand in Cloudflare that no site has.
  const zone = cf.domains[0]!.name;
  names.push({ hostname: `old.${zone}`, domain: zone, site: null, createdByNextServer: false, missing: false });
  names.sort((a, b) => a.hostname.localeCompare(b.hostname));
  const elsewhere: CloudflareRoutes["elsewhere"] = wildcardRecords
    .filter((w) => cf.domains.some((d) => w.name.endsWith("." + d.name)))
    .map((w) => ({ hostname: w.name, domain: w.name.slice(2), type: w.type, content: w.content, wildcard: true, tunnel: w.tunnel }));
  elsewhere.push({ hostname: `legacy.${zone}`, domain: zone, type: "CNAME", content: "1111aaaa-0000-4000-8000-000000000000.cfargotunnel.com", wildcard: false, tunnel: { id: "1111aaaa-0000-4000-8000-000000000000", name: null, service: null } });
  return { checkedAt: new Date().toISOString(), tunnel: cf.tunnel!, names, elsewhere, unreadable: [] };
});
route("POST", "/api/sites/([^/]+)/public/([^/]+)", (m, b) => {
  const [site, host] = publicHost(m);
  const cur = hostOut(host);
  if (cur.state === "none") fail(409, "invalid_state", `${host} isn't under a domain connected to Cloudflare yet.`);
  if (cf.records.some((r) => r.hostname === host)) fail(409, "invalid_state", "This address is already public.");
  const foreign = foreignRecords.get(host);
  const confirm = `c-${host.length}-${foreign?.length ?? 0}`;
  if (foreign && b?.confirm !== confirm) {
    hostInfo.set(host, { state: "conflict", createdAt: null, checkedAt: null, error: null, existing: foreign, confirm });
    emitPublic(site);
    return hostOut(host);
  }
  foreignRecords.delete(host);
  cf.records = [...cf.records, { hostname: host, site: site.name, domain: cur.domain! }];
  emitCf();
  hostInfo.set(host, { state: "checking", createdAt: new Date().toISOString(), checkedAt: null, error: null, existing: null, confirm: null });
  emitPublic(site);
  void checkHost(host);
  return { status: 202, body: hostOut(host) };
});
route("DELETE", "/api/sites/([^/]+)/public/([^/]+)", async (m) => {
  const [site, host] = publicHost(m);
  if (!cf.records.some((r) => r.hostname === host)) {
    // Dismissing a failure, a conflict or a sign-in's message.
    const st = hostInfo.get(host)?.state;
    if (st !== "failed" && st !== "conflict" && st !== "none") fail(409, "invalid_state", "NextServer didn't make this address public.");
    hostInfo.delete(host);
    emitPublic(site);
    return hostOut(host);
  }
  setHost(host, { state: "removing" });
  await wait(600);
  cf.records = cf.records.filter((r) => r.hostname !== host);
  hostInfo.delete(host);
  emitCf();
  emitPublic(site);
  return hostOut(host);
});
route("POST", "/api/sites/([^/]+)/public/([^/]+)/check", (m) => {
  const [, host] = publicHost(m);
  const st = hostOut(host).state;
  if (st !== "public" && st !== "unreachable") fail(409, "invalid_state", "There's nothing to check yet.");
  void checkHost(host, st !== "public");
  hostInfo.get(host)!.state = "checking";
  return { status: 202, body: hostOut(host) };
});
route("POST", "/api/sites/([^/]+)/public/([^/]+)/purge-cache", async (m) => {
  const [, host] = publicHost(m);
  await wait(300);
  return { purged: true, hostname: host };
});

/** A site's domains changed or it was deleted: its records for dropped names go. */
function cfSiteChanged(name: string, domains: string[]) {
  const gone = cf.records.filter((r) => r.site === name && !domains.includes(r.hostname));
  if (!gone.length) return;
  cf.records = cf.records.filter((r) => !gone.includes(r));
  for (const r of gone) hostInfo.delete(r.hostname);
  emitCf();
}

// ---- GitHub (section 12) -------------------------------------------------
//
// ?gh=off|signin|connected|norepos|needs|ratelimited|token|sso|expired.
// "Connect GitHub" shows a device code; the sign-in completes by itself
// after about 8 seconds. A token shorter than 20 characters is refused, one
// containing "bad" lacks a permission. Branches of a repo whose name
// contains "missing" or "private" are not found.

const ghScenario = new URLSearchParams(location.search).get("gh") ?? (mode === "setup" || mode === "empty" ? "off" : "connected");
const GH_INSTALL = "https://github.com/apps/windows-easy-next-server/installations/new";
const GH_DEVICE = "https://github.com/login/device";

const ghRepos: GitHubRepo[] = (
  [
    ["acme", "api", true, 40 * MIN],
    ["acme", "billing", true, 7 * HOUR],
    ["acme", "crm", true, 2 * DAY],
    ["acme", "docs", false, 2 * HOUR],
    ["acme", "landing", true, 25 * MIN],
    ["acme", "marketing-site", false, 12 * DAY],
    ["acme", "monorepo", true, 3 * DAY],
    ["acme", "shop", true, 3 * DAY],
    ["acme", "status-page", false, 30 * DAY],
    ["ana", "notes", true, 5 * DAY],
    ["ana", "portfolio", false, 20 * DAY],
    ["ana", "recipes-app", false, 60 * DAY],
  ] as const
).map(([owner, name, priv, pushed]) => ({
  owner,
  name,
  fullName: `${owner}/${name}`,
  url: `https://github.com/${owner}/${name}`,
  private: priv,
  defaultBranch: name === "docs" ? "main" : name === "notes" ? "master" : "main",
  pushedAt: ago(pushed),
}));

const ghInstallations: GitHub["installations"] = [
  { id: 182003660, account: "ana", accountType: "User", selection: "selected", manageUrl: "https://github.com/settings/installations/182003660", suspended: false },
  { id: 182004117, account: "acme", accountType: "Organization", selection: "all", manageUrl: "https://github.com/organizations/acme/settings/installations/182004117", suspended: false },
];

const gh: GitHub = {
  state: "off",
  method: null,
  account: null,
  connectedAt: null,
  signIn: null,
  installations: [],
  repoCount: null,
  reposCheckedAt: null,
  reposLoading: false,
  installUrl: GH_INSTALL,
  rateLimit: { limited: false, resetAt: null, remaining: null, limit: null },
  error: null,
};
/** Repos NextServer may read right now (none until the user chooses some, in "norepos"). */
let ghVisible: GitHubRepo[] = [];
/** Bumped to abandon a running sign-in. */
let ghRun = 0;
/** Sites whose last branch check failed (shown while auto-deploy stays on). */
const autoCheckFailed = new Set<string>();

const emitGh = () => emit("/api/events", "github", gh);
function setGh(patch: Partial<GitHub>) {
  Object.assign(gh, patch);
  emitGh();
  // Paused or resumed automatic deploys follow the connection.
  for (const s of db.sites.values()) if (s.source.kind === "github") emitSite(s);
}

const hhmm = (iso: string) => new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hour12: false });

/** The site's automatic deploy state, from its setting and the connection. */
function autoDeployOf(site: Site): AutoDeploy | null {
  if (site.source.kind === "folder") {
    if (site.config.liveFolder) return null;
    if (!site.config.autoDeploy) return { state: "off", message: null, checkedAt: null, head: null };
    return { state: "on", message: null, checkedAt: ago(5_000), head: null };
  }
  if (site.source.kind !== "github") return null;
  const head = site.release?.commit?.sha ?? null;
  if (!site.config.autoDeploy) return { state: "off", message: null, checkedAt: null, head: null };
  if (gh.state !== "connected")
    return {
      state: "paused",
      message: gh.state === "needs_signin" ? "Paused: GitHub needs a new sign-in." : "Paused: GitHub isn't connected.",
      checkedAt: ago(4 * HOUR),
      head,
    };
  if (gh.rateLimit.limited) return { state: "paused", message: `Paused: GitHub's request limit was reached; checking resumes at ${hhmm(gh.rateLimit.resetAt!)}.`, checkedAt: ago(9 * MIN), head };
  const at = new Date(Date.now() + 4 * MIN).toISOString();
  if (autoCheckFailed.has(site.name)) return { state: "on", message: `The last check failed: GitHub couldn't be reached. NextServer tries again at ${hhmm(at)}.`, checkedAt: ago(22 * MIN), head };
  return { state: "on", message: null, checkedAt: ago(40_000), head };
}

function ghConnected(method: "app" | "token", over: Partial<GitHub> = {}) {
  ghVisible = ghRepos;
  Object.assign(gh, {
    state: "connected",
    method,
    account: { login: "ana", name: "Ana Ruiz" },
    connectedAt: ago(5 * DAY),
    signIn: null,
    installations: method === "app" ? ghInstallations : [],
    repoCount: ghRepos.length,
    reposCheckedAt: ago(3 * MIN),
    reposLoading: false,
    rateLimit: { limited: false, resetAt: null, remaining: 4987, limit: method === "app" ? 5000 : 5000 },
    error: null,
    ...over,
  });
}

function newSignIn(): GitHub["signIn"] {
  const now = Date.now();
  const letters = "BCDFGHJKLMNPQRSTVWXZ";
  const part = () => Array.from({ length: 4 }, () => letters[Math.floor(Math.random() * letters.length)]).join("");
  return { userCode: `${part()}-${part()}`, verificationUri: GH_DEVICE, startedAt: new Date(now).toISOString(), expiresAt: new Date(now + 15 * MIN).toISOString(), intervalMs: 5000 };
}

/** The user types the code on GitHub a few seconds later. */
async function runGhSignIn(delay = 8000) {
  const run = ++ghRun;
  await wait(delay);
  if (run !== ghRun || gh.state !== "signing_in") return;
  setGh({
    state: "connected",
    method: "app",
    account: { login: "ana", name: "Ana Ruiz" },
    connectedAt: new Date().toISOString(),
    signIn: null,
    error: null,
    installations: ghScenario === "norepos" ? [] : ghInstallations,
    repoCount: null,
    reposLoading: true,
    rateLimit: { limited: false, resetAt: null, remaining: 4999, limit: 5000 },
  });
  await listRepos(run);
}

async function listRepos(run = ghRun) {
  await wait(1200);
  if (run !== ghRun || gh.state !== "connected") return;
  ghVisible = gh.method === "app" && !gh.installations.length ? [] : ghRepos;
  setGh({ reposLoading: false, repoCount: ghVisible.length, reposCheckedAt: new Date().toISOString(), error: null });
}

function seedGitHub() {
  switch (ghScenario) {
    case "off":
      return;
    case "expired":
      gh.error = { code: "code_expired", message: "The code wasn't entered in time. Start again to get a new one.", url: null };
      return;
    case "signin":
      Object.assign(gh, { state: "signing_in", signIn: { ...newSignIn()!, userCode: "WDJB-MJHT" } });
      void runGhSignIn();
      return;
    case "norepos":
      ghConnected("app", { installations: [], repoCount: 0, connectedAt: ago(2 * MIN) });
      ghVisible = [];
      return;
    case "needs":
      ghConnected("app", {
        state: "needs_signin",
        error: { code: "needs_signin", message: "GitHub stopped accepting NextServer's sign-in. Sign in again to resume automatic deploys.", url: null },
      });
      return;
    case "ratelimited":
      ghConnected("app", { rateLimit: { limited: true, resetAt: new Date(Date.now() + 23 * MIN).toISOString(), remaining: 0, limit: 5000 } });
      return;
    case "token":
      ghConnected("token");
      return;
    case "sso":
      ghConnected("app", {
        error: { code: "sso_required", message: "The acme organisation uses single sign-on, so its repos are hidden until you authorise it.", url: "https://github.com/orgs/acme/sso" },
      });
      return;
    default:
      ghConnected("app");
  }
}

route("GET", "/api/github", () => gh);
route("POST", "/api/github/connect", () => {
  if (gh.state === "connected") fail(409, "invalid_state", "GitHub is already connected.");
  ghRun++;
  Object.assign(gh, { state: "signing_in", signIn: newSignIn(), error: null });
  emitGh();
  void runGhSignIn();
  return { status: 202, body: gh };
});
route("POST", "/api/github/connect/cancel", () => {
  if (gh.state !== "signing_in") fail(409, "invalid_state", "No sign-in is running.");
  ghRun++;
  // A cancelled re-sign-in goes back to "needs a new sign-in".
  setGh(gh.account ? { state: "needs_signin", signIn: null, error: { code: "needs_signin", message: "GitHub stopped accepting NextServer's sign-in. Sign in again to resume automatic deploys.", url: null } } : { state: "off", signIn: null, error: null });
  return gh;
});
route("POST", "/api/github/token", (_m, b) => {
  if (gh.state === "connected") fail(409, "invalid_state", "Disconnect GitHub first.");
  const token = String(b?.token ?? "").trim();
  if (token.length < 20) fail(400, "invalid_input", "This isn't a GitHub token.", { token: "This isn't a GitHub token. Fine-grained tokens start with github_pat_." });
  if (token.includes("bad")) fail(400, "invalid_input", "This token can't read repository contents.", { token: "This token can't read repository contents. Give it Contents: read." });
  ghRun++;
  ghConnected("token", { connectedAt: new Date().toISOString(), reposCheckedAt: new Date().toISOString() });
  setGh({});
  return gh;
});
route("POST", "/api/github/refresh", () => {
  if (gh.state !== "connected") fail(409, "invalid_state", "GitHub isn't connected.");
  // In "norepos" the user has chosen repos on GitHub meanwhile.
  if (gh.method === "app" && !gh.installations.length) gh.installations = ghInstallations;
  setGh({ reposLoading: true });
  void listRepos();
  return gh;
});
route("POST", "/api/github/disconnect", () => {
  if (gh.state === "off") fail(409, "invalid_state", "GitHub isn't connected.");
  ghRun++;
  ghVisible = [];
  setGh({
    state: "off", method: null, account: null, connectedAt: null, signIn: null, installations: [], repoCount: null, reposCheckedAt: null,
    reposLoading: false, error: null, rateLimit: { limited: false, resetAt: null, remaining: null, limit: null },
  });
  return gh;
});
route("GET", "/api/github/repos", () => {
  if (gh.state !== "connected") fail(409, "invalid_state", "GitHub isn't connected.");
  return { repos: ghVisible };
});
route("GET", "/api/github/repos/([^/]+)/([^/]+)/branches", (m) => {
  const full = `${m[1]}/${m[2]}`.toLowerCase();
  const known = ghRepos.find((r) => r.fullName === full);
  if (/missing|private/.test(full) || (known?.private && gh.state !== "connected")) fail(404, "not_found", "That repo doesn't exist or can't be read.");
  const def = known?.defaultBranch ?? "main";
  const extra = known || full === "acme/storefront" ? ["develop", "feature/new-checkout", "release/2026-11"] : [];
  return { defaultBranch: def, branches: [def, ...extra.filter((b) => b !== def)] };
});

// ---- Secrets export and import (section 13) -------------------------------
//
// Any passphrase of 12+ characters exports. On import a passphrase starting
// with "wrong" is wrong, and a file whose text contains "corrupt" (or
// "newer") is refused. Everything else previews the same realistic file.

const MIN_PASSPHRASE = 12;

function exportSummary() {
  let variables = 0;
  for (const env of db.env.values()) variables += env.size;
  const includes: string[] = [];
  const excludes: string[] = [];
  if (gh.method === "token") includes.push("GitHub token");
  if (cf.method === "token") includes.push("Cloudflare token");
  for (const server of signins.keys()) includes.push(`Network sign-in for \\\\${server}`);
  if (gh.method === "app") excludes.push("GitHub app sign-in (sign in again on the new PC)");
  if (cf.method === "signin") excludes.push("Cloudflare sign-in and tunnel (connect again on the new PC)");
  excludes.push("Database passwords", "The admin password");
  return { sites: db.sites.size, variables, includes, excludes, minPassphrase: MIN_PASSPHRASE };
}

function readExport(b: { file?: unknown; passphrase?: unknown }): void {
  const raw = String(b.file ?? "").replace(/^data:[^,]*;base64,/, "");
  let text = "";
  try {
    text = atob(raw);
  } catch {
    fail(400, "invalid_input", "Check the file.", { file: "This file is not a NextServer secrets export, or it is damaged." });
  }
  if (!raw || text.includes("corrupt")) fail(400, "invalid_input", "Check the file.", { file: "This file is not a NextServer secrets export, or it is damaged." });
  if (text.includes("newer")) fail(400, "invalid_input", "Check the file.", { file: "This file was made by a newer NextServer. Update NextServer on this PC first." });
  const pass = String(b.passphrase ?? "");
  if (!pass || pass.startsWith("wrong")) fail(400, "invalid_input", "The passphrase is wrong.", { passphrase: "The passphrase is wrong." });
}

/** What the sample file holds: per site name, variable → value. */
const fileVars: Record<string, Record<string, string>> = {
  shop: { DATABASE_URL: "postgres://shop:s3cr3t@localhost:5433/shop", STRIPE_SECRET_KEY: "sk_live_51Nf…", NEXT_PUBLIC_SITE_URL: "https://shop.example.com", SENTRY_DSN: "https://…@sentry.io/42" },
  crm: { DATABASE_URL: "postgres://crm:s3cr3t@localhost:5433/crm", REDIS_URL: "redis://localhost:6379" },
  newsletter: { MAILCHIMP_KEY: "abc-us21", LIST_ID: "9f2c" },
};

function importPreview(apply: boolean): ImportPreview {
  const sites: ImportPreview["sites"] = Object.entries(fileVars).map(([name, vars]) => {
    const env = db.env.get(name);
    const row = { name, exists: !!env, add: [] as string[], overwrite: [] as string[], unchanged: [] as string[], skip: [] as string[] };
    for (const [k, v] of Object.entries(vars)) {
      if (!env) row.skip.push(k);
      else if (!env.has(k)) row.add.push(k);
      else if (env.get(k)!.value !== v) row.overwrite.push(k);
      else row.unchanged.push(k);
    }
    return row;
  });
  const items: ImportPreview["items"] = [
    gh.state === "off"
      ? { kind: "github_token", name: "GitHub token", action: "add", reason: null }
      : { kind: "github_token", name: "GitHub token", action: "skip", reason: "GitHub is already connected on this PC." },
    cf.state === "off"
      ? { kind: "cloudflare_token", name: "Cloudflare token", action: "add", reason: null }
      : { kind: "cloudflare_token", name: "Cloudflare token", action: "skip", reason: "Cloudflare is already connected on this PC." },
    { kind: "network_signin", name: "\\\\nas", action: signins.has("nas") ? (signins.get("nas") === "backup" ? "unchanged" : "overwrite") : "add", reason: null },
  ];
  if (apply) {
    const now = new Date().toISOString();
    for (const row of sites) {
      const site = db.sites.get(row.name);
      const env = db.env.get(row.name);
      if (!site || !env || (!row.add.length && !row.overwrite.length)) continue;
      for (const k of [...row.add, ...row.overwrite]) env.set(k, { value: fileVars[row.name]![k]!, updatedAt: now });
      addPending(site, site.type === "static" ? "rebuild" : "restart", "env");
      emitSite(site);
    }
    for (const it of items) {
      if (it.kind === "network_signin" && it.action !== "skip") signins.set("nas", "backup");
      if (it.kind === "github_token" && it.action === "add") {
        ghConnected("token", { connectedAt: now, reposCheckedAt: now });
        setGh({});
      }
      if (it.kind === "cloudflare_token" && it.action === "add") {
        it.action = "failed";
        it.reason = "Cloudflare refused the token: it can't edit DNS records.";
      }
    }
  }
  return { createdAt: ago(2 * HOUR), sites, items, applied: apply };
}

route("GET", "/api/secrets/export", () => exportSummary());
route("POST", "/api/secrets/export", (_m, b) => {
  const pass = String(b?.passphrase ?? "");
  if (pass.length < MIN_PASSPHRASE) fail(400, "invalid_input", "The passphrase is too short.", { passphrase: `Use at least ${MIN_PASSPHRASE} characters.` });
  const bytes = new Uint8Array(2048);
  crypto.getRandomValues(bytes);
  bytes.set(new TextEncoder().encode("NXSECRETS\u0001"), 0);
  const day = new Date().toISOString().slice(0, 10).replace(/-/g, "");
  return new Response(bytes, {
    status: 200,
    headers: { "Content-Type": "application/octet-stream", "Content-Disposition": `attachment; filename="nextserver-secrets-${day}.nxsecrets"` },
  });
});
route("POST", "/api/secrets/import/preview", (_m, b) => {
  readExport(b);
  return importPreview(false);
});
route("POST", "/api/secrets/import", (_m, b) => {
  readExport(b);
  return importPreview(true);
});

// ---- HTTPS on this server (section 11a): mock/https.ts ---------------------
installHttpsMock({ route, emit: (type, data) => emit("/api/events", type, data), sites: () => db.sites, fail });
installRequirementsMock({
  route,
  sites: () => db.sites,
  fail,
  setEnv: (site, key, value) => db.env.get(site)?.set(key, { value, updatedAt: new Date().toISOString() }),
});

// ---- Import from Docker (section 15) --------------------------------------
//
// ?dk=running|not_running|not_answering|access_denied|too_old|error|unavailable|empty
// sets Docker's state (default running). Compose projects: recipes
// (importable: database, Redis, a worker, a release command, two volumes;
// its first Switch over stops at "port busy" once), timesheet (needs its
// GitHub repo; its database check failed), wiki (GitHub clone on a detached
// HEAD, so it asks for the branch; shared database; its first Import is
// refused as "changed since review"), metrics and caches (can't be imported),
// plus two standalone containers. storefront is a clone of the private repo
// acme/storefront on main, one commit behind GitHub (its Source section
// shows the GitHub check).
//
// The GitHub check of storefront and wiki (POST /api/docker/plan "github",
// POST /api/docker/github): not_signed_in while GitHub isn't connected
// (?gh=off; "Connect GitHub" there completes after about 8 seconds and the
// review checks again by itself), else ?ghaccess=ok (default), no_access
// (turns ok at the first "Check again", as if the repo had been chosen),
// not_found, branch_missing (storefront's clone is on
// codex/complete-edition-art, deleted from GitHub: the review offers the
// branch picker, defaulting to main, and the folder; any other branch checks
// ok) or error. ?ghrel= sets how Docker's commit relates to the branch head
// (default local_behind). "Import from the folder for now" makes a
// folder site whose page offers "Link acme/storefront (main) for automatic
// deploys". An import from GitHub stops at "Check the Docker site" when the
// check fails then (disconnect GitHub after the review to see it).
//
// ?imp=importing|import_failed|imported|switching|port_busy|switch_failed|switched|switched_warning|switching_back|switch_back_failed|changed|interrupted|deploy_failed|release_failed|deploy_unreachable|none
// (deploy_unreachable: the import's deploy failed at the health check because
// the app can't reach the database Docker used; SPEC section 25's case, with
// a suggestion from the log).
// (switched_warning: switched, but notes.example.com, which only a wildcard
// covered, didn't reach NextServer; Check again clears it).
// (release_failed: the import's deploy failed at the release command after
// its build, so Try again reads "Try again from Release" and resumes it).
// seeds the site "notes" with an import from Docker in that state (default
// imported; "changed", "interrupted" and "deploy_failed" are import_failed
// with that error).
//
// While importing: a name containing "stuck" stops once at "Copy the
// database"; a name containing "fail" fails its deploy (deploy_failed).

const dkScenario = new URLSearchParams(location.search).get("dk") ?? "running";
const ghAccessScenario = new URLSearchParams(location.search).get("ghaccess") ?? "ok";
const ghRelScenario = new URLSearchParams(location.search).get("ghrel") ?? "local_behind";
const ghChosen = new Set<string>();

const GONE_BRANCH = "codex/complete-edition-art";

/** The review's GitHub check of a repo (docs/api.md 15.1). */
function githubAccessFor(repo: string, branch: string | null, commit: string | null, again = false): GitHubAccess {
  const base = { repo, branch, localCommit: commit, installUrl: null, branchHead: null, relation: "unknown", defaultBranch: null } as const;
  if (gh.state !== "connected") {
    return {
      ...base,
      state: "not_signed_in",
      canDeploy: false,
      message:
        gh.state === "needs_signin"
          ? `GitHub needs you to sign in again before NextServer can read ${repo}.`
          : `NextServer isn't signed in to GitHub, so it can only read public repos, and ${repo} isn't one it can see. Connect GitHub to deploy from it.`,
    };
  }
  // no_access turns ok at "Check again", as if the repo had been chosen meanwhile.
  if (again && ghAccessScenario === "no_access") ghChosen.add(repo);
  const state = ghAccessScenario === "no_access" && ghChosen.has(repo) ? "ok" : ghAccessScenario;
  switch (state) {
    case "no_access":
      return {
        ...base,
        state,
        canDeploy: false,
        installUrl: ghInstallations[0]!.manageUrl,
        message: `NextServer can't see ${repo} yet. Choose it in NextServer's GitHub app on GitHub, then check again. If the repo was renamed or deleted, import from the folder instead.`,
      };
    case "not_found":
      return { ...base, state, canDeploy: false, message: `${repo} doesn't exist on GitHub any more, or it was renamed.` };
    case "error":
      return { ...base, state, canDeploy: false, message: "GitHub answered with an error (HTTP 502); try again later." };
  }
  // The repo can be read from here on.
  const readable = { ...base, defaultBranch: "main" };
  if (!branch) return { ...readable, state: "ok", canDeploy: true, message: null, repoSize: mockRepoSize() };
  if (branch === GONE_BRANCH || branch.includes("deleted"))
    return { ...readable, state: "branch_missing", canDeploy: false, message: `The branch ${branch} no longer exists on GitHub.` };
  const rel = commit ? ghRelScenario : "unknown";
  const head = rel === "same" && commit ? commit : "def5678a9b0c1d2e3f4a5b6c7d8e9f0a1b2c3d4e";
  return { ...readable, state: "ok", canDeploy: true, message: null, branchHead: head, relation: rel, repoSize: mockRepoSize() };
}
const impScenario = new URLSearchParams(location.search).get("imp") ?? "imported";

const IMPORT_STEPS = ["check", "site", "database", "redis", "volumes", "deploy"];
const SWITCH_STEPS = ["check", "stop_app", "database", "volumes", "stop_data", "restart_policy", "port", "domains", "reach"];
const BACK_STEPS = ["domains", "restart_policy", "start"];
const STEP_LABELS: Record<string, string> = {
  check: "Check the Docker site",
  site: "Create the site",
  database: "Copy the database",
  redis: "Turn on Redis",
  volumes: "Copy the files",
  deploy: "Build and start",
  stop_app: "Stop the app's containers",
  stop_data: "Stop the database and Redis containers",
  restart_policy: "Keep the containers stopped",
  port: "Wait for the sites port",
  domains: "Move the domains",
  reach: "Check the domains reach NextServer",
  start: "Start the containers",
};
const stepsOf = (names: string[]): ImportStep[] => names.map((name) => ({ name, label: STEP_LABELS[name] ?? name, status: "pending", message: null }));

const ctr = (id: string, name: string, service: string, image: string, over: Partial<DockerContainer> = {}): DockerContainer => ({
  id: id.padEnd(64, "0"),
  name,
  service,
  image,
  state: "running",
  status: "Up 3 days",
  restartPolicy: "unless-stopped",
  ports: [],
  ...over,
});

/** Docker's containers by project; Switch over and back change their state and policy. */
const dockerProjects: Record<string, DockerContainer[]> = {
  recipes: [
    ctr("a1", "recipes-web-1", "web", "recipes-web", { ports: ["0.0.0.0:80->3000/tcp"] }),
    ctr("a2", "recipes-worker-1", "worker", "recipes-web"),
    ctr("a3", "recipes-migrate-1", "migrate", "recipes-web", { state: "exited", status: "Exited (0) 3 days ago", restartPolicy: "no" }),
    ctr("a4", "recipes-db-1", "db", "postgres:16"),
    ctr("a5", "recipes-redis-1", "redis", "redis:7-alpine"),
  ],
  timesheet: [
    ctr("b1", "timesheet-app-1", "app", "timesheet-app", { ports: ["0.0.0.0:8081->3000/tcp"] }),
    ctr("b2", "timesheet-postgres-1", "postgres", "postgres:15", { restartPolicy: "always" }),
  ],
  wiki: [ctr("c1", "wiki-web-1", "web", "wiki-web", { ports: ["0.0.0.0:8082->3000/tcp"] })],
  storefront: [ctr("h1", "storefront-web-1", "web", "storefront-web", { ports: ["0.0.0.0:8084->3000/tcp"] }), ctr("h2", "storefront-db-1", "db", "postgres:16")],
  metrics: [
    ctr("d1", "metrics-web-1", "web", "metrics-web", { ports: ["0.0.0.0:8083->3000/tcp"] }),
    ctr("d2", "metrics-db-1", "db", "timescale/timescaledb:latest-pg16"),
  ],
  caches: [ctr("e1", "caches-redis-1", "redis", "redis:7"), ctr("e2", "caches-memcached-1", "memcached", "memcached:1.6", { state: "exited", status: "Exited (137) 2 weeks ago" })],
  notes: [ctr("f1", "notes-web-1", "web", "notes-web", { ports: ["0.0.0.0:8090->3000/tcp"] }), ctr("f2", "notes-db-1", "db", "postgres:16")],
  shared: [ctr("g1", "shared-postgres-1", "postgres", "postgres:16", { ports: ["127.0.0.1:5432->5432/tcp"] })],
  // DATABASE_URL names a server by address that no container publishes.
  crm: [ctr("k1", "crm-web-1", "web", "crm-web", { ports: ["0.0.0.0:8085->3000/tcp"] })],
};
const standaloneContainers: DockerContainer[] = [
  ctr("s1", "portainer", "", "portainer/portainer-ce:2.21", { ports: ["0.0.0.0:9443->9443/tcp"], service: undefined }),
  ctr("s2", "pgadmin", "", "dpage/pgadmin4", { state: "exited", status: "Exited (0) 5 days ago", service: undefined }),
];

const verdicts: Record<string, [DockerProject["verdict"], string, string?]> = {
  recipes: ["importable", "Builds from the folder C:\\Users\\sam\\code\\recipes.", "web"],
  timesheet: ["needs_repo", "The build folder is inside the GitHub Actions runner's container, so NextServer can't read it; choose the GitHub repo.", "app"],
  wiki: ["importable", "Builds from acme/wiki on GitHub.", "web"],
  storefront: ["importable", "Builds from acme/storefront on GitHub.", "web"],
  metrics: ["importable", "Builds from the folder C:\\Users\\sam\\code\\metrics.", "web"],
  caches: ["cannot_import", "This project only runs databases, caches or proxies; there is no website to import."],
  notes: ["importable", "Builds from the folder C:\\Users\\sam\\code\\notes.", "web"],
  shared: ["cannot_import", "This project only runs databases, caches or proxies; there is no website to import."],
  crm: ["importable", "Builds from the folder C:\\Users\\sam\\code\\crm.", "web"],
};

let wikiRound = 1;
let wikiChanged = false;

function dockerStatus(): DockerStatus {
  const off = (state: string, message: string): DockerStatus => ({ state, message, version: null, apiVersion: null, overview: null });
  switch (dkScenario) {
    case "not_running":
      return off("not_running", "Docker isn't running on this PC. Start Docker Desktop (it runs only while someone is signed in to Windows) and try again.");
    case "not_answering":
      return off("not_answering", "Docker isn't answering yet. If Docker Desktop is starting, wait a moment and check again.");
    case "access_denied":
      return off("access_denied", "Windows didn't let NextServer use Docker. Make sure NextServer runs as its Windows service, then check again.");
    case "too_old":
      return off("too_old", "This Docker is too old for NextServer (API 1.41). Update Docker Desktop, then check again.");
    case "error":
      return off("error", "Docker answered with an error: the engine is restarting. Check again in a moment.");
    case "unavailable":
      return off("unavailable", "This NextServer can't import from Docker.");
  }
  const projects: DockerProject[] =
    dkScenario === "empty"
      ? []
      : Object.entries(dockerProjects).map(([project, containers]) => {
          const [verdict, reason, web] = verdicts[project]!;
          return { project, containers: clone(containers), running: containers.filter((c) => c.state === "running").length, verdict, reason, ...(web ? { web } : {}) };
        });
  return { state: "running", message: null, version: "29.5.2", apiVersion: "1.54", overview: { projects, standalone: dkScenario === "empty" ? [] : clone(standaloneContainers) } };
}

const svc = (project: string, service: string, over: Partial<PlanService> = {}): PlanService => {
  const c = dockerProjects[project]!.find((x) => x.service === service)!;
  return { service, container: c.name, containerId: c.id, image: c.image, state: c.state, restartPolicy: c.restartPolicy ?? "no", ports: c.ports, command: "", commandFrom: "image", replicas: 1, ...over };
};
const stopOf = (project: string, service: string, role: PlanStop["role"]): PlanStop => {
  const c = dockerProjects[project]!.find((x) => x.service === service)!;
  return { container: c.name, containerId: c.id, service, role, state: c.state, restartPolicy: c.restartPolicy ?? "no" };
};
const nextDetect = (pm = "pnpm"): NonNullable<Plan["detect"]> => ({
  type: "nextjs",
  rootDir: "",
  packageManager: pm,
  nodeVersion: "22",
  installCommand: pm === "pnpm" ? "pnpm install --frozen-lockfile" : "npm ci",
  buildCommand: `${pm} run build`,
  startCommand: "next start",
  problems: [],
});
const blankPlan = (project: string): Plan => ({
  project,
  verdict: verdicts[project]![0],
  reason: verdicts[project]![1],
  name: project,
  source: { kind: "" },
  webAlternatives: [],
  background: [],
  settings: [],
  domains: [],
  volumes: [],
  stop: [],
  attention: [],
  missing: [],
  containers: [],
  fingerprint: `v1:${project}`,
});

function dockerPlanFor(project: string): Plan {
  const p = blankPlan(project);
  switch (project) {
    case "recipes":
      return {
        ...p,
        source: { kind: "folder", path: "C:\\Users\\sam\\code\\recipes", from: "build_folder", buildFolder: "C:\\Users\\sam\\code\\recipes", reason: "The build folder is a Git clone with no remote, so it is imported as a folder." },
        detect: { ...nextDetect(), redis: "bullmq", nodeVersion: "20", nodeVersionFrom: "dockerfile", dockerfile: "C:\\Users\\sam\\code\\recipes\\Dockerfile" },
        web: svc(project, "web", { command: "pnpm start", commandFrom: "compose" }),
        background: [svc(project, "worker", { command: "node apps/worker/src/main.ts", commandFrom: "compose", folder: "", folderFrom: "working_dir", folderNote: "Runs in the top folder, the folder Docker ran it in." })],
        release: svc(project, "migrate", { command: "pnpm db:migrate && pnpm db:seed", commandFrom: "compose", folder: "packages/db", folderFrom: "working_dir", folderNote: "Runs in packages/db, where these scripts are defined." }),
        settings: [
          { name: "DATABASE_URL", decision: "replaced", replace: "database", form: "url", reason: "database", message: "Replaced with the site's own database." },
          { name: "REDIS_URL", decision: "replaced", replace: "redis", form: "url", reason: "redis", message: "Replaced with the site's built-in Redis." },
          { name: "UPLOAD_DIR", decision: "replaced", replace: "storage_path", form: "path", volume: "recipes_uploads", reason: "volume", message: "Points into the volume recipes_uploads; rewritten to the site's storage folder if the volume is copied." },
          { name: "NEXTAUTH_SECRET", decision: "kept" },
          { name: "NEXTAUTH_URL", decision: "kept" },
          { name: "STRIPE_SECRET_KEY", decision: "kept" },
          { name: "SMTP_HOST", decision: "kept" },
          { name: "SMTP_PASSWORD", decision: "kept" },
          { name: "NODE_ENV", decision: "dropped", reason: "image_default", message: "The image sets this itself." },
          { name: "PORT", decision: "dropped", reason: "set_by_nextserver", message: "NextServer sets PORT for the site." },
          { name: "VIRTUAL_HOST", decision: "dropped", reason: "proxy_setting", message: "A reverse-proxy setting; its hostnames become the site's domains." },
          { name: "GOOGLE_APPLICATION_CREDENTIALS", decision: "attention", reason: "bind_mount", message: "GOOGLE_APPLICATION_CREDENTIALS points into the folder C:\\Users\\sam\\keys mounted from this PC, which is not carried over." },
        ],
        domains: [{ host: "recipes.example.com", from: "virtual-host", key: "VIRTUAL_HOST" }],
        database: {
          container: "recipes-db-1", containerId: "a4".padEnd(64, "0"), project, service: "db", image: "postgres:16", setting: "DATABASE_URL", host: "db:5432",
          name: "recipes", user: "recipes", shared: false, serverVersion: "16.4", serverMajor: 16, managedMajor: 18, sizeBytes: 44_040_192,
          extensions: ["plpgsql", "pg_trgm"], missingExtensions: [], verdict: "ok",
        },
        redis: { container: "recipes-redis-1", containerId: "a5".padEnd(64, "0"), project, service: "redis", settings: ["REDIS_URL"], shared: false },
        volumes: [
          { name: "recipes_uploads", containerId: "a1".padEnd(64, "0"), service: "web", destination: "/app/uploads", sizeBytes: 126_877_696, copy: true, settings: ["UPLOAD_DIR"] },
          { name: "recipes_cache", containerId: "a1".padEnd(64, "0"), service: "web", destination: "/app/.cache", sizeBytes: -1, copy: false, settings: [] },
        ],
        stop: [stopOf(project, "web", "web"), stopOf(project, "worker", "background"), stopOf(project, "db", "database"), stopOf(project, "redis", "redis")],
        attention: [
          { kind: "bind_mount", service: "web", setting: "GOOGLE_APPLICATION_CREDENTIALS", message: "GOOGLE_APPLICATION_CREDENTIALS points into the folder C:\\Users\\sam\\keys mounted from this PC, which is not carried over." },
          { kind: "not_carried_over", service: "mailhog", message: "The service mailhog (mailhog/mailhog) is a proxy or tool that NextServer replaces or does not need; it is not carried over." },
        ],
        fingerprint: "v1:recipes-1",
      };
    case "timesheet":
      return {
        ...p,
        source: { kind: "", reason: "The build folder /home/runner/work/timesheet is inside the GitHub Actions runner's container, so NextServer can't read it; choose the GitHub repo." },
        web: svc(project, "app", { command: "npm start", commandFrom: "image" }),
        settings: [
          { name: "DATABASE_URL", decision: "replaced", replace: "database", form: "url", reason: "database", message: "Replaced with the site's own database." },
          { name: "JWT_SECRET", decision: "kept" },
          { name: "HOSTNAME", decision: "dropped", reason: "set_by_nextserver", message: "NextServer sets HOSTNAME for the site." },
        ],
        database: {
          container: "timesheet-postgres-1", containerId: "b2".padEnd(64, "0"), project, service: "postgres", image: "postgres:15", setting: "DATABASE_URL", host: "postgres:5432",
          name: "timesheet", user: "timesheet", shared: false, sizeBytes: -1, extensions: [], missingExtensions: [], verdict: "check_failed",
          reason: "The database container uses POSTGRES_PASSWORD_FILE, which NextServer can't read.",
        },
        stop: [stopOf(project, "app", "web"), stopOf(project, "postgres", "database")],
        attention: [{ kind: "database_check", service: "postgres", message: "The database container uses POSTGRES_PASSWORD_FILE, which NextServer can't read. The site can be imported without its database." }],
        missing: ["repo"],
        fingerprint: "v1:timesheet-1",
      };
    case "wiki":
      return {
        ...p,
        source: { kind: "github", repo: "acme/wiki", commit: "4be1f0c9a2d34e5f6a7b8c9d0e1f2a3b4c5d6e7f", from: "git_clone", path: "C:\\Users\\sam\\code\\wiki", buildFolder: "C:\\Users\\sam\\code\\wiki", reason: "The clone is on a detached HEAD (commit 4be1f0c); choose the branch to deploy." },
        detect: nextDetect("npm"),
        web: svc(project, "web", { command: "npm start", commandFrom: "image" }),
        settings: [
          { name: "PGHOST", decision: "replaced", replace: "database", form: "host", reason: "database", message: "Replaced with the site's own database." },
          { name: "PGUSER", decision: "replaced", replace: "database_user", form: "value", reason: "database_part", message: "Replaced with the user of the site's own database." },
          { name: "PGPASSWORD", decision: "replaced", replace: "database_password", form: "value", reason: "database_part", message: "Replaced with the password of the site's own database." },
          { name: "PGDATABASE", decision: "replaced", replace: "database_name", form: "value", reason: "database_part", message: "Replaced with the name of the site's own database." },
          { name: "WIKI_TITLE", decision: "kept" },
        ],
        database: {
          container: "shared-postgres-1", containerId: "g1".padEnd(64, "0"), project: "shared", service: "postgres", image: "postgres:16", setting: "PGHOST", host: "shared-postgres-1",
          name: "wiki", user: "wiki", shared: true, serverVersion: "16.2", serverMajor: 16, managedMajor: 18, sizeBytes: 9_437_184, extensions: ["plpgsql"], missingExtensions: [], verdict: "ok",
        },
        stop: [stopOf(project, "web", "web")],
        missing: ["branch"],
        fingerprint: `v1:wiki-${wikiRound}`,
      };
    case "storefront":
      return {
        ...p,
        source: { kind: "github", repo: "acme/storefront", branch: ghAccessScenario === "branch_missing" ? GONE_BRANCH : "main", commit: "abc1234f5e6d7c8b9a0f1e2d3c4b5a6f7e8d9c0b", from: "git_clone", path: "C:\\Users\\sam\\code\\storefront", buildFolder: "C:\\Users\\sam\\code\\storefront" },
        detect: nextDetect(),
        web: svc(project, "web", { command: "pnpm start", commandFrom: "compose" }),
        settings: [
          { name: "DATABASE_URL", decision: "replaced", replace: "database", form: "url", reason: "database", message: "Replaced with the site's own database." },
          { name: "STRIPE_SECRET_KEY", decision: "kept" },
        ],
        database: {
          container: "storefront-db-1", containerId: "h2".padEnd(64, "0"), project, service: "db", image: "postgres:16", setting: "DATABASE_URL", host: "db:5432",
          name: "storefront", user: "storefront", shared: false, serverVersion: "16.4", serverMajor: 16, managedMajor: 18, sizeBytes: 23_068_672, extensions: ["plpgsql"], missingExtensions: [], verdict: "ok",
        },
        stop: [stopOf(project, "web", "web"), stopOf(project, "db", "database")],
        fingerprint: "v1:storefront-1",
      };
    case "metrics":
      return {
        ...p,
        verdict: "cannot_import",
        reason: "The database uses TimescaleDB, which NextServer's PostgreSQL doesn't have.",
        source: { kind: "folder", path: "C:\\Users\\sam\\code\\metrics", from: "build_folder", buildFolder: "C:\\Users\\sam\\code\\metrics" },
        detect: nextDetect(),
        web: svc(project, "web", { command: "pnpm start", commandFrom: "compose" }),
        settings: [{ name: "DATABASE_URL", decision: "replaced", replace: "database", form: "url", reason: "database", message: "Replaced with the site's own database." }],
        database: {
          container: "metrics-db-1", containerId: "d2".padEnd(64, "0"), project, service: "db", image: "timescale/timescaledb:latest-pg16", setting: "DATABASE_URL", host: "db:5432",
          name: "metrics", user: "postgres", shared: false, serverVersion: "16.3", serverMajor: 16, managedMajor: 18, sizeBytes: 2_254_857_830,
          extensions: ["plpgsql", "timescaledb"], missingExtensions: ["timescaledb"], verdict: "cannot_import",
          reason: "The database uses TimescaleDB, which NextServer's PostgreSQL doesn't have.",
        },
        stop: [stopOf(project, "web", "web"), stopOf(project, "db", "database")],
      };
    case "notes":
      return {
        ...p,
        source: { kind: "folder", path: "C:\\Users\\sam\\code\\notes", from: "build_folder", buildFolder: "C:\\Users\\sam\\code\\notes" },
        detect: nextDetect(),
        web: svc(project, "web", { command: "pnpm start", commandFrom: "compose" }),
        settings: [
          { name: "DATABASE_URL", decision: "replaced", replace: "database", form: "url", reason: "database", message: "Replaced with the site's own database." },
          { name: "SESSION_SECRET", decision: "kept" },
        ],
        domains: [{ host: "notes.example.com", from: "traefik", key: "traefik.http.routers.notes.rule" }],
        database: {
          container: "notes-db-1", containerId: "f2".padEnd(64, "0"), project, service: "db", image: "postgres:16", setting: "DATABASE_URL", host: "db:5432",
          name: "notes", user: "notes", shared: false, serverVersion: "16.4", serverMajor: 16, managedMajor: 18, sizeBytes: 12_582_912, extensions: ["plpgsql"], missingExtensions: [], verdict: "ok",
        },
        volumes: [{ name: "notes_attachments", containerId: "f1".padEnd(64, "0"), service: "web", destination: "/data/attachments", sizeBytes: 5_242_880, copy: true, settings: [] }],
        stop: [stopOf(project, "web", "web"), stopOf(project, "db", "database")],
        fingerprint: "v1:notes-1",
      };
    case "crm":
      return {
        ...p,
        source: { kind: "folder", path: "C:\\Users\\sam\\code\\crm", from: "build_folder", buildFolder: "C:\\Users\\sam\\code\\crm" },
        detect: nextDetect(),
        web: svc(project, "web", { command: "pnpm start", commandFrom: "compose" }),
        settings: [
          { name: "DATABASE_URL", decision: "kept" },
          { name: "SESSION_SECRET", decision: "kept" },
        ],
        databaseAddress: {
          setting: "DATABASE_URL",
          address: "100.10.0.248:5432",
          form: "url",
          message: "DATABASE_URL points at 100.10.0.248:5432, which isn't a container on this PC. NextServer can't copy that database.",
        },
        stop: [stopOf(project, "web", "web")],
        fingerprint: "v1:crm-1",
      };
    default:
      return { ...p, fingerprint: `v1:${project}-1` };
  }
}

const importsDb: Import[] = [];
let importSeq = 0;

function importSummaryOf(i: Import): ImportSummary {
  const stops = i.kind === "iis" ? iisStopsOf(i.iis) : (i.plan?.stop ?? []).map((c) => `${c.container} (${c.role})`);
  return { id: i.id, kind: i.kind ?? "docker", state: i.state, step: i.step, error: i.error ? clone(i.error) : null, actions: [...i.actions], stops };
}

function importActions(i: Import): string[] {
  switch (i.state) {
    case "import_failed":
      return i.error?.code === "changed" ? ["remove"] : ["retry", "remove"];
    case "imported":
      return ["switch_over", "remove"];
    case "port_busy":
    case "switch_failed":
      return ["retry", "switch_back"];
    case "switched":
      return (i.switch?.checks ?? []).length > 0 ? ["switch_back", "done", "check"] : ["switch_back", "done"];
    case "switch_back_failed":
      return ["retry", "switch_over"];
  }
  return [];
}

function emitImport(i: Import) {
  i.actions = importActions(i);
  i.updatedAt = new Date().toISOString();
  emit("/api/events", "import", i);
  const site = db.sites.get(i.site);
  if (site) {
    site.import = importSummaryOf(i);
    emitSite(site);
  }
}

function findImport(id: string): Import {
  const i = importsDb.find((x) => x.id === id);
  if (!i) fail(404, "not_found", "There's no such import.");
  return i!;
}

function dropImport(i: Import) {
  importsDb.splice(importsDb.indexOf(i), 1);
  const site = db.sites.get(i.site);
  if (site) {
    site.import = null;
    emitSite(site);
  }
  emit("/api/events", "import.deleted", { id: i.id });
}

const setContainer = (id: string, patch: Partial<DockerContainer>) => {
  for (const list of Object.values(dockerProjects)) for (const c of list) if (c.id === id) Object.assign(c, patch);
};

/** Makes the imported site, as the "site" step does. */
function importSite(i: Import, plan: Plan = i.plan!): Site {
  const now = new Date().toISOString();
  const d = plan.detect ?? nextDetect();
  const fromFolder = i.choices.source === "folder" || (plan.source.kind !== "github" && !i.choices.repo);
  const source: Site["source"] = !fromFolder
    ? { kind: "github", url: `https://github.com/${i.choices.repo ?? plan.source.repo}`, branch: i.choices.branch ?? plan.source.branch ?? "main" }
    : { kind: "folder", path: plan.source.path ?? "C:\\Users\\sam\\code\\" + plan.project };
  const suggestedRepo =
    fromFolder && plan.source.kind === "github" && plan.source.repo ? { repo: plan.source.repo, branch: i.choices.branch ?? plan.source.branch ?? null } : null;
  const bg = (plan.background ?? []).map((b) => ({ name: b.service, folder: null, command: b.command || "pnpm start" }));
  const site: Site = {
    name: i.site,
    type: (d.type || "nextjs") as Site["type"],
    state: "stopped",
    stateChangedAt: now,
    serving: false,
    localUrl: localUrl(i.site),
    workspace: false,
    domains: [],
    source,
    config: {
      rootDir: null,
      installCommand: d.installCommand,
      buildCommand: d.buildCommand || null,
      startCommand: d.startCommand || null,
      releaseCommand: plan.release?.command || null,
      outputDir: null,
      nodeVersion: d.nodeVersion || "22",
      healthPath: "/",
      backgroundProcesses: bg,
      autoDeploy: source.kind === "github",
      copyAllFiles: false,
      legacyOpenSSL: false,
      standalone: false,
      liveFolder: false,
    } as SiteConfig,
    release: null,
    process: null,
    crash: null,
    activeDeploy: null,
    lastDeploy: null,
    pending: null,
    processes: bg.map((p) => stoppedBg(bgProcess(p.name))),
    warning: null,
    autoDeploy: null,
    alert: null,
    projectEnv: null,
    envFiles: [],
    redis: { state: "off", needed: !!plan.redis, reason: plan.redis ? "REDIS_URL" : null, ownUrl: false, full: false },
    import: null,
    suggestedRepo,
    createdAt: now,
  };
  syncProcesses(site);
  db.sites.set(site.name, site);
  const env = new Map<string, { value: string; updatedAt: string }>();
  for (const s of plan.settings ?? []) if (s.decision === "kept") env.set(s.name, { value: "value-from-docker", updatedAt: now });
  db.env.set(site.name, env);
  db.logs.set(site.name, []);
  db.deploys.set(site.name, []);
  db.releases.set(site.name, []);
  site.import = importSummaryOf(i);
  emitSite(site);
  return site;
}

const failedOnce = new Set<string>();

async function runImportJob(i: Import) {
  for (const step of i.steps) {
    if (step.status === "done" || step.status === "skipped") continue;
    i.step = step.name;
    step.status = "running";
    emitImport(i);
    await wait(step.name === "database" ? 1800 : step.name === "volumes" ? 1400 : 700);
    if (!importsDb.includes(i)) return;
    const plan = i.plan!;
    switch (step.name) {
      case "check": {
        const repo = i.choices.repo ?? plan.source.repo;
        if (i.choices.source === "github" && repo) {
          const a = githubAccessFor(repo, i.choices.branch ?? plan.source.branch ?? null, null);
          if (!a.canDeploy) {
            step.status = "failed";
            i.state = "import_failed";
            const folder = plan.source.from === "git_clone" && !db.sites.has(i.site) ? " Fix that, then Try again, or remove this import and import it from the folder." : " Fix that, then Try again.";
            i.error = { code: "github", step: "check", message: (a.message ?? `NextServer can't read the GitHub repo ${repo}.`) + folder };
            emitImport(i);
            return;
          }
        }
        break;
      }
      case "site":
        importSite(i);
        break;
      case "database":
        if (!plan.database && plan.databaseAddress && i.choices.emptyDatabase) {
          const now = new Date().toISOString();
          databases.set(i.site, { name: dbNameFor(i.site), role: dbNameFor(i.site), envKey: plan.databaseAddress.form === "url" ? plan.databaseAddress.setting : "DATABASE_URL", sizeBytes: 7_340_032, connections: 0, measuredAt: now, createdAt: now });
          emitDb(i.site);
          step.message = `Set up an empty database. The data at ${plan.databaseAddress.address} was not copied.`;
          break;
        }
        if (!plan.database || i.choices.withoutDatabase) {
          step.status = "skipped";
          step.message = plan.database
            ? "Imported without the database, as chosen."
            : plan.databaseAddress
              ? `${plan.databaseAddress.setting} keeps the address ${plan.databaseAddress.address}, as chosen.`
              : "The site uses no PostgreSQL database.";
          emitImport(i);
          continue;
        }
        if (i.site.includes("stuck") && !failedOnce.has(i.id)) {
          failedOnce.add(i.id);
          step.status = "failed";
          i.state = "import_failed";
          i.error = { code: "step_failed", step: "database", message: "The database copy stopped: pg_dump in recipes-db-1 exited with code 1 (server closed the connection unexpectedly)." };
          emitImport(i);
          return;
        }
        {
          const now = new Date().toISOString();
          databases.set(i.site, { name: dbNameFor(i.site), role: dbNameFor(i.site), envKey: plan.database.setting === "DATABASE_URL" ? "DATABASE_URL" : "DATABASE_URL", sizeBytes: plan.database.sizeBytes > 0 ? plan.database.sizeBytes : 9_175_040, connections: 0, measuredAt: now, createdAt: now });
          emitDb(i.site);
        }
        break;
      case "redis":
        if (!plan.redis) {
          step.status = "skipped";
          step.message = "The site doesn't use Redis.";
          emitImport(i);
          continue;
        }
        {
          const site = db.sites.get(i.site);
          if (site) void turnRedisOn(site);
        }
        break;
      case "volumes": {
        const chosen = (plan.volumes ?? []).filter((v) => i.choices.volumes[v.name] ?? v.copy);
        if (!chosen.length) {
          step.status = "skipped";
          step.message = "No files were chosen to copy.";
          emitImport(i);
          continue;
        }
        if (plan.project === "recipes") {
          i.skipped = ["recipes_uploads: tmp/worker.sock"];
          step.message = "1 entry was left out: it isn't a file or folder.";
        }
        break;
      }
      case "deploy": {
        const site = db.sites.get(i.site);
        if (!site) break;
        // Try again after a deploy that failed after its build resumes it.
        const prev = step.deployId ? db.deploys.get(site.name)?.find((x) => x.id === step.deployId) : undefined;
        const d = queueDeploy(site, prev?.retry?.resumeStep ? "retry" : "import");
        d.importId = i.id;
        if (prev?.retry?.resumeStep) resumeFrom(d, prev);
        markRetry(site);
        step.deployId = d.id;
        emitSite(site);
        emitDeploy(d);
        emitImport(i);
        while (d.status === "queued" || d.status === "running") {
          await wait(500);
          if (!importsDb.includes(i)) return;
        }
        if (d.status !== "succeeded") {
          step.status = "failed";
          i.state = "import_failed";
          i.error = { code: "deploy_failed", step: "deploy", message: d.error?.message ?? "The import's deploy failed. Its log has the details." };
          emitImport(i);
          return;
        }
        break;
      }
    }
    step.status = "done";
  }
  i.step = null;
  i.state = "imported";
  i.error = null;
  emitImport(i);
}

const portBusyOnce = new Set<string>();

function hintFor(host: string) {
  return `Point ${host} at this PC: change its DNS record or reverse proxy so it reaches NextServer's sites port (${db.settings.proxyPort}), or make it public on the site's Internet tab.`;
}

/** Names that fail the reach check (a name containing "elsewhere" always does). Check again clears the others. */
const failingNames = new Set<string>();

function mockNameCheck(host: string): ImportNameCheck {
  const at = new Date().toISOString();
  if (host.includes("elsewhere") || failingNames.has(host))
    return { hostname: host, ok: false, code: "other_server", message: "This name reaches a different server, not NextServer.", details: "HTTP 502, Cloudflare error 502, Ray ID 8a1b2c3d4e5f6789-AMS", checkedAt: at };
  return { hostname: host, ok: true, code: null, message: null, details: null, checkedAt: at };
}

async function runSwitchOver(i: Import) {
  const plan = i.plan!;
  if (!i.switch) i.switch = { containers: [], domains: [], dns: [], hints: [] };
  const sw = i.switch;
  for (const step of i.steps) {
    if (step.status === "done" || step.status === "skipped") continue;
    i.step = step.name;
    step.status = "running";
    emitImport(i);
    await wait(step.name === "port" ? 2500 : step.name === "database" ? 1500 : 700);
    if (!importsDb.includes(i)) return;
    const site = db.sites.get(i.site);
    const stopRoles = (roles: string[]) => {
      for (const c of (plan.stop ?? []).filter((x) => roles.includes(x.role))) {
        if (!sw.containers.some((x) => x.id === c.containerId))
          sw.containers.push({ id: c.containerId, name: c.container, role: c.role, restartPolicy: c.restartPolicy, wasRunning: c.state === "running", stopped: false, policyChanged: false, ports: c.role === "web" ? [80] : [] });
        setContainer(c.containerId, { state: "exited", status: "Exited (0) just now" });
        const rec = sw.containers.find((x) => x.id === c.containerId)!;
        rec.stopped = true;
      }
    };
    switch (step.name) {
      case "stop_app":
        stopRoles(["web", "background"]);
        break;
      case "database":
        if (!plan.database || i.choices.withoutDatabase) {
          step.status = "skipped";
          step.message = "There's no database to copy.";
          emitImport(i);
          continue;
        }
        break;
      case "volumes":
        if (!(plan.volumes ?? []).some((v) => i.choices.volumes[v.name] ?? v.copy)) {
          step.status = "skipped";
          step.message = "No files were chosen to copy.";
          emitImport(i);
          continue;
        }
        i.previous = [`C:\\NextServer\\sites\\${i.site}\\import-previous-${new Date().toISOString().slice(0, 19).replace(/[-:T]/g, "")}`];
        break;
      case "stop_data":
        stopRoles(["database", "redis"]);
        break;
      case "restart_policy":
        for (const c of sw.containers) {
          setContainer(c.id, { restartPolicy: "no" });
          c.policyChanged = true;
        }
        break;
      case "port":
        if (!(plan.web?.ports ?? []).some((p) => p.includes(":80->"))) {
          step.status = "skipped";
          step.message = "The Docker site didn't use the sites port.";
          emitImport(i);
          continue;
        }
        if (!portBusyOnce.has(i.id)) {
          portBusyOnce.add(i.id);
          step.status = "failed";
          i.state = "port_busy";
          i.error = { code: "port_busy", step: "port", message: `Docker Desktop is still holding port ${db.settings.proxyPort} 30 seconds after its containers stopped. Try again in a moment, or Switch back.` };
          emitImport(i);
          return;
        }
        break;
      case "domains": {
        sw.hints = [];
        sw.domains = [];
        for (const d of i.choices.domains ?? []) {
          if (site && ![...db.sites.values()].some((s) => s !== site && s.domains.includes(d))) {
            if (!site.domains.includes(d)) site.domains.push(d);
            sw.domains.push(d);
          }
          const zone = zoneOf(d);
          const cover = zone && !d.startsWith("notes") && !cf.records.some((r) => r.hostname === d) ? coveredBy(d, zone) : null;
          if (zone && d.startsWith("notes")) {
            if (!(sw.dns ?? []).some((x) => x.hostname === d)) (sw.dns ??= []).push({ hostname: d, originalTarget: "5b1f6c2e-old-tunnel.cfargotunnel.com", repointed: true, restored: false, wildcard: null });
          } else if (zone && cover?.wildcard && site) {
            // Only a wildcard covers it (SPEC section 19): NextServer's own record.
            if (!(sw.dns ?? []).some((x) => x.hostname === d)) (sw.dns ??= []).push({ hostname: d, originalTarget: cover.content, repointed: true, restored: false, wildcard: cover.name });
            cf.records = [...cf.records, { hostname: d, site: site.name, domain: zone }];
            hostInfo.set(d, { state: "public", createdAt: new Date().toISOString(), checkedAt: new Date().toISOString(), error: null, existing: null, confirm: null });
            emitCf();
          } else sw.hints.push(hintFor(d));
        }
        if (site) emitSite(site);
        break;
      }
      case "reach": {
        const names = (i.choices.domains ?? []).filter((d) => zoneOf(d));
        if (names.length === 0) {
          step.status = "skipped";
          step.message = "No domain is under a domain connected to Cloudflare.";
          emitImport(i);
          continue;
        }
        sw.checks = names.map(mockNameCheck);
        sw.warning = sw.checks.some((c) => !c.ok);
        step.message = sw.checks.filter((c) => !c.ok).map((c) => `${c.hostname} doesn't reach NextServer: ${c.message}`).join(" ") || null;
        break;
      }
    }
    step.status = "done";
  }
  i.step = null;
  i.state = "switched";
  i.error = null;
  emitImport(i);
}

async function runSwitchBack(i: Import) {
  const sw = i.switch;
  for (const step of i.steps) {
    if (step.status === "done" || step.status === "skipped") continue;
    i.step = step.name;
    step.status = "running";
    emitImport(i);
    await wait(900);
    if (!importsDb.includes(i)) return;
    const site = db.sites.get(i.site);
    switch (step.name) {
      case "domains":
        if (site && sw) {
          site.domains = site.domains.filter((d) => !(sw.domains ?? []).includes(d));
          emitSite(site);
        }
        break;
      case "restart_policy":
        for (const c of sw?.containers ?? []) setContainer(c.id, { restartPolicy: c.restartPolicy });
        break;
      case "start":
        for (const c of sw?.containers ?? []) if (c.wasRunning) setContainer(c.id, { state: "running", status: "Up 1 second" });
        break;
    }
    step.status = "done";
  }
  i.step = null;
  i.state = "imported";
  i.error = null;
  i.switch = null;
  emitImport(i);
}

function newImport(project: string, plan: Plan, choices: Import["choices"]): Import {
  const now = new Date().toISOString();
  return {
    id: String(++importSeq),
    project,
    site: choices.name,
    state: "importing",
    step: "check",
    steps: stepsOf(IMPORT_STEPS),
    error: null,
    plan,
    choices,
    switch: null,
    skipped: [],
    previous: [],
    actions: [],
    createdAt: now,
    updatedAt: now,
  };
}

/** ?imp=…: the site "notes", imported from Docker, in that state. */
function seedDocker() {
  if (mode === "setup" || mode === "empty" || impScenario === "none") return;
  const plan = decoratePlan(dockerPlanFor("notes"));
  const i = newImport("notes", plan, { name: "notes", source: "folder", repo: null, branch: null, volumes: {}, withoutDatabase: false, domains: ["notes.example.com"] });
  i.createdAt = ago(2 * HOUR);
  const done = (names: string[]) => names.map((n) => ({ name: n, label: STEP_LABELS[n] ?? n, status: "done", message: null }) as ImportStep);
  const site = importSite(i);
  const now = new Date().toISOString();
  databases.set("notes", { name: "notes", role: "notes", envKey: "DATABASE_URL", sizeBytes: 12_582_912, connections: 2, measuredAt: now, createdAt: i.createdAt });
  // A served first release.
  const rel: Release = { id: newId("rel"), number: 1, commit: null, createdAt: ago(2 * HOUR) };
  db.releases.set("notes", [rel]);
  Object.assign(site, { state: "running", serving: true, release: rel, process: { pid: 20480, port: 4033, startedAt: ago(2 * HOUR), memoryBytes: 151_000_000, cpuPercent: 0.6, restarts: 0 } });
  syncProcesses(site);
  const switchedInfo = (): Import["switch"] => ({
    containers: (plan.stop ?? []).map((c) => ({ id: c.containerId, name: c.container, role: c.role, restartPolicy: c.restartPolicy, wasRunning: true, stopped: true, policyChanged: true, ports: c.role === "web" ? [80] : [] })),
    domains: ["notes.example.com"],
    dns: [],
    hints: [hintFor("notes.example.com")],
  });
  const stopAll = () => {
    for (const c of plan.stop ?? []) setContainer(c.containerId, { state: "exited", status: "Exited (0) an hour ago", restartPolicy: "no" });
  };
  const sw = (failAt: string | null, runningAt: string | null) =>
    SWITCH_STEPS.map((n, k) => {
      const at = failAt ?? runningAt;
      const idx = at ? SWITCH_STEPS.indexOf(at) : SWITCH_STEPS.length;
      const status = k < idx ? "done" : k === idx ? (failAt ? "failed" : "running") : "pending";
      return { name: n, label: STEP_LABELS[n]!, status, message: n === "port" && status === "done" ? null : null } as ImportStep;
    });
  i.steps = done(IMPORT_STEPS);
  i.state = "imported";
  i.step = null;
  switch (impScenario) {
    case "importing":
      i.state = "importing";
      i.steps = IMPORT_STEPS.map((n, k) => ({ name: n, label: STEP_LABELS[n]!, status: k < 2 ? "done" : k === 2 ? "running" : "pending", message: null }));
      i.step = "database";
      Object.assign(site, { state: "stopped", serving: false, release: null, process: null });
      db.releases.set("notes", []);
      break;
    case "import_failed":
    case "changed":
    case "interrupted":
    case "release_failed":
    case "deploy_unreachable":
    case "deploy_failed": {
      const deployFailed = impScenario === "deploy_failed" || impScenario === "release_failed" || impScenario === "deploy_unreachable";
      const at = deployFailed ? "deploy" : impScenario === "changed" ? "check" : "volumes";
      const k0 = IMPORT_STEPS.indexOf(at);
      i.state = "import_failed";
      i.steps = IMPORT_STEPS.map((n, k) => ({ name: n, label: STEP_LABELS[n]!, status: k < k0 ? "done" : k === k0 ? "failed" : "pending", message: null }));
      i.step = at;
      i.error =
        impScenario === "changed"
          ? { code: "changed", step: "check", message: "The Docker site changed since it was reviewed: the container notes-web-1 was recreated. Remove this import and review it again." }
          : impScenario === "interrupted"
            ? { code: "interrupted", step: "volumes", message: 'NextServer stopped during the import, at the step "Copy the files". Nothing was retried on its own: choose Try again to go on.' }
            : impScenario === "deploy_failed"
              ? { code: "deploy_failed", step: "deploy", message: "The build failed: Type error in app/page.tsx. The deploy's log has the details." }
              : impScenario === "release_failed"
                ? { code: "deploy_failed", step: "deploy", message: "Deploy #1 failed: The release command failed. Its log has the details." }
              : impScenario === "deploy_unreachable"
                ? { code: "deploy_failed", step: "deploy", message: "Deploy #1 failed: The app exited with code 1 before it answered. The app could not reach its database at 100.10.0.248:5432, the address in this site's DATABASE_URL setting. Nothing answered there." }
              : { code: "step_failed", step: "volumes", message: "Copying the volume notes_attachments stopped: the disk is full." };
      if (impScenario === "changed") databases.delete("notes");
      Object.assign(site, { state: "stopped", serving: false, release: null, process: null });
      db.releases.set("notes", []);
      if (deployFailed) {
        const d = queueDeploy(site, "import");
        d.importId = i.id;
        db.queue = db.queue.filter((x) => x !== d.id);
        d.status = "failed";
        if (impScenario === "deploy_unreachable") {
          // The case SPEC section 25 was written for: the app can't reach the database Docker used.
          const line = "Error: connect ECONNREFUSED 100.10.0.248:5432";
          const output = ["> notes@1.4.0 start", "> node build/server.js", "Connecting to Postgres…", line, "    at TCPConnectWrap.afterConnect [as oncomplete] (node:net:1611:16) {", "  errno: -4078,", "  code: 'ECONNREFUSED',", "  syscall: 'connect',", "  address: '100.10.0.248',", "  port: 5432", "}"];
          const message = "The app exited with code 1 before it answered. The app could not reach its database at 100.10.0.248:5432, the address in this site's DATABASE_URL setting. Nothing answered there.";
          d.error = {
            code: "health_failed",
            step: "health",
            message,
            output,
            unreachable: { kind: "database", product: "postgres", host: "100.10.0.248", port: 5432, setting: "DATABASE_URL", thisPc: false, reason: "refused", dockerOnly: false },
            suggestions: [
              suggestion({ code: "unreachable", line, message: "The app couldn't reach 100.10.0.248:5432 from DATABASE_URL.", action: "open_setting", setting: "DATABASE_URL", address: "100.10.0.248:5432", database: true }),
            ],
          };
          const h = d.steps.findIndex((s) => s.name === "health");
          d.steps = d.steps.map((s, k) => ({ ...s, status: k < h ? "succeeded" : k === h ? "failed" : "pending" }));
          d.retry = { resumeStep: "start" };
          db.deployLogs.set(d.id, [
            sys("Deploy #1 of notes (import)."),
            ...(["fetch", "install", "build"] as StepName[]).flatMap((n) => deployLines(site, n)),
            sys("Step start started."),
            sys("Started process 6120 on port 4091."),
            sys("Step health started."),
            sys("The new version exited with code 1 before it answered. The last lines it printed:"),
            ...output.map((t) => (t.startsWith(">") || t.startsWith("Connecting") ? out(t) : err(t))),
            sys("The app could not reach its database at 100.10.0.248:5432, the address in this site's DATABASE_URL setting. Nothing answered there."),
            sys("Deploy failed: The app exited with code 1 before it answered."),
          ]);
        } else if (impScenario === "release_failed") {
          // Failed at the release command after its build: Try again resumes there.
          d.error = { code: "release_failed", step: "release", message: "The release command failed.", output: [] };
          const at = d.steps.findIndex((s) => s.name === "release");
          d.steps = d.steps.map((s, k) => ({ ...s, status: k < at ? "succeeded" : k === at ? "failed" : "pending" }));
          d.retry = { resumeStep: "release" };
        } else {
          d.error = { code: "build_failed", step: "build", message: "The build failed: Type error in app/page.tsx." } as Deploy["error"];
          d.steps = d.steps.map((s, k) => ({ ...s, status: k === 0 || k === 1 ? "succeeded" : k === 2 ? "failed" : "pending" }));
        }
        d.startedAt = ago(30 * MIN);
        d.finishedAt = ago(29 * MIN);
        site.activeDeploy = null;
        site.lastDeploy = summary(d);
        site.state = "stopped";
        i.steps.find((s) => s.name === "deploy")!.deployId = d.id;
      }
      break;
    }
    case "switching":
      i.state = "switching";
      i.steps = sw(null, "database");
      i.step = "database";
      i.switch = { ...switchedInfo()!, domains: [], hints: [] };
      for (const c of plan.stop ?? []) if (c.role === "web") setContainer(c.containerId, { state: "exited", status: "Exited (0) just now" });
      break;
    case "port_busy":
      i.state = "port_busy";
      i.steps = sw("port", null);
      i.step = "port";
      i.error = { code: "port_busy", step: "port", message: "Docker Desktop is still holding port 80 30 seconds after its containers stopped. Try again in a moment, or Switch back." };
      i.switch = { ...switchedInfo()!, domains: [], hints: [] };
      portBusyOnce.add(i.id);
      stopAll();
      break;
    case "switch_failed":
      i.state = "switch_failed";
      i.steps = sw("database", null);
      i.step = "database";
      i.error = { code: "step_failed", step: "database", message: "The second database copy stopped: notes-db-1 isn't running." };
      i.switch = { ...switchedInfo()!, domains: [], hints: [] };
      break;
    case "switched":
    case "switched_warning": {
      // switched: notes.example.com moved from another tunnel and reached
      // NextServer. switched_warning: only the wildcard *.example.com
      // covered it, NextServer created its record, and the check found
      // another server answering (SPEC section 19).
      i.state = "switched";
      i.steps = sw(null, null);
      i.switch = switchedInfo();
      site.domains = ["notes.example.com"];
      const zone = zoneOf("notes.example.com");
      if (zone) {
        const warn = impScenario === "switched_warning";
        if (warn) failingNames.add("notes.example.com");
        i.switch!.hints = [];
        i.switch!.dns = [
          warn
            ? { hostname: "notes.example.com", originalTarget: `${ARO_ID}.cfargotunnel.com`, repointed: true, restored: false, wildcard: "*.example.com" }
            : { hostname: "notes.example.com", originalTarget: "5b1f6c2e-old-tunnel.cfargotunnel.com", repointed: true, restored: false, wildcard: null },
        ];
        i.switch!.checks = [mockNameCheck("notes.example.com")];
        i.switch!.warning = warn;
        const reach = i.steps.find((s) => s.name === "reach");
        if (reach && warn) reach.message = "notes.example.com doesn't reach NextServer: This name reaches a different server, not NextServer.";
        if (!cf.records.some((r) => r.hostname === "notes.example.com")) cf.records = [...cf.records, { hostname: "notes.example.com", site: "notes", domain: zone }];
      }
      stopAll();
      break;
    }
    case "switching_back":
      i.state = "switching_back";
      i.steps = BACK_STEPS.map((n, k) => ({ name: n, label: STEP_LABELS[n]!, status: k === 0 ? "done" : k === 1 ? "running" : "pending", message: null }));
      i.step = "restart_policy";
      i.switch = switchedInfo();
      stopAll();
      break;
    case "switch_back_failed":
      i.state = "switch_back_failed";
      i.steps = BACK_STEPS.map((n, k) => ({ name: n, label: STEP_LABELS[n]!, status: k < 2 ? "done" : "failed", message: null }));
      i.step = "start";
      i.error = { code: "step_failed", step: "start", message: "The Docker container notes-web-1 needs port 80, which NextServer's sites now use. Change NextServer's sites port in Settings, then try again." };
      i.switch = switchedInfo();
      stopAll();
      break;
  }
  i.actions = importActions(i);
  importsDb.push(i);
  site.import = importSummaryOf(i);
  syncProcesses(site);
  // A job that was running when the page loaded carries on.
  if (i.state === "importing") void runImportJob(i);
  if (i.state === "switching") void runSwitchOver(i);
  if (i.state === "switching_back") void runSwitchBack(i);
}

const needDocker = () => {
  if (dkScenario !== "running" && dkScenario !== "empty") fail(502, "docker_error", dockerStatus().message ?? "Docker can't be reached.");
};

route("GET", "/api/docker", async () => {
  await wait(400);
  return dockerStatus();
});
route("POST", "/api/docker/plan", async (_m, b) => {
  const project = typeof b?.project === "string" ? b.project : "";
  if (!project) fail(400, "invalid_input", "Choose a project.", { project: "Choose a project." });
  needDocker();
  if (!dockerProjects[project] || dkScenario === "empty") fail(404, "not_found", "Docker has no containers of that project (any more).");
  await wait(1500);
  const plan = decoratePlan(dockerPlanFor(project));
  const existing = importsDb.find((x) => x.project === project && x.kind !== "iis");
  const github = plan.source.kind === "github" && plan.source.repo ? githubAccessFor(plan.source.repo, plan.source.branch ?? null, plan.source.commit ?? null) : null;
  return { plan, nameTaken: db.sites.has(plan.name), import: existing ? importSummaryOf(existing) : null, github } satisfies DockerPlanResponse;
});
route("POST", "/api/docker/github", async (_m, b) => {
  const repo = typeof b?.repo === "string" ? b.repo.replace(/^https:\/\/github\.com\//, "") : "";
  if (!/^[A-Za-z0-9-]+\/[A-Za-z0-9._-]+$/.test(repo)) fail(400, "invalid_input", "Enter the repo as owner/name, like acme/shop.", { repo: "Enter the repo as owner/name, like acme/shop." });
  await wait(700);
  return githubAccessFor(repo, typeof b?.branch === "string" && b.branch ? b.branch : null, typeof b?.commit === "string" && b.commit ? b.commit : null, true);
});

route("GET", "/api/imports", () => ({ imports: importsDb }));

// The Docker container holding an imported site's database (docs/api.md 15.5).
const dockerDatabaseOf = (site: string) => {
  getSite(site);
  const i = importsDb.find((x) => x.site === site && x.kind !== "iis");
  if (!i?.plan) return fail(404, "not_found", "This site has no import from Docker, so there's no Docker database to copy.");
  needDocker();
  return { database: i.plan.database ?? null, address: i.plan.database ? null : (i.plan.databaseAddress ?? null) };
};
route("GET", "/api/sites/([^/]+)/docker-database", (m) => dockerDatabaseOf(decodeURIComponent(m[1]!)));
route("POST", "/api/sites/([^/]+)/docker-database/copy", async (m) => {
  const site = decodeURIComponent(m[1]!);
  const found = dockerDatabaseOf(site);
  const pgDb = found.database;
  if (!pgDb) return fail(409, "invalid_state", found.address?.message ?? "No Docker container on this PC holds this site's database.");
  if (pg.state !== "running") fail(409, "invalid_state", "The built-in database server isn't running. Turn it on in Settings, Database, then try again.");
  await wait(1500);
  const now = new Date().toISOString();
  databases.set(site, { name: dbNameFor(site), role: dbNameFor(site), envKey: "DATABASE_URL", sizeBytes: pgDb.sizeBytes > 0 ? pgDb.sizeBytes : 9_175_040, connections: 0, measuredAt: now, createdAt: now });
  emitDb(site);
  return found;
});
route("GET", "/api/imports/([^/]+)", (m) => findImport(m[1]!));
route("POST", "/api/imports", async (_m, b) => {
  if (b?.kind === "iis") {
    await wait(600);
    return startIISImport(b);
  }
  const project = String(b?.project ?? "");
  needDocker();
  if (!dockerProjects[project]) fail(404, "not_found", "Docker has no containers of that project (any more).");
  await wait(600);
  const plan = decoratePlan(dockerPlanFor(project));
  if (project === "wiki" && !wikiChanged) {
    wikiChanged = true;
    wikiRound++;
    fail(409, "docker_changed", "The Docker site changed since you reviewed it: the container wiki-web-1 was recreated. Review it again.");
  }
  if (b?.fingerprint !== plan.fingerprint) fail(409, "docker_changed", "The Docker site changed since you reviewed it. Review it again.");
  if (plan.verdict === "cannot_import") fail(409, "invalid_state", plan.reason);
  const cantRun = blockedBy(plan.requirements, b?.notNeeded);
  if (cantRun) fail(409, "invalid_state", cantRun);
  const existing = importsDb.find((x) => x.project === project && x.kind !== "iis");
  if (existing) fail(409, "invalid_state", `This Docker project is already being imported as the site ${existing.site}.`);
  const name = typeof b?.name === "string" ? b.name : "";
  if (!NAME_RE.test(name) || name.length > 40) fail(400, "invalid_input", "Check the highlighted fields.", { name: "Use lowercase letters, numbers and dashes." });
  if (db.sites.has(name) || importsDb.some((x) => x.site === name)) fail(409, "name_taken", "Another site already has this name.", { name: "Another site already has this name." });
  const fields: Record<string, string> = {};
  const hasFolder = !!plan.source.path && (plan.source.kind === "folder" || plan.source.from === "git_clone");
  let source: ImportSource = b?.source === "folder" ? "folder" : "github";
  if (b?.source && b.source !== "github" && b.source !== "folder") fields.source = "Choose GitHub or the folder as the source.";
  else if (plan.source.kind === "folder") {
    if (b?.source === "github") fields.source = "The build folder isn't a clone of a GitHub repo, so the site is imported from the folder.";
    source = "folder";
  } else if (plan.source.kind === "") {
    if (b?.source === "folder") fields.source = "NextServer can't read this site's build folder. Choose its GitHub repo.";
    source = "github";
  } else if (b?.source === "folder" && !hasFolder) fields.source = "The site is built from a GitHub link, so there's no folder on this PC to import from.";
  else if (!b?.source && hasFolder) {
    const a = githubAccessFor(plan.source.repo!, plan.source.branch ?? null, null);
    if (!a.canDeploy) fields.source = `${a.message ?? "NextServer can't read the GitHub repo."} Choose to import from GitHub or from the folder.`;
  }
  const repo = typeof b?.repo === "string" ? b.repo.replace(/^https:\/\/github\.com\//, "") : null;
  if ((plan.missing ?? []).includes("repo") && !repo) fields.repo = "Choose the GitHub repo this site is built from.";
  if ((plan.missing ?? []).includes("branch") && !b?.branch && source === "github") fields.branch = "Choose the branch to deploy.";
  // The clone's branch may be gone from GitHub: GitHub needs another one; the
  // folder's suggested link takes the repo's default branch.
  let branchChoice: string | null = typeof b?.branch === "string" && b.branch ? b.branch : null;
  if (plan.source.kind === "github" && plan.source.branch && !branchChoice && !fields.source) {
    const a = githubAccessFor(plan.source.repo!, plan.source.branch, null);
    if (a.state === "branch_missing") {
      if (source === "github") fields.branch = `${a.message} ${b?.source ? "Choose another branch." : "Choose another branch, or import from the folder."}`;
      else branchChoice = a.defaultBranch ?? null;
    }
  }
  if (plan.database?.verdict === "check_failed" && b?.withoutDatabase !== true) fields.withoutDatabase = plan.database.reason ?? "The database can't be checked.";
  const domains: string[] = Array.isArray(b?.domains) ? b.domains : (plan.domains ?? []).map((d) => d.host);
  domains.forEach((d, k) => {
    if (!DOMAIN_RE.test(d)) fields[`domains.${k}`] = `“${d}” isn't a domain.`;
    for (const s of db.sites.values()) if (s.domains.includes(d)) fail(409, "domain_taken", `${d} is already used by ${s.name}.`, { [`domains.${k}`]: `Already used by ${s.name}.` });
  });
  for (const k of Object.keys(b?.volumes ?? {})) if (!(plan.volumes ?? []).some((v) => v.name === k)) fields[`volumes.${k}`] = "There's no such volume.";
  if (Object.keys(fields).length) fail(400, "invalid_input", "Check the highlighted fields.", fields);
  if (plan.database?.verdict === "ok" && pg.state !== "running") fail(409, "invalid_state", "Turn on NextServer's built-in database first: the import copies the site's database into it.");
  const emptyDatabase = b?.emptyDatabase === true && !plan.database && !!plan.databaseAddress;
  if (b?.emptyDatabase === true && !emptyDatabase) fail(400, "invalid_input", "Check the highlighted fields.", { emptyDatabase: "This Docker site's database is copied; there's no address to replace." });
  if (emptyDatabase && pg.state !== "running") fail(409, "invalid_state", "Turn on the built-in database server (Settings, Database) first, or keep the address.");
  const i = newImport(project, plan, {
    name,
    source,
    repo: (plan.missing ?? []).includes("repo") ? repo : null,
    branch: (plan.missing ?? []).includes("branch") || (plan.missing ?? []).includes("repo") || plan.source.kind === "github" ? branchChoice : null,
    volumes: { ...(b?.volumes ?? {}) },
    withoutDatabase: b?.withoutDatabase === true,
    emptyDatabase,
    domains,
  });
  importsDb.push(i);
  i.actions = importActions(i);
  emit("/api/events", "import", i);
  void runImportJob(i);
  return { status: 202, body: i };
});


// ---- Import from IIS (docs/api.md 15a) -------------------------------------
//
// ?iis=none: IIS isn't installed. Otherwise IIS has Portal (a Next.js app
// behind ARR, run by PM2, HTTPS on 10.0.0.5 with a store certificate; port
// 443 is shared with Default Web Site), Handbook (a static folder on a
// binding with no host name), Intranet (classic ASP.NET: can't be imported)
// and Default Web Site. Switch over of Portal waits once for port 443 while
// Default Web Site holds it; Try again goes on.

const iisScenario = new URLSearchParams(location.search).get("iis") ?? "ok";
const IIS_IMPORT_STEPS = ["check_iis", "site", "deploy"];
const IIS_SWITCH_STEPS = ["check_iis", "stop_pm2", "stop_iis", "ports", "domains", "reach"];
const IIS_BACK_STEPS = ["domains", "https", "start_iis", "start_pm2"];
Object.assign(STEP_LABELS, {
  check_iis: "Check the IIS site",
  stop_pm2: "Stop the PM2 app",
  stop_iis: "Stop the IIS site",
  ports: "Wait for the ports",
  https: "Give the HTTPS port back",
  start_iis: "Start the IIS site",
  start_pm2: "Start the PM2 app",
});

const svcWeb: PM2Home = { path: "C:\\Users\\svc-web\\.pm2", user: "svc-web", profile: "C:\\Users\\svc-web" };
const svcWebPM2: PM2Command = { path: "C:\\Users\\svc-web\\AppData\\Roaming\\npm\\pm2.cmd", how: "the npm global folder of svc-web (C:\\Users\\svc-web\\AppData\\Roaming\\npm)" };
const iisSiteState: Record<string, "Started" | "Stopped"> = { Portal: "Started", Handbook: "Started", Intranet: "Started", "Default Web Site": "Started" };

const iisPlan = (p: Partial<IISPlan> & Pick<IISPlan, "site" | "siteId" | "name" | "kind" | "physicalPath">): IISPlan => ({
  serverAutoStart: true,
  bindings: [],
  domains: [],
  anyName: [],
  settings: [],
  envFiles: [],
  certificates: [],
  ports: [],
  conflicts: [],
  attention: [],
  fingerprint: `v1:iis-${p.siteId}`,
  ...p,
});

function iisPlans(): IISPlan[] {
  const expires = new Date(Date.now() + 200 * DAY).toISOString();
  return [
    iisPlan({
      site: "Portal",
      siteId: 2,
      name: "portal",
      kind: "node",
      physicalPath: "D:\\sites\\portal-proxy",
      bindings: [
        { protocol: "https", ip: "10.0.0.5", port: 443, host: "portal.contoso.com", sni: true, thumbprint: "3A5F0C1D2E3F4A5B6C7D8E9F0A1B2C3D4E5F6A7B", store: "My" },
        { protocol: "https", ip: "10.0.0.5", port: 443, host: "www.portal.contoso.com", sni: true, thumbprint: "3A5F0C1D2E3F4A5B6C7D8E9F0A1B2C3D4E5F6A7B", store: "My" },
        { protocol: "http", ip: "10.0.0.5", port: 80, host: "portal.contoso.com" },
      ],
      domains: ["portal.contoso.com", "www.portal.contoso.com"],
      upstream: { rule: "ReverseProxyInboundRule1", url: "http://localhost:3000/{R:1}", host: "localhost", port: 3000, local: true },
      pm2: {
        name: "portal",
        id: 0,
        home: svcWeb,
        cwd: "D:\\apps\\portal",
        script: "D:\\apps\\portal\\node_modules\\next\\dist\\bin\\next",
        command: "node D:\\apps\\portal\\node_modules\\next\\dist\\bin\\next start",
        status: "online",
        matchedBy: "env",
        pm2: svcWebPM2,
      },
      source: { path: "D:\\apps\\portal", repo: "contoso/portal", branch: "main", commit: "9f8e7d6c5b4a39281706f5e4d3c2b1a098765432" },
      detect: { type: "nextjs", packageManager: "pnpm", nodeVersion: "22", installCommand: "pnpm install --frozen-lockfile", buildCommand: "pnpm run build", startCommand: "next start", problems: [] },
      settings: [
        { name: "APPDATA", decision: "dropped", reason: "windows" },
        { name: "AUTH_SECRET", decision: "kept", secret: true },
        { name: "DATABASE_URL", decision: "kept" },
        { name: "NEXT_PUBLIC_SITE_URL", decision: "kept" },
        { name: "NODE_ENV", decision: "dropped", reason: "nextserver" },
        { name: "PM2_HOME", decision: "dropped", reason: "pm2" },
        { name: "PORT", decision: "dropped", reason: "port" },
        { name: "SMTP_PASSWORD", decision: "kept", secret: true },
        { name: "TZ", decision: "dropped", reason: "machine" },
        { name: "USERPROFILE", decision: "dropped", reason: "windows" },
      ],
      envFiles: [{ file: ".env.production", names: 4 }],
      https: { port: 443, address: "10.0.0.5" },
      certificates: [
        { hostname: "portal.contoso.com", thumbprint: "3A5F0C1D2E3F4A5B6C7D8E9F0A1B2C3D4E5F6A7B", store: "My", subject: "CN=portal.contoso.com, O=Contoso", issuer: "CN=Contoso Issuing CA 01, DC=contoso, DC=local", notAfter: expires, names: ["portal.contoso.com", "www.portal.contoso.com"], found: true },
        { hostname: "www.portal.contoso.com", thumbprint: "3A5F0C1D2E3F4A5B6C7D8E9F0A1B2C3D4E5F6A7B", store: "My", subject: "CN=portal.contoso.com, O=Contoso", issuer: "CN=Contoso Issuing CA 01, DC=contoso, DC=local", notAfter: expires, names: ["portal.contoso.com", "www.portal.contoso.com"], found: true },
      ],
      ports: [{ protocol: "https", port: 443, address: "10.0.0.5" }, { protocol: "http", port: 80 }],
      conflicts: [
        { site: "Default Web Site", port: 443, address: "10.0.0.5", bindings: ["https *:443:"] },
        { site: "Default Web Site", port: 80, bindings: ["http *:80:"] },
      ],
      attention: [{ kind: "application", message: "The application /legacy isn't imported: only the site's root is." }],
      fingerprint: "v1:iis-portal",
    }),
    iisPlan({
      site: "Handbook",
      siteId: 3,
      name: "handbook",
      kind: "static",
      physicalPath: "D:\\sites\\handbook",
      bindings: [{ protocol: "https", ip: "10.0.0.6", port: 8443, thumbprint: "7C2B9E4410AF3D5C6B7A8F9E0D1C2B3A4F5E6D7C", store: "My" }],
      anyName: ["Answers any name on port 8443 at 10.0.0.6."],
      source: { path: "D:\\sites\\handbook" },
      detect: { type: "static", outputDir: ".", problems: [] },
      https: { port: 8443, address: "10.0.0.6" },
      certificates: [{ thumbprint: "7C2B9E4410AF3D5C6B7A8F9E0D1C2B3A4F5E6D7C", store: "My", subject: "CN=*.contoso.com", issuer: "CN=Contoso Issuing CA 01, DC=contoso, DC=local", notAfter: expires, names: ["*.contoso.com"], found: true }],
      ports: [{ protocol: "https", port: 8443, address: "10.0.0.6" }],
    }),
    iisPlan({
      site: "Intranet",
      siteId: 4,
      name: "intranet",
      kind: "unsupported",
      reason: "It's a classic ASP.NET app, which NextServer doesn't run.",
      physicalPath: "D:\\sites\\intranet",
      bindings: [{ protocol: "http", ip: "10.0.0.7", port: 80, host: "intranet.contoso.local" }],
      domains: ["intranet.contoso.local"],
    }),
    iisPlan({
      site: "Default Web Site",
      siteId: 1,
      name: "default-web-site",
      kind: "static",
      physicalPath: "C:\\inetpub\\wwwroot",
      bindings: [
        { protocol: "http", port: 80 },
        { protocol: "https", port: 443, thumbprint: "99887766554433221100FFEEDDCCBBAA99887766", store: "My" },
      ],
      anyName: ["Answers any name on port 80.", "Answers any name on port 443."],
      source: { path: "C:\\inetpub\\wwwroot" },
      detect: { type: "static", outputDir: ".", problems: [] },
      https: { port: 443 },
      certificates: [{ thumbprint: "99887766554433221100FFEEDDCCBBAA99887766", store: "My", found: false, problem: "The certificate isn't in Local Computer, Personal." }],
      ports: [{ protocol: "https", port: 443 }, { protocol: "http", port: 80 }],
      conflicts: [
        { site: "Portal", port: 443, bindings: ["https 10.0.0.5:443:portal.contoso.com", "https 10.0.0.5:443:www.portal.contoso.com"] },
        { site: "Portal", port: 80, bindings: ["http 10.0.0.5:80:portal.contoso.com"] },
      ],
      attention: [{ kind: "certificate", message: "HTTPS for port 443: The certificate isn't in Local Computer, Personal." }],
    }),
  ];
}

const iisImportOf = (site: string) => importsDb.find((x) => x.kind === "iis" && x.project.toLowerCase() === site.toLowerCase());

function iisSiteOf(p: IISPlan): IISSite {
  const imp = iisImportOf(p.site);
  const conflicts = p.conflicts.map((c) => ({ ...c, importing: !!iisImportOf(c.site) }));
  return { plan: { ...p, conflicts }, nameTaken: db.sites.has(p.name), import: imp ? importSummaryOf(imp) : null };
}

const iisStopsOf = (p: IISPlan | null | undefined) => [
  ...(p?.pm2 ? [`PM2 app ${p.pm2.name} (${p.pm2.home.user ? `PM2 of ${p.pm2.home.user}` : "PM2"})`] : []),
  `IIS site ${p?.site ?? "?"}`,
];

route("GET", "/api/iis", async (): Promise<IISStatus> => {
  await wait(700);
  if (iisScenario === "none") return { state: "not_installed", message: "IIS isn't installed on this server.", sites: [], pm2: [], problems: [] };
  return { state: "ok", message: null, sites: iisPlans().map(decorateIISPlan).map(iisSiteOf), pm2: [{ ...svcWeb, apps: ["portal", "portal-worker"], command: svcWebPM2 }], problems: [] };
});
route("POST", "/api/iis/plan", async (_m, b) => {
  const site = typeof b?.site === "string" ? b.site : "";
  if (!site) fail(400, "invalid_input", "Choose an IIS site.", { site: "Choose an IIS site." });
  if (iisScenario === "none") fail(409, "invalid_state", "IIS isn't installed on this server.");
  await wait(900);
  const p = iisPlans().map(decorateIISPlan).find((x) => x.site.toLowerCase() === site.toLowerCase());
  if (!p) return fail(404, "not_found", "IIS has no site of that name (any more).");
  return iisSiteOf(p);
});

function startIISImport(b: any) {
  const p = iisPlans().map(decorateIISPlan).find((x) => x.site.toLowerCase() === String(b?.site ?? "").toLowerCase());
  if (!p) return fail(404, "not_found", "IIS has no site of that name (any more).");
  if (b?.fingerprint !== p.fingerprint) fail(409, "iis_changed", "The IIS site or its PM2 app changed since you reviewed it. Review it again.");
  if (p.kind === "unsupported") fail(409, "invalid_state", p.reason ?? "This IIS site can't be imported.");
  const existing = iisImportOf(p.site);
  if (existing) fail(409, "invalid_state", `This IIS site is already being imported as the site ${existing.site}.`);
  const name = typeof b?.name === "string" ? b.name : "";
  if (!NAME_RE.test(name) || name.length > 40) fail(400, "invalid_input", "Check the highlighted fields.", { name: "Use lowercase letters, numbers and dashes." });
  if (db.sites.has(name) || importsDb.some((x) => x.site === name)) fail(409, "name_taken", "Another site already has this name.", { name: "Another site already has this name." });
  const domains: string[] = Array.isArray(b?.domains) ? b.domains : p.domains;
  const fields: Record<string, string> = {};
  domains.forEach((d, k) => {
    if (!DOMAIN_RE.test(d)) fields[`domains.${k}`] = `“${d}” isn't a domain.`;
    for (const s of db.sites.values()) if (s.domains.includes(d)) fail(409, "domain_taken", `${d} is already used by ${s.name}.`, { [`domains.${k}`]: `Already used by ${s.name}.` });
  });
  if (Object.keys(fields).length) fail(400, "invalid_input", "Check the highlighted fields.", fields);
  const now = new Date().toISOString();
  const i: Import = {
    id: String(++importSeq),
    kind: "iis",
    project: p.site,
    site: name,
    state: "importing",
    step: "check_iis",
    steps: stepsOf(IIS_IMPORT_STEPS),
    error: null,
    plan: null,
    iis: p,
    choices: { name, source: "folder", repo: null, branch: null, volumes: {}, withoutDatabase: false, domains, importEnvFiles: b?.importEnvFiles === true && p.envFiles.length > 0 },
    switch: null,
    skipped: [],
    previous: [],
    actions: [],
    createdAt: now,
    updatedAt: now,
  };
  importsDb.push(i);
  i.actions = importActions(i);
  emit("/api/events", "import", i);
  void runIISImport(i);
  return { status: 202, body: i };
}

/** The Docker-plan view of an IIS plan that importSite needs. */
function iisAsPlan(p: IISPlan): Plan {
  return {
    project: p.site,
    detect: p.detect ? { ...p.detect, type: p.detect.type ?? "nextjs" } : null,
    source: { kind: p.source?.repo ? "github" : "folder", path: p.source?.path ?? p.physicalPath, repo: p.source?.repo, branch: p.source?.branch },
    background: [],
    release: null,
    redis: null,
    settings: p.settings.filter((s) => s.decision === "kept").map((s) => ({ name: s.name, decision: "kept" })),
  } as unknown as Plan;
}

async function runIISImport(i: Import) {
  for (const step of i.steps) {
    if (step.status === "done" || step.status === "skipped") continue;
    i.step = step.name;
    step.status = "running";
    emitImport(i);
    await wait(800);
    if (!importsDb.includes(i)) return;
    if (step.name === "site") importSite(i, iisAsPlan(i.iis!));
    if (step.name === "deploy") {
      const site = db.sites.get(i.site);
      if (!site) break;
      const d = queueDeploy(site, "import");
      d.importId = i.id;
      step.deployId = d.id;
      emitSite(site);
      emitDeploy(d);
      emitImport(i);
      while (d.status === "queued" || d.status === "running") {
        await wait(500);
        if (!importsDb.includes(i)) return;
      }
      if (d.status !== "succeeded") {
        step.status = "failed";
        i.state = "import_failed";
        i.error = { code: "deploy_failed", step: "deploy", message: d.error?.message ?? "The import's deploy failed. Its log has the details." };
        emitImport(i);
        return;
      }
    }
    step.status = "done";
  }
  i.step = null;
  i.state = "imported";
  i.error = null;
  emitImport(i);
}

const iisPortBusyOnce = new Set<string>();

async function runIISSwitchOver(i: Import) {
  const p = i.iis!;
  i.switch ??= { containers: [], domains: [], dns: [], hints: [] };
  const sw = i.switch;
  sw.iis ??= { pm2: null, site: null, https: null, certificates: [] };
  const rec = sw.iis;
  for (const step of i.steps) {
    if (step.status === "done" || step.status === "skipped") continue;
    i.step = step.name;
    step.status = "running";
    emitImport(i);
    await wait(step.name === "ports" ? 2000 : 800);
    if (!importsDb.includes(i)) return;
    const site = db.sites.get(i.site);
    switch (step.name) {
      case "stop_pm2":
        if (!p.pm2) {
          step.status = "skipped";
          step.message = "The IIS site serves files; there's no PM2 app.";
          emitImport(i);
          continue;
        }
        rec.pm2 = { name: p.pm2.name, home: p.pm2.home.path, wasOnline: true, stopped: true };
        break;
      case "stop_iis":
        rec.site = { name: p.site, serverAutoStart: p.serverAutoStart, state: iisSiteState[p.site] ?? "Started", autoStartChanged: p.serverAutoStart, stopped: true };
        iisSiteState[p.site] = "Stopped";
        break;
      case "ports": {
        const holder = p.conflicts.find((c) => c.port === p.https?.port && !iisImportOf(c.site) && iisSiteState[c.site] !== "Stopped");
        if (holder && !iisPortBusyOnce.has(i.id)) {
          iisPortBusyOnce.add(i.id);
          step.status = "failed";
          i.state = "port_busy";
          i.error = {
            code: "port_busy",
            step: "ports",
            message: `Port ${p.https!.port} is used by IIS site ${holder.site}. Remove its HTTPS binding in IIS Manager, or give NextServer its own IP address. The IIS site stopped 30 seconds ago. Try again, or Switch back.`,
          };
          emitImport(i);
          return;
        }
        if (p.https) rec.https = { wasEnabled: false, port: 443, address: null, changed: true };
        break;
      }
      case "domains":
        sw.domains = [];
        for (const d of i.choices.domains ?? []) {
          if (site && !site.domains.includes(d)) site.domains.push(d);
          sw.domains.push(d);
          if (p.https && p.certificates.some((c) => c.found && (c.hostname === d || !c.hostname))) rec.certificates = [...(rec.certificates ?? []), d];
        }
        if (site) emitSite(site);
        break;
      case "reach": {
        const names = i.choices.domains ?? [];
        if (names.length === 0) {
          step.status = "skipped";
          step.message = "The site has no domains yet.";
          emitImport(i);
          continue;
        }
        sw.checks = names.map(mockNameCheck);
        sw.warning = sw.checks.some((c) => !c.ok);
        step.message = sw.checks.filter((c) => !c.ok).map((c) => `${c.hostname} doesn't reach NextServer: ${c.message}`).join(" ") || null;
        break;
      }
    }
    step.status = "done";
  }
  i.step = null;
  i.state = "switched";
  i.error = null;
  emitImport(i);
}

async function runIISSwitchBack(i: Import) {
  const sw = i.switch;
  const rec = sw?.iis;
  for (const step of i.steps) {
    if (step.status === "done" || step.status === "skipped") continue;
    i.step = step.name;
    step.status = "running";
    emitImport(i);
    await wait(800);
    if (!importsDb.includes(i)) return;
    const site = db.sites.get(i.site);
    switch (step.name) {
      case "domains":
        if (site && sw) {
          site.domains = site.domains.filter((d) => !(sw.domains ?? []).includes(d));
          emitSite(site);
        }
        break;
      case "https":
        if (!rec?.https?.changed) {
          step.status = "skipped";
          emitImport(i);
          continue;
        }
        break;
      case "start_iis":
        if (rec?.site) iisSiteState[rec.site.name] = rec.site.state === "Started" ? "Started" : "Stopped";
        break;
      case "start_pm2":
        if (!rec?.pm2) {
          step.status = "skipped";
          emitImport(i);
          continue;
        }
        break;
    }
    step.status = "done";
  }
  i.step = null;
  i.state = "imported";
  i.error = null;
  i.switch = null;
  emitImport(i);
}

const needImportState = (i: Import, ok: string[]) => {
  if (!ok.includes(i.state)) fail(409, "invalid_state", "That isn't possible in the import's current state.");
};

route("POST", "/api/imports/([^/]+)/switch-over", (m, b) => {
  const i = findImport(m[1]!);
  needImportState(i, ["imported", "switch_back_failed"]);
  if (b?.confirm !== i.site) fail(400, "invalid_input", "Type the site name to confirm.", { confirm: "Type the site name to confirm." });
  const iis = i.kind === "iis";
  if (!iis) needDocker();
  i.state = "switching";
  i.error = null;
  i.steps = stepsOf(iis ? IIS_SWITCH_STEPS : SWITCH_STEPS);
  emitImport(i);
  void (iis ? runIISSwitchOver(i) : runSwitchOver(i));
  return { status: 202, body: i };
});
route("POST", "/api/imports/([^/]+)/switch-back", (m) => {
  const i = findImport(m[1]!);
  needImportState(i, ["switched", "switch_failed", "port_busy"]);
  const iis = i.kind === "iis";
  if (!iis) needDocker();
  i.state = "switching_back";
  i.error = null;
  i.steps = stepsOf(iis ? IIS_BACK_STEPS : BACK_STEPS);
  emitImport(i);
  void (iis ? runIISSwitchBack(i) : runSwitchBack(i));
  return { status: 202, body: i };
});
route("POST", "/api/imports/([^/]+)/retry", (m) => {
  const i = findImport(m[1]!);
  needImportState(i, ["import_failed", "switch_failed", "port_busy", "switch_back_failed"]);
  if (i.error?.code === "changed") fail(409, "invalid_state", "The site changed since it was reviewed. Remove this import and review it again.");
  const iis = i.kind === "iis";
  if (!iis) needDocker();
  const was = i.state;
  for (const s of i.steps) if (s.status === "failed" || s.status === "running") s.status = "pending";
  i.error = null;
  if (was === "import_failed") {
    i.state = "importing";
    emitImport(i);
    void (iis ? runIISImport(i) : runImportJob(i));
  } else if (was === "switch_back_failed") {
    i.state = "switching_back";
    emitImport(i);
    void (iis ? runIISSwitchBack(i) : runSwitchBack(i));
  } else {
    i.state = "switching";
    emitImport(i);
    void (iis ? runIISSwitchOver(i) : runSwitchOver(i));
  }
  return { status: 202, body: i };
});
route("POST", "/api/imports/([^/]+)/check", async (m) => {
  const i = findImport(m[1]!);
  needImportState(i, ["switched"]);
  const names = (i.choices.domains ?? []).filter((d) => i.kind === "iis" || zoneOf(d));
  if (names.length === 0) fail(409, "invalid_state", "None of the site's domains is under a domain connected to Cloudflare, so NextServer can't check them.");
  await wait(1200);
  // The record has had time to take effect: names fail now only if they always do.
  for (const n of names) failingNames.delete(n);
  i.switch = { ...(i.switch ?? { containers: [], domains: [], dns: [], hints: [] }), checks: names.map(mockNameCheck) };
  i.switch.warning = i.switch.checks!.some((c) => !c.ok);
  emitImport(i);
  return i;
});
route("POST", "/api/imports/([^/]+)/done", (m) => {
  const i = findImport(m[1]!);
  needImportState(i, ["switched"]);
  dropImport(i);
  return undefined;
});
route("DELETE", "/api/imports/([^/]+)", (m, b) => {
  const i = findImport(m[1]!);
  needImportState(i, ["import_failed", "imported"]);
  if (b?.confirm !== i.site) fail(400, "invalid_input", "Type the site name to confirm.", { confirm: "Type the site name to confirm." });
  dropImport(i);
  const site = db.sites.get(i.site);
  if (site) {
    for (const d of db.deploys.get(site.name) ?? []) if (d.status === "running" || d.status === "queued") d.status = "cancelled";
    db.sites.delete(site.name);
    db.deploys.delete(site.name);
    db.env.delete(site.name);
    db.logs.delete(site.name);
    redisDb.delete(site.name);
    if (databases.delete(site.name)) emitDb(site.name);
    emit("/api/events", "site.deleted", { name: site.name });
  }
  return undefined;
});


// ---- Commands, Try again and tags (docs/api.md 5.1, 6.2, 12.4) ----
//
// ?deploy=release_fails: a site's release command that runs a db: script
// fails the first time (at "Run the release command"); its deploy offers
// "Try again from Release", which reuses the build (fetch, install and build
// shown as reused). ?deploy=script_missing: the next deploy of a site with a
// release command stops right after fetching with script_missing and offers
// "Run it in the top folder". Release commands with "db:" run in the top
// folder (commandChecks note); a release folder "apps/web" is refused with
// the fix "the top folder" (Save anyway saves it). ?tags=on makes shop follow
// tags matching v*; every GitHub repo has the tags v1.2.0, v1.1.0, v1.0.0
// and nightly (?tags=none: no tags).

const deployScenario = new URLSearchParams(location.search).get("deploy");
const tagsScenario = new URLSearchParams(location.search).get("tags");
const failedReleaseOnce = new Set<string>();

function mockTags(repo: string, pattern: string): GitHubTag[] {
  if (tagsScenario === "none") return [];
  const re = new RegExp("^" + pattern.replace(/[.+^${}()|\\]/g, "\\$&").replace(/\*/g, "[^/]*").replace(/\?/g, ".") + "$");
  return ["v1.2.0", "v1.1.0", "v1.0.0", "nightly"]
    .map((name, i) => ({ name, sha: (repo + name).split("").reduce((h, c) => (h * 31 + c.charCodeAt(0)) >>> 0, 7).toString(16).padStart(8, "0").repeat(5), committedAt: ago((i + 1) * 2 * DAY) }))
    .filter((t) => re.test(t.name));
}

/** Where a site's release command and background processes run, as the server checks them. */
function mockCommandChecks(site: Site, over: { releaseCommand?: string | null; releaseFolder?: string | null; background?: BackgroundProcessConfig[] } = {}): CommandCheck[] {
  const out: CommandCheck[] = [];
  if (!site.release) return out;
  const rc = over.releaseCommand !== undefined ? over.releaseCommand : site.config.releaseCommand;
  const rf = over.releaseFolder !== undefined ? over.releaseFolder : (site.config.releaseFolder ?? null);
  if (rc && site.type !== "static") {
    const scripts = [...rc.matchAll(/(?:pnpm|yarn)(?: run)? ([\w-]+:[\w:-]+)|npm run ([\w:-]+)/g)].map((m) => m[1] ?? m[2]!);
    const top = scripts.length > 0;
    const auto = !rf;
    if (top && rf && rf !== ".") {
      out.push({ command: "release", process: null, folder: rf, auto: false, note: null,
        problem: `The release command runs ${scripts.map((s) => "`" + s + "`").join(", ")}, which ${scripts.length > 1 ? "aren't scripts" : "isn't a script"} in ${rf}'s package.json; ${scripts.length > 1 ? "they're" : "it's"} defined in the top folder.`,
        fixFolder: "" });
    } else {
      out.push({ command: "release", process: null, folder: top ? "" : (rf === "." ? "" : (site.config.rootDir ?? "")), auto,
        note: top ? `Runs in the top folder, where ${scripts.length > 1 ? "these scripts are" : "this script is"} defined.` : null, problem: null, fixFolder: null });
    }
  }
  for (const b of over.background ?? site.config.backgroundProcesses) {
    const m = /^node (\S+)/.exec(b.command);
    if (m && m[1]!.startsWith("apps/") && b.folder && b.folder !== "" && !m[1]!.startsWith(b.folder)) {
      out.push({ command: "background", process: b.name, folder: b.folder, auto: false, note: null,
        problem: `The background process ${b.name} runs node ${m[1]}, but there is no such file in ${b.folder} (NextServer looked for ${b.folder}/${m[1]}); it is in the top folder.`, fixFolder: "" });
    }
  }
  return out;
}

function withChecks(site: Site): Site {
  site.commandChecks = mockCommandChecks(site);
  return site;
}

/** The latest finished deploy of a site offers Try again when it failed or was cancelled. */
function markRetry(site: Site) {
  const list = db.deploys.get(site.name) ?? [];
  list.forEach((d, i) => {
    if (i === 0 && (d.status === "failed" || d.status === "cancelled") && d.trigger !== "rollback") {
      const step = d.error?.step;
      d.retry = { resumeStep: step === "release" ? "release" : step === "start" || step === "health" || step === "swap" ? "start" : null };
    } else d.retry = null;
  });
}

/** A retry that resumes: fetch, install and build (and release when it resumes at start) are reused. */
function resumeFrom(d: Deploy, prev: Deploy) {
  const from = prev.retry?.resumeStep;
  if (!from) return;
  d.resumedFrom = { id: prev.id, number: prev.number };
  d.source = prev.source;
  for (const s of d.steps) {
    if (s.name === from) break;
    if (["fetch", "install", "build", "release"].includes(s.name)) {
      s.status = "skipped";
      s.detail = `Reused from deploy #${prev.number}`;
    }
  }
  appendDeployLog(d, [sys(`Trying deploy #${prev.number} again from its ${from} step: nothing the build depends on changed, so its built version is used again.`)]);
}

route("POST", "/api/sites/([^/]+)/deploys/([^/]+)/retry", (m) => {
  const site = getSite(m[1]!);
  needState(site, deployable, "deploy");
  const list = db.deploys.get(site.name) ?? [];
  const prev = list.find((x) => x.id === m[2]) ?? fail(404, "not_found", "That deploy doesn't exist.");
  if (list[0] !== prev || (prev.status !== "failed" && prev.status !== "cancelled"))
    fail(409, "invalid_state", "Only the latest deploy, when it failed or was cancelled, can be tried again.");
  const d = queueDeploy(site, "retry");
  resumeFrom(d, prev);
  markRetry(site);
  publish(site, d);
  return { site, deploy: d };
});

route("POST", "/api/sites/([^/]+)/check-commands", (m, b) => {
  const site = getSite(m[1]!);
  return {
    checks: mockCommandChecks(site, {
      releaseCommand: b?.releaseCommand,
      releaseFolder: b?.releaseFolder,
      background: b?.backgroundProcesses?.map((x: BackgroundProcessConfig) => ({ name: x.name, folder: x.folder ?? "", command: x.command })),
    }),
  };
});

route("GET", "/api/github/repos/([^/]+)/([^/]+)/tags", (m, _b, url) => {
  const pattern = url.searchParams.get("pattern") || "*";
  return { pattern, tags: mockTags(`${m[1]}/${m[2]}`, pattern) };
});

async function handle(method: string, url: URL, body: unknown, headers: Headers): Promise<Response> {
  await wait(url.pathname === "/api/inspect" ? 650 + Math.random() * 400 : 90 + Math.random() * 160);
  const json = (status: number, data: unknown) =>
    new Response(data === undefined ? null : JSON.stringify(data), {
      status: data === undefined ? 204 : status,
      headers: data === undefined ? {} : { "Content-Type": "application/json" },
    });
  try {
    const open = ["/api/session", "/api/setup", "/api/login"].includes(url.pathname);
    if (method !== "GET" && headers.get("X-CSRF-Token") !== csrf) fail(403, "csrf_failed", "Your session expired. Reload the page.");
    if (!open && !db.authed) fail(401, "unauthenticated", "Please sign in.");
    for (const [m, re, h] of routes) {
      if (m !== method) continue;
      const match = url.pathname.match(re);
      if (!match) continue;
      const decoded = match.map((x) => (x ? decodeURIComponent(x) : x)) as unknown as RegExpMatchArray;
      const result = await h(decoded, body ?? {}, url);
      if (result instanceof Response) return result;
      if (result && typeof result === "object" && "status" in result && "body" in result) {
        const r = result as { status: number; body: unknown };
        if (r.status === 201 || r.status === 202) return json(r.status, clone(r.body));
      }
      return json(200, result === undefined ? undefined : clone(result));
    }
    fail(404, "not_found", "Not found.");
  } catch (e) {
    if (e instanceof HttpError) return json(e.status, { error: { code: e.code, message: e.message, fields: e.fields } });
    console.error("[mock]", e);
    return json(500, { error: { code: "internal", message: "Something went wrong.", fields: null } });
  }
  return json(500, null);
}

export function installMock(): void {
  seed();
  for (const s of db.sites.values()) {
    markRetry(s);
    withChecks(s);
  }
  if (tagsScenario === "on") {
    const shop = db.sites.get("shop");
    if (shop && shop.source.kind === "github") shop.source = { ...shop.source, tagPattern: "v*" };
  }
  seedPostgres();
  seedBackups();
  seedCloudflare();
  seedGitHub();
  seedDocker();
  setTransport({
    fetch: async (input, init) => {
      const url = new URL(input, location.origin);
      const body = typeof init.body === "string" ? JSON.parse(init.body) : undefined;
      return handle((init.method ?? "GET").toUpperCase(), url, body, new Headers(init.headers));
    },
    events: (url) => new MockEventSource(url),
    download: (url) => {
      const u = new URL(url, location.origin);
      const m = u.pathname.match(/^\/api\/sites\/([^/]+)\/(logs\/download|deploys\/([^/]+)\/log)$/);
      if (!m) return;
      const name = decodeURIComponent(m[1]!);
      const lines = m[3] ? db.deployLogs.get(decodeURIComponent(m[3])) ?? [] : db.logs.get(name) ?? [];
      const text = lines.map((l) => `${l.time} ${l.stream} ${l.text}`).join("\n") + "\n";
      const a = document.createElement("a");
      a.href = URL.createObjectURL(new Blob([text], { type: "text/plain" }));
      a.download = m[3] ? `${name}-deploy.log` : `${name}.log`;
      a.click();
      window.setTimeout(() => URL.revokeObjectURL(a.href), 1000);
    },
  });
  console.info("NextServer mock API. Try ?mock=setup, ?mock=login, ?mock=empty or ?mock=port80, ?deploy=release_fails|script_missing|stall|notbuilt|program|extension, ?tags=on|none, and ?pg=off|enabling|runtime|failed|crashed|movefail, and ?cf=off|signin|connected|reconnecting|failed|crashed|conflict|leftover|update|token, and ?gh=off|signin|connected|norepos|needs|ratelimited|token|sso|expired (default connected), and ?dk=running|not_running|not_answering|access_denied|too_old|error|unavailable|empty with ?imp=importing|import_failed|imported|switching|port_busy|switch_failed|switched|switched_warning|switching_back|switch_back_failed|changed|interrupted|deploy_failed|deploy_unreachable|none. Secrets import: a passphrase starting with 'wrong' is wrong; a file containing 'corrupt' or 'newer' is refused. Sources containing 'fail', 'missing', 'submodule' or 'yarn' show error paths.");
  void randomSha;
}
