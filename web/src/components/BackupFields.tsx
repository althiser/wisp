import { useState, type FormEvent, type KeyboardEvent } from "react";
import { CircleCheck, KeyRound } from "lucide-react";
import { api, ApiError, errorMessage } from "../api/client";
import { invalidate } from "../api/store";
import { keys } from "../api/queries";
import type { BackupSchedule, BackupScheduleKind, BackupTest } from "../api/types";
import { Button, Field, Input, cx } from "./ui";
import { PasswordInput } from "./PasswordInput";

// Shared by Settings → Backups and a site's own backup settings.

export interface ScheduleForm {
  kind: BackupScheduleKind;
  at: string;
  hours: string;
  days: number[];
}

export const scheduleForm = (s: BackupSchedule): ScheduleForm => ({
  kind: s.kind,
  at: s.at ?? "03:00",
  hours: String(s.hours ?? 6),
  days: s.days ?? [1, 2, 3, 4, 5],
});

export const scheduleBody = (f: ScheduleForm): BackupSchedule => ({
  kind: f.kind,
  at: f.kind === "daily" || f.kind === "weekly" ? f.at : null,
  hours: f.kind === "hours" ? Number(f.hours) : null,
  days: f.kind === "weekly" ? [...f.days].sort() : null,
});

export type ScheduleErrors = { kind?: string; at?: string; hours?: string; days?: string };

/** Client-side checks; the server checks the same. */
export function checkSchedule(f: ScheduleForm): ScheduleErrors {
  const e: ScheduleErrors = {};
  if ((f.kind === "daily" || f.kind === "weekly") && !/^([01]?\d|2[0-3]):[0-5]\d$/.test(f.at)) e.at = "Use a time like 03:00.";
  const h = Number(f.hours);
  if (f.kind === "hours" && (!Number.isInteger(h) || h < 1 || h > 168)) e.hours = "Use 1 to 168.";
  if (f.kind === "weekly" && f.days.length === 0) e.days = "Choose at least one day.";
  return e;
}

export function scheduleErrorsFrom(fields: Record<string, string>): ScheduleErrors {
  return { kind: fields["schedule.kind"], at: fields["schedule.at"], hours: fields["schedule.hours"], days: fields["schedule.days"] };
}

const kinds: { value: BackupScheduleKind; label: string }[] = [
  { value: "daily", label: "Daily" },
  { value: "hours", label: "Every few hours" },
  { value: "weekly", label: "Weekly" },
  { value: "off", label: "Off" },
];

// Monday first; values are 0 Sunday … 6 Saturday.
const dayOrder = [1, 2, 3, 4, 5, 6, 0];
const dayShort = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];

/** Plain words for a schedule: "Daily at 03:00". */
export function describeSchedule(s: BackupSchedule): string {
  switch (s.kind) {
    case "daily":
      return `Daily at ${s.at}`;
    case "hours":
      return s.hours === 1 ? "Every hour" : `Every ${s.hours} hours`;
    case "weekly":
      return `${dayOrder.filter((d) => s.days?.includes(d)).map((d) => dayShort[d]).join(", ")} at ${s.at}`;
    default:
      return "Off";
  }
}

export function ScheduleFields({
  value,
  onChange,
  errors,
}: {
  value: ScheduleForm;
  onChange: (v: ScheduleForm) => void;
  errors: ScheduleErrors;
}) {
  const set = (p: Partial<ScheduleForm>) => onChange({ ...value, ...p });
  function onKey(e: KeyboardEvent<HTMLButtonElement>) {
    const i = kinds.findIndex((k) => k.value === value.kind);
    const d = e.key === "ArrowRight" || e.key === "ArrowDown" ? 1 : e.key === "ArrowLeft" || e.key === "ArrowUp" ? -1 : 0;
    if (!d) return;
    e.preventDefault();
    const next = kinds[(i + d + kinds.length) % kinds.length]!;
    set({ kind: next.value });
    (e.currentTarget.parentElement?.querySelectorAll("button")[kinds.indexOf(next)] as HTMLButtonElement | undefined)?.focus();
  }
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-col gap-1.5">
        <span id="schedule-label" className="text-sm font-medium">
          When
        </span>
        <div role="radiogroup" aria-labelledby="schedule-label" className="grid grid-cols-2 gap-0.5 rounded-control border border-line-strong bg-subtle p-0.5 sm:inline-flex sm:self-start">
          {kinds.map((k) => (
            <button
              key={k.value}
              type="button"
              role="radio"
              aria-checked={value.kind === k.value}
              tabIndex={value.kind === k.value ? 0 : -1}
              onClick={() => set({ kind: k.value })}
              onKeyDown={onKey}
              className={cx(
                "h-8 whitespace-nowrap rounded-[6px] px-3 text-sm font-medium transition-colors",
                value.kind === k.value ? "bg-surface text-text shadow-card" : "text-muted hover:text-text",
              )}
            >
              {k.label}
            </button>
          ))}
        </div>
      </div>
      {value.kind === "weekly" && (
        <div className="flex flex-col gap-1.5">
          <span id="days-label" className="text-sm font-medium">
            Days
          </span>
          <div role="group" aria-labelledby="days-label" className="flex flex-wrap gap-1.5">
            {dayOrder.map((d) => {
              const on = value.days.includes(d);
              return (
                <button
                  key={d}
                  type="button"
                  aria-pressed={on}
                  onClick={() => set({ days: on ? value.days.filter((x) => x !== d) : [...value.days, d] })}
                  className={cx(
                    "h-8 w-12 rounded-control border text-[13px] font-medium transition-colors",
                    on ? "border-accent bg-accent-soft text-accent-text" : "border-line-strong bg-surface text-muted hover:text-text",
                  )}
                >
                  {dayShort[d]}
                </button>
              );
            })}
          </div>
          {errors.days && (
            <p className="text-[13px] text-bad" role="alert">
              {errors.days}
            </p>
          )}
        </div>
      )}
      {(value.kind === "daily" || value.kind === "weekly") && (
        <Field label="Time" error={errors.at} className="max-w-36">
          {(p) => <Input {...p} type="time" value={value.at} onChange={(e) => set({ at: e.target.value })} />}
        </Field>
      )}
      {value.kind === "hours" && (
        <Field label="Every (hours)" error={errors.hours} className="max-w-36">
          {(p) => <Input {...p} inputMode="numeric" value={value.hours} onChange={(e) => set({ hours: e.target.value })} />}
        </Field>
      )}
    </div>
  );
}

/** \\server\… → server (lower case), else null. */
export function networkServer(path: string): string | null {
  const m = /^(?:\\\\|\/\/)([^\\/]+)[\\/][^\\/]/.exec(path.trim());
  return m ? m[1]!.toLowerCase() : null;
}

/** "Test folder": runs inside the service and says plainly what failed. */
export function TestDestination({ destination, disabled }: { destination: string; disabled?: boolean }) {
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<{ for: string; test: BackupTest } | { for: string; error: string } | null>(null);

  async function run() {
    const d = destination.trim();
    setBusy(true);
    setResult(null);
    try {
      setResult({ for: d, test: await api.testBackupDestination(d) });
    } catch (e) {
      setResult({ for: d, error: e instanceof ApiError && e.fields?.destination ? e.fields.destination : errorMessage(e) });
    } finally {
      setBusy(false);
    }
  }

  const current = result && result.for === destination.trim() ? result : null;
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
      <Button onClick={() => void run()} busy={busy} disabled={disabled || !destination.trim()}>
        Test folder
      </Button>
      {current && "test" in current && current.test.ok && (
        <p role="status" className="flex items-center gap-1.5 text-[14px] text-ok ns-fade-in">
          <CircleCheck aria-hidden className="size-4" />
          NextServer can write there
        </p>
      )}
      {current && "test" in current && !current.test.ok && (
        <p role="alert" className="min-w-0 text-[14px] text-bad ns-fade-in">
          {current.test.error?.message}
        </p>
      )}
      {current && "error" in current && (
        <p role="alert" className="min-w-0 text-[14px] text-bad ns-fade-in">
          {current.error}
        </p>
      )}
    </div>
  );
}

/**
 * The sign-in for one network server. The password is sent once and
 * never shown again; a saved sign-in shows only its username.
 */
export function NetworkSignin({ server, username }: { server: string; username: string | null }) {
  const [editing, setEditing] = useState(!username);
  const [user, setUser] = useState(username ?? "");
  const [password, setPassword] = useState("");
  const [errors, setErrors] = useState<{ username?: string; password?: string; form?: string }>({});
  const [busy, setBusy] = useState<"save" | "remove" | null>(null);

  async function save(e: FormEvent) {
    e.preventDefault();
    const er: typeof errors = {};
    if (!user.trim()) er.username = "Enter the username.";
    if (!password) er.password = "Enter the password.";
    setErrors(er);
    if (Object.keys(er).length) return;
    setBusy("save");
    try {
      await api.saveBackupSignin(server, user.trim(), password);
      setPassword("");
      setEditing(false);
      invalidate(keys.backups);
    } catch (err) {
      if (err instanceof ApiError && err.fields && (err.fields.username || err.fields.password)) setErrors({ username: err.fields.username, password: err.fields.password });
      else setErrors({ form: errorMessage(err) });
    } finally {
      setBusy(null);
    }
  }

  async function remove() {
    setBusy("remove");
    try {
      await api.deleteBackupSignin(server);
      setUser("");
      setEditing(true);
      invalidate(keys.backups);
    } catch (err) {
      setErrors({ form: errorMessage(err) });
    } finally {
      setBusy(null);
    }
  }

  if (!editing && username) {
    return (
      <div className="flex flex-col gap-3 rounded-card border border-line bg-subtle/50 p-4 sm:flex-row sm:items-center sm:justify-between">
        <p className="flex min-w-0 items-center gap-2 text-[14.5px]">
          <KeyRound aria-hidden className="size-4 shrink-0 text-muted" />
          <span className="min-w-0 break-all">
            Signed in to <span className="font-medium">{server}</span> as <span className="font-medium">{username}</span>
          </span>
        </p>
        <div className="flex shrink-0 gap-2">
          <Button size="sm" onClick={() => setEditing(true)}>
            Change
          </Button>
          <Button size="sm" variant="ghost" busy={busy === "remove"} onClick={() => void remove()}>
            Remove
          </Button>
        </div>
      </div>
    );
  }

  return (
    <form onSubmit={save} noValidate className="flex flex-col gap-4 rounded-card border border-line bg-subtle/50 p-4" aria-label={`Sign-in for ${server}`}>
      <p className="text-[14.5px] font-medium">
        Sign-in for <span className="break-all">{server}</span>
      </p>
      <div className="grid gap-4 sm:grid-cols-2">
        <Field label="Username" hint="For a PC, SERVER\username." error={errors.username}>
          {(p) => <Input {...p} autoComplete="off" spellCheck={false} value={user} onChange={(e) => setUser(e.target.value)} />}
        </Field>
        <Field label="Password" error={errors.password}>
          {(p) => <PasswordInput {...p} autoComplete="new-password" value={password} onChange={(e) => setPassword(e.target.value)} />}
        </Field>
      </div>
      {errors.form && (
        <p role="alert" className="text-sm text-bad">
          {errors.form}
        </p>
      )}
      <div className="flex items-center gap-2">
        <Button type="submit" variant="primary" busy={busy === "save"}>
          Save sign-in
        </Button>
        {username && (
          <Button variant="ghost" onClick={() => setEditing(false)}>
            Cancel
          </Button>
        )}
      </div>
    </form>
  );
}
