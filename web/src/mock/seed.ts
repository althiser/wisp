// Realistic starting data for mock mode. Dev only.
import type { Commit, Deploy, DeployStep, LogLine, Release, Site, SiteConfig, StepName } from "../api/types";

export const ago = (ms: number) => new Date(Date.now() - ms).toISOString();
export const MIN = 60_000;
export const HOUR = 60 * MIN;
export const DAY = 24 * HOUR;

/** HTTPS on this server (mock/https.ts, ?https=on): each seeded domain's certificate source. */
export const httpsSeedDomains: { site: string; hostname: string; source: "store" | "file" | "acme" }[] = [
  { site: "shop", hostname: "shop.example.com", source: "store" },
  { site: "shop", hostname: "www.shop.example.com", source: "acme" },
  { site: "docs", hostname: "docs.example.com", source: "file" },
];

let idSeq = 1000;
export const newId = (prefix: string) => `${prefix}_${(++idSeq).toString(36)}${Math.random().toString(36).slice(2, 8)}`;
export const randomSha = () => Array.from({ length: 40 }, () => "0123456789abcdef"[Math.floor(Math.random() * 16)]).join("");

export const commit = (message: string, msAgo: number, author = "Ana Ruiz"): Commit => ({
  sha: randomSha(),
  message,
  author,
  committedAt: ago(msAgo),
});

export const nextConfig = (over: Partial<SiteConfig> = {}): SiteConfig => ({
  rootDir: null,
  installCommand: "pnpm install --frozen-lockfile",
  buildCommand: "pnpm run build",
  startCommand: "next start",
  releaseCommand: null,
  outputDir: null,
  nodeVersion: "22",
  healthPath: "/",
  backgroundProcesses: [],
  autoDeploy: false,
  copyAllFiles: false,
  legacyOpenSSL: false,
  standalone: false,
  liveFolder: false,
  ...over,
});

export const nodeConfig = (over: Partial<SiteConfig> = {}): SiteConfig => ({
  rootDir: null,
  installCommand: "npm ci",
  buildCommand: null,
  startCommand: "node server.js",
  releaseCommand: null,
  outputDir: null,
  nodeVersion: "22",
  healthPath: "/health",
  backgroundProcesses: [],
  autoDeploy: false,
  copyAllFiles: false,
  legacyOpenSSL: false,
  standalone: false,
  liveFolder: false,
  ...over,
});

export const staticConfig = (over: Partial<SiteConfig> = {}): SiteConfig => ({
  rootDir: null,
  installCommand: "pnpm install --frozen-lockfile",
  buildCommand: "pnpm run build",
  startCommand: null,
  releaseCommand: null,
  outputDir: "dist",
  nodeVersion: "22",
  healthPath: "/",
  backgroundProcesses: [],
  autoDeploy: false,
  copyAllFiles: false,
  legacyOpenSSL: false,
  standalone: false,
  liveFolder: false,
  ...over,
});

export function stepsFor(site: Pick<Site, "type" | "config">, trigger: string, first: boolean): StepName[] {
  const bg = (site.config.backgroundProcesses ?? []).length > 0;
  if (trigger === "rollback") return site.type === "static" ? ["swap"] : ["start", "health", "swap", ...(bg ? ["background" as const] : []), "drain"];
  if (site.type === "static") return ["fetch", "install", "build", "swap", "prune"];
  const s: StepName[] = ["fetch", "install"];
  if (site.config.buildCommand) s.push("build");
  if (site.config.releaseCommand) s.push("release");
  s.push("start", "health", "swap");
  if (bg) s.push("background");
  if (!first) s.push("drain");
  s.push("prune");
  return s;
}

const stepDur: Record<StepName, number> = {
  fetch: 3100,
  install: 14200,
  build: 41800,
  release: 2200,
  start: 1900,
  health: 2400,
  swap: 40,
  background: 2600,
  drain: 6200,
  prune: 300,
};

/** A finished deploy, for history. */
export function pastDeploy(
  site: Site,
  number: number,
  opts: { status: "succeeded" | "failed" | "cancelled"; trigger?: string; msAgo: number; commit: Commit | null; failAt?: StepName; releaseId?: string; errorCode?: string; errorMessage?: string; rollbackOf?: { releaseId: string; number: number } },
): Deploy {
  const trigger = opts.trigger ?? "manual";
  const names = stepsFor(site, trigger, number === 1);
  const end = Date.now() - opts.msAgo;
  let t = end - names.reduce((a, n) => a + stepDur[n], 0);
  const startedAt = new Date(t).toISOString();
  let failed = false;
  const steps: DeployStep[] = names.map((name) => {
    if (failed) return { name, status: "pending", startedAt: null, finishedAt: null, durationMs: null, detail: null };
    const s = new Date(t).toISOString();
    const d = Math.round(stepDur[name] * (0.8 + Math.random() * 0.4));
    t += d;
    const isFail = opts.failAt === name;
    if (isFail) failed = true;
    return {
      name,
      status: isFail ? (opts.status === "cancelled" ? "cancelled" : "failed") : "succeeded",
      startedAt: s,
      finishedAt: new Date(t).toISOString(),
      durationMs: d,
      detail: null,
    };
  });
  const finishedAt = new Date(t).toISOString();
  return {
    id: newId("dep"),
    site: site.name,
    number,
    trigger,
    status: opts.status,
    source: { ...site.source, commit: opts.commit } as Deploy["source"],
    releaseId: opts.releaseId ?? (opts.status === "succeeded" ? newId("rel") : null),
    rollbackOf: opts.rollbackOf ?? null,
    queuePosition: null,
    createdAt: startedAt,
    startedAt,
    finishedAt,
    durationMs: new Date(finishedAt).getTime() - new Date(startedAt).getTime(),
    steps,
    error:
      opts.status === "failed"
        ? { code: opts.errorCode ?? "build_failed", step: opts.failAt ?? null, message: opts.errorMessage ?? "The build failed. The previous version is still running.", output: [] }
        : null,
  };
}

export function release(d: Deploy): Release {
  return { id: d.releaseId!, number: d.number, commit: d.source.commit, createdAt: d.finishedAt! };
}

// ---- Log text -----------------------------------------------------------

const paths = ["/", "/products", "/products/linen-shirt", "/cart", "/api/cart", "/_next/static/chunks/main.js", "/checkout", "/api/search?q=shoes", "/about", "/favicon.ico", "/images/hero.webp"];
const methods = ["GET", "GET", "GET", "GET", "POST"];

export function requestLine(at = Date.now()): LogLine {
  const p = paths[Math.floor(Math.random() * paths.length)]!;
  const m = p.startsWith("/api") ? methods[Math.floor(Math.random() * methods.length)]! : "GET";
  const r = Math.random();
  const status = r > 0.97 ? 500 : r > 0.93 ? 404 : r > 0.85 ? 304 : 200;
  const ms = Math.round(4 + Math.random() * (status === 500 ? 900 : 120));
  return {
    time: new Date(at).toISOString(),
    stream: status >= 500 ? "err" : "out",
    text: `${m} ${p} ${status} in ${ms}ms`,
  };
}

export function history(count: number, spanMs: number): LogLine[] {
  const out: LogLine[] = [];
  const start = Date.now() - spanMs;
  for (let i = 0; i < count; i++) out.push(requestLine(start + (spanMs * i) / count));
  return out;
}

export const sys = (text: string, msAgo = 0, process: string | null = null): LogLine => ({ time: ago(msAgo), stream: "system", process, text });
export const out = (text: string, msAgo = 0, process: string | null = null): LogLine => ({ time: ago(msAgo), stream: "out", process, text });
export const err = (text: string, msAgo = 0, process: string | null = null): LogLine => ({ time: ago(msAgo), stream: "err", process, text });

const jobs = ["send-welcome-email", "sync-contacts", "resize-avatar", "send-invoice", "refresh-search-index", "notify-owner"];

/** A queue worker's chatter. */
export function workerLine(at = Date.now(), process = "worker"): LogLine {
  const job = jobs[Math.floor(Math.random() * jobs.length)]!;
  const id = 4000 + Math.floor(Math.random() * 6000);
  const ms = Math.round(20 + Math.random() * 400);
  return { time: new Date(at).toISOString(), stream: "out", process, text: `job ${job}#${id} done in ${ms}ms` };
}

/** Website requests mixed with worker lines, oldest first. */
export function mixedHistory(count: number, spanMs: number, processes: string[]): LogLine[] {
  const outLines: LogLine[] = [];
  const start = Date.now() - spanMs;
  for (let i = 0; i < count; i++) {
    const at = start + (spanMs * i) / count;
    const p = processes.length && Math.random() < 0.4 ? processes[Math.floor(Math.random() * processes.length)]! : null;
    outLines.push(p ? (p === "scheduler" ? { time: new Date(at).toISOString(), stream: "out", process: p, text: "tick: queued 3 reminder emails" } : workerLine(at, p)) : requestLine(at));
  }
  return outLines;
}

/** A background worker that cannot reach its database, five times. */
export function workerCrashLog(process = "worker"): LogLine[] {
  const lines: LogLine[] = [];
  for (let i = 5; i >= 1; i--) {
    const t = i * 20_000 + 6 * MIN;
    lines.push(sys("Started.", t + 1200, process));
    lines.push(out("> @acme/worker@1.4.0 start", t + 1100, process));
    lines.push(out("Connecting to the job queue…", t + 900, process));
    lines.push(err("Error: connect ECONNREFUSED 127.0.0.1:5432", t + 400, process));
    lines.push(err("    at TCPConnectWrap.afterConnect [as oncomplete] (node:net:1611:16)", t + 400, process));
    lines.push(sys(i > 1 ? `Exited with code 1. Restarting in ${2 ** (6 - i)} seconds.` : "Exited with code 1. Crashed 5 times in 2 minutes, so it won't be restarted.", t + 300, process));
  }
  return lines;
}

export function crashLog(): LogLine[] {
  const lines: LogLine[] = [];
  for (let i = 5; i >= 1; i--) {
    const t = i * 22_000 + 3 * MIN;
    lines.push(sys("Started on port 4031", t + 1200));
    lines.push(out("> api@2.3.0 start", t + 1100));
    lines.push(out("Connecting to database…", t + 900));
    lines.push(err("Error: DATABASE_URL is not set", t + 400));
    lines.push(err("    at loadConfig (C:\\NextServer\\sites\\api\\releases\\4f1a9c2\\src\\config.js:14:11)", t + 400));
    lines.push(err("    at Object.<anonymous> (C:\\NextServer\\sites\\api\\releases\\4f1a9c2\\server.js:3:16)", t + 400));
    lines.push(sys(i > 1 ? `Exited with code 1. Restarting in ${2 ** (6 - i)} seconds.` : "Exited with code 1. Crashed 5 times in 2 minutes, so it won't be restarted.", t + 300));
  }
  return lines;
}

export function deployLogFor(step: StepName, site: Pick<Site, "name" | "type" | "config" | "source"> & { release?: Site["release"] }): string[] {
  const pm = site.config.installCommand.startsWith("npm") ? "npm" : "pnpm";
  switch (step) {
    case "fetch":
      return site.source.kind === "folder"
        ? [
            // Like the server: a progress line after 5 s (then every 30 s), then the summary.
            `Copying ${site.source.path}.`,
            "Copied 1,610 files (40.0 MB).",
            // Unchanged assets are shared with the last deploy unless the site copies every file.
            site.release && !site.config.copyAllFiles
              ? "Copied 412 files (9.6 MB). Reused 1,520 unchanged files (38.4 MB) from the last deploy. Left out 6 folders not needed to run the site."
              : "Copied 1,932 files (48.0 MB). Left out 6 folders not needed to run the site.",
          ]
        : ["Downloading archive…", "Unpacked 412 files (3.8 MB)"];
    case "install":
      return pm === "pnpm"
        ? [
            `$ ${site.config.installCommand}`,
            "Lockfile is up to date, resolution step is skipped",
            "Progress: resolved 1, reused 0, downloaded 0, added 0",
            "Packages: +487",
            "++++++++++++++++++++++++++++++++++++++++++++++++++",
            "Progress: resolved 487, reused 471, downloaded 16, added 487, done",
            "dependencies:",
            "+ next 16.1.2",
            "+ react 19.3.1",
            "+ react-dom 19.3.1",
            "Done in 11.4s",
          ]
        : [`$ ${site.config.installCommand}`, "added 214 packages, and audited 215 packages in 6s", "found 0 vulnerabilities"];
    case "build":
      return site.type === "static"
        ? [`$ ${site.config.buildCommand}`, "vite v8.3.8 building for production...", "✓ 1342 modules transformed.", "dist/index.html                  0.62 kB", "dist/assets/index-4f2a.css     18.40 kB", "dist/assets/index-9c1e.js     184.22 kB", "✓ built in 4.81s"]
        : [
            `$ ${site.config.buildCommand}`,
            "   ▲ Next.js 16.1.2",
            "   Creating an optimized production build ...",
            " ✓ Compiled successfully in 18.2s",
            "   Linting and checking validity of types ...",
            "   Collecting page data ...",
            " ✓ Generating static pages (24/24)",
            "   Finalizing page optimization ...",
            "Route (app)                    Size  First Load JS",
            "┌ ○ /                         5.2 kB        118 kB",
            "├ ○ /about                    1.1 kB        114 kB",
            "└ ƒ /products/[slug]          3.4 kB        116 kB",
          ];
    case "release":
      return [`$ ${site.config.releaseCommand}`, "Applied 1 migration."];
    case "start":
      return ["Starting on port 4107", "   ▲ Next.js 16.1.2", "   - Local: http://localhost:4107", " ✓ Ready in 812ms"];
    case "health":
      return [`GET ${site.config.healthPath} → waiting`, `GET ${site.config.healthPath} → 200 in 41ms`];
    case "swap":
      return ["Visitors now go to the new version."];
    case "background": {
      const names = (site.config.backgroundProcesses ?? []).map((p) => p.name);
      return [...names.map((n) => `Stopped old ${n}.`), ...names.map((n) => `Started ${n}.`)];
    }
    case "drain":
      return ["Waiting for 3 open requests on the old version…", "Old version stopped."];
    case "prune":
      return ["Removed 1 old release."];
  }
}
