import { useEffect, useState, type FormEvent } from "react";
import { CircleCheck, CircleX, DatabaseBackup, History, LoaderCircle, RotateCcw } from "lucide-react";
import { api, ApiError, errorMessage } from "../../api/client";
import { storeSiteBackups, useBackupFiles, useBackups, useSiteBackups } from "../../api/queries";
import type { BackupActive, BackupFile, BackupFileRef, BackupPart, BackupRun, RestorePlan, Site, SiteBackups } from "../../api/types";
import { Button, ButtonLink, Card, Field, Input, LoadError, Notice, Problem, SectionTitle, Skeleton, cx } from "../../components/ui";
import { Dialog, Disclosure } from "../../components/overlay";
import { Badge, PartBadges, PlanParts, defaultParts, partName, sortParts } from "../../components/BackupRestore";
import {
  ScheduleFields,
  TestDestination,
  checkSchedule,
  describeSchedule,
  networkServer,
  scheduleBody,
  scheduleErrorsFrom,
  scheduleForm,
  type ScheduleErrors,
  type ScheduleForm,
} from "../../components/BackupFields";
import { formatBytes, formatDate, formatDuration, timeAgo, useNow } from "../../lib/format";
import { useAction } from "../../lib/useAction";
import { Stat } from "./Overview";

const backupStepWords: Record<string, string> = {
  redis: "Saving Redis",
  dump: "Saving the database",
  settings: "Encrypting the settings",
  storage: "Reading the storage folder",
  pack: "Writing the backup file",
  check: "Checking the copy",
  connect: "Signing in to the network folder",
  copy: "Copying to the backup folder",
  retention: "Removing old backups",
};

const restoreStepWords: Record<string, string> = {
  fetch: "Fetching the backup",
  check: "Checking the backup",
  stop: "Stopping the site",
  safety: "Taking a safety backup",
  database: "Restoring the database",
  redis: "Restoring Redis",
  settings: "Restoring the settings",
  storage: "Restoring the storage folder",
  site: "Restoring the site configuration",
  start: "Starting the site",
};

const kindWords: Record<string, string> = { scheduled: "Scheduled", manual: "Manual", safety: "Safety backup", restore: "Restore" };
const resultWords: Record<string, string> = { restored: "Restored", failed: "Failed", skipped: "Not done" };

function activeLine(a: BackupActive): string {
  const restore = a.kind === "restore";
  if (a.status === "queued") return restore ? "Restore waiting to start" : "Backup waiting to start";
  const words = a.step ? (restore ? restoreStepWords : backupStepWords)[a.step] ?? a.step : null;
  if (!words) return restore ? "Restoring" : "Backing up";
  if (words.startsWith("Restoring")) return words;
  return `${restore ? "Restoring" : "Backing up"} · ${words}`;
}

/** The storage folder's size: "more than X" when counting was cut short. */
const storageSize = (s: SiteBackups["contents"]["storage"]) =>
  s.bytes === 0 && s.files === 0 ? "empty" : s.complete ? formatBytes(s.bytes) : `more than ${formatBytes(s.bytes)}`;

const hasOwn = (d: SiteBackups) => !!(d.override.schedule || d.override.destination !== null || d.override.keep !== null);

/** A site's Backups tab: whole-site backups (database, Redis, settings, storage folder, configuration). */
export function Backups({ site }: { site: Site }) {
  const b = useSiteBackups(site.name);
  if (b.error && !b.data) return <LoadError message={b.error.message} onRetry={() => void b.reload()} />;
  if (!b.data) {
    return (
      <div aria-label="Loading backups" className="flex flex-col gap-3">
        <Skeleton className="h-6 w-28" />
        <Skeleton className="h-20 w-full" />
        <Skeleton className="h-32 w-full" />
      </div>
    );
  }
  return <BackupsLoaded site={site} d={b.data} />;
}

type Target = { kind: "file"; file: string } | { kind: "path" };

function BackupsLoaded({ site, d }: { site: Site; d: SiteBackups }) {
  const now = useNow(30_000);
  const act = useAction();
  const [target, setTarget] = useState<Target | null>(null);
  const lastRestore = d.runs.find((r) => r.kind === "restore");
  const restoreFailed = lastRestore?.status === "failed" ? lastRestore : null;
  const restoreDone = d.runs[0]?.kind === "restore" && d.runs[0].status === "succeeded" ? d.runs[0] : null;
  const needsSignin = d.network && !d.network.signedIn;
  const own = hasOwn(d);
  const backUp = () => void act.run("now", async () => storeSiteBackups(await api.backUpNow(site.name)));

  return (
    <section className="flex flex-col gap-4">
      <SectionTitle
        action={
          <Button size="sm" icon={<DatabaseBackup aria-hidden className="size-4" />} busy={act.busy === "now"} disabled={!!d.active} onClick={backUp}>
            Back up now
          </Button>
        }
      >
        Backups
      </SectionTitle>

      {d.active && (
        <p role="status" className="flex items-center gap-2 text-[14.5px] text-accent-text">
          <LoaderCircle aria-hidden className="size-4 shrink-0 ns-spin" />
          {activeLine(d.active)}
        </p>
      )}
      {act.error && <Problem message={act.error.message} />}
      {d.destinationError && <Problem message={d.destinationError} />}
      {needsSignin && (
        <Problem
          message={`Save the sign-in for ${d.network!.server} in Settings to back up there.`}
          secondary={
            <ButtonLink href="~/settings" size="sm">
              Open Settings
            </ButtonLink>
          }
        />
      )}
      {restoreFailed && !d.active && <RestoreFailed run={restoreFailed} onRestoreSafety={(file) => setTarget({ kind: "file", file })} />}
      {restoreDone && !d.active && <RestoreDone run={restoreDone} />}
      {d.failing && !d.active && !needsSignin && (
        <Problem message={`The last backup failed: ${d.failing.error?.message ?? "unknown reason."}`} action="Try again" onAction={backUp} />
      )}
      {!d.passwordSet && d.contents.settings > 0 && (
        <Notice
          action={
            <ButtonLink href="~/settings#backup-password" size="sm">
              Set a backup password
            </ButtonLink>
          }
        >
          Settings aren't backed up until a backup password is set.
        </Notice>
      )}
      {d.empty && !d.override.schedule && (
        <p className="text-[14.5px] text-muted">
          This site has no database, Redis, settings or stored files yet, so it isn't backed up on a schedule. You can still back it up now.
        </p>
      )}

      <dl className="grid grid-cols-2 gap-3">
        <Stat label="Last backup" value={d.lastSuccess ? timeAgo(d.lastSuccess.finishedAt ?? d.lastSuccess.startedAt, now) : null} />
        <Stat
          label="Next backup"
          value={d.settings.schedule.kind === "off" ? "Off" : d.nextAt ? whenNext(d.nextAt, now) : d.empty && !d.override.schedule ? "Not scheduled" : null}
        />
      </dl>

      <Contents d={d} />
      <StorageSwitch site={site} d={d} />

      <FileList site={site} d={d} onRestore={setTarget} />

      {d.runs.length > 0 && (
        <Disclosure label="History" summary={`${d.runs.length} recent`} lazy>
          <RunList runs={d.runs} />
        </Disclosure>
      )}
      <Disclosure label="Backup settings" summary={summaryOf(d, own)} lazy>
        <OverrideForm site={site} d={d} />
      </Disclosure>

      <RestoreDialog site={site} target={target} onClose={() => setTarget(null)} />
    </section>
  );
}

function whenNext(iso: string, now: number): string {
  const t = new Date(iso).getTime();
  if (t <= now + 45_000) return "Soon";
  return timeAgo(iso, now);
}

function summaryOf(d: SiteBackups, own: boolean): string {
  return `${describeSchedule(d.settings.schedule)} · keep ${d.settings.keep}${own ? "" : " · defaults"}`;
}

/** "What's backed up", from what the site has now. */
function Contents({ d }: { d: SiteBackups }) {
  const c = d.contents;
  const items: string[] = [];
  if (c.database) items.push("Database");
  if (c.redis) items.push("Redis");
  if (c.settings > 0 && d.passwordSet) items.push(c.settings === 1 ? "1 setting" : `${c.settings} settings`);
  if (d.includeStorage && (c.storage.files > 0 || c.storage.bytes > 0)) items.push(`Storage folder (${storageSize(c.storage)})`);
  items.push("Site configuration");
  return (
    <p className="text-[14px] text-muted">
      What's backed up: <span className="text-text">{items.join(" · ")}</span>
    </p>
  );
}

/** The per-site switch for the storage folder, saved at once. */
function StorageSwitch({ site, d }: { site: Site; d: SiteBackups }) {
  const act = useAction();
  const [pending, setPending] = useState<boolean | null>(null);
  const checked = pending ?? d.includeStorage;
  async function change(on: boolean) {
    setPending(on);
    await act.run("storage", async () => storeSiteBackups(await api.updateSiteBackupSettings(site.name, { ...d.override, includeStorage: on })));
    setPending(null);
  }
  return (
    <div className="flex flex-col gap-1.5">
      <label className="flex items-start gap-2.5 text-[14.5px]">
        <input
          type="checkbox"
          className="mt-[3px] size-4 shrink-0 accent-(--ns-accent)"
          checked={checked}
          disabled={act.busy === "storage"}
          onChange={(e) => void change(e.target.checked)}
        />
        <span>Include the storage folder ({storageSize(d.contents.storage)})</span>
      </label>
      {act.error && (
        <p role="alert" className="text-[13px] text-bad">
          {act.error.message}
        </p>
      )}
    </div>
  );
}

function FileList({ site, d, onRestore }: { site: Site; d: SiteBackups; onRestore: (t: Target) => void }) {
  const files = useBackupFiles(site.name);
  const other = (
    <button type="button" onClick={() => onRestore({ kind: "path" })} disabled={!!d.active} className="self-start text-sm font-medium text-accent-text hover:underline disabled:opacity-55 disabled:no-underline">
      Restore from another file…
    </button>
  );

  let list;
  if (files.error && !files.data) list = <Problem message={files.error.message} action="Try again" onAction={() => void files.reload()} />;
  else if (!files.data) list = <Skeleton className="h-24 w-full" />;
  else if (files.data.error) list = <Problem message={files.data.error.message} action="Try again" onAction={() => void files.reload()} />;
  else if (files.data.files.length === 0) {
    list = (
      <Card className="px-5 py-6 text-center">
        <p className="text-[14.5px] text-muted">No backups yet</p>
      </Card>
    );
  } else {
    list = (
      <Card>
        <ul className="divide-y divide-line" aria-label="Backup files">
          {files.data.files.map((f) => (
            <FileRow key={f.name} f={f} disabled={!!d.active} onRestore={() => onRestore({ kind: "file", file: f.name })} />
          ))}
        </ul>
      </Card>
    );
  }
  return (
    <div className="flex flex-col gap-3">
      {list}
      {other}
    </div>
  );
}

function FileRow({ f, disabled, onRestore }: { f: BackupFile; disabled: boolean; onRestore: () => void }) {
  return (
    <li className="flex items-start justify-between gap-3 px-5 py-3">
      <div className="flex min-w-0 flex-col gap-1">
        <p className="text-[14.5px] font-medium">{formatDate(f.createdAt)}</p>
        <div className="flex flex-wrap items-center gap-x-1.5 gap-y-1 text-[13px] text-muted">
          <span className="mr-0.5">
            {formatBytes(f.sizeBytes)}
            {f.kind === "safety" ? " · safety backup" : f.kind === "manual" ? " · manual" : ""}
          </span>
          {f.format === "database" ? <Badge>Older database backup</Badge> : <PartBadges parts={f.parts} />}
          {f.keyMatches === false && <Badge>Earlier password</Badge>}
          {f.warnings > 0 && <span className="ml-0.5">{f.warnings === 1 ? "1 warning" : `${f.warnings} warnings`}</span>}
        </div>
      </div>
      <Button size="sm" variant="ghost" icon={<RotateCcw aria-hidden className="size-4" />} disabled={disabled} onClick={onRestore} className="shrink-0">
        Restore
      </Button>
    </li>
  );
}

/**
 * Restore: reads the file's plan first (what's in it, what would change),
 * then the user picks the parts and types the site's name.
 */
function RestoreDialog({ site, target, onClose }: { site: Site; target: Target | null; onClose: () => void }) {
  const [path, setPath] = useState("");
  const [plan, setPlan] = useState<RestorePlan | null>(null);
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [chosen, setChosen] = useState<Set<BackupPart>>(new Set());
  const [password, setPassword] = useState<string | null>(null);
  const [passwordBusy, setPasswordBusy] = useState(false);
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [errors, setErrors] = useState<{ path?: string; password?: string; confirm?: string; parts?: string; form?: string }>({});

  const ref: BackupFileRef | null = !target ? null : target.kind === "file" ? { file: target.file } : { path: path.trim() };

  useEffect(() => {
    setPath("");
    setPlan(null);
    setLoadError(null);
    setChosen(new Set());
    setPassword(null);
    setTyped("");
    setErrors({});
    if (target?.kind === "file") void read({ file: target.file });
  }, [target]);

  async function read(r: BackupFileRef) {
    setLoading(true);
    setLoadError(null);
    setErrors({});
    try {
      const p = await api.restorePlan(site.name, r);
      setPlan(p);
      setChosen(defaultParts(p, "existing"));
    } catch (e) {
      if (e instanceof ApiError && e.fields?.path) setErrors({ path: e.fields.path });
      else setLoadError(e instanceof ApiError && e.fields?.file ? e.fields.file : errorMessage(e));
    } finally {
      setLoading(false);
    }
  }

  async function tryPassword(pw: string) {
    if (!ref) return;
    setPasswordBusy(true);
    setErrors((x) => ({ ...x, password: undefined }));
    try {
      const p = await api.restorePlan(site.name, ref, pw);
      setPlan(p);
      if (p.settings?.state === "ready") {
        setPassword(pw);
        setChosen((c) => new Set([...c, "settings"]));
      } else setPassword(null);
    } catch (e) {
      setErrors((x) => ({ ...x, password: e instanceof ApiError && e.fields?.password ? e.fields.password : errorMessage(e) }));
    } finally {
      setPasswordBusy(false);
    }
  }

  async function restore(e: FormEvent) {
    e.preventDefault();
    if (!ref || !plan || typed.trim() !== site.name || chosen.size === 0) return;
    setBusy(true);
    setErrors({});
    try {
      const body = { parts: sortParts([...chosen]), confirm: typed.trim(), ...(password && chosen.has("settings") ? { password } : {}) };
      storeSiteBackups(await api.restore(site.name, ref, body));
      onClose();
    } catch (err) {
      if (err instanceof ApiError && err.fields && Object.keys(err.fields).length) {
        const f = err.fields;
        setErrors({ password: f.password, confirm: f.confirm, parts: f.parts, form: f.file ?? f.path });
      } else setErrors({ form: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  const askingPath = target?.kind === "path" && !plan;
  const title = plan ? `Restore from the backup of ${formatDate(plan.createdAt)}` : askingPath ? "Restore from another file" : "Restore";
  const ok = typed.trim() === site.name && chosen.size > 0;

  return (
    <Dialog
      open={!!target}
      onClose={onClose}
      title={title}
      wide
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          {askingPath ? (
            <Button variant="primary" type="submit" form="restore-path" busy={loading}>
              Read backup
            </Button>
          ) : (
            <Button variant="danger" type="submit" form="restore-confirm" busy={busy} disabled={!plan || !ok}>
              Restore
            </Button>
          )}
        </>
      }
    >
      {askingPath && (
        <form
          id="restore-path"
          noValidate
          onSubmit={(e) => {
            e.preventDefault();
            if (!path.trim()) setErrors({ path: "Enter the full path of a backup file." });
            else void read({ path: path.trim() });
          }}
        >
          <Field label="Backup file" hint={"A .nsbackup file on this PC or in a network folder, like \\\\nas\\backups\\nextserver-shop-20261115T030000Z.nsbackup."} error={errors.path}>
            {(p) => (
              <Input
                {...p}
                mono
                autoFocus
                spellCheck={false}
                autoComplete="off"
                value={path}
                onChange={(e) => {
                  setPath(e.target.value);
                  setErrors({});
                }}
              />
            )}
          </Field>
        </form>
      )}
      {loading && !askingPath && <Skeleton className="h-40" />}
      {loadError && (
        <p role="alert" className="text-[14px] text-bad">
          {loadError}
        </p>
      )}
      {plan && (
        <div className="flex flex-col gap-5">
          {plan.site !== site.name && <p className="text-[14px] text-muted">This backup was made of the site {plan.site}.</p>}
          <PlanParts
            plan={plan}
            mode="existing"
            chosen={chosen}
            onChange={(c) => {
              setChosen(c);
              setErrors((x) => ({ ...x, parts: undefined }));
            }}
            onPassword={(pw) => void tryPassword(pw)}
            passwordBusy={passwordBusy}
            passwordError={errors.password}
            partsError={errors.parts}
          />
          {plan.warnings.length > 0 && (
            <ul className="flex flex-col gap-1 text-[13.5px] text-muted" aria-label="Warnings">
              {plan.warnings.map((w) => (
                <li key={w}>{w}</li>
              ))}
            </ul>
          )}
          <form id="restore-confirm" onSubmit={restore} noValidate className="flex flex-col gap-4 border-t border-line pt-4">
            <p className="text-[14px] text-muted">A safety backup of what you chose is taken first.</p>
            <Field
              label={
                <>
                  Type <span className="font-mono font-semibold text-text">{site.name}</span> to confirm
                </>
              }
              error={errors.confirm}
            >
              {(p) => <Input {...p} mono autoComplete="off" spellCheck={false} value={typed} onChange={(e) => setTyped(e.target.value)} />}
            </Field>
            {errors.form && (
              <p role="alert" className="text-[14px] text-bad">
                {errors.form}
              </p>
            )}
          </form>
        </div>
      )}
    </Dialog>
  );
}

function PartResults({ run }: { run: BackupRun }) {
  if (!run.partResults?.length) return null;
  return (
    <ul className="flex flex-col gap-0.5 text-[13.5px]">
      {sortParts(run.partResults.map((r) => r.part)).map((part) => {
        const r = run.partResults!.find((x) => x.part === part)!;
        return (
          <li key={part} className="break-words">
            <span className="font-medium">{partName[part]}:</span>{" "}
            <span className={r.status === "failed" ? "font-medium text-bad" : r.status === "skipped" ? "text-muted" : "text-ok"}>{resultWords[r.status] ?? r.status}</span>
            {r.message && <span className="text-muted"> · {r.message}</span>}
          </li>
        );
      })}
    </ul>
  );
}

/** A failed restore: which parts came back, and the way back to what was there before. */
function RestoreFailed({ run, onRestoreSafety }: { run: BackupRun; onRestoreSafety: (file: string) => void }) {
  return (
    <div role="alert" className="flex flex-col gap-3 rounded-card border border-bad-line bg-bad-soft px-4 py-3 ns-fade-in">
      <p className="text-[14.5px] font-medium text-bad">{run.error?.message ?? "The restore failed."}</p>
      <PartResults run={run} />
      {run.safetyFile && (
        <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
          <p className="min-w-0 text-[13.5px] text-muted">
            A safety backup was taken first: <span className="font-mono text-[12.5px] break-all">{run.safetyFile}</span>
          </p>
          {run.databaseState === "missing" && (
            <Button size="sm" className="shrink-0 self-start sm:self-auto" onClick={() => onRestoreSafety(run.safetyFile!)}>
              Restore the safety backup
            </Button>
          )}
        </div>
      )}
    </div>
  );
}

/** The newest job was a restore that finished: what came back, and where earlier files were kept. */
function RestoreDone({ run }: { run: BackupRun }) {
  const notes = [...(run.partResults ?? []).filter((r) => r.message).map((r) => r.message!), ...run.warnings];
  if (!notes.length) return null;
  return (
    <Notice>
      <span className="flex flex-col gap-1">
        <span className="font-medium">The restore finished.</span>
        {notes.map((n) => (
          <span key={n} className="text-[13.5px] text-muted">
            {n}
          </span>
        ))}
      </span>
    </Notice>
  );
}

function RunList({ runs }: { runs: BackupRun[] }) {
  return (
    <Card>
      <ul className="divide-y divide-line" aria-label="Backup history">
        {runs.map((r) => (
          <li key={r.id} className="flex gap-3 px-5 py-3">
            <span className="mt-0.5 shrink-0">
              {r.status === "succeeded" ? (
                <CircleCheck aria-label="Succeeded" className="size-4 text-ok" />
              ) : r.status === "failed" ? (
                <CircleX aria-label="Failed" className="size-4 text-bad" />
              ) : (
                <History aria-label="Running" className="size-4 text-accent-text" />
              )}
            </span>
            <div className="flex min-w-0 flex-1 flex-col gap-1">
              <p className="flex flex-wrap items-baseline justify-between gap-x-3 text-[14.5px]">
                <span className="font-medium">{kindWords[r.kind] ?? r.kind}</span>
                <span className="text-[13px] text-muted">{formatDate(r.startedAt)}</span>
              </p>
              <p className={cx("text-[13px]", r.status === "failed" ? "text-bad" : "text-muted")}>
                {r.status === "failed"
                  ? r.error?.message
                  : [r.sizeBytes !== null && r.kind !== "restore" ? formatBytes(r.sizeBytes) : null, r.durationMs !== null ? formatDuration(r.durationMs) : null]
                      .filter(Boolean)
                      .join(" · ") || (r.status === "running" ? "Running" : "")}
              </p>
              {r.kind !== "restore" && r.parts.length > 0 && (
                <div className="flex flex-wrap gap-1">
                  <PartBadges parts={r.parts} />
                </div>
              )}
              {r.kind === "restore" && <PartResults run={r} />}
              {r.warnings.map((w) => (
                <p key={w} className="text-[13px] text-muted">
                  {w}
                </p>
              ))}
            </div>
          </li>
        ))}
      </ul>
    </Card>
  );
}

interface OverrideState {
  own: boolean;
  schedule: ScheduleForm;
  destination: string;
  keep: string;
}

/** This site's own settings; off means "use the defaults". The storage switch is kept as it is. */
function OverrideForm({ site, d }: { site: Site; d: SiteBackups }) {
  const overview = useBackups();
  const ownNow = hasOwn(d);
  const initial = (): OverrideState => ({ own: ownNow, schedule: scheduleForm(d.settings.schedule), destination: d.settings.destination, keep: String(d.settings.keep) });
  const [f, setF] = useState<OverrideState>(initial);
  const [errors, setErrors] = useState<{ schedule: ScheduleErrors; destination?: string; keep?: string; form?: string }>({ schedule: {} });
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState(false);

  async function save(e: FormEvent) {
    e.preventDefault();
    const er: typeof errors = { schedule: f.own ? checkSchedule(f.schedule) : {} };
    const keep = Number(f.keep);
    if (f.own && !f.destination.trim()) er.destination = "Enter a folder.";
    if (f.own && (!Number.isInteger(keep) || keep < 1 || keep > 1000)) er.keep = "Use 1 to 1000.";
    setErrors(er);
    if (Object.values(er.schedule).some(Boolean) || er.destination || er.keep) return;
    setBusy(true);
    setSaved(false);
    try {
      const body = f.own
        ? { schedule: scheduleBody(f.schedule), destination: f.destination.trim(), keep }
        : { schedule: null, destination: null, keep: null };
      storeSiteBackups(await api.updateSiteBackupSettings(site.name, body));
      setSaved(true);
    } catch (err) {
      if (err instanceof ApiError && err.fields) setErrors({ schedule: scheduleErrorsFrom(err.fields), destination: err.fields.destination, keep: err.fields.keep });
      else setErrors({ schedule: {}, form: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  const server = networkServer(f.destination);
  const signedIn = server ? overview.data?.signins.some((s) => s.server === server) : true;
  return (
    <form onSubmit={save} noValidate className="flex flex-col gap-5 rounded-card border border-line bg-surface p-5 shadow-card">
      <label className="flex items-center gap-2.5 text-[14.5px]">
        <input
          type="checkbox"
          className="size-4 accent-(--ns-accent)"
          checked={!f.own}
          onChange={(e) => {
            setF({ ...f, own: !e.target.checked });
            setSaved(false);
          }}
        />
        Use the defaults from Settings
      </label>
      {f.own && (
        <>
          <ScheduleFields value={f.schedule} errors={errors.schedule} onChange={(schedule) => { setF({ ...f, schedule }); setSaved(false); }} />
          <Field label="Folder" error={errors.destination}>
            {(p) => <Input {...p} mono spellCheck={false} autoComplete="off" value={f.destination} onChange={(e) => { setF({ ...f, destination: e.target.value }); setSaved(false); }} />}
          </Field>
          {server && !signedIn && <p className="text-[13.5px] text-muted">Save the sign-in for {server} in Settings → Backups.</p>}
          <Field label="Backups to keep" error={errors.keep} className="max-w-48">
            {(p) => <Input {...p} inputMode="numeric" value={f.keep} onChange={(e) => { setF({ ...f, keep: e.target.value }); setSaved(false); }} />}
          </Field>
          <TestDestination destination={f.destination} />
        </>
      )}
      {errors.form && (
        <p role="alert" className="text-sm text-bad">
          {errors.form}
        </p>
      )}
      <div className="flex items-center gap-4">
        <Button type="submit" variant="primary" busy={busy} disabled={!f.own && !ownNow}>
          Save
        </Button>
        {saved && (
          <p className="flex items-center gap-1.5 text-[14px] text-ok ns-fade-in" role="status">
            <CircleCheck aria-hidden className="size-4" />
            Saved
          </p>
        )}
      </div>
    </form>
  );
}
