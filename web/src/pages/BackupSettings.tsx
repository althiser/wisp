import { useEffect, useRef, useState, type FormEvent } from "react";
import { CircleCheck } from "lucide-react";
import { api, ApiError, errorMessage } from "../api/client";
import { keys, storeSiteBackups, useBackups, useSites } from "../api/queries";
import { invalidate, setData } from "../api/store";
import type { BackupPart, BackupsOverview, RestorePlan } from "../api/types";
import { Button, ButtonLink, Field, Input, LoadError, Skeleton } from "../components/ui";
import { PasswordInput } from "../components/PasswordInput";
import { PlanParts, defaultParts, sortParts } from "../components/BackupRestore";
import { formatBytes, formatDate } from "../lib/format";
import {
  NetworkSignin,
  ScheduleFields,
  TestDestination,
  checkSchedule,
  networkServer,
  scheduleBody,
  scheduleErrorsFrom,
  scheduleForm,
  type ScheduleErrors,
  type ScheduleForm,
} from "../components/BackupFields";

interface Form {
  schedule: ScheduleForm;
  destination: string;
  keep: string;
}

const formOf = (o: BackupsOverview): Form => ({ schedule: scheduleForm(o.settings.schedule), destination: o.settings.destination, keep: String(o.settings.keep) });

/** Settings → Backups: the defaults every site uses unless it has its own. */
export function BackupSettings() {
  const backups = useBackups();
  const [form, setForm] = useState<Form | null>(null);
  const picked = useRef<string | null>(null);
  const [errors, setErrors] = useState<{ schedule: ScheduleErrors; destination?: string; keep?: string; form?: string }>({ schedule: {} });
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState(false);

  useEffect(() => {
    if (!backups.data) return;
    // Follow changes made elsewhere unless the form was edited.
    const next = formOf(backups.data);
    if (form === null || JSON.stringify(form) === picked.current) setForm(next);
    picked.current = JSON.stringify(next);
  }, [backups.data]);

  if (backups.error && !backups.data) return <LoadError message={backups.error.message} onRetry={() => void backups.reload()} />;
  if (!form || !backups.data) return <Skeleton className="h-40" />;
  const o = backups.data;
  const f = form;

  async function save(e: FormEvent) {
    e.preventDefault();
    const er: typeof errors = { schedule: checkSchedule(f.schedule) };
    const keep = Number(f.keep);
    if (!f.destination.trim()) er.destination = "Enter a folder.";
    if (!Number.isInteger(keep) || keep < 1 || keep > 1000) er.keep = "Use 1 to 1000.";
    setErrors(er);
    if (Object.values(er.schedule).some(Boolean) || er.destination || er.keep) return;
    setBusy(true);
    setSaved(false);
    try {
      const s = await api.updateBackupSettings({ schedule: scheduleBody(f.schedule), destination: f.destination.trim(), keep });
      setData<BackupsOverview>(keys.backups, (prev) => (prev ? { ...prev, settings: s } : prev));
      setForm({ schedule: scheduleForm(s.schedule), destination: s.destination, keep: String(s.keep) });
      invalidate(keys.backups);
      setSaved(true);
    } catch (err) {
      if (err instanceof ApiError && err.fields) {
        setErrors({ schedule: scheduleErrorsFrom(err.fields), destination: err.fields.destination, keep: err.fields.keep, form: Object.keys(err.fields).length ? undefined : err.message });
      } else setErrors({ schedule: {}, form: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  const changed = JSON.stringify(f) !== JSON.stringify(formOf(o));
  const server = networkServer(f.destination);
  const signin = server ? o.signins.find((s) => s.server === server) : undefined;

  return (
    <div className="flex flex-col gap-6">
      <form onSubmit={save} noValidate className="flex flex-col gap-5">
        <ScheduleFields value={f.schedule} errors={errors.schedule} onChange={(schedule) => { setForm({ ...f, schedule }); setSaved(false); }} />
        <Field label="Folder" hint={"On this PC, a USB disk, or a network folder like \\\\server\\backups."} error={errors.destination}>
          {(p) => (
            <Input {...p} mono spellCheck={false} autoComplete="off" value={f.destination} onChange={(e) => { setForm({ ...f, destination: e.target.value }); setSaved(false); }} />
          )}
        </Field>
        <Field label="Backups to keep" hint="Per site. Older ones are deleted." error={errors.keep} className="max-w-48">
          {(p) => <Input {...p} inputMode="numeric" value={f.keep} onChange={(e) => { setForm({ ...f, keep: e.target.value }); setSaved(false); }} />}
        </Field>
        {errors.form && (
          <p role="alert" className="text-sm text-bad">
            {errors.form}
          </p>
        )}
        <div className="flex flex-wrap items-center gap-x-4 gap-y-3">
          <Button type="submit" variant="primary" busy={busy} disabled={!changed}>
            Save
          </Button>
          {saved && !changed && (
            <p className="flex items-center gap-1.5 text-[14px] text-ok ns-fade-in" role="status">
              <CircleCheck aria-hidden className="size-4" />
              Saved
            </p>
          )}
        </div>
      </form>
      {server && <NetworkSignin key={`${server}:${signin?.username ?? ""}`} server={server} username={signin?.username ?? null} />}
      <div className="border-t border-line pt-5">
        <TestDestination destination={f.destination} />
      </div>
    </div>
  );
}

const dayFmt = new Intl.DateTimeFormat(undefined, { day: "numeric", month: "long", year: "numeric" });

/**
 * Settings → Backup password: settings are kept in backups only encrypted
 * with it. The password is sent once and never comes back.
 */
export function BackupPasswordSettings() {
  const backups = useBackups();
  const box = useRef<HTMLDivElement>(null);
  const [value, setValue] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState<"set" | "changed" | null>(null);
  const loaded = !!backups.data;

  // "Set a backup password" on a site's Backups tab links here.
  useEffect(() => {
    if (loaded && window.location.hash === "#backup-password") (box.current?.closest("section") ?? box.current)?.scrollIntoView({ block: "start" });
  }, [loaded]);

  if (backups.error && !backups.data) return <LoadError message={backups.error.message} onRetry={() => void backups.reload()} />;
  if (!backups.data) return <Skeleton className="h-28" />;
  const pw = backups.data.password;
  const min = pw.minLength || 12;

  async function save(e: FormEvent) {
    e.preventDefault();
    if (value.length < min) {
      setError(`Use at least ${min} characters.`);
      return;
    }
    setBusy(true);
    setError(null);
    setDone(null);
    try {
      const was = pw.set;
      const next = await api.setBackupPassword(value);
      setValue("");
      setData<BackupsOverview>(keys.backups, (prev) => (prev ? { ...prev, password: next } : prev));
      // Every site's passwordSet, and which files match it, may change.
      invalidate(keys.backups);
      invalidate("backupfiles:");
      setDone(was ? "changed" : "set");
    } catch (err) {
      setError(err instanceof ApiError && err.fields?.password ? err.fields.password : errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div ref={box} className="flex flex-col gap-5">
      <p className="text-[14.5px]">
        {pw.set
          ? `Set${pw.setAt ? ` on ${dayFmt.format(new Date(pw.setAt))}` : ""}. Scheduled backups use it on their own.`
          : "Settings (environment variables) are kept in backups only when they are encrypted with this password. Until you set one, backups leave the settings out."}
      </p>
      <form onSubmit={save} noValidate className="flex flex-col gap-4">
        <input type="text" autoComplete="username" value="nextserver-backups" readOnly hidden />
        <Field label="Backup password" hint={`At least ${min} characters.`} error={error} className="max-w-sm">
          {(p) => (
            <PasswordInput
              {...p}
              autoComplete="new-password"
              value={value}
              onChange={(e) => {
                setValue(e.target.value);
                setError(null);
                setDone(null);
              }}
            />
          )}
        </Field>
        <div className="flex flex-wrap items-center gap-x-4 gap-y-3">
          <Button type="submit" variant="primary" busy={busy}>
            {pw.set ? "Change password" : "Set password"}
          </Button>
          {done && (
            <p className="flex items-center gap-1.5 text-[14px] text-ok ns-fade-in" role="status">
              <CircleCheck aria-hidden className="size-4" />
              {done === "set" ? "Password set" : "Password changed"}
            </p>
          )}
        </div>
      </form>
      <div className="flex flex-col gap-2 text-[13.5px]">
        <p className="font-medium text-text">
          Keep this password somewhere safe. If it's lost, the settings in backups made with it can't be recovered, and NextServer can't reset it.
        </p>
        {pw.set && <p className="text-muted">A new password is used for new backups only. Restoring an older backup asks for the password it was made with.</p>}
      </div>
    </div>
  );
}

/**
 * Settings → Restore a site from a backup file: reads a .nsbackup file (from
 * another PC, say), then creates the site from it, stopped, and restores the
 * chosen parts into it.
 */
export function RestoreSiteFromFile() {
  const sites = useSites();
  const [path, setPath] = useState("");
  const [plan, setPlan] = useState<RestorePlan | null>(null);
  const [name, setName] = useState("");
  const [chosen, setChosen] = useState<Set<BackupPart>>(new Set());
  const [password, setPassword] = useState<string | null>(null);
  const [busy, setBusy] = useState<"read" | "password" | "restore" | null>(null);
  const [errors, setErrors] = useState<{ path?: string; name?: string; password?: string; parts?: string; form?: string }>({});
  const [done, setDone] = useState<{ name: string; plan: RestorePlan } | null>(null);

  function reset() {
    setPlan(null);
    setPassword(null);
    setChosen(new Set());
    setErrors({});
  }

  async function read(e: FormEvent) {
    e.preventDefault();
    const p = path.trim();
    if (!p) {
      setErrors({ path: "Enter the full path of a backup file." });
      return;
    }
    setBusy("read");
    reset();
    try {
      const pl = await api.inspectBackup(p);
      setPlan(pl);
      setName(pl.site);
      setChosen(defaultParts(pl, "new"));
    } catch (err) {
      setErrors({ path: err instanceof ApiError && err.fields?.path ? err.fields.path : errorMessage(err) });
    } finally {
      setBusy(null);
    }
  }

  async function tryPassword(pw: string) {
    setBusy("password");
    setErrors((x) => ({ ...x, password: undefined }));
    try {
      const pl = await api.inspectBackup(path.trim(), pw);
      setPlan(pl);
      if (pl.settings?.state === "ready") {
        setPassword(pw);
        setChosen((c) => new Set([...c, "settings"]));
      } else setPassword(null);
    } catch (err) {
      setErrors((x) => ({ ...x, password: err instanceof ApiError && err.fields?.password ? err.fields.password : errorMessage(err) }));
    } finally {
      setBusy(null);
    }
  }

  const taken = (n: string) => (plan?.nameTaken && n === plan.site) || !!sites.data?.some((s) => s.name === n);

  async function create(e: FormEvent) {
    e.preventDefault();
    if (!plan) return;
    const n = name.trim();
    if (!n) {
      setErrors({ name: "Enter a name for the site." });
      return;
    }
    if (taken(n)) {
      setErrors({ name: "A site with this name already exists." });
      return;
    }
    setBusy("restore");
    setErrors({});
    try {
      const parts = sortParts([...chosen, "site"]);
      const r = await api.restoreSite({ path: path.trim(), name: n, parts, ...(password && chosen.has("settings") ? { password } : {}) });
      storeSiteBackups(r);
      invalidate(keys.sites);
      setDone({ name: r.site, plan });
      setPath("");
      reset();
    } catch (err) {
      if (err instanceof ApiError && err.code === "name_taken") setErrors({ name: "A site with this name already exists." });
      else if (err instanceof ApiError && err.fields && Object.keys(err.fields).length) {
        const f = err.fields;
        setErrors({ name: f.name, password: f.password, parts: f.parts, path: f.path });
      } else setErrors({ form: errorMessage(err) });
    } finally {
      setBusy(null);
    }
  }

  if (done) {
    const src = done.plan.source;
    return (
      <div className="flex flex-col gap-4">
        <p className="flex items-start gap-2 text-[14.5px] text-ok" role="status">
          <CircleCheck aria-hidden className="mt-0.5 size-4 shrink-0" />
          <span>
            <span className="font-medium">{done.name}</span> was created and is stopped. Deploy it to build and start it.
          </span>
        </p>
        {src?.kind === "folder" && src.available === false && (
          <p className="text-[14px] text-muted">
            Its source folder <span className="font-mono text-[13px] break-all text-text">{src.location}</span> isn't on this PC. Change the source in the site's settings, then deploy.
          </p>
        )}
        <div className="flex flex-wrap gap-2">
          <ButtonLink href={`~/sites/${done.name}`} variant="primary">
            Open {done.name}
          </ButtonLink>
          <Button variant="ghost" onClick={() => setDone(null)}>
            Restore another file
          </Button>
        </div>
      </div>
    );
  }

  return (
    <div className="flex flex-col gap-5">
      <form onSubmit={read} noValidate className="flex flex-col gap-4">
        <Field
          label="Backup file"
          hint={"A .nsbackup file on this PC or in a network folder, like \\\\nas\\backups\\nextserver-shop-20261115T030000Z.nsbackup."}
          error={errors.path}
        >
          {(p) => (
            <Input
              {...p}
              mono
              spellCheck={false}
              autoComplete="off"
              value={path}
              onChange={(e) => {
                setPath(e.target.value);
                if (plan) reset();
                setErrors({});
              }}
            />
          )}
        </Field>
        {!plan && (
          <div>
            <Button type="submit" busy={busy === "read"}>
              Read backup
            </Button>
          </div>
        )}
      </form>

      {plan && (
        <form onSubmit={create} noValidate className="flex flex-col gap-5 border-t border-line pt-5 ns-fade-in">
          <p className="text-[14.5px]">
            Backup of <span className="font-medium">{plan.site}</span> from {formatDate(plan.createdAt)}
            <span className="text-muted"> · {formatBytes(plan.sizeBytes)}</span>
          </p>
          <Field label="Site name" error={errors.name} className="max-w-sm">
            {(p) => (
              <Input
                {...p}
                mono
                spellCheck={false}
                autoComplete="off"
                value={name}
                onChange={(e) => {
                  setName(e.target.value.toLowerCase());
                  setErrors((x) => ({ ...x, name: undefined }));
                }}
              />
            )}
          </Field>
          {plan.nameTaken && name.trim() === plan.site && !errors.name && <p className="-mt-3 text-[13px] text-bad">A site with this name already exists.</p>}
          <PlanParts
            plan={plan}
            mode="new"
            chosen={chosen}
            onChange={(c) => {
              setChosen(c);
              setErrors((x) => ({ ...x, parts: undefined }));
            }}
            onPassword={(pw) => void tryPassword(pw)}
            passwordBusy={busy === "password"}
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
          {errors.form && (
            <p role="alert" className="text-sm text-bad">
              {errors.form}
            </p>
          )}
          <div className="flex flex-wrap gap-2">
            <Button type="submit" variant="primary" busy={busy === "restore"}>
              Create site and restore
            </Button>
            <Button variant="ghost" onClick={() => { setPath(""); reset(); }}>
              Cancel
            </Button>
          </div>
        </form>
      )}
    </div>
  );
}
