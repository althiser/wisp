import { useEffect, useMemo, useState, type ReactNode } from "react";
import { Link, useLocation } from "wouter";
import { ArrowLeft, ArrowUpRight, CircleCheck, Download, FolderInput, Power, Undo2 } from "lucide-react";
import { api, errorMessage } from "../../api/client";
import { keys, storeDeploy, storeRedis, storeSite, useDatabase, useDeploy, usePostgres, useReleases } from "../../api/queries";
import { invalidate } from "../../api/store";
import type { Deploy, DeployStep, DockerDatabase, LogLine, MissingPath, Site, Unreachable } from "../../api/types";
import { Button, ButtonLink, Card, LoadError, Notice, Problem, Skeleton, StatusLabel } from "../../components/ui";
import { Dialog, Disclosure } from "../../components/overlay";
import { ProgressBar, StepList } from "../../components/DeployProgress";
import { LogView, WrapToggle, useLogStream } from "../../components/LogView";
import { CopyFromExistingDialog } from "../../components/DatabaseElsewhere";
import { firstLine, formatDate, formatDuration, useNow } from "../../lib/format";
import { deployStatusLabel, deployTone, fixFor, retryLabel, stepLabel, triggerLabel, versionLabel } from "../../lib/status";
import { ImportStrip } from "../../components/ImportParts";
import { SuggestionList } from "../../components/Suggestions";
import { useAction } from "../../lib/useAction";
import { missingSettings, namesIn } from "../../lib/projectEnv";
import { CommitLink } from "./Deploys";
import { REDIS_WHAT, TurnOnRedis } from "./Redis";
import { createSiteDatabase, isVariableExists, ReplaceSettingDialog } from "./Database";

export function DeployDetail({ site, id }: { site: Site; id: string }) {
  const deploy = useDeploy(site.name, id);
  const now = useNow(1000);

  return (
    <div className="flex flex-col gap-6">
      <Link href="/deploys" className="inline-flex items-center gap-1.5 self-start rounded-control text-sm font-medium text-muted hover:text-text">
        <ArrowLeft aria-hidden className="size-4" />
        All deploys
      </Link>
      {deploy.error && !deploy.data ? (
        <LoadError message={deploy.error.code === "not_found" ? "This deploy no longer exists." : deploy.error.message} onRetry={() => void deploy.reload()} />
      ) : !deploy.data ? (
        <Card className="flex flex-col gap-4 p-6">
          <Skeleton className="h-6 w-40" />
          {[0, 1, 2, 3, 4].map((i) => (
            <Skeleton key={i} className="h-5 w-56" />
          ))}
        </Card>
      ) : (
        <Body site={site} d={deploy.data} now={now} />
      )}
    </div>
  );
}

function Body({ site, d, now }: { site: Site; d: Deploy; now: number }) {
  const [, navigate] = useLocation();
  const act = useAction();
  const releases = useReleases(site.name);
  const active = d.status === "queued" || d.status === "running";
  const swapped = d.steps.some((s) => s.name === "swap" && s.status === "succeeded");
  // The import's strip offers Try again for a deploy that is part of the import.
  const importId = d.importId && site.import?.id === d.importId ? d.importId : null;
  const importRetry = !!importId && !!site.import?.actions.includes("retry");
  // The log is open at the failed step below, and Try again sits at the top:
  // the problem box doesn't offer either again.
  const rawFix = fixFor(d);
  const fix = rawFix && rawFix.action !== "logs" && rawFix.action !== "retry" ? rawFix : null;
  const elapsed = d.durationMs ?? (d.startedAt ? now - new Date(d.startedAt).getTime() : null);

  const rollbackTarget =
    d.status === "succeeded" && d.trigger !== "rollback" && d.releaseId && d.releaseId !== site.release?.id
      ? releases.data?.find((r) => r.id === d.releaseId)
      : undefined;

  const doFix = () => {
    if (!fix) return;
    if (fix.action === "settings") navigate("/settings");
    else if (fix.action === "logs") navigate("/logs");
    else if (fix.action === "env") navigate("/environment");
    else retry();
  };
  // "Try again": the same source, resuming after the build when it kept it.
  const retry = () =>
    void act.run("retry", async () => {
      const r = d.retry ? await api.retryDeploy(site.name, d.id) : await api.deploy(site.name);
      storeSite(r.site);
      storeDeploy(r.deploy);
      navigate(`/deploys/${r.deploy.id}`);
    });
  const cmdFix = d.status === "failed" ? d.error?.commandFix : null;
  // Run the command in the folder that has its scripts, then try again.
  const applyFix = () =>
    void act.run("fix", async () => {
      if (!cmdFix) return;
      if (cmdFix.command === "release") {
        await api.updateSite(site.name, { config: { releaseFolder: cmdFix.folder === "" ? "." : cmdFix.folder } });
      } else {
        const bg = site.config.backgroundProcesses.map((b) => ({
          name: b.name,
          folder: b.name === cmdFix.process ? cmdFix.folder : b.folder,
          command: b.command,
        }));
        await api.updateSite(site.name, { config: { backgroundProcesses: bg } });
      }
      const r = await api.deploy(site.name);
      storeSite(r.site);
      storeDeploy(r.deploy);
      navigate(`/deploys/${r.deploy.id}`);
    });

  return (
    <>
      {importId && <ImportStrip site={site} importId={importId} />}
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <div className="flex flex-wrap items-baseline gap-x-3">
            <h2 className="text-xl font-semibold">
              {triggerLabel(d.trigger)} #{d.number}
            </h2>
            <StatusLabel tone={deployTone(d.status)} className="text-[14.5px]">
              {deployStatusLabel[d.status]}
            </StatusLabel>
          </div>
          <p className="mt-1 text-[13.5px] text-muted">
            {d.trigger === "rollback" && d.rollbackOf
              ? `Back to ${versionLabel(d.rollbackOf.number).toLowerCase()}`
              : d.source.commit
                ? <>
                    {d.source.kind === "github" && d.source.tag && <span className="font-medium text-text">{d.source.tag} · </span>}
                    <CommitLink url={d.source.kind === "github" ? d.source.url : null} sha={d.source.commit.sha} className="text-[13px]" /> · {firstLine(d.source.commit.message) || "Latest commit"}
                    {d.source.commit.author && <> · {d.source.commit.author}</>}
                  </>
                : d.source.kind === "folder"
                  ? d.source.path
                  : d.source.url.replace("https://", "")}
            {d.startedAt && <> · {formatDate(d.startedAt)}</>}
            {elapsed !== null && <> · {formatDuration(elapsed)}</>}
          </p>
          {d.resumedFrom && (
            <p className="mt-1 text-[13px] text-muted">
              Reused the build of <Link href={`/deploys/${d.resumedFrom.id}`} className="underline underline-offset-2">deploy #{d.resumedFrom.number}</Link>.
            </p>
          )}
        </div>
        {d.retry && !active && !importRetry && (
          <Button variant={d.retry.resumeStep ? "primary" : "secondary"} busy={act.busy === "retry"} onClick={retry}>
            {retryLabel(d, site.source.kind)}
          </Button>
        )}
        {active && !swapped && (
          <Button
            variant="ghost"
            busy={act.busy === "cancel"}
            onClick={() => void act.run("cancel", async () => storeDeploy(await api.cancelDeploy(site.name, d.id)))}
          >
            Cancel
          </Button>
        )}
      </div>

      {act.error && <Problem message={act.error.message} action="Try again" onAction={act.error.retry} />}

      {/* One problem: the failure with its cause, and what the log suggests (SPEC 21, 25). */}
      {d.status === "failed" && d.error && (
        <div role="alert" className="flex flex-col gap-3 rounded-card border border-bad-line bg-bad-soft px-4 py-3 ns-fade-in">
          <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
            <p className="text-[14.5px] font-medium text-bad">
              {/* The notice below says what a Docker path means; the message doesn't repeat it. */}
              {d.error.missingPath && site.lastDeploy?.id === d.id ? d.error.message.replace(` ${missingPathSentence(d.error.missingPath)}`, "") : d.error.message}
            </p>
            {fix && (
              <Button size="sm" className="shrink-0" onClick={doFix}>
                {fix.label}
              </Button>
            )}
          </div>
          <SuggestionList site={site} suggestions={d.error.suggestions ?? []} />
        </div>
      )}

      {d.stall && (active || d.status === "failed") && <StallNote d={d} now={now} />}

      {d.status === "failed" && d.error && (d.error.step === "health" || d.error.step === "start") && <SettingsNotice site={site} d={d} />}

      {d.status === "failed" && d.error && (d.error.step === "health" || d.error.step === "start") && <DatabaseNotice site={site} d={d} />}

      {d.status === "failed" && d.error && (d.error.step === "health" || d.error.step === "start") && <RedisNotice site={site} d={d} />}

      {d.status === "failed" && d.error?.missingPath && <StorageNotice site={site} d={d} mp={d.error.missingPath} />}

      {cmdFix && (
        <Notice
          action={
            <Button busy={act.busy === "fix"} onClick={applyFix}>
              Run it there and deploy again
            </Button>
          }
        >
          {cmdFix.command === "release" ? "The release command" : `The background process ${cmdFix.process}`} finds what it needs in{" "}
          {cmdFix.folder === "" ? "the top folder" : cmdFix.folder}.
        </Notice>
      )}

      {d.status === "succeeded" && site.release?.id === d.releaseId && site.state === "running" && (
        <div className="flex flex-col gap-3 rounded-card border border-line bg-ok-soft px-4 py-3 sm:flex-row sm:items-center sm:justify-between ns-fade-in" role="status">
          <p className="flex items-center gap-2 text-[14.5px] font-medium text-ok">
            <CircleCheck aria-hidden className="size-5" />
            {d.trigger === "create" ? "Your site is running." : "This version is live."}
          </p>
          <ButtonLink href={site.localUrl} external size="sm" variant="primary" icon={<ArrowUpRight aria-hidden className="size-4" />}>
            Open site
          </ButtonLink>
        </div>
      )}

      <Card className="p-5 sm:p-6">
        {active && (
          <div className="mb-6">
            <ProgressBar deploy={d} />
          </div>
        )}
        <StepList
          deploy={d}
          now={now}
          // A failure shows its step's log at once, at the first error line.
          body={d.status === "failed" ? (s) => (s.status === "failed" ? <StepLog site={site} d={d} step={s} /> : null) : undefined}
        />
      </Card>

      {rollbackTarget && (
        <Card className="flex flex-col gap-3 px-5 py-4 sm:flex-row sm:items-center sm:justify-between">
          <div>
            <p className="font-medium">{versionLabel(rollbackTarget.number)} is still kept</p>
            <p className="text-[13.5px] text-muted">Rolling back doesn't undo database changes.</p>
          </div>
          <Button
            icon={<Undo2 aria-hidden className="size-4" />}
            disabled={site.state === "deploying"}
            busy={act.busy === "rollback"}
            onClick={() =>
              void act.run("rollback", async () => {
                const r = await api.rollback(site.name, rollbackTarget.id);
                storeSite(r.site);
                storeDeploy(r.deploy);
                navigate(`/deploys/${r.deploy.id}`);
              })
            }
          >
            Roll back to this version
          </Button>
        </Card>
      )}

      {d.status !== "failed" && <Details site={site} d={d} />}
    </>
  );
}

/**
 * Settings the project lists with no value, but only those the app's last
 * lines actually name (the same rule as the failure message).
 */
function SettingsNotice({ site, d }: { site: Site; d: Deploy }) {
  const named = namesIn(missingSettings(site), d.error?.output ?? []);
  if (named.length === 0) return null;
  return (
    <Notice action={<ButtonLink href="/environment" size="sm">Open environment variables</ButtonLink>}>
      {named.length === 1 ? `The app's output names a setting that has no value yet: ${named[0]}.` : `The app's output names settings that have no value yet: ${named.join(", ")}.`}
    </Notice>
  );
}

/** "Deploy again" once the fix is in place (the newest deploy only). */
function DeployAgain({ site, children }: { site: Site; children: ReactNode }) {
  const [, navigate] = useLocation();
  const act = useAction();
  return (
    <Notice
      action={
        <Button
          size="sm"
          variant="primary"
          busy={act.busy === "redeploy"}
          onClick={() =>
            void act.run("redeploy", async () => {
              const r = await api.deploy(site.name);
              storeSite(r.site);
              storeDeploy(r.deploy);
              navigate(`/deploys/${r.deploy.id}`);
            })
          }
        >
          Deploy again
        </Button>
      }
    >
      {children}
      {act.error && <span className="mt-1 block text-[13px] text-bad">{act.error.message}</span>}
    </Notice>
  );
}

/**
 * The app could not reach its Postgres database. A site imported from
 * Docker (its import record still kept) is first offered "Copy the database
 * from Docker" when a container on this PC holds it (by name, or by the
 * port it publishes at the setting's address). Every site without a
 * NextServer database is offered "Set up an empty database"; when the site
 * has its own setting for it, the user first confirms that its value is
 * replaced.
 */
function DatabaseNotice({ site, d }: { site: Site; d: Deploy }) {
  const u = d.error?.unreachable;
  const relevant = !!u && u.kind === "database" && (u.product === "postgres" || u.product === null) && site.type !== "static" && site.lastDeploy?.id === d.id;
  return relevant ? <DatabaseOffer site={site} u={u} /> : null;
}

/** The Docker container holding an imported site's database; null when none, or the site has no import record. */
function useDockerDatabase(site: Site): DockerDatabase["database"] | undefined {
  const imported = !!site.import;
  const [found, setFound] = useState<DockerDatabase["database"] | undefined>(imported ? undefined : null);
  useEffect(() => {
    if (!imported) {
      setFound(null);
      return;
    }
    let live = true;
    api.dockerDatabase(site.name).then(
      (r) => live && setFound(r.database && r.database.verdict === "ok" ? r.database : null),
      () => live && setFound(null),
    );
    return () => {
      live = false;
    };
  }, [site.name, imported]);
  return found;
}

function DatabaseOffer({ site, u }: { site: Site; u: Unreachable }) {
  const db = useDatabase(site.name);
  const pg = usePostgres();
  const docker = useDockerDatabase(site);
  const [made, setMade] = useState<"empty" | "copied" | null>(null);
  const [confirm, setConfirm] = useState(false);
  const [copyExistingOpen, setCopyExistingOpen] = useState(false);
  const [busy, setBusy] = useState<"empty" | "copy" | null>(null);
  const [error, setError] = useState<string | null>(null);
  const envKey = u.setting ?? "DATABASE_URL";
  if (made === "copied") {
    return <DeployAgain site={site}>The database was copied from Docker into this site's own database. Deploy again to start the app with it.</DeployAgain>;
  }
  if (made === "empty") {
    return <DeployAgain site={site}>This site has its own empty database now, and {envKey} points at it. Deploy again to start the app with it.</DeployAgain>;
  }
  if (!db.data || !pg.data || docker === undefined) return null;
  const hasOwn = !!db.data.database;
  if (hasOwn && !docker) return null;

  async function run(replace: boolean) {
    setBusy("empty");
    setError(null);
    try {
      await createSiteDatabase(site, envKey, replace);
      setConfirm(false);
      setMade("empty");
    } catch (e) {
      if (isVariableExists(e) && !replace) setConfirm(true);
      else setError(errorMessage(e));
    } finally {
      setBusy(null);
    }
  }

  async function copy() {
    setBusy("copy");
    setError(null);
    try {
      await api.copyDockerDatabase(site.name);
      invalidate(keys.database(site.name));
      invalidate(keys.env(site.name));
      storeSite(await api.site(site.name));
      setMade("copied");
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(null);
    }
  }

  const empty = u.setting
    ? `Or NextServer can run an empty database for this site instead of the address in its ${u.setting} setting. The old data isn't copied.`
    : "Or NextServer can run an empty database for this site, found through DATABASE_URL. The old data isn't copied.";
  const what = docker
    ? [`The site's database is in the Docker container ${docker.container}. NextServer can copy it into this site's own database.`, hasOwn ? "" : empty].join(" ").trim()
    : u.setting
      ? `NextServer can run an empty database for this site instead of the address in its ${u.setting} setting. The old data isn't copied.`
      : "NextServer can run an empty database for this site, found through DATABASE_URL. The old data isn't copied.";
  if (pg.data.state !== "running") {
    return (
      <Notice action={<ButtonLink href="~/settings" size="sm">Open Settings</ButtonLink>}>
        {what} Turn on the built-in database in Settings first.
      </Notice>
    );
  }
  const emptyButton = !hasOwn && (
    <Button size="sm" variant={docker ? undefined : "primary"} busy={busy === "empty" && !confirm} disabled={busy === "copy"} onClick={() => (u.setting ? setConfirm(true) : void run(false))}>
      Set up an empty database
    </Button>
  );
  return (
    <>
      <Notice
        action={
          <>
            {docker && (
              <Button size="sm" variant="primary" busy={busy === "copy"} disabled={busy === "empty"} onClick={() => void copy()}>
                Copy the database from Docker
              </Button>
            )}
            <Button size="sm" variant="secondary" disabled={!!busy} onClick={() => setCopyExistingOpen(true)}>
              Copy from an existing database
            </Button>
            {emptyButton}
          </>
        }
      >
        {what}
        {error && !confirm && <span className="mt-1 block text-[13px] text-bad">{error}</span>}
      </Notice>
      {copyExistingOpen && (
        <CopyFromExistingDialog
          siteName={site.name}
          onClose={() => setCopyExistingOpen(false)}
          onDone={() => {
            setCopyExistingOpen(false);
            setMade("copied");
            invalidate(keys.env(site.name));
            void api.site(site.name).then(storeSite).catch(() => {});
          }}
        />
      )}
      <ReplaceSettingDialog
        open={confirm}
        envKey={envKey}
        busy={busy === "empty"}
        error={confirm ? error : null}
        onClose={() => {
          setConfirm(false);
          setError(null);
        }}
        onConfirm={() => void run(true)}
      />
    </>
  );
}

/**
 * Redis, for the newest deploy: the app's last lines name REDIS_URL while
 * the site has neither Redis nor its own value, or say it could not reach a
 * Redis server. A site's own REDIS_URL wins over NextServer's Redis, so when
 * that setting points somewhere unreachable, the offer removes it (after a
 * confirmation) and turns Redis on. Then "Deploy again".
 */
function RedisNotice({ site, d }: { site: Site; d: Deploy }) {
  const [turned, setTurned] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const u = d.error?.unreachable;
  const unreachable = u?.kind === "redis";
  const mentions = (d.error?.output ?? []).some((l) => /\bREDIS_URL\b/.test(l));
  if (site.type === "static" || site.lastDeploy?.id !== d.id) return null;
  if (turned) return <DeployAgain site={site}>Redis is on for this site. Deploy again to start the app with it.</DeployAgain>;

  // Its own REDIS_URL is what could not be reached.
  if (unreachable && site.redis.ownUrl && u?.setting === "REDIS_URL") {
    const replace = async () => {
      setBusy(true);
      setError(null);
      try {
        await api.patchEnv(site.name, {}, ["REDIS_URL"]);
        invalidate(keys.env(site.name));
        if (site.redis.state === "off") storeRedis(site.name, await api.enableRedis(site.name));
        storeSite(await api.site(site.name));
        setConfirm(false);
        setTurned(true);
      } catch (e) {
        setError(errorMessage(e));
      } finally {
        setBusy(false);
      }
    };
    return (
      <>
        <Notice
          action={
            <Button size="sm" variant="primary" icon={<Power aria-hidden className="size-4" />} onClick={() => setConfirm(true)}>
              {site.redis.state === "off" ? "Use NextServer's Redis" : "Remove the setting"}
            </Button>
          }
        >
          {site.redis.state === "off" ? "NextServer can run Redis for this site instead. " : "This site's Redis is on, but the site doesn't use it. "}
          The site's own REDIS_URL setting always wins, so it has to be removed for that. {site.redis.state === "off" && REDIS_WHAT}
        </Notice>
        <Dialog
          open={confirm}
          onClose={() => setConfirm(false)}
          title="Remove this site's REDIS_URL setting?"
          footer={
            <>
              <Button onClick={() => setConfirm(false)}>Cancel</Button>
              <Button variant="primary" busy={busy} onClick={() => void replace()}>
                {site.redis.state === "off" ? "Remove and turn on Redis" : "Remove setting"}
              </Button>
            </>
          }
        >
          <div className="flex flex-col gap-3 text-[14.5px]">
            <p>
              The site's own REDIS_URL value is deleted{site.redis.state === "off" ? " and Redis is turned on for this site" : ""}. From its next start the site uses NextServer's Redis,
              which starts empty.
            </p>
            <p className="text-muted">The old value isn't shown or kept here. If you still need it, it's in your project's own files.</p>
            {error && (
              <p role="alert" className="text-[13.5px] text-bad">
                {error}
              </p>
            )}
          </div>
        </Dialog>
      </>
    );
  }

  if (!(mentions || unreachable) || site.redis.ownUrl || site.redis.state !== "off") return null;
  return (
    <Notice action={<TurnOnRedis site={site} variant="primary" onDone={() => setTurned(true)} />}>
      {unreachable ? "The app could not reach a Redis server, and this site has no Redis yet." : "The app asked for REDIS_URL, and this site has no Redis yet."} {REDIS_WHAT}
    </Notice>
  );
}

/**
 * The build, release command or app tried to use a path from a Linux or
 * Docker setup (/data/assets). For the newest deploy: point the setting
 * that holds it at the site's storage folder (after a confirmation when it
 * replaces the site's own value), then "Deploy again".
 */
/** The sentences the server adds to the failure message (deploy.missingPathMessage). */
function missingPathSentence(mp: MissingPath): string {
  const what = `The app tried to use the ${mp.folder ? "folder" : "file"} ${mp.path}, which is a path from a Linux or Docker setup and doesn't exist on this PC.`;
  return mp.setting
    ? `${what} Its ${mp.setting} setting can point at this site's storage folder instead.`
    : `${what} If one of its settings holds that path, point it at this site's storage folder instead (shown under Environment variables).`;
}

function StorageNotice({ site, d, mp }: { site: Site; d: Deploy; mp: MissingPath }) {
  const [done, setDone] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  if (site.lastDeploy?.id !== d.id) return null;
  const setting = mp.setting;
  const value = mp.value;
  if (done && setting) return <DeployAgain site={site}>{setting} now points at this site's storage folder. Deploy again to use it.</DeployAgain>;

  const what = `The app tried to use the ${mp.folder ? "folder" : "file"} ${mp.path}, which is a path from a Linux or Docker setup and doesn't exist on this PC.`;
  if (!setting || !value) {
    return (
      <Notice action={<ButtonLink href="/environment" size="sm">Open environment variables</ButtonLink>}>
        {what} If one of its settings holds that path, point it at this site's storage folder instead.
      </Notice>
    );
  }

  async function apply() {
    setBusy(true);
    setError(null);
    try {
      await api.patchEnv(site.name, { [setting!]: value! }, []);
      invalidate(keys.env(site.name));
      storeSite(await api.site(site.name));
      setConfirm(false);
      setDone(true);
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <Notice
        action={
          <Button size="sm" variant="primary" busy={busy && !confirm} icon={<FolderInput aria-hidden className="size-4" />} onClick={() => (mp.set ? setConfirm(true) : void apply())}>
            Use storage folder
          </Button>
        }
      >
        {what} Its {setting} setting can point at this site's storage folder instead.
        <span className="mt-1 block font-mono text-[12.5px] break-all text-muted">{value}</span>
        {error && !confirm && <span className="mt-1 block text-[13px] text-bad">{error}</span>}
      </Notice>
      <Dialog
        open={confirm}
        onClose={() => {
          setConfirm(false);
          setError(null);
        }}
        title={`Replace this site's ${setting} setting?`}
        footer={
          <>
            <Button onClick={() => setConfirm(false)}>Cancel</Button>
            <Button variant="primary" busy={busy} onClick={() => void apply()}>
              Replace
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3 text-[14.5px]">
          <p>
            {setting} is <span className="font-mono">{mp.path}</span> now. It becomes a {mp.folder ? "folder" : "file"} in this site's storage folder:
          </p>
          <p className="font-mono text-[13px] break-all">{value}</p>
          <p className="text-muted">Files the app keeps there stay between deploys.</p>
          {error && (
            <p role="alert" className="text-[13.5px] text-bad">
              {error}
            </p>
          )}
        </div>
      </Dialog>
    </>
  );
}

/** The raw log, only fetched once the user asks for it. */
function Details({ site, d }: { site: Site; d: Deploy }) {
  return (
    <Disclosure label="Show details" lazy>
      <DetailsBody site={site} d={d} />
    </Disclosure>
  );
}

function DetailsBody({ site, d }: { site: Site; d: Deploy }) {
  const log = useLogStream(`/sites/${encodeURIComponent(site.name)}/deploys/${encodeURIComponent(d.id)}/stream`);
  return (
    <div className="flex flex-col gap-3">
      <LogView label="Deploy log" className="h-[26rem]" lines={log.lines} empty={log.status === "ended" ? "This deploy wrote no log." : "Waiting for output…"} />
      <div className="flex flex-wrap gap-2">
        <Button size="sm" icon={<Download aria-hidden className="size-4" />} onClick={() => api.downloadDeployLog(site.name, d.id)}>
          Download log
        </Button>
        <WrapToggle className="h-8" />
      </div>
    </div>
  );
}

/** The start shows no progress (SPEC 21): said while it waits, and kept when it then failed. */
function StallNote({ d, now }: { d: Deploy; now: number }) {
  const st = d.stall!;
  const since = new Date(st.since).getTime();
  const health = d.steps.find((s) => s.name === "health");
  const active = d.status === "queued" || d.status === "running";
  const until = active ? now : new Date(health?.finishedAt ?? d.finishedAt ?? st.since).getTime();
  const shown = [...st.lines, ...(st.spinner ? [`… ${st.spinner}`] : [])];
  return (
    <div role="status" className="flex flex-col gap-2 rounded-card border border-line bg-accent-soft px-4 py-3 ns-fade-in">
      <p className="text-[14.5px] text-text">
        <span className="font-medium">
          {active ? "The start has shown no progress for" : "The start showed no progress for"} {formatDuration(Math.max(0, until - since))}.
        </span>{" "}
        {active ? <span className="text-muted">Still waiting for it to answer.</span> : null}
      </p>
      {shown.length > 0 ? (
        <pre className="max-h-40 overflow-auto font-mono text-[12.5px] leading-relaxed break-all whitespace-pre-wrap text-muted">{shown.join("\n")}</pre>
      ) : (
        <p className="text-[13.5px] text-muted">It printed nothing.</p>
      )}
    </div>
  );
}

const SECTION_RE = /^Step (.+) started\.$/;
const ERROR_RE = /\b(error|errors|failed|failure|ERR!|exception|cannot|could not|not found|refused|denied)\b/i;

/** Where a step's lines start and end in the deploy log (from "Step <name> started."). */
function stepSection(lines: LogLine[], title: string): { start: number; end: number } | null {
  const start = lines.findIndex((l) => l.stream === "system" && l.text === `Step ${title} started.`);
  if (start < 0) return null;
  let end = lines.length;
  for (let i = start + 1; i < lines.length; i++) {
    if (lines[i]!.stream === "system" && SECTION_RE.test(lines[i]!.text)) {
      end = i;
      break;
    }
  }
  return { start, end };
}

/** The first line of lines that looks like the error: a suggestion's line, else stderr, else error words. */
function firstError(lines: LogLine[], d: Deploy): number {
  const wanted = (d.error?.suggestions ?? []).map((s) => s.line.trim()).filter(Boolean);
  for (const w of wanted) {
    const i = lines.findIndex((l) => l.text.includes(w) || (l.text.trim().length > 8 && w.includes(l.text.trim())));
    if (i >= 0) return i;
  }
  let i = lines.findIndex((l) => l.stream === "err" && l.text.trim() !== "");
  if (i >= 0) return i;
  i = lines.findIndex((l) => l.stream !== "system" && ERROR_RE.test(l.text));
  if (i >= 0) return i;
  i = lines.findIndex((l) => ERROR_RE.test(l.text));
  return i >= 0 ? i : Math.max(0, lines.length - 1);
}

/** The failed step's part of the deploy log, open at its first error line; the full log is one click away. */
function StepLog({ site, d, step }: { site: Site; d: Deploy; step: DeployStep }) {
  const log = useLogStream(`/sites/${encodeURIComponent(site.name)}/deploys/${encodeURIComponent(d.id)}/stream`);
  const [full, setFull] = useState(false);
  const title = step.name === "fetch" && d.source.kind === "folder" ? "copy files" : step.name;
  const view = useMemo(() => {
    const sec = stepSection(log.lines, title);
    const part = sec ? log.lines.slice(sec.start, sec.end) : log.lines;
    const at = firstError(part, d);
    return { part, at, fullAt: (sec?.start ?? 0) + at };
  }, [log.lines, title, d]);
  const lines = full ? log.lines : view.part;
  const at = log.lines.length === 0 ? null : full ? view.fullAt : view.at;
  return (
    <div className="mt-3 flex flex-col gap-2">
      <LogView
        label={full ? "Deploy log" : `Log of ${stepLabel(step.name, d.source.kind)}`}
        className="h-72"
        lines={lines}
        follow={false}
        scrollToIndex={at}
        markIndex={at}
        empty={log.status === "ended" ? "This deploy wrote no log." : "Loading the log…"}
      />
      <div className="flex flex-wrap gap-2">
        <Button size="sm" onClick={() => setFull((f) => !f)}>
          {full ? "Show this step only" : "Show the full log"}
        </Button>
        <Button size="sm" variant="ghost" icon={<Download aria-hidden className="size-4" />} onClick={() => api.downloadDeployLog(site.name, d.id)}>
          Download log
        </Button>
        <WrapToggle className="h-8" />
      </div>
    </div>
  );
}
