import { useState } from "react";
import { Link, useLocation } from "wouter";
import { ArrowUpRight, CircleCheck, Eraser, Play, RotateCw, Square } from "lucide-react";
import { api } from "../../api/client";
import { storeDeploy, storeSite, useDeploy, usePublicHosts } from "../../api/queries";
import type { Site } from "../../api/types";
import { Button, ButtonLink, Card, Notice, Problem, SectionTitle, StatusDot, cx } from "../../components/ui";
import { ProgressBar } from "../../components/DeployProgress";
import { formatBytes, formatDuration, shortSha, timeAgo, useNow } from "../../lib/format";
import { HttpsAlerts } from "../../components/HttpsAlerts";
import { alertLine, backgroundProcesses, processStatus, rebuildWith, stepLabel, versionLabel } from "../../lib/status";
import { typeLabel } from "../../lib/source";
import { useAction } from "../../lib/useAction";
import { ImportCard, importCardShown } from "../../components/ImportParts";
import { SuggestionList } from "../../components/Suggestions";
import { RequirementsPanel } from "../../components/Requirements";
import { SiteRedirectsCard } from "../../components/SiteRedirectsCard";

export function Overview({ site }: { site: Site }) {
  const now = useNow(1000);
  const [, navigate] = useLocation();
  const act = useAction();
  const publicHostsQuery = usePublicHosts(site.name);
  const publicHosts = (publicHostsQuery.data ?? []).filter((h) => h.state === "public");
  const [purgedHosts, setPurgedHosts] = useState<string[] | null>(null);

  const purgeAllPublic = () =>
    void act.run("purge", async () => {
      setPurgedHosts(null);
      for (const h of publicHosts) {
        await api.purgePublicCache(site.name, h.hostname);
      }
      setPurgedHosts(publicHosts.map((h) => h.hostname));
    });

  const call = (id: string, fn: () => Promise<Site>) =>
    act.run(id, async () => {
      storeSite(await fn());
    });
  const deploy = (id: "deploy" | "redeploy") =>
    act.run(id, async () => {
      const r = await (id === "deploy" ? api.deploy(site.name) : api.redeploy(site.name));
      storeSite(r.site);
      storeDeploy(r.deploy);
      navigate(`/deploys/${r.deploy.id}`);
    });

  const s = site.state;
  // A crashed site is restarted from the problem banner, not from here.
  const canStart = s === "stopped" && !!site.release;
  const canStop = s === "running" || s === "starting" || s === "stopping";
  const canRestart = s === "running" || s === "starting" || s === "crashed";
  const isStatic = site.type === "static";
  // Served live from its source folder: there is nothing to deploy for new files.
  const liveFolder = site.release?.liveFolder ?? null;
  const lastFailed = site.lastDeploy?.status === "failed" && s !== "deploying";
  // The import's card (SPEC 25) shows its deploy and its failure; nothing here repeats them.
  const importCard = !!site.import && importCardShown(site.import.state);
  const installedAndRunning = !!site.release && s === "running";

  return (
    <div className="flex flex-col gap-8">
      {act.error && <Problem message={act.error.message} action="Try again" onAction={act.error.retry} />}

      {importCard && <ImportCard site={site} />}

      {s === "crashed" && (
        <div className="flex flex-col gap-2">
          <Problem
            message="This site kept crashing, so NextServer stopped trying."
            action="Restart"
            busy={act.busy === "restart"}
            onAction={() => void call("restart", () => api.restart(site.name))}
            secondary={
              <ButtonLink href="/logs" size="sm" variant="ghost">
                Open logs
              </ButtonLink>
            }
          />
          <SuggestionList site={site} suggestions={site.crash?.suggestions ?? []} />
        </div>
      )}

      {site.alert && s !== "deploying" && (
        <Problem
          message={
            <>
              {alertLine(site)}
              <span className="mt-0.5 block font-normal text-text">{site.alert.message}</span>
            </>
          }
          action="Open the log"
          onAction={() => navigate(`/deploys/${site.alert!.deployId}`)}
        />
      )}

      <HttpsAlerts site={site.name} />

      {(site.redirects?.length ?? 0) > 0 && <SiteRedirectsCard site={site} />}

      {lastFailed && site.lastDeploy && !site.alert && !importCard && (
        <Problem
          message={
            site.release && liveFolder
              ? `The last update failed. The site still serves ${liveFolder}.`
              : site.release
              ? `The last update failed. Visitors still see ${versionLabel(site.release.number).toLowerCase()}.`
              : "The first deploy failed, so the site isn't running yet."
          }
          action="See what happened"
          onAction={() => navigate(`/deploys/${site.lastDeploy!.id}`)}
        />
      )}

      {site.activeDeploy && !(importCard && site.import?.state === "importing") && <ActiveDeploy site={site} />}

      {site.pending && s !== "deploying" && (
        <Notice
          action={
            site.pending.action === "restart" ? (
              <Button size="sm" variant="primary" busy={act.busy === "restart"} onClick={() => void call("restart", () => api.restart(site.name))}>
                Restart now
              </Button>
            ) : (
              <Button size="sm" variant="primary" busy={act.busy === rebuildWith(site)} onClick={() => void deploy(rebuildWith(site))}>
                {site.config.liveFolder ? "Apply now" : "Rebuild now"}
              </Button>
            )
          }
        >
          {site.pending.action === "restart"
            ? "Restart the site to use your saved changes."
            : site.config.liveFolder
              ? "Apply your saved changes to the site."
              : "Rebuild the site to use your saved changes."}
        </Notice>
      )}

      <section aria-label="Controls" className="flex flex-wrap gap-2 empty:hidden">
        {site.serving && (
          <ButtonLink href={site.localUrl} external variant="primary" icon={<ArrowUpRight aria-hidden className="size-4" />}>
            Open site
          </ButtonLink>
        )}
        {canStart && (
          <Button
            variant={site.serving ? "secondary" : "primary"}
            icon={<Play aria-hidden className="size-4" />}
            busy={act.busy === "start"}
            onClick={() => void call("start", () => api.start(site.name))}
          >
            Start
          </Button>
        )}
        {!site.release && s === "stopped" && (
          <Button variant="primary" busy={act.busy === "deploy"} onClick={() => void deploy("deploy")}>
            Deploy
          </Button>
        )}
        {canRestart && !isStatic && s !== "crashed" && (
          <Button icon={<RotateCw aria-hidden className="size-4" />} busy={act.busy === "restart"} onClick={() => void call("restart", () => api.restart(site.name))}>
            Restart
          </Button>
        )}
        {canStop && (
          <Button icon={<Square aria-hidden className="size-3.5" />} busy={act.busy === "stop" || s === "stopping"} onClick={() => void call("stop", () => api.stop(site.name))}>
            Stop
          </Button>
        )}
        {publicHosts.length > 0 && (
          <Button
            icon={<Eraser aria-hidden className="size-4" />}
            busy={act.busy === "purge"}
            onClick={purgeAllPublic}
            title={`Purge Cloudflare cache for ${publicHosts.map((h) => h.hostname).join(", ")}`}
          >
            Purge Cloudflare cache
          </Button>
        )}
      </section>

      {purgedHosts && !act.error && (
        <p role="status" className="-mt-4 flex items-center gap-1.5 text-[13.5px] text-ok ns-fade-in">
          <CircleCheck aria-hidden className="size-4 shrink-0" />
          Purged Cloudflare cache for {purgedHosts.join(", ")}.
        </p>
      )}

      {backgroundProcesses(site).length > 0 && (
        <Processes
          site={site}
          now={now}
          busy={act.busy}
          onRestart={(p) => void call(`proc:${p}`, () => api.restartProcess(site.name, p))}
        />
      )}

      {!installedAndRunning && <RequirementsPanel site={site} />}

      <section>
        <SectionTitle>{liveFolder ? "Serving" : "Current version"}</SectionTitle>
        <Card className="px-5 py-4">
          {site.release && liveFolder ? (
            <div className="flex flex-col gap-1 sm:flex-row sm:items-center sm:justify-between sm:gap-6">
              <div className="min-w-0">
                <p className="font-medium">Serving live from the folder</p>
                <p className="break-all font-mono text-[13px] text-muted">{liveFolder}</p>
                <p className="mt-1 text-[14px] text-muted">Files you add or change there go live right away. No deploy needed.</p>
              </div>
              <p className="shrink-0 text-[13.5px] text-muted">
                Since {timeAgo(site.release.createdAt, now)} ·{" "}
                <Link href="/settings" className="font-medium text-accent-text hover:underline">
                  Settings
                </Link>
              </p>
            </div>
          ) : site.release ? (
            <div className="flex flex-col gap-1 sm:flex-row sm:items-center sm:justify-between sm:gap-6">
              <div className="min-w-0">
                <p className="font-medium">
                  {versionLabel(site.release.number)}
                  {site.release.commit && <span className="ml-2 font-mono text-[13px] font-normal text-muted">{shortSha(site.release.commit.sha)}</span>}
                </p>
                {site.release.commit && <p className="truncate text-[14px] text-muted">{site.release.commit.message}</p>}
              </div>
              <p className="shrink-0 text-[13.5px] text-muted">
                Deployed {timeAgo(site.release.createdAt, now)} ·{" "}
                <Link href="/deploys" className="font-medium text-accent-text hover:underline">
                  History
                </Link>
              </p>
            </div>
          ) : (
            <p className="text-muted">Nothing deployed yet.</p>
          )}
        </Card>
      </section>

      {!isStatic && (
        <section>
          <SectionTitle>Resources</SectionTitle>
          <dl className="grid grid-cols-2 gap-3 sm:grid-cols-4">
            <Stat label="Memory" value={site.process ? formatBytes(site.process.memoryBytes) : null} />
            <Stat label="CPU" value={site.process ? `${site.process.cpuPercent.toFixed(1)}%` : null} />
            <Stat label="Up for" value={site.process ? formatDuration(now - new Date(site.process.startedAt).getTime()) : null} />
            <Stat
              label="Restarts"
              value={site.process ? String(site.process.restarts) : site.crash ? String(site.crash.count) : null}
              bad={(site.process?.restarts ?? 0) > 0 || !!site.crash}
            />
          </dl>
        </section>
      )}

      <section>
        <SectionTitle>Details</SectionTitle>
        <Card>
          <dl className="divide-y divide-line text-[14.5px]">
            <Row label="Type" value={typeLabel[site.type]} />
            <Row label="Source" value={site.source.kind === "folder" ? site.source.path : `${site.source.url.replace("https://", "")} · ${site.source.branch}`} mono />
            {site.process && <Row label="Internal port" value={String(site.process.port)} mono />}
          </dl>
        </Card>
      </section>

      {installedAndRunning && <RequirementsPanel site={site} compact />}
    </div>
  );
}

/** The website and each background process, one compact row each. */
function Processes({ site, now, busy, onRestart }: { site: Site; now: number; busy: string | null; onRestart: (process: string) => void }) {
  const canRestart = site.state !== "deploying" && site.state !== "stopping" && !!site.release;
  return (
    <section>
      <SectionTitle>Processes</SectionTitle>
      <Card>
        <ul className="divide-y divide-line">
          {site.processes.map((p) => {
            const st = processStatus(p);
            const crashed = p.state === "crashed";
            const warning = site.warning?.process === p.name ? site.warning : null;
            const running = p.state === "running" || p.state === "starting";
            const facts = [
              running && p.startedAt ? `Up ${formatDuration(now - new Date(p.startedAt).getTime())}` : null,
              running && p.memoryBytes ? formatBytes(p.memoryBytes) : null,
            ].filter(Boolean);
            return (
              <li key={p.name} className={cx("px-5 py-3", crashed && "bg-bad-soft")}>
                <div className="flex flex-wrap items-center justify-between gap-x-6 gap-y-1">
                  <p className="flex min-w-0 items-center gap-2.5 text-[14.5px]">
                    <StatusDot tone={st.tone} />
                    <span className="truncate font-medium">{p.kind === "web" ? "Website" : p.name}</span>
                    <span className={cx("shrink-0 text-[13.5px]", st.tone === "bad" ? "font-medium text-bad" : "text-muted")}>{st.label}</span>
                  </p>
                  {facts.length > 0 && <p className="pl-5 text-[13.5px] tabular-nums text-muted sm:pl-0">{facts.join(" · ")}</p>}
                  {crashed && p.kind === "background" && (
                    <Button size="sm" busy={busy === `proc:${p.name}`} disabled={!canRestart} onClick={() => onRestart(p.name)} icon={<RotateCw aria-hidden className="size-3.5" />}>
                      Restart
                    </Button>
                  )}
                </div>
                {(crashed || warning) && p.kind === "background" && (
                  <div className="mt-1.5 flex flex-col gap-1 pl-5">
                    {warning && <p className="text-[13.5px] text-text">{warning.message}</p>}
                    {p.lastError && !(p.crash?.suggestions ?? []).some((x) => x.line === p.lastError) && (
                      <p className="break-all font-mono text-[12.5px] text-bad">{p.lastError}</p>
                    )}
                    {crashed && <SuggestionList site={site} suggestions={p.crash?.suggestions ?? []} className="mt-1" />}
                    {crashed && (
                      <Link href="/logs" className="self-start text-[13px] font-medium text-accent-text hover:underline">
                        Open logs
                      </Link>
                    )}
                  </div>
                )}
              </li>
            );
          })}
        </ul>
      </Card>
    </section>
  );
}

function ActiveDeploy({ site }: { site: Site }) {
  const d = site.activeDeploy!;
  const full = useDeploy(site.name, d.id);
  const label = d.status === "queued" ? "Waiting for another site to finish building" : d.step ? stepLabel(d.step, site.source.kind) : "Getting ready";
  const index = full.data && d.step ? full.data.steps.findIndex((x) => x.name === d.step) + 1 : null;
  return (
    <Card className="px-5 py-4">
      <div className="mb-3 flex items-center justify-between gap-4">
        <p className="text-[14.5px]">
          <span className="font-semibold">{d.trigger === "create" ? "Setting up" : d.trigger === "rollback" ? "Rolling back" : "Updating"}</span>
          <span className="text-muted">
            {" "}
            · {label}
            {index && full.data ? ` (step ${index} of ${full.data.steps.length})` : ""}
          </span>
        </p>
        <Link href={`/deploys/${d.id}`} className="shrink-0 text-sm font-medium text-accent-text hover:underline">
          View progress
        </Link>
      </div>
      {full.data && <ProgressBar deploy={full.data} />}
    </Card>
  );
}

export function Stat({ label, value, bad }: { label: string; value: string | null; bad?: boolean }) {
  return (
    <div className="rounded-card border border-line bg-surface px-4 py-3.5 shadow-card">
      <dt className="text-[13px] text-muted">{label}</dt>
      <dd className={cx("mt-1 text-xl font-semibold tabular-nums", value === null && "text-faint", bad && "text-bad")}>{value ?? "—"}</dd>
    </div>
  );
}

export function Row({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <div className="flex flex-col gap-0.5 px-5 py-3 sm:flex-row sm:gap-6">
      <dt className="w-32 shrink-0 text-muted">{label}</dt>
      <dd className={cx("min-w-0 break-all", mono && "font-mono text-[13.5px]")}>{value}</dd>
    </div>
  );
}
