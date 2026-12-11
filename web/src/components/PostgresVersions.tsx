import { useEffect, useState, type ReactNode } from "react";
import { Link } from "wouter";
import { ArrowRightLeft, ArrowUpRight, Copy, Database as DatabaseIcon, Play, Plus, Power, Puzzle, RotateCw, Trash2 } from "lucide-react";
import { api, ApiError, errorMessage } from "../api/client";
import { refreshPostgresLists, storePostgresServer, useExtensionPacks, usePostgresDatabases, usePostgresServers } from "../api/pgversions";
import type { ExtensionPack, OldDatabase, PackPlan, PostgresDatabaseRow, PostgresServer } from "../api/types";
import { Button, Card, Field, Input, LoadError, Notice, Skeleton, StatusLabel, cx } from "./ui";
import { Dialog, TypedConfirm } from "./overlay";
import { RestoreFromFileDialog } from "./DatabaseElsewhere";
import { formatBytes } from "../lib/format";
import type { Tone } from "../lib/status";
import { useAction } from "../lib/useAction";

// Settings â†’ Database: PostgreSQL versions, their databases, and extension
// packs (SPEC section 22, docs/api.md 10.5). The version cards and the
// database list are separate components so the Databases page of section
// 23 can place and extend them.

const stateTone: Record<PostgresServer["state"], Tone> = {
  off: "idle",
  installing: "busy",
  runtime_missing: "bad",
  initializing: "busy",
  starting: "busy",
  running: "ok",
  stopping: "busy",
  crashed: "bad",
  failed: "bad",
  moving: "busy",
};

const stateLabel: Record<PostgresServer["state"], string> = {
  off: "Stopped",
  installing: "Installing",
  runtime_missing: "Needs the Visual C++ runtime",
  initializing: "Setting up",
  starting: "Starting",
  running: "Running",
  stopping: "Stopping",
  crashed: "Crashed",
  failed: "Couldn't start",
  moving: "Moving its data folder",
};

/** Everything of section 22 on the Settings page; nothing until the built-in server was turned on. */
export function PostgresVersions() {
  const servers = usePostgresServers();
  const [restoreTarget, setRestoreTarget] = useState<{ open: true; db?: PostgresDatabaseRow } | null>(null);
  if (servers.error && !servers.data) return <LoadError message={servers.error.message} onRetry={() => void servers.reload()} />;
  if (!servers.data) return <Skeleton className="h-24" />;
  if (servers.data.servers.length === 0) return null;
  return (
    <div className="mt-6 flex flex-col gap-8 border-t border-line pt-6">
      <PostgresVersionCards />
      <PostgresDatabaseList onRestoreFile={(db) => setRestoreTarget({ open: true, db })} />
      {restoreTarget && (
        <RestoreFromFileDialog
          existingDatabase={restoreTarget.db?.name}
          onClose={() => setRestoreTarget(null)}
        />
      )}
    </div>
  );
}

// ---- Versions -------------------------------------------------------------

/** One card per installed version, and "Install another version". */
export function PostgresVersionCards() {
  const servers = usePostgresServers();
  const [adding, setAdding] = useState(false);
  if (!servers.data) return null;
  const { servers: list, available } = servers.data;
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="text-[15px] font-semibold">Versions</h3>
        {available.length > 0 && !adding && (
          <Button size="sm" icon={<Plus aria-hidden className="size-4" />} onClick={() => setAdding(true)}>
            Install another version
          </Button>
        )}
      </div>
      {list.length > 3 && <Notice>More than three versions are installed. Each running one is its own service and uses its own memory.</Notice>}
      {adding && <InstallVersionForm available={available} onDone={() => setAdding(false)} />}
      <div className="grid gap-4 md:grid-cols-2">
        {list.map((s) => (
          <VersionCard key={s.major} s={s} />
        ))}
      </div>
    </div>
  );
}

function InstallVersionForm({ available, onDone }: { available: { major: number; version: string }[]; onDone: () => void }) {
  const [major, setMajor] = useState(available[0]?.major ?? 0);
  const act = useAction();
  return (
    <div className="flex flex-col gap-4 rounded-card border border-line bg-subtle/50 p-4">
      <Field label="Version" hint="Its own service, port and data folder. About 50 MB to download.">
        {({ invalid: _invalid, ...f }) => (
          <select
            {...f}
            className="h-9 rounded-control border border-line-strong bg-surface px-3 text-sm"
            value={major}
            onChange={(e) => setMajor(Number(e.target.value))}
          >
            {available.map((v) => (
              <option key={v.major} value={v.major}>
                PostgreSQL {v.major} ({v.version})
              </option>
            ))}
          </select>
        )}
      </Field>
      <div className="flex items-center gap-2">
        <Button
          variant="primary"
          busy={act.busy === "install"}
          onClick={() =>
            void act.run("install", async () => {
              storePostgresServer(await api.installPostgresServer(major));
              onDone();
            })
          }
        >
          Install
        </Button>
        <Button variant="ghost" onClick={onDone} disabled={!!act.busy}>
          Cancel
        </Button>
      </div>
      <ActionError message={act.error?.message} />
    </div>
  );
}

function VersionCard({ s }: { s: PostgresServer }) {
  const act = useAction();
  const [stopping, setStopping] = useState(false);
  const busy = ["installing", "initializing", "starting", "stopping", "moving"].includes(s.state);
  const progress =
    s.state === "installing" && s.progress?.step === "download" && s.progress.totalBytes
      ? `${formatBytes(s.progress.receivedBytes ?? 0)} of ${formatBytes(s.progress.totalBytes)}`
      : null;
  const run = (id: "start" | "restart") =>
    void act.run(id, async () => {
      storePostgresServer(await api.postgresServerAction(s.major, id));
    });
  return (
    <Card className="flex flex-col gap-4 p-4">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <p className="font-semibold">
          PostgreSQL {s.major}
          {s.default && <span className="ml-2 text-[12.5px] font-normal text-muted">default</span>}
        </p>
        <StatusLabel tone={stateTone[s.state]}>{progress ? `Downloading · ${progress}` : stateLabel[s.state]}</StatusLabel>
      </div>
      {s.error && s.state !== "running" && <p className="text-[13.5px] text-bad">{s.error.message}</p>}
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-5 gap-y-1.5 text-[14px]">
        <Row label="Version" value={s.version ?? "—"} mono />
        <Row label="Port" value={s.port !== null ? String(s.port) : "—"} mono />
        <Row label="Data folder" value={s.dataDir ?? "—"} mono />
        <Row label="Disk" value={s.diskBytes !== null ? formatBytes(s.diskBytes) : "—"} />
        <Row label="Memory" value={s.memoryBytes !== null ? formatBytes(s.memoryBytes) : "—"} />
        <Row label="Connections" value={s.connections !== null ? String(s.connections) : "—"} />
        <Row label="Databases" value={String(s.databases)} />
        {s.packs.length > 0 && <Row label="Packs" value={s.packs.join(", ")} />}
      </dl>
      <div className="flex flex-wrap items-center gap-2">
        {s.state === "running" || s.state === "crashed" ? (
          <>
            <Button size="sm" icon={<RotateCw aria-hidden className="size-4" />} busy={act.busy === "restart"} onClick={() => run("restart")}>
              Restart
            </Button>
            <Button size="sm" variant="ghost" icon={<Power aria-hidden className="size-4" />} onClick={() => setStopping(true)}>
              Stop
            </Button>
          </>
        ) : (
          !busy && (
            <Button size="sm" icon={<Play aria-hidden className="size-4" />} busy={act.busy === "start"} onClick={() => run("start")}>
              Start
            </Button>
          )
        )}
      </div>
      <ActionError message={act.error?.message} />
      <StopDialog s={s} open={stopping} onClose={() => setStopping(false)} />
    </Card>
  );
}

function Row({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <>
      <dt className="text-muted">{label}</dt>
      <dd className={cx("min-w-0 break-all", mono && "font-mono text-[13px]")}>{value}</dd>
    </>
  );
}

function StopDialog({ s, open, onClose }: { s: PostgresServer; open: boolean; onClose: () => void }) {
  const act = useAction();
  return (
    <Dialog
      open={open}
      onClose={onClose}
      title={`Stop PostgreSQL ${s.major}?`}
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button
            variant="primary"
            busy={act.busy === "stop"}
            onClick={() =>
              void act.run("stop", async () => {
                storePostgresServer(await api.postgresServerAction(s.major, "stop"));
                onClose();
              })
            }
          >
            Stop
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-2 text-[14.5px] text-muted">
        <p>{s.databases > 0 ? `Its ${s.databases === 1 ? "database is" : `${s.databases} databases are`} unreachable until it starts again.` : "It has no databases."}</p>
        <ActionError message={act.error?.message} />
      </div>
    </Dialog>
  );
}

// ---- Databases --------------------------------------------------------------

/** Every database with its version and packs: Move to version…, Add extension…, and old copies. */
export function PostgresDatabaseList({ onRestoreFile }: { onRestoreFile?: (db?: PostgresDatabaseRow) => void } = {}) {
  const dbs = usePostgresDatabases();
  const servers = usePostgresServers();
  const [moving, setMoving] = useState<PostgresDatabaseRow | null>(null);
  const [adding, setAdding] = useState<PostgresDatabaseRow | null>(null);
  const [dropping, setDropping] = useState<OldDatabase | null>(null);
  const [deletingDb, setDeletingDb] = useState<PostgresDatabaseRow | null>(null);
  const [creatingDb, setCreatingDb] = useState(false);
  if (dbs.error && !dbs.data) return <LoadError message={dbs.error.message} onRetry={() => void dbs.reload()} />;
  if (!dbs.data) return <Skeleton className="h-16" />;
  const { databases, oldCopies } = dbs.data;
  const serverList = servers.data?.servers ?? [];
  const several = serverList.length > 1;
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="text-[15px] font-semibold">Databases</h3>
        <div className="flex flex-wrap gap-2">
          {onRestoreFile && (
            <Button size="sm" variant="secondary" onClick={() => onRestoreFile(undefined)}>
              Restore from a file…
            </Button>
          )}
          <Button size="sm" icon={<Plus aria-hidden className="size-4" />} onClick={() => setCreatingDb(true)}>
            New database
          </Button>
        </div>
      </div>
      {databases.length === 0 && oldCopies.length === 0 && <p className="text-[14px] text-muted">No databases yet.</p>}
      <ul className="flex flex-col divide-y divide-line rounded-card border border-line">
        {databases.map((d) => (
          <li key={d.name} className="flex flex-col gap-3 p-4 sm:flex-row sm:items-center sm:justify-between">
            <div className="min-w-0">
              <p className="font-medium">
                <span className="font-mono">{d.name}</span>
                <span className="ml-2 text-[13px] font-normal text-muted">{d.site ?? "No site"}</span>
              </p>
              <p className="text-[13px] text-muted">
                PostgreSQL {d.server ?? "—"}
                {d.sizeBytes !== null && ` · ${formatBytes(d.sizeBytes)}`}
                {d.connections !== null && ` · ${d.connections} connection${d.connections === 1 ? "" : "s"}`}
                {d.packs && d.packs.length > 0 && ` · ${d.packs.join(", ")}`}
              </p>
            </div>
            <div className="flex flex-wrap gap-2">
              {d.server && (
                <Link
                  href={`/databases/${d.server}/${encodeURIComponent(d.name)}`}
                  className="inline-flex h-8 items-center gap-1.5 rounded-control border border-line-strong bg-surface px-3 text-xs font-medium text-text hover:bg-subtle"
                >
                  <DatabaseIcon aria-hidden className="size-3.5" />
                  Open
                </Link>
              )}
              <Button size="sm" variant="ghost" icon={<Puzzle aria-hidden className="size-4" />} onClick={() => setAdding(d)}>
                Add extension…
              </Button>
              {onRestoreFile && (
                <Button size="sm" variant="ghost" onClick={() => onRestoreFile(d)}>
                  Restore from a file…
                </Button>
              )}
              {several && (
                <Button size="sm" variant="ghost" icon={<ArrowRightLeft aria-hidden className="size-4" />} onClick={() => setMoving(d)}>
                  Move to version…
                </Button>
              )}
              {!d.site && (
                <Button size="sm" variant="ghost" icon={<Trash2 aria-hidden className="size-4" />} onClick={() => setDeletingDb(d)}>
                  Delete
                </Button>
              )}
            </div>
          </li>
        ))}
        {oldCopies.map((o) => (
          <li key={`${o.server}/${o.name}`} className="flex flex-col gap-3 p-4 sm:flex-row sm:items-center sm:justify-between">
            <div className="min-w-0">
              <p className="font-medium">
                <span className="font-mono">{o.name}</span>
                <span className="ml-2 text-[13px] font-normal text-muted">old copy</span>
              </p>
              <p className="text-[13px] text-muted">
                PostgreSQL {o.server} · moved to {o.movedTo}
              </p>
            </div>
            <Button size="sm" variant="ghost" icon={<Trash2 aria-hidden className="size-4" />} onClick={() => setDropping(o)}>
              Delete
            </Button>
          </li>
        ))}
      </ul>
      {creatingDb && <NewDatabaseDialog servers={serverList} onClose={() => setCreatingDb(false)} />}
      {moving && <MoveDatabaseDialog db={moving} onClose={() => setMoving(null)} />}
      {adding && <AddExtensionDialog db={adding} onClose={() => setAdding(null)} />}
      {dropping && <DropOldDialog o={dropping} onClose={() => setDropping(null)} />}
      {deletingDb && <DeleteStandaloneDialog db={deletingDb} onClose={() => setDeletingDb(null)} />}
    </div>
  );
}

function NewDatabaseDialog({ servers, onClose }: { servers: PostgresServer[]; onClose: () => void }) {
  const [name, setName] = useState("");
  const running = servers.filter((s) => s.state === "running");
  const [major, setMajor] = useState<number>(running[0]?.major ?? servers[0]?.major ?? 0);
  const [createdUrl, setCreatedUrl] = useState<string | null>(null);
  const act = useAction();

  return (
    <Dialog open title="New database" onClose={onClose} footer={null}>
      {createdUrl ? (
        <div className="flex flex-col gap-3 text-sm">
          <p>Database <code className="font-mono font-semibold">{name}</code> created with its own login. Copy the connection string now — the password is shown once:</p>
          <code className="break-all rounded-control border border-line bg-subtle p-3 font-mono text-xs">{createdUrl}</code>
          <div className="flex justify-end gap-2">
            <Button size="sm" variant="secondary" icon={<Copy className="size-3.5" />} onClick={() => void navigator.clipboard.writeText(createdUrl)}>
              Copy URL
            </Button>
            <Button size="sm" variant="primary" onClick={onClose}>Done</Button>
          </div>
        </div>
      ) : (
        <form
          className="flex flex-col gap-4"
          onSubmit={(e) => {
            e.preventDefault();
            void act.run("create", async () => {
              const res = await api.createStandaloneDatabase(name.trim(), major || undefined);
              refreshPostgresLists();
              setCreatedUrl(res.url);
            });
          }}
        >
          <Field label="Database name" hint="Lowercase letters, digits and underscores. A login with the same name is created for it.">
            {({ invalid: _inv, ...f }) => (
              <Input {...f} mono autoFocus placeholder="analytics" value={name} onChange={(e) => setName(e.target.value)} />
            )}
          </Field>
          {servers.length > 1 && (
            <Field label="PostgreSQL version">
              {({ invalid: _inv, ...f }) => (
                <select
                  {...f}
                  className="h-9 rounded-control border border-line-strong bg-surface px-3 text-sm"
                  value={major}
                  onChange={(e) => setMajor(Number(e.target.value))}
                >
                  {servers.map((s) => (
                    <option key={s.major} value={s.major} disabled={s.state !== "running"}>
                      PostgreSQL {s.major} {s.state !== "running" ? "(stopped)" : ""}
                    </option>
                  ))}
                </select>
              )}
            </Field>
          )}
          <ActionError message={act.error?.message} />
          <div className="flex justify-end gap-2">
            <Button variant="ghost" onClick={onClose}>Cancel</Button>
            <Button type="submit" variant="primary" busy={act.busy === "create"} disabled={!name.trim()}>Create</Button>
          </div>
        </form>
      )}
    </Dialog>
  );
}

function DeleteStandaloneDialog({ db, onClose }: { db: PostgresDatabaseRow; onClose: () => void }) {
  const act = useAction();
  return (
    <TypedConfirm
      open
      onClose={onClose}
      title={`Delete database ${db.name}?`}
      body={<p>The database and its login are deleted from PostgreSQL {db.server} for good. Backups already taken are kept.</p>}
      word={db.name}
      action="Delete"
      busy={act.busy === "del"}
      error={act.error?.message}
      onConfirm={() =>
        void act.run("del", async () => {
          await api.deleteStandaloneDatabase(db.name, db.name);
          refreshPostgresLists();
          onClose();
        })
      }
    />
  );
}

function DropOldDialog({ o, onClose }: { o: OldDatabase; onClose: () => void }) {
  const act = useAction();
  return (
    <TypedConfirm
      open
      onClose={onClose}
      title={`Delete the old copy of ${o.name}?`}
      body={<p>The copy on PostgreSQL {o.server} is deleted for good. The database on PostgreSQL {o.movedTo} isn't touched.</p>}
      word={o.name}
      action="Delete"
      busy={act.busy === "drop"}
      error={act.error?.message}
      onConfirm={() =>
        void act.run("drop", async () => {
          await api.dropOldDatabase(o.server, o.name, o.name);
          refreshPostgresLists();
          onClose();
        })
      }
    />
  );
}

/** Move to version…: pick a running version; a pack that loads at start asks before the restart. */
export function MoveDatabaseDialog({ db, onClose }: { db: PostgresDatabaseRow; onClose: () => void }) {
  const servers = usePostgresServers();
  const targets = (servers.data?.servers ?? []).filter((s) => s.major !== db.server);
  const [to, setTo] = useState<number>(targets.find((s) => s.state === "running")?.major ?? targets[0]?.major ?? 0);
  const [restart, setRestart] = useState<string | null>(null);
  const [done, setDone] = useState<string | null>(null);
  const act = useAction();
  const target = targets.find((s) => s.major === to);
  const older = db.server !== undefined && to < db.server;

  async function move(confirmRestart: boolean) {
    try {
      const r = await api.moveDatabase(db.name, to, confirmRestart);
      refreshPostgresLists();
      setDone(r.site ? `Moved to PostgreSQL ${r.to}. ${r.site} uses it after its next restart.` : `Moved to PostgreSQL ${r.to}.`);
    } catch (err) {
      if (err instanceof ApiError && err.code === "restart_required") {
        setRestart(err.message);
        return;
      }
      throw err;
    }
  }

  return (
    <Dialog
      open
      onClose={onClose}
      title={`Move ${db.name} to another version`}
      footer={
        done ? (
          <Button variant="primary" onClick={onClose}>
            Done
          </Button>
        ) : (
          <>
            <Button onClick={onClose}>Cancel</Button>
            <Button
              variant="primary"
              disabled={!target || target.state !== "running"}
              busy={act.busy === "move"}
              onClick={() => void act.run("move", () => move(restart !== null))}
            >
              {restart ? `Restart PostgreSQL ${to} and move` : "Move"}
            </Button>
          </>
        )
      }
    >
      <div className="flex flex-col gap-4 text-[14.5px]">
        {done ? (
          <p role="status">{done}</p>
        ) : (
          <>
            {targets.length === 0 ? (
              <p className="text-muted">Install another version first.</p>
            ) : (
              <Field label="Version">
                {({ invalid: _invalid, ...f }) => (
                  <select
                    {...f}
                    className="h-9 rounded-control border border-line-strong bg-surface px-3 text-sm"
                    value={to}
                    onChange={(e) => {
                      setTo(Number(e.target.value));
                      setRestart(null);
                      act.clearError();
                    }}
                  >
                    {targets.map((s) => (
                      <option key={s.major} value={s.major}>
                        PostgreSQL {s.major}
                        {s.state !== "running" ? " (stopped)" : ""}
                      </option>
                    ))}
                  </select>
                )}
              </Field>
            )}
            <p className="text-muted">
              The database is copied, {db.site ? `${db.site}'s setting is switched to it` : "the copy is used from then on"}, and the old copy stays on
              PostgreSQL {db.server} until you delete it.
              {older && ` A database using something PostgreSQL ${to} doesn't have can't move.`}
            </p>
            {restart && (
              <p role="alert" className="text-[14px]">
                {restart}
              </p>
            )}
            <ActionError message={act.error?.message} />
          </>
        )}
      </div>
    </Dialog>
  );
}

export function AddExtensionDialog({ db, onClose }: { db: PostgresDatabaseRow; onClose: () => void }) {
  const packs = useExtensionPacks();
  const [chosen, setChosen] = useState<ExtensionPack | null>(null);
  if (chosen) return <ExtensionPackDialog database={db.name} pack={chosen.id} onClose={onClose} />;
  const list = (packs.data ?? []).filter((p) => p.major === db.server);
  const elsewhere = (packs.data ?? []).filter((p) => p.major !== db.server && !list.some((x) => x.extension === p.extension));
  return (
    <Dialog open onClose={onClose} title={`Add an extension to ${db.name}`} footer={<Button onClick={onClose}>Cancel</Button>}>
      <div className="flex flex-col gap-3 text-[14.5px]">
        {!packs.data && <Skeleton className="h-10" />}
        {packs.data && list.length === 0 && <p className="text-muted">No extension packs for PostgreSQL {db.server} yet.</p>}
        {list.map((p) => (
          <button
            key={p.id}
            type="button"
            className="flex flex-col items-start gap-0.5 rounded-control border border-line p-3 text-left hover:bg-subtle"
            onClick={() => setChosen(p)}
          >
            <span className="font-medium">
              {p.name} {p.version}
            </span>
            <span className="text-[13px] text-muted">{p.license.name}</span>
          </button>
        ))}
        {elsewhere.map((p) => (
          <p key={p.id} className="text-[13px] text-muted">
            {p.name}: only for PostgreSQL {p.major}. Move the database there first.
          </p>
        ))}
      </div>
    </Dialog>
  );
}

/**
 * Installing an extension pack into a database: the licence first, then,
 * for a pack that loads at start, the sites that lose their database while
 * the server restarts. `pack` is a pack ID or an extension name (section
 * 21's requirement lines pass the extension).
 */
export function ExtensionPackDialog({
  database,
  pack,
  onClose,
  onInstalled,
}: {
  database: string;
  pack: string;
  onClose: () => void;
  onInstalled?: () => void;
}) {
  const [plan, setPlan] = useState<PackPlan | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [done, setDone] = useState(false);
  const act = useAction();
  useEffect(() => {
    let live = true;
    api.planPack(database, pack).then(
      (p) => live && setPlan(p),
      (e) => live && setLoadError(errorMessage(e)),
    );
    return () => {
      live = false;
    };
  }, [database, pack]);

  const install = () =>
    void act.run("install", async () => {
      await api.installPack(database, pack, plan?.restartNeeded ?? false);
      refreshPostgresLists();
      setDone(true);
      onInstalled?.();
    });

  let body: ReactNode;
  if (loadError) body = <p className="text-bad">{loadError}</p>;
  else if (!plan) body = <Skeleton className="h-24" />;
  else if (done) body = <p role="status">{plan.pack.name} is installed in {database}.</p>;
  else
    body = (
      <>
        <p className="text-muted">
          {plan.pack.name} {plan.pack.version} for PostgreSQL {plan.server} · {formatBytes(plan.pack.sizeBytes)} from {plan.pack.source}
        </p>
        <div className="flex flex-col gap-1.5 rounded-card border border-line bg-subtle/50 p-3">
          <p className="font-medium">{plan.pack.license.name}</p>
          <p className="text-[13.5px] text-muted">{plan.pack.license.summary}</p>
          <a className="inline-flex items-center gap-1 text-[13.5px] text-accent hover:underline" href={plan.pack.license.url} target="_blank" rel="noreferrer">
            Read the licence <ArrowUpRight aria-hidden className="size-3.5" />
          </a>
        </div>
        {plan.restartNeeded && (
          <div role="alert" className="flex flex-col gap-1.5">
            <p>
              {plan.pack.name} loads when PostgreSQL {plan.server} starts, so it restarts now.
              {plan.sites.length > 0 ? " These sites lose their database for a moment:" : ""}
            </p>
            {plan.sites.length > 0 && (
              <ul className="list-disc pl-5 text-[14px]">
                {plan.sites.map((s) => (
                  <li key={s}>{s}</li>
                ))}
              </ul>
            )}
          </div>
        )}
        <ActionError message={act.error?.message} />
      </>
    );

  return (
    <Dialog
      open
      onClose={onClose}
      wide
      title={`Install ${plan?.pack.name ?? "the extension"} in ${database}?`}
      footer={
        done || loadError ? (
          <Button variant="primary" onClick={onClose}>
            {done ? "Done" : "Close"}
          </Button>
        ) : (
          <>
            <Button onClick={onClose}>Cancel</Button>
            <Button variant="primary" disabled={!plan} busy={act.busy === "install"} onClick={install}>
              {plan?.restartNeeded ? `Agree, restart and install` : "Agree and install"}
            </Button>
          </>
        )
      }
    >
      <div className="flex flex-col gap-4 text-[14.5px]">{body}</div>
    </Dialog>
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
