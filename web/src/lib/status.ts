// All user-facing wording for states, steps and deploys lives here, so the
// dashboard, site header and deploy screens always say the same thing.

import type { Deploy, DeployStatus, DeploySummary, DeployTrigger, ProcessState, Site, SiteProcess, Source, StepName } from "../api/types";
import { formatDuration } from "./format";

export type Tone = "ok" | "bad" | "busy" | "idle";

const stepNames: Record<StepName, string> = {
  fetch: "Get code",
  install: "Install packages",
  build: "Build",
  release: "Release command",
  start: "Start",
  health: "Check it responds",
  swap: "Switch visitors over",
  background: "Restart background work",
  drain: "Stop old version",
  prune: "Clean up",
};

/** A step's name. A local folder's first step copies it: "Copy files". */
export const stepLabel = (name: StepName, kind?: Source["kind"]): string =>
  name === "fetch" && kind === "folder" ? "Copy files" : stepNames[name];

const stepDoing: Record<StepName, string> = {
  fetch: "Getting the code",
  install: "Installing packages",
  build: "Building",
  release: "Running the release command",
  start: "Starting the new version",
  health: "Checking it responds",
  swap: "Switching visitors over",
  background: "Restarting background work",
  drain: "Stopping the old version",
  prune: "Cleaning up",
};

export const triggerLabel = (t: DeployTrigger): string =>
  ({ create: "First deploy", manual: "Deploy", redeploy: "Redeploy", rollback: "Roll back", push: "Automatic deploy", import: "Import from Docker", retry: "Try again" })[t as string] ?? "Deploy";

/** A failed automatic deploy, as one line: "Automatic deploy #15 failed at “Build”". */
export const alertLine = (site: Site): string | null => {
  const a = site.alert;
  if (!a) return null;
  return a.step ? `Automatic deploy #${a.number} failed at “${stepLabel(a.step, site.source.kind)}”` : `Automatic deploy #${a.number} failed`;
};

export const deployStatusLabel: Record<DeployStatus, string> = {
  queued: "Waiting",
  running: "In progress",
  succeeded: "Done",
  failed: "Failed",
  cancelled: "Cancelled",
};

export const deployTone = (s: DeployStatus): Tone =>
  s === "succeeded" ? "ok" : s === "failed" ? "bad" : s === "cancelled" ? "idle" : "busy";

export interface SiteStatus {
  tone: Tone;
  label: string;
  /** One line saying what is happening, or null. */
  line: string | null;
  /** True when the line is a problem the user should act on. */
  alert: boolean;
}

function deployLine(d: DeploySummary, kind: Source["kind"]): string {
  if (d.status === "queued") return "Waiting for another site to finish building";
  if (d.step === "fetch" && kind === "folder") return "Copying files…";
  return d.step ? `${stepDoing[d.step]}…` : "Getting ready…";
}

function failedLine(d: DeploySummary, first: boolean, kind: Source["kind"]): string {
  const what = first ? "First deploy failed" : "Last update failed";
  return d.failedStep ? `${what} at “${stepLabel(d.failedStep, kind)}”` : what;
}

export function siteStatus(site: Site, now = Date.now()): SiteStatus {
  const last = site.lastDeploy;
  const lastFailed = last?.status === "failed";

  switch (site.state) {
    case "deploying": {
      const d = site.activeDeploy;
      const label = d?.trigger === "rollback" ? "Rolling back" : site.release ? "Updating" : "Setting up";
      return { tone: "busy", label, line: d ? deployLine(d, site.source.kind) : null, alert: false };
    }
    case "crashed": {
      const c = site.crash;
      const line = c ? `Crashed ${c.count} times in a row${c.exitCode !== null ? ` · exit code ${c.exitCode}` : ""}` : "Stopped working";
      return { tone: "bad", label: "Crashed", line, alert: true };
    }
    case "starting": {
      if (site.crash?.retryAt) {
        const secs = Math.max(0, Math.round((new Date(site.crash.retryAt).getTime() - now) / 1000));
        return { tone: "bad", label: "Restarting", line: `Crashed · trying again in ${secs} s`, alert: true };
      }
      return { tone: "busy", label: "Starting", line: null, alert: false };
    }
    case "stopping":
      return { tone: "busy", label: "Stopping", line: null, alert: false };
    case "stopped":
      if (site.alert) return { tone: "idle", label: "Stopped", line: alertLine(site), alert: true };
      if (lastFailed && last) return { tone: "idle", label: "Stopped", line: failedLine(last, !site.release, site.source.kind), alert: true };
      return { tone: "idle", label: "Stopped", line: null, alert: false };
    case "running": {
      if (site.alert) return { tone: "ok", label: "Running", line: alertLine(site), alert: true };
      if (lastFailed && last) return { tone: "ok", label: "Running", line: failedLine(last, false, site.source.kind), alert: true };
      if (site.warning?.code === "background_crashed") return { tone: "ok", label: "Running", line: `“${site.warning.process}” stopped working`, alert: true };
      if (site.pending) {
        return {
          tone: "ok",
          label: "Running",
          line: site.pending.action === "rebuild" ? "Changes saved · rebuild to apply" : "Changes saved · restart to apply",
          alert: false,
        };
      }
      const up = site.process ? `Up ${formatDuration(now - new Date(site.process.startedAt).getTime())}` : null;
      return { tone: "ok", label: "Running", line: up, alert: false };
    }
  }
}

export const versionLabel = (n: number) => `Version ${n}`;

/** The site's background processes (empty for sites with only a website). */
export const backgroundProcesses = (site: Site): SiteProcess[] => (site.processes ?? []).filter((p) => p.kind === "background");

const processStateLabel: Record<ProcessState, string> = {
  stopped: "Stopped",
  starting: "Starting",
  running: "Running",
  stopping: "Stopping",
  crashed: "Crashed",
};

/** Tone and word for one process. A process waiting to be restarted after a crash reads "Restarting". */
export function processStatus(p: SiteProcess): { tone: Tone; label: string } {
  if (p.state === "crashed") return { tone: "bad", label: "Crashed" };
  if (p.state === "starting" && p.crash?.retryAt) return { tone: "bad", label: "Restarting" };
  if (p.state === "running") return { tone: "ok", label: "Running" };
  if (p.state === "stopped") return { tone: "idle", label: "Stopped" };
  return { tone: "busy", label: processStateLabel[p.state] };
}

/**
 * How "Rebuild now" applies a pending rebuild. A redeploy rebuilds the
 * current version's code, which is enough for variables and commands; a
 * settings change (which may be a new source or branch) needs the latest
 * code, so it deploys that instead.
 */
export const rebuildWith = (site: Site): "deploy" | "redeploy" =>
  site.pending?.reasons.includes("settings") || !site.release ? "deploy" : "redeploy";

/** What one button should offer for a failed deploy. */
export type FixAction = "retry" | "settings" | "logs" | "env";

export function fixFor(d: Deploy): { action: FixAction; label: string } | null {
  if (d.status !== "failed") return null;
  // A Docker path in a setting: the fix is the setting, not the command.
  if (d.error?.missingPath) return { action: "env", label: "Open environment variables" };
  // Native modules with no ready-made build for this Node: the fix is the Node version.
  if (d.error?.nativeBuild) return { action: "settings", label: "Change the Node version" };
  switch (d.error?.code) {
    case "fetch_failed":
    case "source_problem":
      return { action: "settings", label: "Check the source" };
    case "release_failed":
      return { action: "settings", label: "Edit the release command" };
    case "script_missing":
      return d.error?.commandFix ? null : { action: "settings", label: "Open settings" };
    case "health_failed":
      return { action: "logs", label: "Open logs" };
    case "start_failed":
      return { action: "logs", label: "Open logs" };
    default:
      return { action: "retry", label: "Try again" };
  }
}

/** "Try again from Release" for a deploy that kept its build, else "Try again". */
export function retryLabel(d: Deploy, kind?: Source["kind"]): string {
  const step = d.retry?.resumeStep;
  return step ? `Try again from ${stepLabel(step, kind)}` : "Try again";
}
