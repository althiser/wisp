import { useEffect, useState } from "react";
import { Link } from "wouter";
import { ChevronDown, ChevronRight, ExternalLink } from "lucide-react";
import { api } from "../api/client";
import { invalidate, setData, useQuery } from "../api/store";
import type { RequirementInstall, RequirementLine, RequirementState, Site, SiteRequirements } from "../api/types";
import { Button, Card, Input, Problem, SectionTitle, Skeleton, StatusDot, cx } from "./ui";
import { ExtensionPackDialog } from "./PostgresVersions";
import { useAction } from "../lib/useAction";

// What an app needs (SPEC section 21, docs/api.md 5.9): one line per
// requirement with its state and at most one primary action.

const stateLabel: Record<RequirementState, string> = {
  ready: "Ready",
  provide: "NextServer can provide it",
  install: "Install on this server",
  another_server: "Use another server",
  cant_run: "Can't run on Windows",
  not_needed: "Not needed",
};

const stateTone = (s: RequirementState) => (s === "ready" ? "ok" : s === "cant_run" ? "bad" : s === "not_needed" ? "idle" : "busy");

/** Lines still needing something, given local acknowledgements. */
export function openLines(lines: RequirementLine[] | null | undefined, notNeeded: string[] = []): RequirementLine[] {
  return (lines ?? []).filter((l) => l.state !== "ready" && l.state !== "not_needed" && !notNeeded.includes(l.id));
}

/** Lines that block an import or a first deploy, given local acknowledgements. */
export function blockingLines(lines: RequirementLine[] | null | undefined, notNeeded: string[] = []): RequirementLine[] {
  return (lines ?? []).filter((l) => l.blocking && !notNeeded.includes(l.id));
}

/** The sentence a blocked import or Add site shows. */
export function blockingMessage(lines: RequirementLine[]): string | null {
  if (!lines.length) return null;
  return lines.length === 1 ? lines[0]!.message : `${lines[0]!.message.replace(/\.$/, "")} (and ${lines.length - 1} more that can't run on Windows).`;
}

/** The one-time warning before the first deploy while some lines are open. */
export function openWarning(n: number): string {
  return n === 1 ? "1 requirement is still open. The first deploy may fail until it is resolved." : `${n} requirements are still open. The first deploy may fail until they are resolved.`;
}

function Evidence({ line }: { line: RequirementLine }) {
  if (!line.evidence.length) return null;
  return (
    <details className="mt-1 text-[12.5px] text-muted">
      <summary className="cursor-pointer select-none hover:text-text">Where it was found</summary>
      <ul className="mt-1 flex flex-col gap-0.5">
        {line.evidence.map((e, i) => (
          <li key={i} className="break-all font-mono">
            {e.file ? `${e.file}${e.line ? `:${e.line}` : ""}` : ""}
            {e.text ? <span className="text-faint">{e.file ? "  " : ""}{e.text}</span> : null}
          </li>
        ))}
      </ul>
    </details>
  );
}

/** "Install with winget": the command in full before it runs, then its output. */
function WingetInstall({ line, onDone }: { line: RequirementLine; onDone?: () => void }) {
  const a = line.action!;
  const [asked, setAsked] = useState(false);
  const [run, setRun] = useState<RequirementInstall | null>(null);
  const act = useAction();
  useEffect(() => {
    if (run?.state !== "running") return;
    const t = window.setInterval(async () => {
      try {
        const list = await api.requirementInstalls();
        const cur = list.installs.find((x) => x.wingetId === a.wingetId);
        if (cur) setRun(cur);
        if (cur && cur.state !== "running") onDone?.();
      } catch {
        /* the next poll tries again */
      }
    }, 1500);
    return () => window.clearInterval(t);
  }, [run?.state, a.wingetId, onDone]);
  const start = () =>
    act.run("install", async () => {
      const x = await api.installRequirement(line.id);
      setRun(x);
      if (x.state !== "running") onDone?.();
    });
  return (
    <div className="mt-2 flex flex-col gap-2">
      {!asked && !run && (
        <Button size="sm" variant="secondary" className="self-start" onClick={() => setAsked(true)}>
          {a.label}
        </Button>
      )}
      {asked && !run && (
        <div className="flex flex-col gap-2 rounded-control border border-line bg-subtle px-3 py-2.5">
          <p className="text-[13px] text-muted">NextServer will run, as the service:</p>
          <code className="break-all font-mono text-[12.5px]">{a.command}</code>
          <div className="flex gap-2">
            <Button size="sm" variant="primary" busy={act.busy === "install"} onClick={() => void start()}>
              Install
            </Button>
            <Button size="sm" variant="ghost" onClick={() => setAsked(false)}>
              Cancel
            </Button>
          </div>
        </div>
      )}
      {run && (
        <div className="flex flex-col gap-1.5">
          <p className={cx("text-[13px] font-medium", run.state === "failed" ? "text-bad" : run.state === "done" ? "text-ok" : "text-accent-text")}>
            {run.state === "running" ? `Installing ${run.title}…` : (run.message ?? (run.state === "done" ? "Installed." : "The install failed."))}
          </p>
          <details open={run.state === "failed"} className="text-[12.5px]">
            <summary className="cursor-pointer select-none text-muted hover:text-text">Show details</summary>
            <code className="mt-1 block break-all font-mono text-faint">{run.command}</code>
            <pre className="mt-1 max-h-48 overflow-auto whitespace-pre-wrap rounded-control bg-subtle p-2 font-mono text-[12px]">{run.output || "No output yet."}</pre>
          </details>
        </div>
      )}
      {act.error && <p className="text-[13px] font-medium text-bad">{act.error.message}</p>}
    </div>
  );
}

function LineRow({
  line,
  notNeeded,
  onNotNeeded,
  action,
}: {
  line: RequirementLine;
  notNeeded: boolean;
  onNotNeeded?: (v: boolean) => void;
  action?: React.ReactNode;
}) {
  const state: RequirementState = notNeeded ? "not_needed" : line.state;
  return (
    <li className={cx("flex gap-3 px-5 py-3.5", state === "not_needed" && "opacity-60")}>
      <StatusDot tone={stateTone(state)} className="mt-1.5" />
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
          <p className="text-[14.5px] font-medium">
            {line.title}
            <span className={cx("ml-2 text-[12.5px] font-normal", state === "cant_run" ? "text-bad" : "text-muted")}>{stateLabel[state]}</span>
          </p>
          {onNotNeeded && state !== "ready" && (
            <button type="button" className="text-[12.5px] font-medium text-muted hover:text-text" onClick={() => onNotNeeded(!notNeeded)}>
              {notNeeded ? "Undo" : "Not needed"}
            </button>
          )}
        </div>
        <p className="text-[13.5px] text-muted">{line.message}</p>
        {line.found && state === "ready" && <p className="break-all text-[12.5px] text-faint">{line.found}</p>}
        {state !== "not_needed" && state !== "ready" && action}
        <Evidence line={line} />
      </div>
    </li>
  );
}

/** A preview action before the site exists: install now, or a link. */
function PreviewAction({ line }: { line: RequirementLine }) {
  const a = line.action;
  if (!a) return null;
  if (a.kind === "winget") return <WingetInstall line={line} />;
  if (a.kind === "download" && a.url)
    return (
      <a href={a.url} target="_blank" rel="noopener noreferrer" className="mt-1 inline-flex items-center gap-1 text-[13px] font-medium text-accent-text hover:underline">
        {a.label}
        <ExternalLink aria-hidden className="size-3.5" />
      </a>
    );
  if (a.kind === "postgres")
    return (
      <Link href="~/settings" className="mt-1 inline-block text-[13px] font-medium text-accent-text hover:underline">
        {a.label}
      </Link>
    );
  if (a.kind === "use_server") return <p className="mt-1 text-[13px] text-muted">Set the other server's address in {a.setting ?? "the site's settings"} after the site is made.</p>;
  return null;
}

/**
 * "What this app needs" before the first deploy (Add site, import review).
 * Not needed is kept here and sent with the create or import.
 */
export function WhatThisAppNeeds({
  lines,
  notNeeded,
  onNotNeeded,
}: {
  lines: RequirementLine[] | null | undefined;
  notNeeded: string[];
  onNotNeeded: (ids: string[]) => void;
}) {
  if (!lines?.length) return null;
  const blocked = blockingLines(lines, notNeeded);
  return (
    <section aria-label="What this app needs">
      <SectionTitle>What this app needs</SectionTitle>
      <Card tone={blocked.length ? "bad" : undefined}>
        <ul className="divide-y divide-line">
          {lines.map((l) => (
            <LineRow
              key={l.id}
              line={l}
              notNeeded={notNeeded.includes(l.id)}
              onNotNeeded={(v) => onNotNeeded(v ? [...notNeeded, l.id] : notNeeded.filter((x) => x !== l.id))}
              action={<PreviewAction line={l} />}
            />
          ))}
        </ul>
      </Card>
    </section>
  );
}

/** Use another server: paste the address; it is stored as the site's setting. */
function UseServer({ site, line, onDone }: { site: string; line: RequirementLine; onDone: (r: SiteRequirements) => void }) {
  const [open, setOpen] = useState(false);
  const [address, setAddress] = useState("");
  const act = useAction();
  const setting = line.action?.kind === "use_server" ? line.action.setting : line.setting;
  if (!open)
    return (
      <Button size="sm" variant="secondary" className="mt-2 self-start" onClick={() => setOpen(true)}>
        Use another server
      </Button>
    );
  return (
    <form
      className="mt-2 flex flex-col gap-2 sm:flex-row sm:items-center"
      onSubmit={(e) => {
        e.preventDefault();
        void act.run("server", async () => onDone(await api.useAnotherServer(site, line.id, address.trim(), setting)));
      }}
    >
      <Input
        mono
        autoFocus
        aria-label={`Address for ${setting ?? "the setting"}`}
        placeholder={line.name === "postgres" || line.kind === "extension" ? "postgres://user:password@host:5432/db" : "host:port or URL"}
        value={address}
        onChange={(e) => setAddress(e.target.value)}
      />
      <Button size="sm" type="submit" variant="primary" busy={act.busy === "server"} disabled={!address.trim()}>
        Save to {setting ?? "the setting"}
      </Button>
      {act.error && <p className="text-[13px] font-medium text-bad">{act.error.message}</p>}
    </form>
  );
}

/** The Requirements panel of the site page (anchor #requirements). */
export function RequirementsPanel({ site, compact = false }: { site: Site; compact?: boolean }) {
  const key = `requirements:${site.name}`;
  const q = useQuery<SiteRequirements>(key, () => api.requirements(site.name));
  const [packModal, setPackModal] = useState<{ database: string; pack: string } | null>(null);
  const [expanded, setExpanded] = useState(false);
  const act = useAction();
  const set = (r: SiteRequirements) => setData(key, r);
  // Re-read after each deploy.
  const deployId = site.lastDeploy?.id ?? null;
  useEffect(() => {
    if (deployId) invalidate(key);
  }, [deployId, key]);
  // Links to #requirements (deploy suggestions) land here once it has loaded.
  const loaded = !!q.data;
  useEffect(() => {
    if (loaded && window.location.hash === "#requirements") {
      setExpanded(true);
      document.getElementById("requirements")?.scrollIntoView({ block: "start" });
    }
  }, [loaded]);
  if (q.data && q.data.requirements.length === 0) return null;
  const openCount = q.data ? openLines(q.data.requirements).length : 0;
  const readyCount = q.data ? q.data.requirements.filter((l) => l.state === "ready").length : 0;
  const notNeededCount = q.data ? q.data.requirements.filter((l) => l.state === "not_needed").length : 0;
  const showCompact = compact && !!q.data && openCount === 0 && !expanded;
  const actionFor = (l: RequirementLine) => {
    const a = l.action;
    const nodes: React.ReactNode[] = [];
    if (a?.kind === "winget") nodes.push(<WingetInstall key="w" line={l} onDone={() => void act.run("check", async () => set(await api.checkRequirements(site.name)))} />);
    else if (a?.kind === "download" && a.url)
      nodes.push(
        <a key="d" href={a.url} target="_blank" rel="noopener noreferrer" className="mt-1 inline-flex items-center gap-1 text-[13px] font-medium text-accent-text hover:underline">
          {a.label}
          <ExternalLink aria-hidden className="size-3.5" />
        </a>,
      );
    else if (a?.kind === "redis")
      nodes.push(
        <Button key="r" size="sm" className="mt-2 self-start" busy={act.busy === `a:${l.id}`} onClick={() => void act.run(`a:${l.id}`, async () => { await api.enableRedis(site.name); set(await api.checkRequirements(site.name)); })}>
          {a.label}
        </Button>,
      );
    else if (a?.kind === "database")
      nodes.push(
        <Button key="db" size="sm" className="mt-2 self-start" busy={act.busy === `a:${l.id}`} onClick={() => void act.run(`a:${l.id}`, async () => { await api.createDatabase(site.name); set(await api.checkRequirements(site.name)); })}>
          {a.label}
        </Button>,
      );
    else if (a?.kind === "postgres")
      nodes.push(
        <Link key="pg" href="~/settings" className="mt-1 inline-block text-[13px] font-medium text-accent-text hover:underline">
          {a.label}
        </Link>,
      );
    else if (a?.kind === "pack" && a.pack)
      nodes.push(
        <Button
          key="pack"
          size="sm"
          className="mt-2 self-start"
          busy={act.busy === `a:${l.id}`}
          onClick={() =>
            void act.run(`a:${l.id}`, async () => {
              const db = await api.database(site.name);
              if (db.database) {
                setPackModal({ database: db.database.name, pack: a.pack! });
                return;
              }
              const created = await api.createDatabase(site.name);
              if (created.database) setPackModal({ database: created.database.name, pack: a.pack! });
            })
          }
        >
          {a.label}
        </Button>,
      );
    else if (a?.kind === "command")
      nodes.push(
        <div key="c" className="mt-2 flex flex-col gap-1.5">
          <code className="break-all font-mono text-[12.5px]">{a.command}</code>
          <Button size="sm" className="self-start" busy={act.busy === `a:${l.id}`} onClick={() => void act.run(`a:${l.id}`, async () => set(await api.useDockerCommand(site.name, l.id)))}>
            {a.label}
          </Button>
        </div>,
      );
    else if (a?.kind === "check")
      nodes.push(
        <Button key="k" size="sm" className="mt-2 self-start" busy={act.busy === "check"} onClick={() => void act.run("check", async () => set(await api.checkRequirements(site.name)))}>
          {a.label}
        </Button>,
      );
    if (l.useServer || a?.kind === "use_server") nodes.push(<UseServer key="s" site={site.name} line={l} onDone={set} />);
    return <div className="flex flex-col">{nodes}</div>;
  };
  if (showCompact) {
    const summaryParts: string[] = [];
    if (readyCount > 0) summaryParts.push(`${readyCount} ready`);
    if (notNeededCount > 0) summaryParts.push(`${notNeededCount} not needed`);
    return (
      <section id="requirements" className="scroll-mt-6">
        <button
          type="button"
          onClick={() => setExpanded(true)}
          aria-expanded={false}
          className="flex w-full items-center justify-between gap-3 rounded-control border border-line bg-surface/60 px-4 py-2.5 text-left text-[13px] text-muted transition-colors hover:bg-subtle hover:text-text"
        >
          <span className="flex items-center gap-2.5">
            <StatusDot tone="ok" />
            <span className="font-medium text-text">What this app needs</span>
            <span className="text-muted">· {summaryParts.join(" · ") || "All ready"}</span>
          </span>
          <ChevronRight aria-hidden className="size-4 shrink-0 text-faint" />
        </button>
      </section>
    );
  }
  return (
    <section id="requirements" className="scroll-mt-6">
      <SectionTitle
        action={
          q.data && (
            <div className="flex items-center gap-1">
              <Button size="sm" variant="ghost" busy={act.busy === "check"} onClick={() => void act.run("check", async () => set(await api.checkRequirements(site.name)))}>
                Check again
              </Button>
              {compact && openCount === 0 && (
                <Button size="sm" variant="ghost" icon={<ChevronDown aria-hidden className="size-3.5" />} onClick={() => setExpanded(false)}>
                  Hide
                </Button>
              )}
            </div>
          )
        }
      >
        What this app needs
      </SectionTitle>
      {act.error && <Problem className="mb-3" message={act.error.message} action="Try again" onAction={act.error.retry} />}
      {!q.data ? (
        q.error ? (
          <Problem message="The requirements couldn't be read." action="Try again" onAction={() => invalidate(key)} />
        ) : (
          <Skeleton className="h-24" />
        )
      ) : (
        <Card>
          <ul className="divide-y divide-line">
            {q.data.requirements.map((l) => (
              <LineRow
                key={l.id}
                line={l}
                notNeeded={l.state === "not_needed"}
                onNotNeeded={(v) => void act.run(`nn:${l.id}`, async () => set(await api.setRequirementNotNeeded(site.name, l.id, v)))}
                action={actionFor(l)}
              />
            ))}
          </ul>
        </Card>
      )}
      {packModal && (
        <ExtensionPackDialog
          database={packModal.database}
          pack={packModal.pack}
          onClose={() => {
            setPackModal(null);
            void act.run("check", async () => set(await api.checkRequirements(site.name)));
          }}
        />
      )}
    </section>
  );
}
