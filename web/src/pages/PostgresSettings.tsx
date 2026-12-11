import { useEffect, useState, type FormEvent, type ReactNode } from "react";
import { ArrowUpRight, FolderInput, Power, RotateCw } from "lucide-react";
import { api, ApiError, errorMessage } from "../api/client";
import { storePostgres, usePostgres } from "../api/queries";
import type { Postgres, PostgresStep } from "../api/types";
import { Button, ButtonLink, Field, Input, LoadError, Skeleton, StatusLabel, cx } from "../components/ui";
import { Dialog } from "../components/overlay";
import { formatBytes, formatDuration, useNow } from "../lib/format";
import type { Tone } from "../lib/status";
import { useAction } from "../lib/useAction";

const stepWords: Record<PostgresStep, string> = {
  download: "Downloading",
  verify: "Checking the download",
  extract: "Unpacking",
  init: "Setting up",
  start: "Starting",
  move: "Moving files",
};

const busyStates = new Set<Postgres["state"]>(["installing", "initializing", "starting", "moving", "stopping"]);

/** Settings → Database: the built-in PostgreSQL server. */
export function PostgresSettings() {
  const pg = usePostgres();
  const loaded = !!pg.data;
  useEffect(() => {
    // Linked from the Docker import's review ("Open Settings", in a new tab).
    if (loaded && window.location.hash === "#database") document.getElementById("database")?.scrollIntoView({ block: "start" });
  }, [loaded]);
  if (pg.error && !pg.data) return <LoadError message={pg.error.message} onRetry={() => void pg.reload()} />;
  if (!pg.data) return <Skeleton className="h-10" />;
  const p = pg.data;

  if (p.state === "off") return <Off p={p} />;
  if (p.state === "starting" && p.crash?.retryAt) return <Retrying p={p} />;
  if (busyStates.has(p.state)) return <Busy p={p} />;
  if (p.state === "runtime_missing") return <RuntimeMissing p={p} />;
  if (p.state === "failed") return <Failed p={p} />;
  if (p.state === "crashed") return <Crashed p={p} />;
  return <Running p={p} />;
}

function Status({ tone, label, detail }: { tone: Tone; label: string; detail?: ReactNode }) {
  return (
    <p className="flex flex-wrap items-center gap-x-2 gap-y-1 text-[14.5px]" role="status">
      <StatusLabel tone={tone}>{label}</StatusLabel>
      {detail && <span className="text-muted">· {detail}</span>}
    </p>
  );
}

function ActionError({ message }: { message: string | null | undefined }) {
  if (!message) return null;
  return (
    <p role="alert" className="text-[14px] text-bad ns-fade-in">
      {message}
    </p>
  );
}

// ---- Off: one row, and the enable form behind its button ----------------

function Off({ p }: { p: Postgres }) {
  const [open, setOpen] = useState(false);
  if (open) return <EnableForm p={p} onCancel={() => setOpen(false)} />;
  return (
    <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
      <p className="font-medium">Use a built-in PostgreSQL server</p>
      <Button variant="primary" onClick={() => setOpen(true)}>
        Turn on
      </Button>
    </div>
  );
}

function EnableForm({ p, onCancel }: { p: Postgres; onCancel: () => void }) {
  const [dataDir, setDataDir] = useState(p.dataDir ?? p.defaults.dataDir);
  const [port, setPort] = useState(String(p.port ?? p.defaults.port));
  const [errors, setErrors] = useState<{ dataDir?: string; port?: string; form?: string }>({});
  const [busy, setBusy] = useState(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    const er: typeof errors = {};
    const n = Number(port);
    if (!dataDir.trim()) er.dataDir = "Enter a folder, like C:\\NextServer\\pgdata.";
    if (!Number.isInteger(n) || n < 1024 || n > 65535) er.port = "Use a number from 1024 to 65535.";
    setErrors(er);
    if (Object.keys(er).length) return;
    setBusy(true);
    try {
      storePostgres(await api.enablePostgres({ dataDir: dataDir.trim(), port: n }));
    } catch (err) {
      if (err instanceof ApiError && err.fields && (err.fields.dataDir || err.fields.port)) {
        setErrors({ dataDir: err.fields.dataDir, port: err.fields.port });
      } else {
        setErrors({ form: errorMessage(err) });
      }
      setBusy(false);
    }
  }

  return (
    <form onSubmit={submit} noValidate className="flex flex-col gap-5">
      <div className="grid gap-5 sm:grid-cols-[minmax(0,1fr)_8rem]">
        <Field label="Data folder" hint="Your databases are kept here." error={errors.dataDir}>
          {(f) => <Input {...f} mono spellCheck={false} autoComplete="off" value={dataDir} onChange={(e) => setDataDir(e.target.value)} />}
        </Field>
        <Field label="Port" error={errors.port}>
          {(f) => <Input {...f} inputMode="numeric" value={port} onChange={(e) => setPort(e.target.value)} />}
        </Field>
      </div>
      <ActionError message={errors.form} />
      <div className="flex items-center gap-2">
        <Button type="submit" variant="primary" busy={busy}>
          Turn on
        </Button>
        <Button variant="ghost" onClick={onCancel} disabled={busy}>
          Cancel
        </Button>
      </div>
    </form>
  );
}

// ---- Turning on, starting, moving, stopping -----------------------------

const stateWords: Partial<Record<Postgres["state"], string>> = {
  installing: "Installing",
  initializing: "Setting up",
  starting: "Starting",
  moving: "Moving the data folder",
  stopping: "Stopping",
};

function Busy({ p }: { p: Postgres }) {
  const step = p.progress?.step;
  const downloading = step === "download";
  const received = p.progress?.receivedBytes ?? 0;
  const total = p.progress?.totalBytes ?? null;
  const fraction = downloading && total ? Math.min(1, received / total) : null;
  const detail = downloading
    ? total
      ? `${formatBytes(received)} of ${formatBytes(total)}`
      : formatBytes(received)
    : null;
  const label = step ? stepWords[step] : (stateWords[p.state] ?? "Working");
  return (
    <div className="flex flex-col gap-3">
      <Status tone="busy" label={label} detail={detail} />
      {p.state !== "stopping" && (
        <div
          className="h-1.5 overflow-hidden rounded-full bg-subtle"
          role="progressbar"
          aria-label={label}
          aria-valuenow={fraction !== null ? Math.round(fraction * 100) : undefined}
          aria-valuemin={0}
          aria-valuemax={100}
        >
          <div
            className={cx("h-full rounded-full bg-accent transition-[width] duration-500", fraction === null && "w-1/3 ns-pulse")}
            style={fraction !== null ? { width: `${fraction * 100}%` } : undefined}
          />
        </div>
      )}
      {p.dataDir && p.state !== "installing" && (
        <p className="text-[13.5px] text-muted">
          <span className="font-mono break-all">{p.dataDir}</span>
        </p>
      )}
    </div>
  );
}

function Retrying({ p }: { p: Postgres }) {
  const now = useNow(1000);
  const secs = Math.max(0, Math.round((new Date(p.crash!.retryAt!).getTime() - now) / 1000));
  return <Status tone="bad" label="Restarting" detail={`Stopped unexpectedly · trying again in ${secs} s`} />;
}

// ---- Problems -----------------------------------------------------------

function RuntimeMissing({ p }: { p: Postgres }) {
  const act = useAction();
  return (
    <div className="flex flex-col gap-4">
      <Status tone="bad" label="This PC needs the Microsoft Visual C++ runtime." />
      <div className="flex flex-wrap items-center gap-2">
        {p.runtime?.downloadUrl && (
          <ButtonLink href={p.runtime.downloadUrl} external variant="primary" icon={<ArrowUpRight aria-hidden className="size-4" />}>
            Get the runtime
          </ButtonLink>
        )}
        <Button busy={act.busy === "check"} onClick={() => void act.run("check", async () => storePostgres(await api.enablePostgres()))}>
          Check again
        </Button>
      </div>
      <ActionError message={act.error?.message} />
    </div>
  );
}

function Failed({ p }: { p: Postgres }) {
  const act = useAction();
  const [editing, setEditing] = useState(false);
  if (editing) return <EnableForm p={p} onCancel={() => setEditing(false)} />;
  return (
    <div className="flex flex-col gap-4">
      <Status tone="bad" label={p.error?.message ?? "The database server couldn't be turned on."} />
      <div className="flex flex-wrap items-center gap-2">
        <Button variant="primary" busy={act.busy === "retry"} onClick={() => void act.run("retry", async () => storePostgres(await api.enablePostgres()))}>
          Try again
        </Button>
        <Button variant="ghost" onClick={() => setEditing(true)}>
          Change folder or port
        </Button>
      </div>
      <ActionError message={act.error?.message} />
    </div>
  );
}

function Crashed({ p }: { p: Postgres }) {
  const act = useAction();
  return (
    <div className="flex flex-col gap-4">
      <Status
        tone="bad"
        label="Crashed"
        detail={p.crash ? `Stopped after ${p.crash.count} tries${p.crash.exitCode !== null ? ` · exit code ${p.crash.exitCode}` : ""}` : null}
      />
      <div className="flex flex-wrap items-center gap-2">
        <Button variant="primary" icon={<RotateCw aria-hidden className="size-4" />} busy={act.busy === "restart"} onClick={() => void act.run("restart", async () => storePostgres(await api.restartPostgres()))}>
          Restart
        </Button>
        <DisableButton p={p} />
      </div>
      <ActionError message={act.error?.message} />
    </div>
  );
}

// ---- Running ------------------------------------------------------------

function Running({ p }: { p: Postgres }) {
  const now = useNow(30_000);
  const act = useAction();
  const [moving, setMoving] = useState(false);
  const up = p.startedAt ? `Up ${formatDuration(now - new Date(p.startedAt).getTime())}` : null;
  return (
    <div className="flex flex-col gap-5">
      <Status tone="ok" label="Running" detail={up} />
      <dl className="flex flex-col gap-2.5 text-[14.5px]">
        <Detail label="Version" value={p.version ?? "—"} mono />
        <Detail label="Port" value={p.port !== null ? String(p.port) : "—"} mono />
        <Detail label="Data folder" value={p.dataDir ?? "—"} mono />
      </dl>
      {p.error && <ActionError message={p.error.message} />}
      {moving ? (
        <MoveForm p={p} onDone={() => setMoving(false)} />
      ) : (
        <div className="flex flex-wrap items-center gap-2">
          <Button icon={<RotateCw aria-hidden className="size-4" />} busy={act.busy === "restart"} onClick={() => void act.run("restart", async () => storePostgres(await api.restartPostgres()))}>
            Restart
          </Button>
          <Button icon={<FolderInput aria-hidden className="size-4" />} onClick={() => setMoving(true)}>
            Move data folder
          </Button>
          <DisableButton p={p} />
        </div>
      )}
      <ActionError message={act.error?.message} />
    </div>
  );
}

function Detail({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <div className="flex flex-col gap-0.5 sm:flex-row sm:items-baseline sm:gap-6">
      <dt className="w-28 shrink-0 text-muted">{label}</dt>
      <dd className={cx("min-w-0 break-all", mono && "font-mono text-[13.5px]")}>{value}</dd>
    </div>
  );
}

function MoveForm({ p, onDone }: { p: Postgres; onDone: () => void }) {
  const [dataDir, setDataDir] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    const dir = dataDir.trim();
    if (!dir) return setError("Enter the new folder.");
    if (dir.toLowerCase() === p.dataDir?.toLowerCase()) return setError("That's the folder it's in now.");
    setBusy(true);
    setError(null);
    try {
      storePostgres(await api.movePostgres(dir));
      onDone();
    } catch (err) {
      setError(err instanceof ApiError && err.fields?.dataDir ? err.fields.dataDir : errorMessage(err));
      setBusy(false);
    }
  }

  return (
    <form onSubmit={submit} noValidate className="flex flex-col gap-4 rounded-card border border-line bg-subtle/50 p-4">
      <Field label="New data folder" hint="Sites can't use their databases while the files are moved." error={error}>
        {(f) => (
          <Input {...f} mono autoFocus spellCheck={false} autoComplete="off" placeholder="D:\NextServer\pgdata" value={dataDir} onChange={(e) => { setDataDir(e.target.value); setError(null); }} />
        )}
      </Field>
      <div className="flex items-center gap-2">
        <Button type="submit" variant="primary" busy={busy}>
          Move
        </Button>
        <Button variant="ghost" onClick={onDone} disabled={busy}>
          Cancel
        </Button>
      </div>
    </form>
  );
}

function DisableButton({ p }: { p: Postgres }) {
  const [open, setOpen] = useState(false);
  const act = useAction();
  return (
    <>
      <Button variant="ghost" icon={<Power aria-hidden className="size-4" />} onClick={() => { act.clearError(); setOpen(true); }}>
        Turn off
      </Button>
      <Dialog
        open={open}
        onClose={() => setOpen(false)}
        title="Turn off the database server?"
        footer={
          <>
            <Button onClick={() => setOpen(false)}>Cancel</Button>
            <Button
              variant="primary"
              busy={act.busy === "disable"}
              onClick={() =>
                void act.run("disable", async () => {
                  storePostgres(await api.disablePostgres());
                  setOpen(false);
                })
              }
            >
              Turn off
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-2 text-[14.5px] text-muted">
          <p>Sites can't reach their databases until you turn it back on.</p>
          {p.dataDir && (
            <p>
              Your databases stay in <span className="font-mono break-all text-text">{p.dataDir}</span>.
            </p>
          )}
          <ActionError message={act.error?.message} />
        </div>
      </Dialog>
    </>
  );
}
