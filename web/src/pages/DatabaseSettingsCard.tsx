import { useState, type FormEvent } from "react";
import { ArrowRightLeft, Copy, Database as DatabaseIcon, Download, FolderInput, Play, Plus, Power, Puzzle, RotateCw, Trash2, Upload } from "lucide-react";
import { Link } from "wouter";
import { api, ApiError, errorMessage } from "../api/client";
import { storePostgres, usePostgres } from "../api/queries";
import { refreshPostgresLists, storePostgresServer, usePostgresDatabases, usePostgresServers } from "../api/pgversions";
import type { OldDatabase, Postgres, PostgresDatabaseRow, PostgresServer } from "../api/types";
import { ActionMenu, type ActionMenuItem } from "../components/ActionMenu";
import { RestoreFromFileDialog } from "../components/DatabaseElsewhere";
import { AddExtensionDialog, MoveDatabaseDialog } from "../components/PostgresVersions";
import { Dialog, TypedConfirm } from "../components/overlay";
import { Button, Card, Field, Input, LoadError, Notice, Skeleton, StatusLabel, cx } from "../components/ui";
import { formatBytes } from "../lib/format";
import type { Tone } from "../lib/status";
import { useAction } from "../lib/useAction";
import { PostgresSettings } from "./PostgresSettings";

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
  runtime_missing: "Needs VC++ runtime",
  initializing: "Setting up",
  starting: "Starting",
  running: "Running",
  stopping: "Stopping",
  crashed: "Crashed",
  failed: "Couldn't start",
  moving: "Moving data folder",
};

/** Settings → Database: unified card grouping PostgreSQL versions, stats, and nested databases. */
export function DatabaseSettingsCard() {
  const pg = usePostgres();
  const servers = usePostgresServers();
  const dbs = usePostgresDatabases();

  if (pg.error && !pg.data) {
    return (
      <Card className="p-5">
        <LoadError message={pg.error.message} onRetry={() => void pg.reload()} />
      </Card>
    );
  }
  if (!pg.data) {
    return (
      <Card className="p-5">
        <Skeleton className="h-12" />
      </Card>
    );
  }

  // When PostgreSQL is off, installing, failed, runtime_missing, or crashed with no version list yet,
  // delegate to PostgresSettings inside a padded card.
  const serverList = servers.data?.servers ?? [];
  if (pg.data.state !== "running" && serverList.length === 0) {
    return (
      <Card className="p-5">
        <PostgresSettings />
      </Card>
    );
  }

  return <RunningDatabaseCard pg={pg.data} servers={servers.data?.servers ?? []} available={servers.data?.available ?? []} databases={dbs.data?.databases ?? []} oldCopies={dbs.data?.oldCopies ?? []} loading={!servers.data || !dbs.data} />;
}

function RunningDatabaseCard({
  pg,
  servers,
  available,
  databases,
  oldCopies,
  loading,
}: {
  pg: Postgres;
  servers: PostgresServer[];
  available: { major: number; version: string }[];
  databases: PostgresDatabaseRow[];
  oldCopies: OldDatabase[];
  loading: boolean;
}) {
  const act = useAction();
  const [installOpen, setInstallOpen] = useState(false);
  const [newDbOpen, setNewDbOpen] = useState(false);
  const [restoreTarget, setRestoreTarget] = useState<{ open: true; db?: PostgresDatabaseRow } | null>(null);
  const [moveDirOpen, setMoveDirOpen] = useState(false);
  const [stopServer, setStopServer] = useState<PostgresServer | null>(null);
  const [backupDb, setBackupDb] = useState<PostgresDatabaseRow | null>(null);
  const [offlineDb, setOfflineDb] = useState<PostgresDatabaseRow | null>(null);
  const [addingExt, setAddingExt] = useState<PostgresDatabaseRow | null>(null);
  const [movingDb, setMovingDb] = useState<PostgresDatabaseRow | null>(null);
  const [deletingDb, setDeletingDb] = useState<PostgresDatabaseRow | null>(null);
  const [droppingOld, setDroppingOld] = useState<OldDatabase | null>(null);

  const runningCount = servers.filter((s) => s.state === "running").length;
  const several = servers.length > 1;

  const runServerAction = (major: number, action: "start" | "restart") =>
    void act.run(`${major}:${action}`, async () => {
      storePostgresServer(await api.postgresServerAction(major, action));
    });

  return (
    <Card className="p-0">
      {/* Header Status & Primary Actions */}
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-line px-5 py-3.5">
        <div className="flex flex-wrap items-center gap-2 text-[13.5px]" role="status">
          <StatusLabel tone={runningCount > 0 ? "ok" : "idle"}>{runningCount > 0 ? "Running" : "Stopped"}</StatusLabel>
          <span className="text-muted">
            · {servers.length} {servers.length === 1 ? "version" : "versions"} · {databases.length} {databases.length === 1 ? "database" : "databases"}
          </span>
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          <Button size="sm" variant="secondary" icon={<Upload aria-hidden className="size-3.5 text-muted" />} onClick={() => setRestoreTarget({ open: true })}>
            Restore file…
          </Button>
          <Button size="sm" variant="secondary" icon={<Plus aria-hidden className="size-3.5 text-muted" />} onClick={() => setNewDbOpen(true)}>
            New database
          </Button>
          {available.length > 0 && (
            <Button size="sm" variant="secondary" icon={<Plus aria-hidden className="size-3.5 text-muted" />} onClick={() => setInstallOpen(true)}>
              Version
            </Button>
          )}
        </div>
      </div>

      {act.error && (
        <div className="border-b border-line bg-bad-soft px-5 py-2.5 text-[13px] text-bad" role="alert">
          {act.error.message}
        </div>
      )}

      {servers.length > 3 && (
        <div className="px-5 pt-4">
          <Notice>More than three PostgreSQL versions are installed. Each running one is its own service and uses its own memory.</Notice>
        </div>
      )}

      {/* Versions -> Stats -> Indented Databases */}
      <div className="px-5 py-4">
        {loading ? (
          <Skeleton className="h-24" />
        ) : (
          <div className="divide-y divide-line">
            {servers.map((s) => {
              const verDbs = databases.filter((d) => d.server === s.major);
              const verOld = oldCopies.filter((o) => o.server === s.major);
              const busy = ["installing", "initializing", "starting", "stopping", "moving"].includes(s.state);
              const progress =
                s.state === "installing" && s.progress?.step === "download" && s.progress.totalBytes
                  ? `${formatBytes(s.progress.receivedBytes ?? 0)} of ${formatBytes(s.progress.totalBytes)}`
                  : null;

              const verMenu: ActionMenuItem[] = [];
              if (s.state === "running" || s.state === "crashed") {
                verMenu.push({
                  label: `Restart PostgreSQL ${s.major}`,
                  icon: <RotateCw aria-hidden className="size-3.5 text-muted" />,
                  onClick: () => runServerAction(s.major, "restart"),
                });
              } else if (!busy) {
                verMenu.push({
                  label: `Start PostgreSQL ${s.major}`,
                  icon: <Play aria-hidden className="size-3.5 text-muted" />,
                  onClick: () => runServerAction(s.major, "start"),
                });
              }
              if (s.default && s.state === "running") {
                verMenu.push({
                  label: "Move data folder…",
                  icon: <FolderInput aria-hidden className="size-3.5 text-muted" />,
                  onClick: () => setMoveDirOpen(true),
                });
              }
              if (s.state === "running" || s.state === "crashed") {
                verMenu.push({ kind: "divider" });
                verMenu.push({
                  label: `Stop PostgreSQL ${s.major}`,
                  icon: <Power aria-hidden className="size-3.5" />,
                  tone: "danger",
                  onClick: () => setStopServer(s),
                });
              }

              const stats: string[] = [];
              if (s.diskBytes !== null) stats.push(`${formatBytes(s.diskBytes)} disk`);
              if (s.memoryBytes !== null) stats.push(`${formatBytes(s.memoryBytes)} memory`);
              if (s.connections !== null) stats.push(`${s.connections} ${s.connections === 1 ? "connection" : "connections"}`);

              return (
                <div key={s.major} className="py-4 first:pt-0 last:pb-0">
                  {/* Version Heading + Per-Version Menu */}
                  <div className="flex flex-wrap items-start justify-between gap-2">
                    <div className="min-w-0">
                      <div className="flex flex-wrap items-center gap-2">
                        <span
                          aria-hidden
                          className={cx(
                            "size-[7px] shrink-0 rounded-full",
                            stateTone[s.state] === "ok" && "bg-ok-dot",
                            stateTone[s.state] === "busy" && "bg-accent ns-pulse",
                            stateTone[s.state] === "bad" && "bg-bad",
                            stateTone[s.state] === "idle" && "bg-idle-dot",
                          )}
                        />
                        <span className="font-mono text-[14px] font-semibold text-text">PostgreSQL {s.version ?? s.major}</span>
                        {s.port !== null && (
                          <span className="rounded border border-line bg-subtle/70 px-1.5 py-0.5 font-mono text-[11px] text-muted">:{s.port}</span>
                        )}
                        {s.default && (
                          <span className="rounded bg-accent-soft px-1.5 py-0.5 text-[11px] font-medium text-accent-text">Default</span>
                        )}
                        {s.state !== "running" && (
                          <span className={cx("text-[12px] font-medium", stateTone[s.state] === "bad" ? "text-bad" : "text-muted")}>
                            {progress ? `Downloading · ${progress}` : stateLabel[s.state]}
                          </span>
                        )}
                        {s.packs.map((pack) => (
                          <span key={pack} className="rounded border border-line bg-subtle/70 px-1.5 py-0.5 text-[11px] text-muted">
                            {pack}
                          </span>
                        ))}
                      </div>

                      {(stats.length > 0 || s.dataDir) && (
                        <p className="mt-1 pl-4 text-[12.5px] text-muted">
                          {stats.join(" · ")}
                          {stats.length > 0 && s.dataDir && " · "}
                          {s.dataDir && <span className="font-mono text-[11.5px] break-all">{s.dataDir}</span>}
                        </p>
                      )}
                      {s.error && s.state !== "running" && <p className="mt-1 pl-4 text-[12.5px] text-bad">{s.error.message}</p>}
                    </div>

                    <ActionMenu label={`PostgreSQL ${s.major} actions`} items={verMenu} />
                  </div>

                  {/* Indented Databases under this Version */}
                  <div className="mt-3 space-y-1.5 pl-5">
                    {verDbs.length === 0 && verOld.length === 0 ? (
                      <p className="text-[12.5px] text-faint">No databases on this version yet.</p>
                    ) : (
                      <>
                        {verDbs.map((d) => {
                          const dbMenu: ActionMenuItem[] = [
                            {
                              label: "Back up database…",
                              icon: <Download aria-hidden className="size-3.5 text-muted" />,
                              onClick: () => setBackupDb(d),
                            },
                            {
                              label: "Add extension…",
                              icon: <Puzzle aria-hidden className="size-3.5 text-muted" />,
                              onClick: () => setAddingExt(d),
                            },
                            {
                              label: "Restore from file…",
                              icon: <Upload aria-hidden className="size-3.5 text-muted" />,
                              onClick: () => setRestoreTarget({ open: true, db: d }),
                            },
                          ];
                          if (several) {
                            dbMenu.push({
                              label: "Move to version…",
                              icon: <ArrowRightLeft aria-hidden className="size-3.5 text-muted" />,
                              onClick: () => setMovingDb(d),
                            });
                          }
                          dbMenu.push({ kind: "divider" });
                          dbMenu.push({
                            label: d.offline ? "Bring online…" : "Take offline…",
                            icon: <Power aria-hidden className="size-3.5" />,
                            tone: d.offline ? "default" : "danger",
                            onClick: () => setOfflineDb(d),
                          });
                          if (!d.site) {
                            dbMenu.push({
                              label: "Delete database…",
                              icon: <Trash2 aria-hidden className="size-3.5" />,
                              tone: "danger",
                              onClick: () => setDeletingDb(d),
                            });
                          }

                          const meta: string[] = [];
                          if (d.sizeBytes !== null) meta.push(formatBytes(d.sizeBytes));
                          if (d.connections !== null) meta.push(`${d.connections} ${d.connections === 1 ? "connection" : "connections"}`);

                          return (
                            <div
                              key={d.name}
                              className="-mx-2.5 flex flex-col gap-2 rounded-control px-2.5 py-1.5 transition-colors hover:bg-subtle/60 sm:flex-row sm:items-center sm:justify-between"
                            >
                              <div className="min-w-0">
                                <div className="flex flex-wrap items-center gap-2 text-[13px]">
                                  <span
                                    aria-hidden
                                    className={cx("size-[7px] shrink-0 rounded-full", d.offline ? "bg-bad" : "bg-ok-dot")}
                                  />
                                  <span className="truncate font-mono font-semibold text-text">{d.name}</span>
                                  {d.offline && (
                                    <span className="rounded bg-bad-soft px-1.5 py-0.5 text-[11px] font-medium text-bad">Offline</span>
                                  )}
                                  {d.site ? (
                                    <span className="text-[12.5px] text-muted">
                                      →{" "}
                                      <Link href={`~/sites/${encodeURIComponent(d.site)}/database`} className="font-medium text-accent-text hover:underline">
                                        {d.site}
                                      </Link>
                                    </span>
                                  ) : (
                                    <span className="rounded border border-line bg-subtle/70 px-1.5 py-0.5 text-[11px] text-muted">Standalone</span>
                                  )}
                                  {d.packs &&
                                    d.packs.map((p) => (
                                      <span key={p} className="rounded border border-line bg-subtle/70 px-1.5 py-0.5 text-[11px] text-muted">
                                        {p}
                                      </span>
                                    ))}
                                </div>
                                {meta.length > 0 && <p className="mt-0.5 pl-4 text-[12px] text-muted">{meta.join(" · ")}</p>}
                              </div>

                              <div className="flex shrink-0 items-center gap-1 pl-4 sm:pl-0">
                                {d.server && !d.offline && (
                                  <Link
                                    href={`/databases/${d.server}/${encodeURIComponent(d.name)}`}
                                    className="inline-flex h-8 items-center gap-1.5 rounded-control border border-line-strong bg-surface px-2.5 text-[12.5px] font-medium text-text transition-colors hover:bg-subtle"
                                  >
                                    <DatabaseIcon aria-hidden className="size-3.5 text-muted" />
                                    Open
                                  </Link>
                                )}
                                <ActionMenu label={`${d.name} actions`} variant="ghost" items={dbMenu} />
                              </div>
                            </div>
                          );
                        })}

                        {verOld.map((o) => (
                          <div
                            key={`${o.server}/${o.name}`}
                            className="-mx-2.5 flex flex-col gap-2 rounded-control px-2.5 py-1.5 sm:flex-row sm:items-center sm:justify-between"
                          >
                            <div className="min-w-0 text-[12.5px]">
                              <span className="font-mono font-medium text-muted">{o.name}</span>
                              <span className="ml-2 text-faint">old copy · moved to PostgreSQL {o.movedTo}</span>
                            </div>
                            <Button size="sm" variant="ghost" icon={<Trash2 aria-hidden className="size-3.5" />} onClick={() => setDroppingOld(o)}>
                              Delete
                            </Button>
                          </div>
                        ))}
                      </>
                    )}
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </div>

      {/* Dialogs */}
      {installOpen && <InstallVersionDialog available={available} onClose={() => setInstallOpen(false)} />}
      {newDbOpen && <NewDatabaseDialog servers={servers} onClose={() => setNewDbOpen(false)} />}
      {moveDirOpen && <MoveDataDirDialog pg={pg} onClose={() => setMoveDirOpen(false)} />}
      {stopServer && <StopServerDialog s={stopServer} onClose={() => setStopServer(null)} />}
      {backupDb && <BackupDatabaseDialog db={backupDb} onClose={() => setBackupDb(null)} />}
      {offlineDb && <OfflineDatabaseDialog db={offlineDb} onClose={() => setOfflineDb(null)} />}
      {addingExt && <AddExtensionDialog db={addingExt} onClose={() => setAddingExt(null)} />}
      {movingDb && <MoveDatabaseDialog db={movingDb} onClose={() => setMovingDb(null)} />}
      {deletingDb && <DeleteStandaloneDialog db={deletingDb} onClose={() => setDeletingDb(null)} />}
      {droppingOld && <DropOldDialog o={droppingOld} onClose={() => setDroppingOld(null)} />}
      {restoreTarget && (
        <RestoreFromFileDialog existingDatabase={restoreTarget.db?.name} onClose={() => setRestoreTarget(null)} />
      )}
    </Card>
  );
}

// ---- Dialogs ----------------------------------------------------------------

function BackupDatabaseDialog({ db, onClose }: { db: PostgresDatabaseRow; onClose: () => void }) {
  const [format, setFormat] = useState<"custom" | "sql">("custom");
  const act = useAction();

  return (
    <Dialog
      open
      onClose={onClose}
      title={`Back up ${db.name}`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            icon={<Download aria-hidden className="size-4" />}
            busy={act.busy === "backup"}
            onClick={() =>
              void act.run("backup", async () => {
                await api.backupSingleDatabase(db.name, format);
                onClose();
              })
            }
          >
            Download backup
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3 text-[13.5px]">
        <p className="text-muted">Export a standalone PostgreSQL backup of this database.</p>
        <div className="flex flex-col gap-2">
          <label className={cx("flex cursor-pointer items-start gap-2.5 rounded-control border px-3 py-2.5", format === "custom" ? "border-accent bg-accent-soft/60" : "border-line")}>
            <input type="radio" name="db-bak-fmt" className="mt-1 size-4 accent-accent" checked={format === "custom"} onChange={() => setFormat("custom")} />
            <span>
              <span className="font-medium text-text">PostgreSQL custom archive (.dump)</span>
              <span className="block text-[12.5px] text-muted">Compressed and fastest to restore with NextServer or pg_restore.</span>
            </span>
          </label>
          <label className={cx("flex cursor-pointer items-start gap-2.5 rounded-control border px-3 py-2.5", format === "sql" ? "border-accent bg-accent-soft/60" : "border-line")}>
            <input type="radio" name="db-bak-fmt" className="mt-1 size-4 accent-accent" checked={format === "sql"} onChange={() => setFormat("sql")} />
            <span>
              <span className="font-medium text-text">Plain SQL (.sql)</span>
              <span className="block text-[12.5px] text-muted">Human-readable SQL script for inspection or manual import.</span>
            </span>
          </label>
        </div>
        {act.error && (
          <p role="alert" className="text-[13px] text-bad">
            {act.error.message}
          </p>
        )}
      </div>
    </Dialog>
  );
}

function OfflineDatabaseDialog({ db, onClose }: { db: PostgresDatabaseRow; onClose: () => void }) {
  const act = useAction();
  const isOffline = !!db.offline;

  return (
    <Dialog
      open
      onClose={onClose}
      title={isOffline ? `Bring ${db.name} back online?` : `Take ${db.name} offline?`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant={isOffline ? "primary" : "danger"}
            busy={act.busy === "offline"}
            onClick={() =>
              void act.run("offline", async () => {
                await api.setDatabaseOffline(db.name, !isOffline);
                refreshPostgresLists();
                onClose();
              })
            }
          >
            {isOffline ? "Bring online" : "Take offline"}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-2 text-[14px] text-muted">
        {isOffline ? (
          <p>
            <span className="font-mono text-text">{db.name}</span> will immediately accept connections again.
          </p>
        ) : (
          <>
            <p>
              Active connections to <span className="font-mono text-text">{db.name}</span> will be terminated and new connections will be refused without deleting any data.
            </p>
            <p>Bring it back online anytime from this menu.</p>
          </>
        )}
        {act.error && (
          <p role="alert" className="text-[13px] text-bad">
            {act.error.message}
          </p>
        )}
      </div>
    </Dialog>
  );
}

function InstallVersionDialog({ available, onClose }: { available: { major: number; version: string }[]; onClose: () => void }) {
  const [major, setMajor] = useState(available[0]?.major ?? 0);
  const act = useAction();
  return (
    <Dialog
      open
      onClose={onClose}
      title="Install PostgreSQL version"
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={!!act.busy}>
            Cancel
          </Button>
          <Button
            variant="primary"
            busy={act.busy === "install"}
            onClick={() =>
              void act.run("install", async () => {
                storePostgresServer(await api.installPostgresServer(major));
                onClose();
              })
            }
          >
            Install
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <Field label="Version" hint="Runs as its own Windows service, port, and data folder (~50 MB download).">
          {({ invalid: _inv, ...f }) => (
            <select {...f} className="h-9 rounded-control border border-line-strong bg-surface px-3 text-sm" value={major} onChange={(e) => setMajor(Number(e.target.value))}>
              {available.map((v) => (
                <option key={v.major} value={v.major}>
                  PostgreSQL {v.major} ({v.version})
                </option>
              ))}
            </select>
          )}
        </Field>
        {act.error && (
          <p role="alert" className="text-[13px] text-bad">
            {act.error.message}
          </p>
        )}
      </div>
    </Dialog>
  );
}

function MoveDataDirDialog({ pg, onClose }: { pg: Postgres; onClose: () => void }) {
  const [dataDir, setDataDir] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    const dir = dataDir.trim();
    if (!dir) return setError("Enter the new folder.");
    if (dir.toLowerCase() === pg.dataDir?.toLowerCase()) return setError("That's the folder it's in now.");
    setBusy(true);
    setError(null);
    try {
      storePostgres(await api.movePostgres(dir));
      onClose();
    } catch (err) {
      setError(err instanceof ApiError && err.fields?.dataDir ? err.fields.dataDir : errorMessage(err));
      setBusy(false);
    }
  }

  return (
    <Dialog
      open
      onClose={onClose}
      title="Move PostgreSQL data folder"
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button type="submit" form="move-pg-dir-form" variant="primary" busy={busy}>
            Move folder
          </Button>
        </>
      }
    >
      <form id="move-pg-dir-form" onSubmit={submit} noValidate className="flex flex-col gap-3">
        <Field label="New data folder" hint="Sites can't use their databases while files move." error={error}>
          {(f) => (
            <Input
              {...f}
              mono
              autoFocus
              spellCheck={false}
              autoComplete="off"
              placeholder="D:\NextServer\pgdata"
              value={dataDir}
              onChange={(e) => {
                setDataDir(e.target.value);
                setError(null);
              }}
            />
          )}
        </Field>
      </form>
    </Dialog>
  );
}

function StopServerDialog({ s, onClose }: { s: PostgresServer; onClose: () => void }) {
  const act = useAction();
  return (
    <Dialog
      open
      onClose={onClose}
      title={`Stop PostgreSQL ${s.major}?`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="danger"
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
      <div className="flex flex-col gap-2 text-[14px] text-muted">
        <p>{s.databases > 0 ? `Its ${s.databases === 1 ? "database is" : `${s.databases} databases are`} unreachable until it starts again.` : "It has no databases."}</p>
        {act.error && (
          <p role="alert" className="text-[13px] text-bad">
            {act.error.message}
          </p>
        )}
      </div>
    </Dialog>
  );
}

function NewDatabaseDialog({ servers, onClose }: { servers: PostgresServer[]; onClose: () => void }) {
  const [name, setName] = useState("");
  const running = servers.filter((s) => s.state === "running");
  const [major, setMajor] = useState<number>(running[0]?.major ?? servers[0]?.major ?? 0);
  const [createdUrl, setCreatedUrl] = useState<string | null>(null);
  const act = useAction();

  return (
    <Dialog open title="New standalone database" onClose={onClose} footer={null}>
      {createdUrl ? (
        <div className="flex flex-col gap-3 text-sm">
          <p>
            Database <code className="font-mono font-semibold">{name}</code> created with its own login. Copy the connection string now — the password is shown once:
          </p>
          <code className="break-all rounded-control border border-line bg-subtle p-3 font-mono text-xs">{createdUrl}</code>
          <div className="flex justify-end gap-2">
            <Button size="sm" variant="secondary" icon={<Copy className="size-3.5" />} onClick={() => void navigator.clipboard.writeText(createdUrl)}>
              Copy URL
            </Button>
            <Button size="sm" variant="primary" onClick={onClose}>
              Done
            </Button>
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
            {({ invalid: _inv, ...f }) => <Input {...f} mono autoFocus placeholder="analytics" value={name} onChange={(e) => setName(e.target.value)} />}
          </Field>
          {servers.length > 1 && (
            <Field label="PostgreSQL version">
              {({ invalid: _inv, ...f }) => (
                <select {...f} className="h-9 rounded-control border border-line-strong bg-surface px-3 text-sm" value={major} onChange={(e) => setMajor(Number(e.target.value))}>
                  {servers.map((s) => (
                    <option key={s.major} value={s.major} disabled={s.state !== "running"}>
                      PostgreSQL {s.major} {s.state !== "running" ? "(stopped)" : ""}
                    </option>
                  ))}
                </select>
              )}
            </Field>
          )}
          {act.error && (
            <p role="alert" className="text-[13px] text-bad">
              {act.error.message}
            </p>
          )}
          <div className="flex justify-end gap-2">
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" variant="primary" busy={act.busy === "create"} disabled={!name.trim()}>
              Create
            </Button>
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
