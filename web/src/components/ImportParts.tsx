// Pieces shared by the site page's import card and banner, the deploy
// page's import strip and the review's progress (SPEC section 25): the step
// list, the state wording and the actions with their confirmations. The UI
// offers only the actions an import lists.

import { useEffect, useState, type ReactNode } from "react";
import { Circle, CircleCheck, CircleMinus, CircleX, LoaderCircle } from "lucide-react";
import { api, errorMessage } from "../api/client";
import { Link, useLocation } from "wouter";
import { retryLabel } from "../lib/status";
import { forgetImport, storeImport, useCloudflare, useDeploy, useImport } from "../api/queries";
import type { Import, ImportAction, ImportStep, ImportSummary, PlanStop, Site } from "../api/types";
import { formatBytes, formatDuration, useNow } from "../lib/format";
import { Button, Card, Problem, Skeleton, cx } from "./ui";
import { Dialog, Disclosure, TypedConfirm } from "./overlay";
import { ProgressBar, StepList } from "./DeployProgress";
import { useLogStream } from "./LogView";

// ---- Words ----------------------------------------------------------------

export const roleLabel: Record<string, string> = {
  web: "website",
  background: "background process",
  database: "database",
  redis: "Redis",
  release: "release command",
};

/** Import states where a job runs. */
export const importRunning = (state: string) => state === "importing" || state === "switching" || state === "switching_back";

/**
 * Import states whose steps and actions the site's Overview shows in a card
 * (running, stopped, or waiting for Switch over); Switched over keeps its
 * actions in the banner.
 */
export const importCardShown = (state: string) => state !== "switched";

/** The import made its site: the review hands over to the site's page. */
export const importMadeSite = (imp: Import) =>
  imp.steps.some((s) => s.name === "site" && s.status === "done") || (imp.state !== "importing" && imp.state !== "import_failed");

/** The review page of an import (where it shows progress until the site exists). */
export function importReviewPath(imp: Import): string {
  return isIIS(imp)
    ? `/sites/new/iis/${encodeURIComponent(imp.iis?.site ?? imp.project)}`
    : `/sites/new/docker/${encodeURIComponent(imp.project)}`;
}

/** Import states that wait for the user to fix something. */
export const importStuck = (state: string) => ["import_failed", "port_busy", "switch_failed", "switch_back_failed"].includes(state);

/** A step's label from the full import, else its name. */
export function stepName(imp: Import | null | undefined, step: string | null): string {
  if (!step) return "";
  return imp?.steps.find((s) => s.name === step)?.label ?? step;
}

/** "a, b and c" */
export function andList(items: string[]): string {
  if (items.length <= 1) return items.join("");
  return `${items.slice(0, -1).join(", ")} and ${items[items.length - 1]}`;
}

/** Whether an import (or its summary) is from IIS rather than Docker. */
export const isIIS = (x: { kind?: string } | null | undefined) => x?.kind === "iis";

/** "IIS" or "Docker": what the import came from, for the wording. */
export const importSourceName = (x: { kind?: string } | null | undefined) => (isIIS(x) ? "IIS" : "Docker");

/** The size of a volume or database, or "Size unknown" when Docker doesn't report it. */
export const sizeText = (bytes: number) => (bytes >= 0 ? formatBytes(bytes) : "Size unknown");

// ---- Step list --------------------------------------------------------------

function StepIcon({ status }: { status: ImportStep["status"] }) {
  const cls = "size-5 shrink-0";
  switch (status) {
    case "running":
      return <LoaderCircle aria-hidden className={cx(cls, "text-accent ns-spin")} />;
    case "done":
      return <CircleCheck aria-hidden className={cx(cls, "text-ok ns-pop")} />;
    case "failed":
      return <CircleX aria-hidden className={cx(cls, "text-bad ns-pop")} />;
    case "skipped":
      return <CircleMinus aria-hidden className={cx(cls, "text-faint")} />;
    default:
      return <Circle aria-hidden className={cx(cls, "text-line-strong")} />;
  }
}

const statusWord: Record<string, string> = { pending: "not started", running: "in progress", done: "done", skipped: "skipped", failed: "failed" };

/**
 * The job's steps as a checklist, as the deploy screen shows a deploy's.
 * `body` adds content under a step (the deploy's own steps under "Build and
 * start").
 */
export function ImportSteps({ steps, label = "Import steps", body }: { steps: ImportStep[]; label?: string; body?: (s: ImportStep) => ReactNode }) {
  return (
    <ol className="flex flex-col" aria-label={label}>
      {steps.map((s, i) => {
        const last = i === steps.length - 1;
        return (
          <li key={s.name} className="relative flex gap-3.5 pb-4 last:pb-0">
            {!last && (
              <span
                aria-hidden
                className={cx("absolute left-[9.5px] top-6 bottom-0.5 w-px transition-colors duration-500", s.status === "done" ? "bg-ok-dot" : "bg-line")}
              />
            )}
            <StepIcon status={s.status} />
            <div className="min-w-0 flex-1">
              <p
                className={cx(
                  "text-[14.5px]",
                  s.status === "pending" || s.status === "skipped" ? "text-faint" : s.status === "failed" ? "font-semibold text-bad" : "text-text",
                  s.status === "running" && "font-semibold",
                )}
              >
                {s.label}
                <span className="sr-only">, {statusWord[s.status] ?? s.status}</span>
              </p>
              {s.message && <p className="mt-0.5 text-[13px] text-muted ns-fade-in">{s.message}</p>}
              {body?.(s)}
            </div>
          </li>
        );
      })}
    </ol>
  );
}

// ---- The import's deploy ------------------------------------------------------

/**
 * The import's deploy inside its "Build and start" step: the deploy's own
 * steps with their times, the latest log line while it runs, and "Watch the
 * build". `href` is the deploy's page (relative to the caller's router).
 */
export function ImportDeploy({ site, deployId, href }: { site: string; deployId: string; href: string }) {
  const q = useDeploy(site, deployId);
  const d = q.data;
  const active = !!d && (d.status === "queued" || d.status === "running");
  const now = useNow(1000);
  const log = useLogStream(active ? `/sites/${encodeURIComponent(site)}/deploys/${encodeURIComponent(deployId)}/stream` : null);
  const last = [...log.lines].reverse().find((l) => l.text.trim() !== "");
  if (!d) return null;
  const elapsed = d.durationMs ?? (d.startedAt ? now - new Date(d.startedAt).getTime() : null);
  return (
    <div className="mt-3 flex flex-col gap-3 rounded-control border border-line bg-surface px-3.5 py-3 ns-fade-in" aria-label={`Deploy #${d.number}`}>
      <div className="flex items-baseline justify-between gap-3">
        <p className="text-[13.5px] font-medium">
          Deploy #{d.number}
          <span className="font-normal text-muted">
            {d.status === "queued"
              ? d.queuePosition
                ? ` · waiting for ${d.queuePosition === 1 ? "another build" : `${d.queuePosition} other builds`}`
                : " · waiting to start"
              : d.status === "running"
                ? " · building"
                : d.status === "succeeded"
                  ? " · done"
                  : d.status === "failed"
                    ? " · failed"
                    : " · cancelled"}
          </span>
        </p>
        {elapsed !== null && <span className="shrink-0 text-[13px] tabular-nums text-faint">{formatDuration(elapsed)}</span>}
      </div>
      {active && <ProgressBar deploy={d} />}
      <StepList deploy={d} now={now} />
      {active && d.stall && <p className="text-[13px] font-medium text-text">{d.stall.message}</p>}
      {active && last && (
        <p className="truncate font-mono text-[12.5px] text-muted" title={last.text} aria-live="polite">
          {last.text}
        </p>
      )}
      <Link href={href} className="self-start text-sm font-medium text-accent-text hover:underline">
        {active ? "Watch the build" : "Open the deploy's log"}
      </Link>
    </div>
  );
}

/** The deploy step's body for ImportSteps: the deploy once it is queued. */
export function importDeployBody(site: string, hrefOf: (deployId: string) => string) {
  return (s: ImportStep): ReactNode =>
    s.name === "deploy" && s.deployId && s.status !== "pending" ? <ImportDeploy site={site} deployId={s.deployId} href={hrefOf(s.deployId)} /> : null;
}

// ---- Actions ----------------------------------------------------------------

type Dialogs = "switch_over" | "switch_back" | "done" | "remove" | null;

/**
 * The buttons for an import's actions, in a fixed order, with their
 * confirmations. `imp` (the full import) adds the details the dialogs list;
 * without it they fall back to the summary's container names.
 */
export function ImportActions({
  summary,
  imp,
  site,
  localUrl,
  onRemoved,
  onRetried,
  size = "sm",
}: {
  summary: ImportSummary | Import;
  imp: Import | null | undefined;
  site: string;
  localUrl?: string;
  onRemoved?: () => void;
  /** After Try again started the job again. */
  onRetried?: () => void;
  size?: "sm" | "md";
}) {
  const [open, setOpen] = useState<Dialogs>(null);
  const [busy, setBusy] = useState<ImportAction | null>(null);
  const [error, setError] = useState<{ action: ImportAction; message: string } | null>(null);
  const id = summary.id;
  const actions = summary.actions;
  const iis = isIIS(summary) || isIIS(imp);
  const from = iis ? "IIS" : "Docker";
  const pm2Name = imp?.iis?.pm2?.name ?? null;

  async function run(action: ImportAction, fn: () => Promise<Import | void>, close = true) {
    setBusy(action);
    setError(null);
    try {
      const r = await fn();
      if (r) storeImport(r);
      if (close) setOpen(null);
      return true;
    } catch (e) {
      setError({ action, message: errorMessage(e) });
      return false;
    } finally {
      setBusy(null);
    }
  }

  const dialogError = (a: ImportAction) => (error?.action === a ? error.message : null);
  // A deploy that failed after its build: Try again resumes it ("Try again from Release").
  const failedDeploy = imp?.steps.find((s) => s.name === "deploy" && s.status === "failed")?.deployId ?? null;
  const has = (a: ImportAction) => actions.includes(a);
  const order: [ImportAction, ReactNode][] = [];
  // After a stop, Try again is the main way on; otherwise Switch over is.
  if (has("retry"))
    order.push([
      "retry",
      <Button
        key="rt"
        size={size}
        variant="primary"
        busy={busy === "retry"}
        onClick={() => void run("retry", () => api.retryImport(id)).then((ok) => ok && onRetried?.())}
      >
        {failedDeploy ? <RetryLabel site={site} deployId={failedDeploy} /> : "Try again"}
      </Button>,
    ]);
  if (has("switch_over"))
    order.push([
      "switch_over",
      <Button key="so" size={size} variant={has("retry") ? "secondary" : "primary"} onClick={() => setOpen("switch_over")}>
        Switch over
      </Button>,
    ]);
  if (has("switch_back"))
    order.push([
      "switch_back",
      <Button key="sb" size={size} onClick={() => setOpen("switch_back")}>
        Switch back
      </Button>,
    ]);
  if (has("done"))
    order.push([
      "done",
      <Button key="dn" size={size} onClick={() => setOpen("done")}>
        Done with {from}
      </Button>,
    ]);
  if (has("remove"))
    order.push([
      "remove",
      <Button key="rm" size={size} variant="ghost" onClick={() => setOpen("remove")}>
        Remove this import
      </Button>,
    ]);

  if (order.length === 0) return null;
  return (
    <>
      <div className="flex flex-wrap items-center gap-2">{order.map(([, b]) => b)}</div>
      {error && error.action === "retry" && (
        <p role="alert" className="text-[13.5px] font-medium text-bad">
          {error.message}
        </p>
      )}

      <SwitchOverDialog
        iis={iis}
        open={open === "switch_over"}
        onClose={() => setOpen(null)}
        summary={summary}
        imp={imp}
        site={site}
        busy={busy === "switch_over"}
        error={dialogError("switch_over")}
        onConfirm={() => void run("switch_over", () => api.switchOver(id, site))}
      />

      <Dialog
        open={open === "switch_back"}
        onClose={() => setOpen(null)}
        title={`Switch back to ${from}?`}
        footer={
          <>
            <Button onClick={() => setOpen(null)}>Cancel</Button>
            <Button variant="primary" busy={busy === "switch_back"} onClick={() => void run("switch_back", () => api.switchBack(id))}>
              Switch back
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3 text-[14.5px] text-muted">
          {iis ? (
            <p>
              The domains move back, the IIS site starts again{pm2Name ? <>, and PM2 restarts {pm2Name}</> : null}. HTTPS on this server is put back as it was.
            </p>
          ) : (
            <p>The domains move back and the Docker containers start again with their own restart policies.</p>
          )}
          <p className="font-medium text-text">
            Anything written to {site} since Switch over is not copied back to {from}.
          </p>
          {dialogError("switch_back") && (
            <p role="alert" className="text-[13.5px] font-medium text-bad">
              {dialogError("switch_back")}
            </p>
          )}
        </div>
      </Dialog>

      <Dialog
        open={open === "done"}
        onClose={() => setOpen(null)}
        title={`Done with ${from}?`}
        footer={
          <>
            <Button onClick={() => setOpen(null)}>Cancel</Button>
            <Button
              variant="primary"
              busy={busy === "done"}
              onClick={() =>
                void run("done", async () => {
                  await api.doneWithDocker(id);
                  forgetImport(id);
                })
              }
            >
              Done with {from}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3 text-[14.5px] text-muted">
          <p>
            This affects only the import of <span className="font-medium text-text">{site}</span>: NextServer forgets it, and Switch back will no longer be offered for this site.
          </p>
          <p>{iis ? "The IIS site and the PM2 app stay stopped. Nothing is deleted in IIS or PM2." : "The Docker containers stay stopped. Nothing is deleted in Docker."}</p>
          {dialogError("done") && (
            <p role="alert" className="text-[13.5px] font-medium text-bad">
              {dialogError("done")}
            </p>
          )}
        </div>
      </Dialog>

      <TypedConfirm
        open={open === "remove"}
        onClose={() => setOpen(null)}
        title="Remove this import?"
        body={
          <div className="flex flex-col gap-3">
            <p>
              The site <span className="font-medium text-text">{site}</span>
              {localUrl ? <> ({localUrl.replace(/^https?:\/\//, "")})</> : null}
              {iis ? " is deleted" : ", its database and the files copied into it are deleted"}. This can't be undone.
            </p>
            <p>{iis ? "IIS and PM2 aren't touched: the IIS site keeps running." : "Docker isn't touched: the Docker site keeps running."}</p>
          </div>
        }
        word={site}
        action="Remove import"
        busy={busy === "remove"}
        error={dialogError("remove")}
        onConfirm={() =>
          void run("remove", async () => {
            await api.removeImport(id, site);
            forgetImport(id);
          }).then((ok) => {
            if (ok) onRemoved?.();
          })
        }
      />
    </>
  );
}

/** Switch over's confirmation: what it stops and what happens, then the site's name. */
function SwitchOverDialog({
  iis,
  open,
  onClose,
  summary,
  imp,
  site,
  busy,
  error,
  onConfirm,
}: {
  iis: boolean;
  open: boolean;
  onClose: () => void;
  summary: ImportSummary | Import;
  imp: Import | null | undefined;
  site: string;
  busy: boolean;
  error: string | null;
  onConfirm: () => void;
}) {
  const cf = useCloudflare().data;
  const plan = imp?.plan;
  const stops: PlanStop[] | null = plan?.stop ?? null;
  const fallbackStops = "stops" in summary ? summary.stops : [];
  const domains = imp?.choices.domains ?? [];
  const copiesDb = !!plan?.database && !imp?.choices.withoutDatabase && plan.database.verdict === "ok";
  const volumes = (plan?.volumes ?? []).filter((v) => imp?.choices.volumes[v.name] ?? v.copy);
  const shared = plan?.database?.shared ? plan.database.container : null;
  const copied = copiesDb && volumes.length ? "The database and files are" : copiesDb ? "The database is" : volumes.length ? "The files are" : null;

  if (iis) {
    const p = imp?.iis ?? null;
    const blocking = [...new Set((p?.conflicts ?? []).filter((c) => !c.importing).map((c) => c.site))];
    return (
      <TypedConfirm
        open={open}
        onClose={onClose}
        wide
        primary
        title="Switch over from IIS?"
        body={
          <div className="flex flex-col gap-4">
            <div>
              <p className="mb-1.5 font-medium text-text">These stop</p>
              <ul className="flex flex-col gap-1">
                {fallbackStops.map((s) => (
                  <li key={s} className="text-[13.5px] text-text">
                    {s}
                  </li>
                ))}
              </ul>
            </div>
            <ul className="flex list-disc flex-col gap-1.5 pl-5">
              {p?.pm2 && <li>PM2 saves its list, so {p.pm2.name} stays stopped after a restart.</li>}
              <li>The IIS site is set not to start automatically.</li>
              {p?.https && (
                <li>
                  HTTPS on this server starts on port {p.https.port}
                  {p.https.address ? ` at ${p.https.address}` : ""}, with the certificates IIS used.
                </li>
              )}
              {domains.length > 0 && (
                <li>
                  {andList(domains)} {domains.length > 1 ? "move" : "moves"} to {site}.
                </li>
              )}
              {blocking.length > 0 && (
                <li className="text-bad">
                  {andList(blocking)} {blocking.length > 1 ? "use" : "uses"} the same port, so Switch over waits and then stops.
                </li>
              )}
              <li>Switch back undoes all of this.</li>
            </ul>
          </div>
        }
        word={site}
        action="Switch over"
        busy={busy}
        error={error}
        onConfirm={onConfirm}
      />
    );
  }

  return (
    <TypedConfirm
      open={open}
      onClose={onClose}
      wide
      primary
      title="Switch over from Docker?"
      body={
        <div className="flex flex-col gap-4">
          <div>
            <p className="mb-1.5 font-medium text-text">These Docker containers stop</p>
            <ul className="flex flex-col gap-1">
              {stops
                ? stops.map((c) => (
                    <li key={c.containerId || c.container} className="flex flex-wrap items-baseline gap-x-2">
                      <span className="font-mono text-[13px] text-text">{c.container}</span>
                      <span className="text-[13px]">{roleLabel[c.role] ?? c.role}</span>
                    </li>
                  ))
                : fallbackStops.map((s) => (
                    <li key={s} className="font-mono text-[13px] text-text">
                      {s}
                    </li>
                  ))}
            </ul>
            {shared && <p className="mt-1.5 text-[13px]">{shared} keeps running: another Docker project uses it.</p>}
          </div>
          <ul className="flex list-disc flex-col gap-1.5 pl-5">
            {copied && (
              <li>
                {copied} copied again, so nothing written in the meantime is lost. {site} stops during the copy.
              </li>
            )}
            <li>Their restart policy is set to “no”, so Docker doesn't start them again after a restart.</li>
            {domains.length > 0 && (
              <li>
                {andList(domains)} {domains.length > 1 ? "move" : "moves"} to {site}.
                {cf?.method ? " A Cloudflare record that points at another tunnel is pointed at NextServer." : ""}
              </li>
            )}
            <li>Switch back undoes all of this.</li>
          </ul>
        </div>
      }
      word={site}
      action="Switch over"
      busy={busy}
      error={error}
      onConfirm={onConfirm}
    />
  );
}

/** "Try again from Release" when the import's failed deploy kept its build. */
function RetryLabel({ site, deployId }: { site: string; deployId: string }) {
  const q = useDeploy(site, deployId);
  return <>{q.data ? retryLabel(q.data) : "Try again"}</>;
}

// ---- Where the import shows (SPEC section 25) --------------------------------

const cardTitle: Record<string, (from: string) => string> = {
  importing: (from) => `Importing from ${from}`,
  import_failed: () => "Import steps",
  imported: (from) => `Imported from ${from}`,
  switching: () => "Switching over",
  switching_back: (from) => `Switching back to ${from}`,
  port_busy: () => "Switch over steps",
  switch_failed: () => "Switch over steps",
  switch_back_failed: () => "Switch back steps",
};

/**
 * The site's Overview card for its import: the steps (the deploy's own
 * steps under "Build and start") and the actions, while the import runs,
 * stopped, or waits for Switch over. The banner above says where it stands.
 */
export function ImportCard({ site }: { site: Site }) {
  const summary = site.import;
  const q = useImport(summary?.id ?? null);
  const imp = q.data;
  const [, navigate] = useLocation();
  if (!summary || !importCardShown(summary.state)) return null;
  if (!imp) return q.error ? null : <Skeleton className="h-40 w-full" />;
  const from = importSourceName(imp);
  const reviewAgain = imp.error?.code === "changed";
  const list = isIIS(imp) ? "/sites/new/iis" : "/sites/new/docker";
  const label = imp.state === "switching_back" || imp.state === "switch_back_failed" ? "Switch back steps" : imp.state.startsWith("switch") || imp.state === "port_busy" ? "Switch over steps" : "Import steps";
  return (
    <section aria-label={label}>
      <Card className="flex flex-col gap-5 px-5 py-5 sm:px-6">
        <h2 className="text-[15px] font-semibold text-text">{(cardTitle[imp.state] ?? (() => "Import steps"))(from)}</h2>
        <ImportSteps steps={imp.steps} label={label} body={importDeployBody(site.name, (id) => `/deploys/${encodeURIComponent(id)}`)} />
        <ImportActions
          summary={summary}
          imp={imp}
          site={site.name}
          size="md"
          localUrl={site.localUrl}
          onRemoved={() => navigate(reviewAgain ? `~${list}/${encodeURIComponent(imp.project)}` : `~${list}`)}
        />
        {(imp.skipped ?? []).length > 0 && (
          <Disclosure label="Files that weren't copied" summary={String((imp.skipped ?? []).length)}>
            <ul className="flex flex-col gap-0.5">
              {(imp.skipped ?? []).map((x) => (
                <li key={x} className="break-all font-mono text-[12.5px] text-muted">
                  {x}
                </li>
              ))}
            </ul>
          </Disclosure>
        )}
        {(imp.previous ?? []).length > 0 && (
          <Disclosure label="Earlier files kept in">
            <ul className="flex flex-col gap-0.5">
              {(imp.previous ?? []).map((x) => (
                <li key={x} className="break-all font-mono text-[12.5px] text-muted">
                  {x}
                </li>
              ))}
            </ul>
          </Disclosure>
        )}
      </Card>
    </section>
  );
}

/**
 * The deploy page's strip for a deploy that is part of the site's import:
 * "Part of the import from Docker · Try again · Remove this import".
 */
export function ImportStrip({ site, importId }: { site: Site; importId: string }) {
  const summary = site.import && site.import.id === importId ? site.import : null;
  const imp = useImport(summary?.id ?? null).data;
  const [, navigate] = useLocation();
  if (!summary) return null;
  const from = importSourceName(summary);
  const actions = summary.actions.filter((a) => a === "retry" || a === "remove");
  return (
    <section
      aria-label={`Import from ${from}`}
      className="flex flex-col gap-2 rounded-card border border-line bg-accent-soft px-4 py-2.5 sm:flex-row sm:items-center sm:justify-between sm:gap-4"
    >
      <p className="text-[14px] text-text">
        Part of the{" "}
        <Link href="/" className="font-medium text-accent-text hover:underline">
          import from {from}
        </Link>
      </p>
      <ImportActions
        summary={{ ...summary, actions }}
        imp={imp}
        site={site.name}
        localUrl={site.localUrl}
        onRetried={() => navigate("/")}
        onRemoved={() => navigate(isIIS(summary) ? "~/sites/new/iis" : "~/sites/new/docker")}
      />
    </section>
  );
}

/**
 * The review page's progress once the import started, until the import
 * made its site; then the site's page takes over. A stop before that (the
 * project changed, GitHub can't be read) shows here with its actions.
 */
export function ImportStarting({ id }: { id: string }) {
  const q = useImport(id);
  const imp = q.data;
  const [, navigate] = useLocation();
  const made = !!imp && importMadeSite(imp);
  const site = imp?.site;
  useEffect(() => {
    if (made && site) navigate(`~/sites/${encodeURIComponent(site)}`, { replace: true });
  }, [made, site, navigate]);
  if (imp === null || (imp === undefined && q.error?.code === "not_found")) {
    return <Problem message="This import is no longer kept." />;
  }
  if (!imp || made) {
    return (
      <Card className="flex flex-col gap-4 px-5 py-6 sm:px-8">
        <Skeleton className="h-5 w-48" />
        <Skeleton className="h-24 w-full" />
      </Card>
    );
  }
  const from = importSourceName(imp);
  return (
    <div className="flex flex-col gap-4">
      {imp.error && (
        <Problem
          message={
            <>
              {imp.error.step ? `${stepName(imp, imp.error.step)} failed` : "The import stopped"}
              <span className="mt-0.5 block font-normal text-text">{imp.error.message}</span>
            </>
          }
        />
      )}
      <Card className="flex flex-col gap-5 px-5 py-5 sm:px-6">
        <div>
          <h2 className="text-[15px] font-semibold text-text">Importing as {imp.site}</h2>
          {imp.state === "importing" && <p className="mt-0.5 text-[13.5px] text-muted">The {from} site keeps running.</p>}
        </div>
        <ImportSteps steps={imp.steps} />
        <ImportActions
          summary={imp}
          imp={imp}
          site={imp.site}
          size="md"
          onRemoved={() => navigate(isIIS(imp) ? "~/sites/new/iis" : "~/sites/new/docker")}
        />
      </Card>
    </div>
  );
}

/** /imports/<id>: the site's page, or the review while the import has not made its site yet. */
export function ImportRedirect({ id }: { id: string }) {
  const q = useImport(id);
  const imp = q.data;
  const [, navigate] = useLocation();
  useEffect(() => {
    if (!imp) return;
    navigate(importMadeSite(imp) ? `/sites/${encodeURIComponent(imp.site)}` : `${importReviewPath(imp)}?import=${encodeURIComponent(imp.id)}`, { replace: true });
  }, [imp, navigate]);
  if (imp === null || (imp === undefined && q.error?.code === "not_found")) {
    return (
      <div className="flex flex-col items-center gap-4 py-20 text-center">
        <h1 className="text-xl font-semibold">This import is no longer kept</h1>
        <div className="flex gap-4">
          <Link href="/sites/new/docker" className="text-sm font-medium text-accent-text hover:underline">
            Sites in Docker
          </Link>
          <Link href="/sites/new/iis" className="text-sm font-medium text-accent-text hover:underline">
            Sites in IIS
          </Link>
        </div>
      </div>
    );
  }
  return <Skeleton className="mx-auto h-56 w-full max-w-2xl" />;
}
