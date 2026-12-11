import { useState, type ReactNode } from "react";
import type { BackupPart, RestorePlan } from "../api/types";
import { formatBytes } from "../lib/format";
import { Button, Field, cx } from "./ui";
import { PasswordInput } from "./PasswordInput";

// Shared by a site's restore dialog and Settings → Backups ("Restore a site
// from a backup file"). Passwords live in component state only.

export const partOrder: BackupPart[] = ["database", "redis", "settings", "storage", "site"];

/** Names in lists and checkboxes. */
export const partName: Record<BackupPart, string> = {
  database: "Database",
  redis: "Redis",
  settings: "Settings",
  storage: "Storage folder",
  site: "Site configuration",
};

/** Short labels on a file's row. */
const partShort: Record<BackupPart, string> = { database: "Database", redis: "Redis", settings: "Settings", storage: "Storage", site: "Site" };

export const sortParts = (parts: BackupPart[]) => partOrder.filter((p) => parts.includes(p));

/** A small quiet label, like the other badges in the UI. */
export function Badge({ children, tone }: { children: ReactNode; tone?: "bad" }) {
  return (
    <span
      className={cx(
        "inline-flex shrink-0 items-center rounded-full px-1.5 text-[11px] leading-[18px]",
        tone === "bad" ? "bg-bad-soft font-medium text-bad" : "border border-line-strong text-muted",
      )}
    >
      {children}
    </span>
  );
}

export function PartBadges({ parts }: { parts: BackupPart[] }) {
  return (
    <>
      {sortParts(parts).map((p) => (
        <Badge key={p}>{partShort[p]}</Badge>
      ))}
    </>
  );
}

/** "existing": restoring into this site. "new": the plan of a file being restored as a new site. */
export type PlanMode = "existing" | "new";

/** The parts checked when a plan first shows: every part present, except the site configuration (into an existing site) and settings not yet opened. */
export function defaultParts(plan: RestorePlan, mode: PlanMode): Set<BackupPart> {
  const s = new Set<BackupPart>();
  for (const { part } of plan.parts) {
    if (part === "site" && mode === "existing") continue;
    if (part === "settings" && plan.settings?.state !== "ready") continue;
    s.add(part);
  }
  if (mode === "new") s.add("site");
  return s;
}

const sizeOf = (p: RestorePlan["parts"][number]) => {
  const bits = [p.sizeBytes !== null && p.part !== "site" ? formatBytes(p.sizeBytes) : null, p.files !== null ? `${p.files} ${p.files === 1 ? "file" : "files"}` : null].filter(Boolean);
  return bits.join(", ");
};

/**
 * "Choose what to bring back": one checkbox per part in the file, with what
 * restoring it does. Settings need the backup password they were made with;
 * `onPassword` asks for the plan again with it.
 */
export function PlanParts({
  plan,
  mode,
  chosen,
  onChange,
  onPassword,
  passwordBusy,
  passwordError,
  partsError,
}: {
  plan: RestorePlan;
  mode: PlanMode;
  chosen: Set<BackupPart>;
  onChange: (next: Set<BackupPart>) => void;
  onPassword: (password: string) => void;
  passwordBusy: boolean;
  /** An error for the password from the restore request itself. */
  passwordError?: string | null;
  partsError?: string | null;
}) {
  const toggle = (p: BackupPart, on: boolean) => {
    const next = new Set(chosen);
    if (on) next.add(p);
    else next.delete(p);
    onChange(next);
  };
  const parts = partOrder.map((p) => plan.parts.find((x) => x.part === p)).filter((x): x is RestorePlan["parts"][number] => !!x);
  return (
    <fieldset className="flex flex-col gap-3">
      <legend className="mb-3 text-[14.5px] font-medium">Choose what to bring back.</legend>
      {parts.map((p) => {
        const size = sizeOf(p);
        const label = (
          <>
            <span className="font-medium">{partName[p.part]}</span>
            {size && <span className="text-muted"> · {size}</span>}
          </>
        );
        if (mode === "new" && p.part === "site") {
          return (
            <div key={p.part} className="flex flex-col gap-1 text-[14.5px]">
              <p>{label}</p>
              <p className="text-[13.5px] text-muted">Always included: the new site is made from it.</p>
            </div>
          );
        }
        const settingsLocked = p.part === "settings" && plan.settings?.state !== "ready";
        return (
          <div key={p.part} className="flex flex-col gap-1 text-[14.5px]">
            <label className={cx("flex items-start gap-2.5", settingsLocked && "text-muted")}>
              <input
                type="checkbox"
                className="mt-[3px] size-4 shrink-0 accent-(--ns-accent)"
                checked={chosen.has(p.part)}
                disabled={settingsLocked}
                onChange={(e) => toggle(p.part, e.target.checked)}
              />
              <span className="min-w-0">{label}</span>
            </label>
            <div className="flex flex-col gap-1 pl-[26px] text-[13.5px] text-muted">
              <PartDetail plan={plan} part={p.part} mode={mode} onPassword={onPassword} passwordBusy={passwordBusy} passwordError={passwordError} />
            </div>
          </div>
        );
      })}
      {partsError && (
        <p role="alert" className="text-[13px] text-bad">
          {partsError}
        </p>
      )}
    </fieldset>
  );
}

function PartDetail({
  plan,
  part,
  mode,
  onPassword,
  passwordBusy,
  passwordError,
}: {
  plan: RestorePlan;
  part: BackupPart;
  mode: PlanMode;
  onPassword: (password: string) => void;
  passwordBusy: boolean;
  passwordError?: string | null;
}) {
  switch (part) {
    case "database":
      return <p>{mode === "existing" ? "Replaces the database. The site stops while this runs." : "A database is made for the new site from this backup."}</p>;
    case "redis":
      return <p>{mode === "existing" ? "Replaces the Redis data. The site stops while this runs." : "Redis is turned on for the new site with this data."}</p>;
    case "storage":
      return <p>{mode === "existing" ? "The current files are kept in a storage.before-restore folder beside it; nothing is merged." : "The files go into the new site's storage folder."}</p>;
    case "site":
      return (
        <>
          {plan.siteChanges.length === 0 ? (
            <p>No changes.</p>
          ) : (
            <ul className="flex flex-col gap-0.5">
              {plan.siteChanges.map((c) => (
                <li key={c.field} className="break-words">
                  <span className="text-text">{c.field}:</span> {c.from || "none"} → <span className="text-text">{c.to || "none"}</span>
                </li>
              ))}
            </ul>
          )}
          <p>The source isn't changed.</p>
        </>
      );
    case "settings": {
      const s = plan.settings;
      if (!s) return null;
      if (s.state !== "ready") {
        return <SettingsPassword earlier={s.earlierPassword} wrong={s.state === "wrong_password"} error={passwordError} busy={passwordBusy} onPassword={onPassword} />;
      }
      return (
        <>
          <Names label="Added" names={s.add} />
          <Names label="Replaced" names={s.replace} />
          {s.unchanged > 0 && <p>Unchanged: {s.unchanged}</p>}
          {s.add.length === 0 && s.replace.length === 0 && s.unchanged === 0 && <p>No settings.</p>}
          {mode === "existing" && <p>Settings this site has that the backup doesn't are kept.</p>}
        </>
      );
    }
  }
}

function Names({ label, names }: { label: string; names: string[] }) {
  if (!names.length) return null;
  return (
    <p className="break-words">
      {label}: <span className="font-mono text-[12.5px] text-text">{names.join(", ")}</span>
    </p>
  );
}

function SettingsPassword({
  earlier,
  wrong,
  error,
  busy,
  onPassword,
}: {
  earlier: boolean;
  wrong: boolean;
  error?: string | null;
  busy: boolean;
  onPassword: (password: string) => void;
}) {
  const [value, setValue] = useState("");
  const [empty, setEmpty] = useState(false);
  const submit = () => {
    if (!value) {
      setEmpty(true);
      return;
    }
    onPassword(value);
  };
  const shownError = empty ? "Enter the password." : wrong ? "That password doesn't open this backup's settings." : error;
  return (
    <div className="flex flex-col gap-2">
      <p>
        {earlier
          ? "This backup was made with an earlier backup password. Enter that password to restore its settings."
          : "No backup password is set on this PC. Enter the password this backup was made with."}
      </p>
      <div className="flex flex-col gap-2 sm:flex-row sm:items-start">
        <Field label="Backup password" error={shownError} className="min-w-0 flex-1 [&>label]:sr-only">
          {(p) => (
            <PasswordInput
              {...p}
              autoComplete="off"
              value={value}
              onChange={(e) => {
                setValue(e.target.value);
                setEmpty(false);
              }}
              onKeyDown={(e) => {
                if (e.key === "Enter") {
                  e.preventDefault();
                  submit();
                }
              }}
            />
          )}
        </Field>
        <Button busy={busy} onClick={submit} className="self-start">
          Use password
        </Button>
      </div>
    </div>
  );
}
