// Mock of what an app needs (docs/api.md 5.9).
//
// Add site: a folder or repo whose path says "timescale" needs TimescaleDB
// (as a drizzle migration does), "linux" an apt package that
// can't run on Windows, "ffmpeg" or "video" ffmpeg (Install with winget),
// and "monorepo" builds with the workspace top's own build
// script. Docker plans: "recipes" builds with its Dockerfile's commands
// and runs ffmpeg; "metrics" needs TimescaleDB; "storefront" has
// a Linux-only package (inotify-tools), so it can't be imported until it is
// marked Not needed. Sites "shop" and "clips" carry requirements on their
// Overview (#requirements).

import type { IISPlan, Inspection, Plan, RequirementInstall, RequirementLine, Site, SiteRequirements } from "../api/types";

type Route = (method: string, pattern: string, h: (m: RegExpMatchArray, body: any, url: URL) => unknown) => void;

export interface RequirementsMockDeps {
  route: Route;
  sites: () => Map<string, Site>;
  fail: (status: number, code: string, message: string, fields?: Record<string, string> | null) => never;
  /** Sets a site variable as PATCH /env would. */
  setEnv: (site: string, key: string, value: string) => void;
}

const WINGET = (id: string) => `winget install --id ${id} --exact --silent --accept-package-agreements --accept-source-agreements --scope machine`;

// Whether ffmpeg is on this (mock) server yet.
let ffmpegInstalled = false;
const installs: RequirementInstall[] = [];

const ffmpegLine = (file = "src/lib/thumbnail.ts"): RequirementLine =>
  ffmpegInstalled
    ? {
        id: "program:ffmpeg", kind: "program", name: "ffmpeg", title: "FFmpeg",
        evidence: [{ file, line: 5, text: 'return spawn("ffmpeg", ["-i", input, "-frames:v", "1", output]);' }],
        state: "ready", message: "Runs FFmpeg.", found: "C:\\Program Files\\WinGet\\Links\\ffmpeg.exe", path: "C:\\Program Files\\WinGet\\Links",
        action: null, useServer: false, blocking: false,
      }
    : {
        id: "program:ffmpeg", kind: "program", name: "ffmpeg", title: "FFmpeg",
        evidence: [{ file, line: 5, text: 'return spawn("ffmpeg", ["-i", input, "-frames:v", "1", output]);' }],
        state: "install", message: "Needs ffmpeg. It isn't on this server.",
        action: { kind: "winget", label: "Install with winget", wingetId: "Gyan.FFmpeg", command: WINGET("Gyan.FFmpeg") },
        useServer: false, blocking: false,
      };

const timescaleLine = (): RequirementLine => ({
  id: "extension:timescaledb", kind: "extension", name: "timescaledb", title: "TimescaleDB",
  evidence: [{ file: "drizzle/0009_card_prices_hypertable.sql", line: 1, text: "CREATE EXTENSION IF NOT EXISTS timescaledb CASCADE;" }],
  state: "another_server", message: "Needs the Postgres extension timescaledb. No Windows build is available for Postgres 18 yet.",
  action: { kind: "use_server", label: "Use another server", setting: "DATABASE_URL" }, useServer: true, blocking: false,
});

const postgresLine = (): RequirementLine => ({
  id: "service:postgres", kind: "service", name: "postgres", title: "PostgreSQL", setting: "DATABASE_URL", address: "localhost:5432",
  evidence: [{ file: ".env.example", line: 2, text: "DATABASE_URL=postgres://metrics:•••@localhost:5432/metrics" }],
  state: "provide", message: "Needs PostgreSQL. NextServer can provide it.", action: { kind: "database", label: "Add the database" }, useServer: true, blocking: false,
});

const inotifyLine = (): RequirementLine => ({
  id: "package:inotify-tools", kind: "package", name: "inotify-tools", title: "inotify-tools",
  detail: "It uses Linux's inotify, which Windows doesn't have.",
  evidence: [{ file: "Dockerfile", line: 3, text: "apt inotify-tools" }],
  state: "cant_run", message: "Docker installed inotify-tools, which can't run on Windows. It uses Linux's inotify, which Windows doesn't have.",
  action: null, useServer: false, blocking: true,
});

const nodeLine = (v = "22"): RequirementLine => ({
  id: "node:node", kind: "node", name: "node", title: "Node.js", version: v,
  evidence: [{ file: ".nvmrc", line: 1, text: v }], state: "ready", found: "Node 22.12.0 on this server", message: `Runs on Node ${v}.`,
  action: null, useServer: false, blocking: false,
});

const dockerBuildLine = (cmd = "pnpm build"): RequirementLine => ({
  id: "command:build", kind: "command", name: "build", title: "The build command", command: cmd,
  evidence: [{ file: "Dockerfile", line: 8, text: `RUN ${cmd}` }],
  state: "ready", found: "From the Dockerfile", message: `The build runs ${cmd}, as in the Dockerfile.`, action: null, useServer: false, blocking: false,
});

const dockerStartLine = (): RequirementLine => ({
  id: "command:start", kind: "command", name: "start", title: "The start command", command: "node apps/server/dist/index.js",
  evidence: [{ file: "Dockerfile", text: "CMD node apps/server/dist/index.js" }],
  state: "ready", found: "NextServer starts it with node dist/index.js", message: "Docker started it with node apps/server/dist/index.js.",
  action: null, useServer: false, blocking: false,
});

/** Requirements and command sources for POST /api/inspect. */
export function decorateInspection(ins: Inspection, hint: string): Inspection {
  const lines: RequirementLine[] = [];
  if (ins.problems.some((p) => p.blocking)) return { ...ins, requirements: [] };
  if (/timescale|metrics/.test(hint)) lines.push(timescaleLine(), postgresLine());
  if (/linux/.test(hint)) lines.push(inotifyLine());
  if (/ffmpeg|video|metrics/.test(hint)) lines.push(ffmpegLine());
  if (ins.nodeVersionFrom === "nvmrc") lines.push(nodeLine(ins.nodeVersion));
  const out: Inspection = { ...ins, requirements: lines };
  if (/monorepo/.test(hint)) {
    out.buildCommandFrom = "package.json";
    out.packageBuildCommand = out.buildCommand;
    out.buildCommand = "pnpm run build";
  }
  return out;
}

/** Requirements and the Dockerfile's commands for a Docker plan. */
export function decoratePlan(plan: Plan): Plan {
  switch (plan.project) {
    case "recipes":
      return {
        ...plan,
        detect: plan.detect && {
          ...plan.detect,
          buildCommand: "pnpm build",
          buildCommandFrom: "dockerfile",
          detectedBuildCommand: 'pnpm --filter "@recipes/web..." run build',
          installCommandFrom: "dockerfile",
          dockerStart: "node apps/server/dist/index.js",
        },
        requirements: [dockerBuildLine(), dockerStartLine(), ffmpegLine("apps/worker/src/thumbs.ts"), nodeLine("20")],
      };
    case "metrics":
      return { ...plan, requirements: [timescaleLine(), nodeLine()] };
    case "storefront":
      return { ...plan, requirements: [inotifyLine(), ffmpegLine()] };
    default:
      return { ...plan, requirements: plan.requirements ?? [] };
  }
}

/** Requirements for an IIS plan. */
export function decorateIISPlan(plan: IISPlan): IISPlan {
  if (plan.kind !== "node") return { ...plan, requirements: [] };
  return { ...plan, requirements: [ffmpegLine(), nodeLine()] };
}

// ---- per site ----

const notNeeded = new Map<string, Set<string>>();
const otherServer = new Map<string, string>(); // site -> address

function linesFor(site: string): RequirementLine[] {
  let lines: RequirementLine[];
  switch (site) {
    case "shop":
      lines = [dockerBuildLine(), timescaleLine(), ffmpegLine(), nodeLine()];
      break;
    case "clips":
      lines = [ffmpegLine("src/render.ts"), nodeLine()];
      break;
    default:
      lines = [];
  }
  const addr = otherServer.get(site);
  if (addr)
    lines = lines.map((l) =>
      l.id === "extension:timescaledb"
        ? { ...l, state: "ready", action: null, found: `The database server at ${addr}`, message: `Uses the Postgres extension timescaledb on ${addr}.` }
        : l,
    );
  const nn = notNeeded.get(site) ?? new Set();
  return lines.map((l) => (nn.has(l.id) ? { ...l, state: "not_needed", action: null, blocking: false } : l));
}

function view(site: string): SiteRequirements {
  const requirements = linesFor(site);
  return {
    requirements,
    open: requirements.filter((l) => l.state !== "ready" && l.state !== "not_needed").length,
    blocking: requirements.filter((l) => l.blocking).length,
    installs: installs.slice(),
  };
}

export function installRequirementsMock(d: RequirementsMockDeps): void {
  const site = (name: string) => {
    if (!d.sites().has(name)) d.fail(404, "not_found", "There's no site with that name.");
    return name;
  };
  const id = (b: any): string => {
    if (typeof b?.id !== "string" || !/^[a-z]+:[A-Za-z0-9@._+/-]+$/.test(b.id)) d.fail(400, "invalid_input", "Choose a requirement.", { id: "Choose a requirement." });
    return b.id;
  };
  const known = (s: string, i: string) => {
    if (!linesFor(s).some((l) => l.id === i)) d.fail(404, "not_found", "This site has no such requirement.");
  };
  d.route("GET", "/api/sites/([^/]+)/requirements", (m) => view(site(m[1]!)));
  d.route("POST", "/api/sites/([^/]+)/requirements/check", (m) => view(site(m[1]!)));
  d.route("POST", "/api/sites/([^/]+)/requirements/not-needed", (m, b) => {
    const s = site(m[1]!);
    const i = id(b);
    if (typeof b?.notNeeded !== "boolean") d.fail(400, "invalid_input", "Say whether it is needed.", { notNeeded: "Say whether it is needed." });
    known(s, i);
    const set = notNeeded.get(s) ?? new Set<string>();
    if (b.notNeeded) set.add(i);
    else set.delete(i);
    notNeeded.set(s, set);
    return view(s);
  });
  d.route("POST", "/api/sites/([^/]+)/requirements/use-server", (m, b) => {
    const s = site(m[1]!);
    const i = id(b);
    const address = typeof b?.address === "string" ? b.address.trim() : "";
    if (!address) d.fail(400, "invalid_input", "Paste the server's address.", { address: "Paste the server's address." });
    known(s, i);
    const setting = (typeof b?.setting === "string" && b.setting) || linesFor(s).find((l) => l.id === i)?.action?.setting || "DATABASE_URL";
    d.setEnv(s, setting, address);
    const hostPort = /@([^/?]+)/.exec(address)?.[1] ?? address.replace(/^[a-z+]+:\/\//, "").split("/")[0]!;
    if (i === "extension:timescaledb") otherServer.set(s, hostPort);
    return view(s);
  });
  d.route("POST", "/api/sites/([^/]+)/requirements/use-command", (m, b) => {
    const s = site(m[1]!);
    const i = id(b);
    if (!i.startsWith("command:")) d.fail(409, "invalid_state", "This requirement has no command to use.");
    return view(s);
  });
  d.route("POST", "/api/requirements/install", async (_m, b) => {
    const i = id(b);
    if (i !== "program:ffmpeg") d.fail(409, "invalid_state", "NextServer has no winget package for this requirement.");
    const now = new Date().toISOString();
    const x: RequirementInstall = {
      wingetId: "Gyan.FFmpeg", title: "FFmpeg", command: WINGET("Gyan.FFmpeg"), state: "running",
      output: "Found FFmpeg [Gyan.FFmpeg] Version 7.1\nThis application is licensed to you by its owner.\nDownloading https://github.com/GyanD/codexffmpeg/releases/download/7.1/ffmpeg-7.1-full_build.zip\n",
      exitCode: null, message: null, startedAt: now, finishedAt: null,
    };
    installs.unshift(x);
    window.setTimeout(() => {
      x.state = "done";
      x.exitCode = 0;
      x.output += "Successfully verified installer hash\nExtracting archive...\nSuccessfully extracted archive\nStarting package install...\nPath environment variable modified; restart your shell to use the new value.\nCommand line alias added: \"ffmpeg\"\nSuccessfully installed\n";
      x.message = "FFmpeg is installed. Check again.";
      x.finishedAt = new Date().toISOString();
      ffmpegInstalled = true;
    }, 3500);
    return { ...x };
  });
  d.route("GET", "/api/requirements/installs", () => ({ installs: installs.map((x) => ({ ...x })) }));
}

/** Whether creating a site or importing is blocked by a cant_run line not marked Not needed. */
export function blockedBy(lines: RequirementLine[] | null | undefined, nn: unknown): string | null {
  const ids = Array.isArray(nn) ? (nn as string[]) : [];
  const open = (lines ?? []).filter((l) => l.blocking && !ids.includes(l.id));
  if (!open.length) return null;
  return open.length === 1 ? open[0]!.message : `${open[0]!.message.replace(/\.$/, "")} (and ${open.length - 1} more that can't run on Windows).`;
}
