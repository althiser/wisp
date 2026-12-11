import { useEffect, useRef, useState, type FormEvent } from "react";
import { Check, Copy, Eye, EyeOff, Plus } from "lucide-react";
import { api, ApiError, errorMessage } from "../../api/client";
import { keys, storeDatabase, storeSite, useDatabase, usePostgres } from "../../api/queries";
import { invalidate } from "../../api/store";
import type { Database as Db, Postgres, Site } from "../../api/types";
import { Button, ButtonLink, Card, Field, Input, LoadError, Problem, SectionTitle, Skeleton } from "../../components/ui";
import { Dialog, Disclosure, TypedConfirm } from "../../components/overlay";
import { formatBytes, timeAgo, useNow } from "../../lib/format";
import { PendingPrompt } from "./Environment";
import { Row, Stat } from "./Overview";
import { Link } from "wouter";
import { RedisArea } from "./Redis";
import { CopyFromExistingDialog, PreviousDatabaseCard, RestoreFromFileDialog } from "../../components/DatabaseElsewhere";

const KEY_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;

export function Database({ site }: { site: Site }) {
  const pg = usePostgres();
  const db = useDatabase(site.name);

  const failed = (db.error && !db.data) || (pg.error && !pg.data);
  if (failed) {
    return (
      <LoadError
        message={(db.error ?? pg.error)!.message}
        onRetry={() => {
          void db.reload();
          void pg.reload();
        }}
      />
    );
  }
  if (!db.data || !pg.data) {
    return (
      <div className="flex flex-col gap-3" aria-label="Loading database">
        <Skeleton className="h-24 w-full" />
        <Skeleton className="h-16 w-full" />
      </div>
    );
  }

  const database = db.data.database;
  const rebuildKeys = site.type === "static" && database ? [database.envKey] : [];
  const reloadAll = () => {
    void db.reload();
    invalidate(keys.env(site.name));
    void api.site(site.name).then(storeSite).catch(() => {});
  };
  return (
    <div className="flex flex-col gap-5">
      <PendingPrompt site={site} rebuildKeys={rebuildKeys} />
      {database ? <HasDatabase site={site} database={database} pg={pg.data} onReload={reloadAll} /> : pg.data.state === "running" ? <Create site={site} onReload={reloadAll} /> : <ServerOff pg={pg.data} />}
      <PreviousDatabaseCard site={site.name} onChanged={reloadAll} />
      <div className={database ? "border-t border-line pt-8" : undefined}>
        <RedisArea site={site} />
      </div>
    </div>
  );
}

/** One line on why there's nothing here yet, and where to fix it. */
function ServerOff({ pg }: { pg: Postgres }) {
  const line =
    pg.state === "crashed"
      ? "The built-in database stopped. Restart it in Settings."
      : pg.state === "off" || pg.state === "failed" || pg.state === "runtime_missing"
        ? "Turn on the built-in database in Settings."
        : "The built-in database is starting.";
  return (
    <Card className="flex flex-col gap-3 px-5 py-4 sm:flex-row sm:items-center sm:justify-between">
      <p className="text-[14.5px]">{line}</p>
      <ButtonLink href="~/settings" size="sm">
        Open Settings
      </ButtonLink>
    </Card>
  );
}

/**
 * Makes the site's database. With `replace`, the site's own value for envKey is overwritten
 * (the caller asked the user first); without it, a site that has its own value is refused
 * with 409 variable_exists.
 */
export async function createSiteDatabase(site: Site, envKey: string, replace: boolean): Promise<void> {
  const r = await api.createDatabase(site.name, envKey === "DATABASE_URL" ? undefined : envKey, replace);
  storeDatabase(site.name, r);
  invalidate(keys.env(site.name));
  // The new variable sets `pending`; the site event usually brings it, this makes sure.
  storeSite(await api.site(site.name));
}

/** True for the refusal that asks to confirm replacing the site's own value. */
export const isVariableExists = (e: unknown) => e instanceof ApiError && e.code === "variable_exists";

/**
 * The deliberate step before a new database replaces the site's own setting.
 * The old value is never shown here.
 */
export function ReplaceSettingDialog({
  open,
  envKey,
  busy,
  error,
  onClose,
  onConfirm,
}: {
  open: boolean;
  envKey: string;
  busy: boolean;
  error: string | null;
  onClose: () => void;
  onConfirm: () => void;
}) {
  return (
    <Dialog
      open={open}
      onClose={onClose}
      title={`Replace this site's ${envKey} setting?`}
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button variant="primary" busy={busy} onClick={onConfirm}>
            Replace and set up an empty database
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3 text-[14.5px]">
        <p>The site has its own {envKey} value. The new database's address takes its place, so the site uses the new database from its next start.</p>
        <p className="text-muted">The old value isn't shown or kept here. If you still need it, it's in your project's own files. The new database starts empty.</p>
        {error && (
          <p role="alert" className="text-[13.5px] text-bad">
            {error}
          </p>
        )}
      </div>
    </Dialog>
  );
}

function Create({ site, onReload }: { site: Site; onReload: () => void }) {
  const [envKey, setEnvKey] = useState("DATABASE_URL");
  const [errors, setErrors] = useState<{ envKey?: string; form?: string }>({});
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const [confirmError, setConfirmError] = useState<string | null>(null);
  const [copyOpen, setCopyOpen] = useState(false);
  const [restoreOpen, setRestoreOpen] = useState(false);

  async function run(k: string, replace: boolean) {
    setBusy(true);
    setErrors({});
    setConfirmError(null);
    try {
      await createSiteDatabase(site, k, replace);
      setConfirm(false);
    } catch (err) {
      if (isVariableExists(err)) setConfirm(true);
      else if (replace) setConfirmError(errorMessage(err));
      else if (err instanceof ApiError && err.fields?.envKey) setErrors({ envKey: err.fields.envKey });
      else setErrors({ form: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  async function create(e: FormEvent) {
    e.preventDefault();
    const k = envKey.trim();
    if (!KEY_RE.test(k)) {
      setErrors({ envKey: k ? "Use letters, numbers and _ only, not starting with a number." : "Type a name." });
      return;
    }
    await run(k, false);
  }

  return (
    <Card className="p-5 sm:p-6">
      <form onSubmit={create} noValidate className="flex flex-col gap-4">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <p className="font-medium">No database yet</p>
          <div className="flex flex-wrap gap-2">
            <Button type="button" size="sm" variant="secondary" onClick={() => setCopyOpen(true)}>
              Copy from an existing database…
            </Button>
            <Button type="button" size="sm" variant="secondary" onClick={() => setRestoreOpen(true)}>
              Restore from a file…
            </Button>
            <Button type="submit" variant="primary" busy={busy} icon={<Plus aria-hidden className="size-4" />}>
              Create database
            </Button>
          </div>
        </div>
        {errors.form && <Problem message={errors.form} />}
        <Disclosure label="Advanced" summary={envKey !== "DATABASE_URL" ? envKey : undefined} forceOpen={!!errors.envKey}>
          <Field label="Variable name" hint="The site finds its database through this variable." error={errors.envKey} className="max-w-sm">
            {(p) => (
              <Input
                {...p}
                mono
                spellCheck={false}
                autoComplete="off"
                value={envKey}
                onChange={(e) => {
                  setEnvKey(e.target.value.replace(/\s/g, "_"));
                  setErrors({});
                }}
              />
            )}
          </Field>
        </Disclosure>
      </form>
      <ReplaceSettingDialog
        open={confirm}
        envKey={envKey.trim()}
        busy={busy}
        error={confirmError}
        onClose={() => setConfirm(false)}
        onConfirm={() => void run(envKey.trim(), true)}
      />
      {copyOpen && (
        <CopyFromExistingDialog
          siteName={site.name}
          onClose={() => setCopyOpen(false)}
          onDone={onReload}
          onSwitchToFile={() => {
            setCopyOpen(false);
            setRestoreOpen(true);
          }}
        />
      )}
      {restoreOpen && <RestoreFromFileDialog siteName={site.name} onClose={() => setRestoreOpen(false)} onDone={onReload} />}
    </Card>
  );
}

function HasDatabase({ site, database, pg, onReload }: { site: Site; database: Db; pg: Postgres; onReload: () => void }) {
  const now = useNow(15_000);
  const running = pg.state === "running";
  const [copyOpen, setCopyOpen] = useState(false);
  const [restoreOpen, setRestoreOpen] = useState(false);
  return (
    <>
      {!running && <ServerOff pg={pg} />}
      <section>
        <SectionTitle
          action={
            <div className="flex flex-wrap gap-2">
              {running && (
                <ButtonLink href={`~/databases/${database.server ?? 18}/${encodeURIComponent(database.name)}`} size="sm" variant="primary">
                  Open
                </ButtonLink>
              )}
              {running && (
                <Button size="sm" variant="secondary" onClick={() => setCopyOpen(true)}>
                  Copy from existing…
                </Button>
              )}
              {running && (
                <Button size="sm" variant="secondary" onClick={() => setRestoreOpen(true)}>
                  Restore from a file…
                </Button>
              )}
            </div>
          }
        >
          Database
        </SectionTitle>
        <dl className="grid grid-cols-2 gap-3">
          <Stat label="Size" value={database.sizeBytes !== null ? formatBytes(database.sizeBytes) : null} />
          <Stat label="Open connections" value={database.connections !== null ? String(database.connections) : null} />
        </dl>
        <p className="mt-2 text-[12.5px] text-faint">
          {database.measuredAt && running ? `Measured ${timeAgo(database.measuredAt, now)}` : running ? "Not measured yet" : " "}
        </p>
      </section>

      <Card>
        <dl className="divide-y divide-line text-[14.5px]">
          <Row label="Name" value={database.name} mono />
          <Row label="Variable" value={database.envKey} mono />
        </dl>
        <div className="border-t border-line px-5 py-4">
          <Connection site={site} disabled={!running} key={database.createdAt} />
        </div>
      </Card>

      <p className="text-[14px] text-muted">
        The database is backed up with the rest of the site on the{" "}
        <Link href="/backups" className="font-medium text-accent-text hover:underline">
          Backups
        </Link>{" "}
        tab.
      </p>

      <Disclosure label="Advanced">
        <Card>
          <dl className="text-[14.5px]">
            <Row label="Role" value={database.role} mono />
          </dl>
        </Card>
      </Disclosure>

      <DropDatabase site={site} database={database} disabled={!running} />
      {copyOpen && (
        <CopyFromExistingDialog
          siteName={site.name}
          onClose={() => setCopyOpen(false)}
          onDone={onReload}
          onSwitchToFile={() => {
            setCopyOpen(false);
            setRestoreOpen(true);
          }}
        />
      )}
      {restoreOpen && (
        <RestoreFromFileDialog
          siteName={site.name}
          existingDatabase={database.name}
          onClose={() => setRestoreOpen(false)}
          onDone={onReload}
        />
      )}
    </>
  );
}

const mask = (url: string) => url.replace(/^([a-z]+:\/\/[^:/@]+:)[^@]*@/i, "$1••••••••@");

/**
 * Fetched only when asked for and kept in this component's state alone:
 * never in the shared cache, never logged.
 */
function Connection({ site, disabled }: { site: Site; disabled: boolean }) {
  const [url, setUrl] = useState<string | null>(null);
  const [shown, setShown] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [copied, setCopied] = useState(false);
  const code = useRef<HTMLElement>(null);
  const timer = useRef<number | undefined>(undefined);
  useEffect(() => () => window.clearTimeout(timer.current), []);

  async function load() {
    setBusy(true);
    setError(null);
    try {
      setUrl(await api.databaseConnection(site.name));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  async function copy() {
    if (!url) return;
    try {
      await navigator.clipboard.writeText(url);
      setCopied(true);
      window.clearTimeout(timer.current);
      timer.current = window.setTimeout(() => setCopied(false), 2000);
    } catch {
      // No clipboard access (e.g. plain http on the LAN): show it selected instead.
      setShown(true);
      window.setTimeout(() => {
        if (!code.current) return;
        const range = document.createRange();
        range.selectNodeContents(code.current);
        window.getSelection()?.removeAllRanges();
        window.getSelection()?.addRange(range);
      }, 0);
    }
  }

  if (!url) {
    return (
      <div className="flex flex-col items-start gap-3">
        <Button onClick={() => void load()} busy={busy} disabled={disabled} icon={<Eye aria-hidden className="size-4" />}>
          Show connection string
        </Button>
        {error && (
          <p role="alert" className="text-[14px] text-bad">
            {error}
          </p>
        )}
      </div>
    );
  }

  return (
    <div className="flex flex-col gap-3">
      <p className="text-sm font-medium">Connection string</p>
      <code ref={code} aria-label="Connection string" className="block rounded-control border border-line-strong bg-subtle px-3 py-2 font-mono text-[13px] leading-relaxed break-all text-text">
        {shown ? url : mask(url)}
      </code>
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" onClick={() => void copy()} icon={copied ? <Check aria-hidden className="size-4 text-ok" /> : <Copy aria-hidden className="size-4" />}>
          {copied ? "Copied" : "Copy"}
        </Button>
        <Button size="sm" variant="ghost" onClick={() => setShown((s) => !s)} icon={shown ? <EyeOff aria-hidden className="size-4" /> : <Eye aria-hidden className="size-4" />}>
          {shown ? "Hide password" : "Show password"}
        </Button>
        <Button
          size="sm"
          variant="ghost"
          onClick={() => {
            setUrl(null);
            setShown(false);
          }}
        >
          Close
        </Button>
      </div>
    </div>
  );
}

function DropDatabase({ site, database, disabled }: { site: Site; database: Db; disabled: boolean }) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function drop() {
    setBusy(true);
    setError(null);
    try {
      await api.dropDatabase(site.name, database.name);
      setOpen(false);
      storeDatabase(site.name, { database: null });
      invalidate(keys.env(site.name));
      storeSite(await api.site(site.name));
    } catch (e) {
      setError(e instanceof ApiError && e.fields?.confirm ? e.fields.confirm : errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="border-t border-line pt-8">
      <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h2 className="text-[15px] font-semibold">Delete database</h2>
          <p className="text-[14px] text-muted">{disabled ? "The database server has to be running." : "Removes all its data."}</p>
        </div>
        <Button
          variant="danger"
          disabled={disabled}
          onClick={() => {
            setError(null);
            setOpen(true);
          }}
        >
          Delete database
        </Button>
      </div>
      <TypedConfirm
        open={open}
        onClose={() => setOpen(false)}
        title={`Delete the database ${database.name}?`}
        body={`All its data is removed, and ${database.envKey} is taken out of the site's variables unless you changed it. This can't be undone.`}
        word={database.name}
        action="Delete database"
        onConfirm={() => void drop()}
        busy={busy}
        error={error}
      />
    </section>
  );
}
