import { useEffect, useState } from "react";
import { Copy, RotateCcw, Upload } from "lucide-react";
import { api, ApiError } from "../api/client";
import { refreshPostgresLists, usePostgresServers } from "../api/pgversions";
import type { ElsewhereResult, ExtensionStatus, FileInspect, PreviousAddress, RemoteInspect } from "../api/pgelsewhere";
import { Button, Card, Field, Input, Notice, Problem, Spinner, StatusDot } from "./ui";
import { Dialog } from "./overlay";
import { formatBytes } from "../lib/format";
import { useAction } from "../lib/useAction";

// Databases from elsewhere (SPEC section 24): Copy from an existing live
// Postgres server, Restore from a file (full path or upload), and the
// site's "Previous address" card.

function BusyBanner({ active, label, detail }: { active: boolean; label: string; detail?: string }) {
  const [sec, setSec] = useState(0);
  useEffect(() => {
    if (!active) {
      setSec(0);
      return;
    }
    setSec(0);
    const id = window.setInterval(() => setSec((s) => s + 1), 1000);
    return () => window.clearInterval(id);
  }, [active]);
  if (!active) return null;
  return (
    <div role="status" className="flex items-start gap-2.5 rounded-control border border-accent/30 bg-accent/5 px-3.5 py-3 text-xs">
      <Spinner className="mt-0.5 size-4 shrink-0 text-accent" />
      <div className="min-w-0 flex-1">
        <p className="font-medium text-text">
          {label} {sec > 0 ? `(${sec}s)` : ""}
        </p>
        {detail && <p className="mt-0.5 text-muted">{detail}</p>}
      </div>
    </div>
  );
}

function ExtensionList({ extensions }: { extensions: ExtensionStatus[] }) {
  if (!extensions.length) return null;
  return (
    <div className="flex flex-col gap-1.5">
      <p className="text-xs font-semibold text-muted">Extensions</p>
      <ul className="divide-y divide-line rounded-control border border-line text-xs">
        {extensions.map((ex) => (
          <li key={ex.name} className="flex items-start gap-2.5 px-3 py-2">
            <StatusDot tone={ex.status === "ready" ? "ok" : ex.status === "missing" ? "bad" : "busy"} className="mt-1" />
            <div className="min-w-0 flex-1">
              <p className="font-mono font-medium">
                {ex.name}
                {ex.packName && <span className="ml-1.5 font-sans font-normal text-muted">({ex.packName} pack)</span>}
              </p>
              {ex.message && <p className="text-muted">{ex.message}</p>}
              {ex.license && (
                <p className="mt-0.5 text-[11px] text-faint">
                  Licence: {ex.license.name}. {ex.license.summary}
                </p>
              )}
            </div>
          </li>
        ))}
      </ul>
    </div>
  );
}

/** Copy from an existing live PostgreSQL server by address (SPEC section 24). */
export function CopyFromExistingDialog({
  siteName,
  onClose,
  onDone,
  onSwitchToFile,
}: {
  siteName?: string;
  onClose: () => void;
  onDone?: () => void;
  onSwitchToFile?: () => void;
}) {
  const servers = usePostgresServers();
  const running = (servers.data?.servers ?? []).filter((s) => s.state === "running");
  const [url, setUrl] = useState("");
  const [targetMajor, setTargetMajor] = useState<number>(running[0]?.major ?? 0);
  const [dbName, setDbName] = useState("");
  const [inspect, setInspect] = useState<RemoteInspect | null>(null);
  const [restartMsg, setRestartMsg] = useState<string | null>(null);
  const [result, setResult] = useState<ElsewhereResult | null>(null);
  const act = useAction();

  // If opened for a site, inspect its current DATABASE_URL automatically (masked).
  useEffect(() => {
    if (!siteName) return;
    void act.run("inspect", async () => {
      try {
        const res = await api.inspectRemoteDatabase({ siteName, targetMajor: targetMajor || undefined });
        setInspect(res);
      } catch {
        // Site may not have a postgres:// setting yet; user can paste one.
      }
    });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [siteName]);

  const doInspect = () =>
    void act.run("inspect", async () => {
      setInspect(null);
      setRestartMsg(null);
      const res = await api.inspectRemoteDatabase({
        remoteUrl: url.trim() || undefined,
        siteName,
        targetMajor: targetMajor || undefined,
      });
      setInspect(res);
    });

  const doCopy = (confirmRestart: boolean) =>
    void act.run("copy", async () => {
      try {
        const res = await api.copyRemoteDatabase({
          remoteUrl: url.trim() || undefined,
          siteName,
          databaseName: dbName.trim() || undefined,
          targetMajor: targetMajor || undefined,
          confirmRestart,
        });
        refreshPostgresLists();
        setResult(res);
        setRestartMsg(null);
        onDone?.();
      } catch (e) {
        if (e instanceof ApiError && e.code === "restart_required") {
          setRestartMsg(e.message);
          return;
        }
        throw e;
      }
    });

  const hasMissing = inspect?.extensions.some((e) => e.status === "missing") ?? false;

  return (
    <Dialog open title="Copy from an existing database" onClose={onClose} footer={null} wide>
      {result ? (
        <div className="flex flex-col gap-3 text-sm">
          <p className="font-medium text-ok">
            Database <code className="font-mono">{result.database?.name}</code> copied to PostgreSQL {result.server}.
          </p>
          {result.previousAddress && (
            <p className="text-muted">
              The previous address (<code className="font-mono text-xs">{result.previousAddress}</code>) is kept under Previous address so you can switch back or compare.
            </p>
          )}
          {result.url && (
            <div className="flex flex-col gap-1">
              <p className="text-xs text-muted">Connection URL (shown once):</p>
              <code className="break-all rounded-control border border-line bg-subtle p-2.5 font-mono text-xs">{result.url}</code>
            </div>
          )}
          <div className="flex justify-end gap-2">
            {result.url && (
              <Button size="sm" variant="secondary" icon={<Copy className="size-3.5" />} onClick={() => void navigator.clipboard.writeText(result.url!)}>
                Copy URL
              </Button>
            )}
            <Button size="sm" variant="primary" onClick={onClose}>Done</Button>
          </div>
        </div>
      ) : (
        <div className="flex flex-col gap-4">
          <Field
            label="Source PostgreSQL URL"
            hint={siteName ? "Leave blank to use this site's current DATABASE_URL, or paste another address." : "e.g. postgres://user:password@10.0.0.5:5432/mydb"}
          >
            {({ invalid: _inv, ...f }) => (
              <div className="flex gap-2">
                <Input
                  {...f}
                  mono
                  type="password"
                  placeholder={inspect?.maskedUrl || "postgres://user:password@host:5432/database"}
                  value={url}
                  onChange={(e) => setUrl(e.target.value)}
                />
                <Button size="sm" variant="secondary" busy={act.busy === "inspect"} onClick={doInspect}>
                  Check
                </Button>
              </div>
            )}
          </Field>

          {running.length > 1 && (
            <Field label="Target PostgreSQL version">
              {({ invalid: _inv, ...f }) => (
                <select
                  {...f}
                  className="h-9 rounded-control border border-line-strong bg-surface px-3 text-sm"
                  value={targetMajor}
                  onChange={(e) => setTargetMajor(Number(e.target.value))}
                >
                  {running.map((s) => (
                    <option key={s.major} value={s.major}>PostgreSQL {s.major}</option>
                  ))}
                </select>
              )}
            </Field>
          )}

          {!siteName && (
            <Field label="New database name (optional)">
              {({ invalid: _inv, ...f }) => (
                <Input {...f} mono placeholder="Leave blank to generate a name" value={dbName} onChange={(e) => setDbName(e.target.value)} />
              )}
            </Field>
          )}

          {inspect && inspect.dockerOnly && (
            <div className="flex flex-col gap-2 rounded-control border border-bad-line bg-bad-soft p-3 text-xs text-bad">
              <p>{inspect.message}</p>
              {onSwitchToFile && (
                <Button size="sm" variant="secondary" className="self-start" onClick={onSwitchToFile}>
                  Restore from a file instead
                </Button>
              )}
            </div>
          )}

          {inspect && !inspect.dockerOnly && (
            <div className="flex flex-col gap-3 rounded-control border border-line bg-subtle/40 p-3 text-xs">
              <div className="flex flex-wrap gap-x-4 gap-y-1">
                <span><strong>Source:</strong> <code className="font-mono">{inspect.host}:{inspect.port}/{inspect.database}</code></span>
                <span><strong>Version:</strong> PostgreSQL {inspect.serverVersion}</span>
                {inspect.sizeBytes > 0 && <span><strong>Size:</strong> {formatBytes(inspect.sizeBytes)}</span>}
              </div>
              <ExtensionList extensions={inspect.extensions} />
            </div>
          )}

          {restartMsg && (
            <Notice>
              <p className="mb-2">{restartMsg}</p>
              <Button size="sm" variant="primary" busy={act.busy === "copy"} onClick={() => doCopy(true)}>
                Restart PostgreSQL and copy
              </Button>
            </Notice>
          )}

          <BusyBanner
            active={act.busy === "copy"}
            label="Copying database into NextServer…"
            detail="Dumping from the source server and restoring locally. Large databases can take a few minutes."
          />

          {act.error && <Problem message={act.error.message} />}

          <div className="flex justify-end gap-2">
            <Button variant="ghost" onClick={onClose} disabled={act.busy === "copy"}>Cancel</Button>
            <Button
              variant="primary"
              busy={act.busy === "copy"}
              disabled={!inspect || inspect.dockerOnly || hasMissing}
              onClick={() => doCopy(false)}
            >
              Copy database
            </Button>
          </div>
        </div>
      )}
    </Dialog>
  );
}

/** Restore from a dump file (full path on this PC or browser upload; SPEC section 24). */
export function RestoreFromFileDialog({
  siteName,
  existingDatabase,
  onClose,
  onDone,
}: {
  siteName?: string;
  existingDatabase?: string;
  onClose: () => void;
  onDone?: () => void;
}) {
  const servers = usePostgresServers();
  const running = (servers.data?.servers ?? []).filter((s) => s.state === "running");
  const [path, setPath] = useState("");
  const [mode, setMode] = useState<"new" | "replace">(existingDatabase ? "replace" : "new");
  const [dbName, setDbName] = useState(existingDatabase ?? "");
  const [targetMajor, setTargetMajor] = useState<number>(running[0]?.major ?? 0);
  const [inspect, setInspect] = useState<FileInspect | null>(null);
  const [restartMsg, setRestartMsg] = useState<string | null>(null);
  const [result, setResult] = useState<ElsewhereResult | null>(null);
  const act = useAction();

  const inspectPath = (p: string) =>
    void act.run("inspect", async () => {
      setInspect(null);
      setRestartMsg(null);
      setInspect(await api.inspectDumpFile(p, targetMajor || undefined));
    });

  const handleUpload = (file: File) =>
    void act.run("upload", async () => {
      const up = await api.uploadDumpFile(file);
      setPath(up.path);
      setInspect(await api.inspectDumpFile(up.path, targetMajor || undefined));
    });

  const doRestore = (confirmRestart: boolean) =>
    void act.run("restore", async () => {
      try {
        const res = await api.restoreDumpFile({
          path: path.trim(),
          mode,
          databaseName: dbName.trim() || undefined,
          siteName,
          targetMajor: targetMajor || undefined,
          confirmRestart,
        });
        refreshPostgresLists();
        setResult(res);
        setRestartMsg(null);
        onDone?.();
      } catch (e) {
        if (e instanceof ApiError && e.code === "restart_required") {
          setRestartMsg(e.message);
          return;
        }
        throw e;
      }
    });

  const hasMissing = inspect?.extensions.some((e) => e.status === "missing") ?? false;

  return (
    <Dialog open title="Restore from a file" onClose={onClose} footer={null} wide>
      {result ? (
        <div className="flex flex-col gap-3 text-sm">
          <p className="font-medium text-ok">
            Restored into <code className="font-mono">{result.database?.name}</code> on PostgreSQL {result.server}.
          </p>
          {result.safetyBackup && (
            <p className="text-xs text-muted">
              Safety backup saved before replacing: <code className="font-mono">{result.safetyBackup}</code>
            </p>
          )}
          {result.url && (
            <div className="flex flex-col gap-1">
              <p className="text-xs text-muted">Connection URL (shown once):</p>
              <code className="break-all rounded-control border border-line bg-subtle p-2.5 font-mono text-xs">{result.url}</code>
            </div>
          )}
          <div className="flex justify-end gap-2">
            {result.url && (
              <Button size="sm" variant="secondary" icon={<Copy className="size-3.5" />} onClick={() => void navigator.clipboard.writeText(result.url!)}>
                Copy URL
              </Button>
            )}
            <Button size="sm" variant="primary" onClick={onClose}>Done</Button>
          </div>
        </div>
      ) : (
        <div className="flex flex-col gap-4">
          <Field label="Upload a dump file" hint="Supports pg_dump custom (-Fc), tar, or plain .sql files.">
            {() => (
              <label className="inline-flex cursor-pointer items-center gap-2 self-start rounded-control border border-line-strong bg-surface px-3 py-2 text-xs font-medium hover:bg-subtle">
                <Upload className="size-3.5" />
                <span>{act.busy === "upload" ? "Uploading…" : "Choose file from computer"}</span>
                <input
                  type="file"
                  className="hidden"
                  disabled={act.busy === "upload"}
                  onChange={(e) => {
                    const f = e.target.files?.[0];
                    if (f) handleUpload(f);
                  }}
                />
              </label>
            )}
          </Field>

          <Field label="Or full path on this PC" hint="Supports files and pg_dump directory archives.">
            {({ invalid: _inv, ...f }) => (
              <div className="flex gap-2">
                <Input {...f} mono placeholder="C:\Backups\myapp.dump" value={path} onChange={(e) => setPath(e.target.value)} />
                <Button size="sm" variant="secondary" busy={act.busy === "inspect"} disabled={!path.trim()} onClick={() => inspectPath(path.trim())}>
                  Inspect
                </Button>
              </div>
            )}
          </Field>

          {!siteName && (
            <div className="flex flex-wrap gap-4 text-xs">
              <label className="flex items-center gap-1.5">
                <input type="radio" checked={mode === "new"} onChange={() => setMode("new")} />
                Into a new database
              </label>
              <label className="flex items-center gap-1.5">
                <input type="radio" checked={mode === "replace"} onChange={() => setMode("replace")} />
                Replace an existing database (safety backup taken first)
              </label>
            </div>
          )}

          {!siteName && (
            <Field label={mode === "replace" ? "Existing database to replace" : "New database name (optional)"}>
              {({ invalid: _inv, ...f }) => (
                <Input
                  {...f}
                  mono
                  placeholder={mode === "replace" ? "myapp" : "Leave blank to generate a name"}
                  value={dbName}
                  onChange={(e) => setDbName(e.target.value)}
                />
              )}
            </Field>
          )}

          {running.length > 1 && mode === "new" && (
            <Field label="Target PostgreSQL version">
              {({ invalid: _inv, ...f }) => (
                <select
                  {...f}
                  className="h-9 rounded-control border border-line-strong bg-surface px-3 text-sm"
                  value={targetMajor}
                  onChange={(e) => setTargetMajor(Number(e.target.value))}
                >
                  {running.map((s) => (
                    <option key={s.major} value={s.major}>PostgreSQL {s.major}</option>
                  ))}
                </select>
              )}
            </Field>
          )}

          {inspect && (
            <div className="flex flex-col gap-3 rounded-control border border-line bg-subtle/40 p-3 text-xs">
              <div className="flex flex-wrap gap-x-4 gap-y-1">
                <span><strong>Format:</strong> {inspect.format === "plain" ? "Plain SQL (.sql)" : `pg_dump ${inspect.format}`}</span>
                <span><strong>Size:</strong> {formatBytes(inspect.sizeBytes)}</span>
                {inspect.sourceVersion && <span><strong>Source:</strong> PostgreSQL {inspect.sourceVersion}</span>}
                {inspect.objectCount > 0 && <span><strong>Objects:</strong> {inspect.objectCount.toLocaleString()}</span>}
              </div>
              <ExtensionList extensions={inspect.extensions} />
            </div>
          )}

          {restartMsg && (
            <Notice>
              <p className="mb-2">{restartMsg}</p>
              <Button size="sm" variant="primary" busy={act.busy === "restore"} onClick={() => doRestore(true)}>
                Restart PostgreSQL and restore
              </Button>
            </Notice>
          )}

          <BusyBanner
            active={act.busy === "upload" || act.busy === "inspect" || act.busy === "restore"}
            label={
              act.busy === "upload"
                ? "Uploading backup file…"
                : act.busy === "inspect"
                  ? "Inspecting backup file…"
                  : "Restoring database…"
            }
            detail={
              act.busy === "restore"
                ? mode === "replace"
                  ? "Taking a safety backup first, restoring into a new database, and swapping it into place. Large backups can take a few minutes."
                  : "Creating the database and restoring the backup. Large backups can take a few minutes."
                : undefined
            }
          />

          {act.error && <Problem message={act.error.message} />}

          <div className="flex justify-end gap-2">
            <Button variant="ghost" onClick={onClose} disabled={!!act.busy}>Cancel</Button>
            <Button
              variant="primary"
              busy={act.busy === "restore"}
              disabled={!inspect || hasMissing || (mode === "replace" && !dbName.trim())}
              onClick={() => doRestore(false)}
            >
              Restore
            </Button>
          </div>
        </div>
      )}
    </Dialog>
  );
}

/** Shows a site's saved "Previous address" after copying from an existing DB. */
export function PreviousDatabaseCard({ site, onChanged }: { site: string; onChanged?: () => void }) {
  const [prev, setPrev] = useState<PreviousAddress | null>(null);
  const act = useAction();

  useEffect(() => {
    api.sitePreviousDatabase(site).then(setPrev).catch(() => setPrev(null));
  }, [site]);

  if (!prev?.hasPrevious) return null;

  return (
    <Card className="p-4 text-sm">
      <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
        <div className="min-w-0">
          <p className="font-medium">Previous address ({prev.envKey})</p>
          <p className="truncate font-mono text-xs text-muted">{prev.maskedUrl}</p>
        </div>
        <div className="flex shrink-0 gap-2">
          <Button
            size="sm"
            variant="secondary"
            icon={<RotateCcw className="size-3.5" />}
            busy={act.busy === "back"}
            onClick={() =>
              void act.run("back", async () => {
                await api.switchBackPreviousDatabase(site);
                onChanged?.();
              })
            }
          >
            Switch back
          </Button>
          <Button
            size="sm"
            variant="ghost"
            busy={act.busy === "forget"}
            onClick={() =>
              void act.run("forget", async () => {
                await api.forgetPreviousDatabase(site);
                setPrev({ hasPrevious: false });
              })
            }
          >
            Remove
          </Button>
        </div>
      </div>
      {act.error && <div className="mt-2"><Problem message={act.error.message} /></div>}
    </Card>
  );
}
