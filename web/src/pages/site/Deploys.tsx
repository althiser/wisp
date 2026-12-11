import { useEffect, useState } from "react";
import { Link, useLocation } from "wouter";
import { ChevronRight, GitCommitHorizontal, Rocket } from "lucide-react";
import { api } from "../../api/client";
import { keys, storeDeploy, storeSite, useDeploys } from "../../api/queries";
import { setData } from "../../api/store";
import type { Deploy, GitHubTag, Site } from "../../api/types";
import { Button, Card, LoadError, Problem, Skeleton, StatusDot, cx } from "../../components/ui";
import { ProgressBar } from "../../components/DeployProgress";
import { firstLine, formatDuration, shortSha, timeAgo, useNow } from "../../lib/format";
import { deployStatusLabel, deployTone, stepLabel, triggerLabel, versionLabel } from "../../lib/status";
import { useAction } from "../../lib/useAction";

export function DeployActions({ site, act }: { site: Site; act: ReturnType<typeof useAction> }) {
  const [, navigate] = useLocation();
  const busy = site.state === "deploying" || site.state === "stopping";
  const go = (id: "deploy" | "redeploy") =>
    act.run(id, async () => {
      const r = await (id === "deploy" ? api.deploy(site.name) : api.redeploy(site.name));
      storeSite(r.site);
      storeDeploy(r.deploy);
      navigate(`/deploys/${r.deploy.id}`);
    });
  // Served live from its folder: new files are live already; a deploy only
  // points the site at the folder again.
  const live = site.config.liveFolder;
  return (
    <div className="flex flex-wrap gap-2">
      <Button
        variant={live ? "secondary" : "primary"}
        icon={<Rocket aria-hidden className="size-4" />}
        disabled={busy}
        busy={act.busy === "deploy"}
        onClick={() => void go("deploy")}
      >
        {live ? "Reload" : "Deploy latest"}
      </Button>
      {site.release && !live && (
        <Button disabled={busy} busy={act.busy === "redeploy"} onClick={() => void go("redeploy")}>
          Redeploy
        </Button>
      )}
      {site.source.kind === "github" && site.source.tagPattern && <TagPicker site={site} act={act} disabled={busy} />}
    </div>
  );
}

/** Deploy a chosen tag of a site that follows tags (newest first). */
function TagPicker({ site, act, disabled }: { site: Site; act: ReturnType<typeof useAction>; disabled: boolean }) {
  const [, navigate] = useLocation();
  const [tags, setTags] = useState<GitHubTag[] | null>(null);
  const [tag, setTag] = useState("");
  const repo = site.source.kind === "github" ? site.source.url.replace("https://github.com/", "") : "";
  const pattern = site.source.kind === "github" ? (site.source.tagPattern ?? "*") : "*";
  useEffect(() => {
    const [o = "", r = ""] = repo.split("/");
    let live = true;
    api
      .githubTags(o, r, pattern)
      .then((x) => live && setTags(x.tags))
      .catch(() => live && setTags([]));
    return () => {
      live = false;
    };
  }, [repo, pattern]);
  if (!tags?.length) return null;
  const chosen = tag || tags[0]!.name;
  return (
    <div className="flex items-center gap-2">
      <label htmlFor="deploy-tag" className="sr-only">
        Tag to deploy
      </label>
      <select
        id="deploy-tag"
        className="h-9 rounded-control border border-line bg-surface px-2 font-mono text-[13.5px]"
        value={chosen}
        onChange={(e) => setTag(e.target.value)}
      >
        {tags.map((t, i) => (
          <option key={t.name} value={t.name}>
            {t.name}
            {i === 0 ? " (newest)" : ""}
          </option>
        ))}
      </select>
      <Button
        disabled={disabled}
        busy={act.busy === "tag"}
        onClick={() =>
          void act.run("tag", async () => {
            const r = await api.deploy(site.name, chosen);
            storeSite(r.site);
            storeDeploy(r.deploy);
            navigate(`/deploys/${r.deploy.id}`);
          })
        }
      >
        Deploy this tag
      </Button>
    </div>
  );
}

export function Deploys({ site }: { site: Site }) {
  const page = useDeploys(site.name);
  const act = useAction();
  const now = useNow(5000);
  const [loadingMore, setLoadingMore] = useState(false);

  async function more() {
    const last = page.data?.deploys.at(-1);
    if (!last) return;
    setLoadingMore(true);
    try {
      const r = await api.deploys(site.name, last.number);
      setData(keys.deploys(site.name), { deploys: [...page.data!.deploys, ...r.deploys], hasMore: r.hasMore });
    } finally {
      setLoadingMore(false);
    }
  }

  // The newest successful deploy of the release being served.
  const liveId = page.data?.deploys.find((d) => d.status === "succeeded" && d.releaseId === site.release?.id)?.id;

  return (
    <div className="flex flex-col gap-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <DeployActions site={site} act={act} />
        {site.state === "deploying" && <p className="text-[13.5px] text-muted">A deploy is in progress.</p>}
      </div>
      {act.error && <Problem message={act.error.message} action="Try again" onAction={act.error.retry} />}

      {page.error && !page.data ? (
        <LoadError message={page.error.message} onRetry={() => void page.reload()} />
      ) : !page.data ? (
        <Card>
          {[0, 1, 2, 3].map((i) => (
            <div key={i} className="flex items-center gap-4 border-t border-line px-5 py-4 first:border-t-0">
              <Skeleton className="size-2.5 rounded-full" />
              <Skeleton className="h-4 w-24" />
              <Skeleton className="h-4 w-48" />
            </div>
          ))}
        </Card>
      ) : page.data.deploys.length === 0 ? (
        <p className="py-12 text-center text-muted">No deploys yet.</p>
      ) : (
        <>
          <Card className="overflow-hidden">
            <ul>
              {page.data.deploys.map((d) => (
                <DeployRow key={d.id} d={d} live={d.id === liveId} now={now} />
              ))}
            </ul>
          </Card>
          {page.data.hasMore && (
            <Button className="self-center" busy={loadingMore} onClick={() => void more()}>
              Show older
            </Button>
          )}
        </>
      )}
    </div>
  );
}

function DeployRow({ d, live, now }: { d: Deploy; live: boolean; now: number }) {
  const tone = deployTone(d.status);
  const active = d.status === "running" || d.status === "queued";
  const runningStep = d.steps.find((s) => s.status === "running");
  const c = d.source.commit;
  const what =
    d.trigger === "rollback" && d.rollbackOf
      ? `Back to ${versionLabel(d.rollbackOf.number).toLowerCase()}`
      : c?.message
        ? firstLine(c.message)
        : d.source.kind === "folder"
          ? "Folder contents"
          : "Latest commit";
  const statusText =
    d.status === "failed" && d.error?.step
      ? `Failed at “${stepLabel(d.error.step, d.source.kind)}”`
      : d.status === "running" && runningStep
        ? stepLabel(runningStep.name, d.source.kind)
        : deployStatusLabel[d.status];

  return (
    <li className="relative border-t border-line first:border-t-0 transition-colors hover:bg-subtle">
      <div className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-x-4 gap-y-1 px-5 py-4 sm:grid-cols-[auto_3.5rem_minmax(0,1fr)_9rem_10.5rem_1rem]">
        <StatusDot tone={tone} />
        <Link
          href={`/deploys/${d.id}`}
          className="font-semibold tabular-nums after:absolute after:inset-0 after:content-['']"
          aria-label={`Deploy ${d.number}, ${statusText}`}
        >
          #{d.number}
        </Link>
        <div className="col-span-3 col-start-2 row-start-2 min-w-0 sm:col-span-1 sm:col-start-auto sm:row-start-auto">
          <p className="flex min-w-0 items-baseline gap-2 text-[14.5px]">
            {d.source.kind === "github" && d.source.tag && d.trigger !== "rollback" && (
              <span className="shrink-0 rounded-md bg-subtle px-1.5 font-mono text-[12.5px]">{d.source.tag}</span>
            )}
            {c && d.trigger !== "rollback" && <CommitLink url={d.source.kind === "github" ? d.source.url : null} sha={c.sha} />}
            <span className="truncate">{what}</span>
          </p>
          <p className="flex flex-wrap items-center gap-x-2 text-[13px] text-muted empty:hidden">
            {d.status === "failed" && <span className="font-medium text-bad sm:hidden">{statusText}</span>}
            {d.trigger === "push" ? (
              <span className="inline-flex items-center gap-1">
                <GitCommitHorizontal aria-hidden className="size-3.5" />
                Push
              </span>
            ) : (
              d.trigger !== "manual" && <span>{triggerLabel(d.trigger)}</span>
            )}
            {c?.author && d.trigger !== "rollback" && <span className="min-w-0 truncate">{c.author}</span>}
            {live && <span className="rounded-full bg-ok-soft px-2 py-px text-[12px] font-medium text-ok">Live</span>}
          </p>
        </div>
        <p className={cx("hidden text-[13.5px] sm:block", tone === "bad" ? "font-medium text-bad" : tone === "busy" ? "font-medium text-accent-text" : "text-muted")}>
          {statusText}
        </p>
        <p className="col-start-3 row-start-1 whitespace-nowrap text-right text-[13px] text-faint tabular-nums sm:col-start-auto sm:row-start-auto">
          {active ? "now" : d.finishedAt ? timeAgo(d.finishedAt, now) : ""}
          {d.durationMs !== null && <span className="hidden sm:inline"> · {formatDuration(d.durationMs)}</span>}
        </p>
        <ChevronRight aria-hidden className="hidden size-4 text-faint sm:block" />
      </div>
      {active && (
        <div className="px-5 pb-4 sm:pl-[4.25rem]">
          <ProgressBar deploy={d} />
        </div>
      )}
    </li>
  );
}

/** The short commit hash, linking to the commit on GitHub (new tab). Sits above the row's own link. */
export function CommitLink({ url, sha, className }: { url: string | null; sha: string; className?: string }) {
  const text = shortSha(sha);
  if (!url) return <span className={cx("shrink-0 font-mono text-[12.5px] text-faint", className)}>{text}</span>;
  return (
    <a
      href={`${url.replace(/\/$/, "")}/commit/${sha}`}
      target="_blank"
      rel="noopener noreferrer"
      title="Open the commit on GitHub"
      className={cx("relative z-10 shrink-0 font-mono text-[12.5px] text-accent-text hover:underline", className)}
    >
      {text}
    </a>
  );
}
