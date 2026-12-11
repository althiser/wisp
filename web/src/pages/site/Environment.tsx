import { useEffect, useMemo, useRef, useState } from "react";
import { useLocation, useSearch } from "wouter";
import { Check, ClipboardPaste, Copy, Dices, Eye, EyeOff, FolderInput, FolderOpen, Plus, Trash2, Undo2 } from "lucide-react";
import { api, errorMessage } from "../../api/client";
import { keys, storeDeploy, storeSite, useEnv, useStorage } from "../../api/queries";
import { invalidate, setData } from "../../api/store";
import type { EnvImportResult, EnvVar, EnvVarLine, Site } from "../../api/types";
import { Button, Card, Input, LoadError, Notice, Problem, Skeleton, Spinner, cx } from "../../components/ui";
import { EnvPaste } from "../../components/EnvPaste";
import { useAction } from "../../lib/useAction";
import { rebuildWith } from "../../lib/status";
import { exampleVars, layoutForm } from "../../lib/projectEnv";
import { isPathSetting, storagePathFor } from "../../lib/storagePath";
import { formatBytes } from "../../lib/format";
import { TurnOnRedis } from "./Redis";

interface Row {
  key: string;
  isNew: boolean;
  buildTime: boolean;
  /** Known plain value: revealed, typed, or pasted. */
  value: string | null;
  /** Value the server has, once revealed, to tell real edits apart. */
  original: string | null;
  changed: boolean;
  deleted: boolean;
  revealed: boolean;
}

const KEY_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;
const isBuildTime = (site: Site, key: string) => site.type === "static" || (site.type === "nextjs" && key.startsWith("NEXT_PUBLIC_"));

function fromServer(vars: EnvVar[]): Row[] {
  return vars.map((v) => ({ key: v.key, isNew: false, buildTime: v.buildTime, value: null, original: null, changed: false, deleted: false, revealed: false }));
}

const rowId = (key: string) => `env-row-${key}`;

/** Line n of a comment run looks hand-wrapped: long, with another line after it. */
const wrapped = (lines: string[], n: number) => n + 1 < lines.length && lines[n]!.length >= 50;

/** Scrolls a row into view and focuses its value field. */
function jumpTo(key: string) {
  window.setTimeout(() => {
    document.getElementById(rowId(key))?.scrollIntoView({ block: "center", behavior: "smooth" });
    document.getElementById(`env-val-${key}`)?.focus({ preventScroll: true });
  }, 0);
}

export function Environment({ site }: { site: Site }) {
  const env = useEnv(site.name);
  const storage = useStorage(site.name);
  const storagePath = storage.data?.path ?? null;
  // Its size changes while the site runs: count again on the next visit.
  useEffect(() => () => invalidate(keys.storage(site.name)), [site.name]);
  const [rows, setRows] = useState<Row[] | null>(null);
  const [pasting, setPasting] = useState(false);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [keyError, setKeyError] = useState<string | null>(null);
  const [rebuildKeys, setRebuildKeys] = useState<string[]>([]);
  const [showHidden, setShowHidden] = useState(false);
  /** Hidden names while a change is on its way to the server. */
  const [hiddenDraft, setHiddenDraft] = useState<string[] | null>(null);

  // Take the server list whenever there are no local edits.
  const dirtyCount = rows?.filter((r) => r.isNew || r.changed || r.deleted).length ?? 0;
  useEffect(() => {
    if (env.data && dirtyCount === 0) setRows(fromServer(env.data.vars));
  }, [env.data]);

  // "Open the setting" (a suggestion on the deploy page) links here with ?key=NAME.
  const wantKey = new URLSearchParams(useSearch()).get("key");
  const jumped = useRef(false);
  useEffect(() => {
    if (!wantKey || jumped.current || !rows?.some((r) => r.key === wantKey)) return;
    jumped.current = true;
    jumpTo(wantKey);
  }, [wantKey, rows]);

  const update = (key: string, patch: Partial<Row>) => setRows((rs) => rs!.map((r) => (r.key === key ? { ...r, ...patch } : r)));

  async function reveal(r: Row) {
    if (r.revealed) {
      update(r.key, { revealed: false });
      return;
    }
    if (r.value !== null) {
      update(r.key, { revealed: true });
      return;
    }
    update(r.key, { revealed: true });
    try {
      const value = await api.revealEnv(site.name, r.key);
      update(r.key, { value, original: value });
    } catch (e) {
      update(r.key, { revealed: false });
      setSaveError(errorMessage(e));
    }
  }

  function merge(vars: { key: string; value: string }[]) {
    setRows((rs) => {
      const next = rs!.slice();
      for (const v of vars) {
        const i = next.findIndex((r) => r.key === v.key);
        if (i >= 0) {
          const r = next[i]!;
          next[i] = { ...r, value: v.value, changed: r.isNew ? false : r.original !== v.value, deleted: false };
        } else {
          next.push({ key: v.key, isNew: true, buildTime: isBuildTime(site, v.key), value: v.value, original: null, changed: false, deleted: false, revealed: false });
        }
      }
      return next;
    });
    setPasting(false);
  }

  /** Typing into a row of the example form: an empty row becomes a new variable, and clearing it again drops it. */
  function typeInto(key: string, value: string) {
    setRows((rs) => {
      const r = rs!.find((x) => x.key === key);
      if (!r) return value === "" ? rs : [...rs!, { key, isNew: true, buildTime: isBuildTime(site, key), value, original: null, changed: false, deleted: false, revealed: true }];
      if (r.isNew && value === "") return rs!.filter((x) => x.key !== key);
      return rs!.map((x) => (x.key === key ? { ...x, value, changed: !x.isNew && value !== x.original } : x));
    });
  }

  const pe = site.projectEnv;
  const listed = useMemo(() => exampleVars(pe), [pe]);
  const listedNames = useMemo(() => new Set(listed.map((l) => l.name)), [listed]);
  const rowBy = useMemo(() => new Map((rows ?? []).map((r) => [r.key, r])), [rows]);
  /** No stored value and nothing typed. */
  const isEmpty = (key: string) => {
    const r = rowBy.get(key);
    return !r || (r.isNew && (r.value ?? "") === "");
  };
  const hiddenNames = useMemo(() => new Set(hiddenDraft ?? listed.filter((l) => l.hidden).map((l) => l.name)), [hiddenDraft, listed]);
  const isHidden = (l: EnvVarLine) => hiddenNames.has(l.name) && !l.provided && isEmpty(l.name);
  const hiddenCount = listed.filter(isHidden).length;
  const asked = listed.filter((l) => l.asked && !l.provided && isEmpty(l.name));
  const items = pe && rows ? layoutForm(pe, isHidden, showHidden) : [];

  async function setHidden(names: string[]) {
    setHiddenDraft(names);
    try {
      storeSite(await api.setHiddenEnv(site.name, names));
    } catch (e) {
      setSaveError(errorMessage(e));
    } finally {
      setHiddenDraft(null);
    }
  }

  function showAsked() {
    const first = asked[0];
    if (!first) return;
    if (isHidden(first)) setShowHidden(true);
    jumpTo(first.name);
  }

  const [draftKey, setDraftKey] = useState<string | null>(null);

  function addDraft() {
    const k = draftKey?.trim() ?? "";
    if (!KEY_RE.test(k)) {
      setKeyError(k ? "Use letters, numbers and _ only, not starting with a number." : "Type a name first.");
      return;
    }
    if (listedNames.has(k) && !rows!.some((r) => r.key === k && !r.deleted)) {
      // The form already has a row for it.
      const line = listed.find((l) => l.name === k)!;
      if (isHidden(line)) setShowHidden(true);
      setDraftKey(null);
      setKeyError(null);
      jumpTo(k);
      return;
    }
    if (rows!.some((r) => r.key === k && !r.deleted)) {
      setKeyError("That variable already exists.");
      return;
    }
    setRows((rs) => [...rs!.filter((r) => r.key !== k), { key: k, isNew: true, buildTime: isBuildTime(site, k), value: "", original: null, changed: false, deleted: false, revealed: true }]);
    setDraftKey(null);
    setKeyError(null);
    window.setTimeout(() => document.getElementById(`env-val-${k}`)?.focus(), 0);
  }

  async function save() {
    if (!rows) return;
    const set: Record<string, string> = {};
    const del: string[] = [];
    for (const r of rows) {
      if (r.deleted && !r.isNew) del.push(r.key);
      else if (!r.deleted && (r.isNew || r.changed) && r.value !== null) set[r.key] = r.value;
    }
    setSaving(true);
    setSaveError(null);
    try {
      const res = await api.patchEnv(site.name, set, del);
      setData(keys.env(site.name), { vars: res.vars, pending: res.pending });
      setRows(fromServer(res.vars));
      setRebuildKeys(res.rebuildKeys);
      const fresh = await api.site(site.name);
      storeSite(fresh);
    } catch (e) {
      setSaveError(errorMessage(e));
    } finally {
      setSaving(false);
    }
  }

  function imported(res: EnvImportResult) {
    setData(keys.env(site.name), { vars: res.vars, pending: res.pending });
    if (dirtyCount === 0) setRows(fromServer(res.vars));
    else
      // Keep unsaved edits; add the imported names, and turn a new row whose
      // name now exists into an edit of it.
      setRows((rs) => {
        const next = rs!.map((r) => (r.isNew && res.vars.some((v) => v.key === r.key) ? { ...r, isNew: false, changed: true } : r));
        for (const row of fromServer(res.vars)) if (!next.some((r) => r.key === row.key)) next.push(row);
        return next;
      });
    setRebuildKeys(res.rebuildKeys);
  }

  if (env.error && !env.data) return <LoadError message={env.error.message} onRetry={() => void env.reload()} />;

  // Rows of the plain list: every variable without an example file, else those the file does not list.
  const others = (rows ?? []).filter((r) => !pe || !listedNames.has(r.key));
  const rowHandlers = (r: Row) => ({
    onReveal: () => void reveal(r),
    onChange: (value: string) => update(r.key, { value, changed: !r.isNew && value !== r.original }),
    onDelete: () => (r.isNew ? setRows((rs) => rs!.filter((x) => x.key !== r.key)) : update(r.key, { deleted: true })),
    onUndo: () => update(r.key, { deleted: false }),
  });

  const draftRow = draftKey !== null && (
    <li className="border-t border-line px-4 py-3 first:border-t-0 sm:px-5">
      <form
        className="flex flex-col gap-2 sm:flex-row sm:items-start"
        onSubmit={(e) => {
          e.preventDefault();
          addDraft();
        }}
      >
        <div className="flex-1">
          <Input
            mono
            autoFocus
            aria-label="New variable name"
            placeholder="NAME"
            spellCheck={false}
            autoComplete="off"
            invalid={!!keyError}
            value={draftKey}
            onChange={(e) => {
              setDraftKey(e.target.value.replace(/\s/g, "_"));
              setKeyError(null);
            }}
            onKeyDown={(e) => {
              if (e.key === "Escape") setDraftKey(null);
            }}
          />
          {keyError && (
            <p role="alert" className="mt-1.5 text-[13px] text-bad">
              {keyError}
            </p>
          )}
        </div>
        <div className="flex gap-2">
          <Button type="submit" size="md" variant="primary">
            Add
          </Button>
          <Button size="md" variant="ghost" onClick={() => setDraftKey(null)}>
            Cancel
          </Button>
        </div>
      </form>
    </li>
  );

  return (
    <div className="flex flex-col gap-5">
      <PendingPrompt site={site} rebuildKeys={rebuildKeys} />

      <EnvFilesOffer site={site} onImported={imported} />

      {asked.length > 0 && (
        <Notice
          action={
            <Button size="sm" onClick={showAsked}>
              Show
            </Button>
          }
        >
          {asked.length === 1 ? "The app asked for 1 setting that has no value." : `The app asked for ${asked.length} settings that have no value.`}
        </Notice>
      )}

      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="flex min-w-0 items-baseline gap-2 text-[15px] font-semibold">
          Variables
          {pe && <span className="truncate font-mono text-[12.5px] font-normal text-faint">{pe.file}</span>}
        </h2>
        {!pasting && rows && (
          <div className="flex flex-wrap gap-2">
            {pe && hiddenCount > 0 && (
              <Button
                size="sm"
                variant="ghost"
                aria-pressed={showHidden}
                className={cx(showHidden && "bg-subtle text-text")}
                onClick={() => setShowHidden((v) => !v)}
                icon={showHidden ? <EyeOff aria-hidden className="size-4" /> : <Eye aria-hidden className="size-4" />}
              >
                Show hidden ({hiddenCount})
              </Button>
            )}
            <Button size="sm" onClick={() => setPasting(true)} icon={<ClipboardPaste aria-hidden className="size-4" />}>
              Paste .env
            </Button>
            <Button size="sm" onClick={() => setDraftKey("")} icon={<Plus aria-hidden className="size-4" />}>
              Add variable
            </Button>
          </div>
        )}
      </div>

      {pasting && (
        <Card className="p-4">
          <EnvPaste onParsed={merge} onCancel={() => setPasting(false)} />
        </Card>
      )}

      {saveError && <Problem message={saveError} action="Try again" onAction={() => void save()} busy={saving} />}

      {!rows ? (
        <Card className="overflow-hidden">
          <div className="flex flex-col gap-4 p-5">
            {[0, 1, 2].map((i) => (
              <Skeleton key={i} className="h-5 w-full max-w-md" />
            ))}
          </div>
        </Card>
      ) : pe ? (
        <>
          <Card className="py-2">
            {items.map((it) =>
              it.kind === "blank" ? (
                <div key={it.key} aria-hidden className="h-3" />
              ) : it.kind === "comment" ? (
                <p key={it.key} className={cx("px-4 pt-0.5 text-[12.5px] leading-snug break-words text-muted sm:px-5", it.hidden && "opacity-50")}>
                  {it.lines.map((t, n) => (
                    // On a phone, prose the file wrapped by hand (a long line and the one after it) flows as one paragraph.
                    <span key={n} className={cx("sm:block", !(wrapped(it.lines, n) || (n > 0 && wrapped(it.lines, n - 1))) && "block")}>
                      {t}{" "}
                    </span>
                  ))}
                </p>
              ) : it.kind === "file" ? (
                <p key={it.key} className={cx("px-4 text-[12.5px] text-faint sm:px-5", it.hidden && "opacity-50")}>
                  From <span className="font-mono">{it.file}</span>
                </p>
              ) : (
                <FormRow
                  key={it.key}
                  site={site}
                  line={it.line}
                  r={rowBy.get(it.line.name)}
                  hidden={it.hidden}
                  storagePath={storagePath}
                  buildTime={isBuildTime(site, it.line.name)}
                  onType={(v) => typeInto(it.line.name, v)}
                  onHide={() => void setHidden([...hiddenNames, it.line.name])}
                  onUnhide={() => void setHidden([...hiddenNames].filter((n) => n !== it.line.name))}
                  onReveal={() => {
                    const r = rowBy.get(it.line.name);
                    if (r) void reveal(r);
                  }}
                  onDelete={() => update(it.line.name, { deleted: true })}
                  onUndo={() => update(it.line.name, { deleted: false })}
                />
              ),
            )}
          </Card>
          {(others.length > 0 || draftKey !== null) && (
            <div className="flex flex-col gap-2">
              <h3 className="text-[14px] font-semibold">Other settings</h3>
              <Card className="overflow-hidden">
                <ul>
                  {others.map((r) => (
                    <EnvRowView key={r.key} r={r} storagePath={storagePath} {...rowHandlers(r)} />
                  ))}
                  {draftRow}
                </ul>
              </Card>
            </div>
          )}
        </>
      ) : (
        <Card className="overflow-hidden">
          {others.length === 0 && draftKey === null ? (
            <div className="flex flex-col items-center gap-1 px-6 py-12 text-center">
              <p className="font-medium">No variables yet</p>
              <p className="text-[14px] text-muted">Paste a .env file or add them one at a time.</p>
            </div>
          ) : (
            <ul>
              {others.map((r) => (
                <EnvRowView key={r.key} r={r} storagePath={storagePath} {...rowHandlers(r)} />
              ))}
              {draftRow}
            </ul>
          )}
        </Card>
      )}

      {storage.data && <StorageLine path={storage.data.path} bytes={storage.data.bytes} complete={storage.data.complete} />}

      {dirtyCount > 0 && (
        <div className="sticky bottom-4 z-10 flex items-center justify-between gap-3 rounded-card border border-line-strong bg-surface px-4 py-3 shadow-pop ns-fade-in">
          <p className="text-[14.5px] font-medium">
            {dirtyCount} unsaved {dirtyCount === 1 ? "change" : "changes"}
          </p>
          <div className="flex gap-2">
            <Button variant="ghost" onClick={() => env.data && setRows(fromServer(env.data.vars))} disabled={saving}>
              Discard
            </Button>
            <Button variant="primary" busy={saving} onClick={() => void save()}>
              Save
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}

const rowTag = (r: Row | undefined) => (!r ? null : r.deleted ? "Removed" : r.isNew ? "New" : r.changed ? "Changed" : null);

function Tags({ r, buildTime }: { r: Row | undefined; buildTime: boolean }) {
  const tag = rowTag(r);
  return (
    <>
      {buildTime && r && !r.deleted && (
        <span title="Changing this needs a rebuild" className="shrink-0 rounded-full border border-line-strong px-1.5 text-[11px] text-muted">
          Build
        </span>
      )}
      {tag && <span className={cx("shrink-0 text-[12px] font-medium", r!.deleted ? "text-bad" : "text-accent-text")}>{tag}</span>}
    </>
  );
}

/** The value field of a row: masked until revealed for stored values, a plain field otherwise. */
function ValueField({ name, r, placeholder, onReveal, onChange }: { name: string; r: Row | undefined; placeholder?: string; onReveal: () => void; onChange: (v: string) => void }) {
  if (r?.deleted) return null;
  if (r && !r.revealed)
    return (
      <button
        type="button"
        onClick={onReveal}
        aria-label={`Show and edit ${name}`}
        className="flex h-8 w-full items-center rounded-control px-3 text-left font-mono text-[14px] tracking-widest text-faint hover:bg-subtle"
      >
        ••••••••••
      </button>
    );
  if (r && r.revealed && r.value === null)
    return (
      <div className="flex h-8 items-center">
        <Spinner className="text-faint" />
      </div>
    );
  return (
    <Input
      id={`env-val-${name}`}
      mono
      aria-label={`Value of ${name}`}
      spellCheck={false}
      autoComplete="off"
      className="h-8! px-2.5 text-[13px]!"
      placeholder={placeholder || undefined}
      value={r?.value ?? ""}
      onChange={(e) => onChange(e.target.value)}
    />
  );
}

/** One variable line of the example file. */
function FormRow({
  site,
  line,
  r,
  hidden,
  storagePath,
  buildTime,
  onType,
  onHide,
  onUnhide,
  onReveal,
  onDelete,
  onUndo,
}: {
  site: Site;
  line: EnvVarLine;
  r: Row | undefined;
  hidden: boolean;
  storagePath: string | null;
  buildTime: boolean;
  onType: (v: string) => void;
  onHide: () => void;
  onUnhide: () => void;
  onReveal: () => void;
  onDelete: () => void;
  onUndo: () => void;
}) {
  const empty = !r || (r.isNew && (r.value ?? "") === "");
  const supplied = line.provided && !r;
  // REDIS_URL with no value while the site's Redis is off: NextServer can run one.
  const redisOffer = line.name === "REDIS_URL" && empty && !hidden && site.type !== "static" && site.redis.state === "off";
  return (
    <div
      id={rowId(line.name)}
      className={cx(
        "group grid scroll-mt-24 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 px-4 py-0.5 sm:grid-cols-[minmax(0,2fr)_minmax(0,3fr)_minmax(5.5rem,auto)] sm:px-5",
        hidden && "opacity-50",
      )}
    >
      <div className="flex min-w-0 items-center gap-1.5">
        <span title={line.name} className={cx("truncate font-mono text-[13px] font-medium", r?.deleted && "text-faint line-through")}>
          {line.name}
        </span>
        {line.asked && empty && !supplied && <span className="shrink-0 rounded-full bg-bad-soft px-1.5 text-[11px] font-medium text-bad">App asked</span>}
        <Tags r={r} buildTime={buildTime} />
      </div>
      {supplied ? (
        <p className="col-start-2 row-start-1 flex h-8 items-center text-[12.5px] text-faint sm:col-start-auto sm:row-start-auto sm:px-3">Set by NextServer</p>
      ) : (
        <div className="col-span-2 row-start-2 min-w-0 sm:col-span-1 sm:row-start-auto">
          <ValueField name={line.name} r={r} placeholder={line.example} onReveal={onReveal} onChange={onType} />
        </div>
      )}
      {!supplied && (
      <div
        className={cx(
          "col-start-2 row-start-1 flex min-h-8 items-center justify-end gap-0.5 sm:col-start-3",
          empty && !hidden && "invisible group-focus-within:visible group-hover:visible",
        )}
      >
        {r?.deleted ? (
          <Button size="sm" variant="ghost" onClick={onUndo} icon={<Undo2 aria-hidden className="size-4" />}>
            Undo
          </Button>
        ) : empty ? (
          <>
            {!hidden &&
              (storagePath && isPathSetting(line.name, line.example) ? (
                <UseStorage onValue={onType} value={storagePathFor(storagePath, line.name, line.example)} compact />
              ) : (
                <GenerateValue onValue={onType} compact />
              ))}
            <button type="button" onClick={hidden ? onUnhide : onHide} className="rounded-control px-1.5 py-1 text-[12px] text-muted hover:bg-subtle hover:text-text">
              {hidden ? "Unhide" : "Hide"}
            </button>
          </>
        ) : (
          <>
            {!r!.isNew && (
              <Button
                size="sm"
                variant="ghost"
                onClick={onReveal}
                aria-label={r!.revealed ? `Hide the value of ${line.name}` : `Show ${line.name}`}
                icon={r!.revealed ? <EyeOff aria-hidden className="size-4" /> : <Eye aria-hidden className="size-4" />}
              />
            )}
            <Button size="sm" variant="ghost" onClick={r!.isNew ? () => onType("") : onDelete} aria-label={`Remove ${line.name}`} icon={<Trash2 aria-hidden className="size-4" />} />
          </>
        )}
      </div>
      )}
      {line.comment && (
        <p className={cx("col-span-full -mt-0.5 pb-0.5 text-[12px] leading-snug break-words text-faint sm:row-start-2", supplied ? "row-start-2" : "row-start-3")}>{line.comment}</p>
      )}
      {redisOffer && (
        <div className="col-span-full flex flex-wrap items-center gap-x-2 gap-y-1 pb-1.5 text-[12.5px] text-muted">
          <span>Or let NextServer run Redis for this site and set this for you.</span>
          <TurnOnRedis site={site} />
        </div>
      )}
    </div>
  );
}

/** A variable the example file does not list (or any variable when there is no example file). */
function EnvRowView({
  r,
  storagePath,
  onReveal,
  onChange,
  onDelete,
  onUndo,
}: {
  r: Row;
  storagePath: string | null;
  onReveal: () => void;
  onChange: (v: string) => void;
  onDelete: () => void;
  onUndo: () => void;
}) {
  const empty = r.isNew && (r.value ?? "") === "";
  return (
    <li className={cx("grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4 gap-y-2 border-t border-line px-4 py-2.5 first:border-t-0 sm:grid-cols-[minmax(0,2fr)_minmax(0,3fr)_auto] sm:gap-4 sm:px-5", r.deleted && "bg-subtle")}>
      <div className="flex min-w-0 items-center gap-2">
        <span className={cx("truncate font-mono text-[13.5px] font-medium", r.deleted && "text-faint line-through")}>{r.key}</span>
        <Tags r={r} buildTime={r.buildTime} />
      </div>
      <div className="col-span-2 row-start-2 min-w-0 empty:hidden sm:col-span-1 sm:row-start-auto">
        <ValueField name={r.key} r={r} onReveal={onReveal} onChange={onChange} />
      </div>
      <div className="col-start-2 row-start-1 flex justify-end gap-1 sm:col-start-3">
        {r.deleted ? (
          <Button size="sm" variant="ghost" onClick={onUndo} icon={<Undo2 aria-hidden className="size-4" />}>
            Undo
          </Button>
        ) : (
          <>
            {!r.isNew && (
              <Button
                size="sm"
                variant="ghost"
                onClick={onReveal}
                aria-label={r.revealed ? `Hide ${r.key}` : `Show ${r.key}`}
                icon={r.revealed ? <EyeOff aria-hidden className="size-4" /> : <Eye aria-hidden className="size-4" />}
              />
            )}
            {empty &&
              (storagePath && isPathSetting(r.key, "") ? (
                <UseStorage onValue={onChange} value={storagePathFor(storagePath, r.key, "")} />
              ) : (
                <GenerateValue onValue={onChange} />
              ))}
            <Button size="sm" variant="ghost" onClick={onDelete} aria-label={`Remove ${r.key}`} icon={<Trash2 aria-hidden className="size-4" />} />
          </>
        )}
      </div>
    </li>
  );
}

/** "Restart now" / "Rebuild now" while the site has saved changes that aren't live. */
export function PendingPrompt({ site, rebuildKeys }: { site: Site; rebuildKeys: string[] }) {
  const act = useAction();
  const [, navigate] = useLocation();
  if (!site.pending || site.state === "deploying") return null;
  if (act.error) return <Problem message={act.error.message} action="Try again" onAction={act.error.retry} />;
  if (site.pending.action === "restart") {
    return (
      <Notice
        action={
          <Button size="sm" variant="primary" busy={!!act.busy} onClick={() => void act.run("restart", async () => storeSite(await api.restart(site.name)))}>
            Restart now
          </Button>
        }
      >
        Restart the site to use the new values.
      </Notice>
    );
  }
  return (
    <Notice
      action={
        <Button
          size="sm"
          variant="primary"
          busy={!!act.busy}
          onClick={() =>
            void act.run("redeploy", async () => {
              const r = await (rebuildWith(site) === "deploy" ? api.deploy(site.name) : api.redeploy(site.name));
              storeSite(r.site);
              storeDeploy(r.deploy);
              navigate(`/deploys/${r.deploy.id}`);
            })
          }
        >
          Rebuild now
        </Button>
      }
    >
      {rebuildKeys.length === 1
        ? `${rebuildKeys[0]} is built into the site. Rebuild to use the new value.`
        : rebuildKeys.length > 1
          ? `${rebuildKeys.length} changed values are built into the site. Rebuild to use them.`
          : "Rebuild the site to use the new values."}
    </Notice>
  );
}

/** A random 32-byte value, as base64 or hex. Only fills the field; nothing is saved until Save. */
function randomValue(kind: "base64" | "hex"): string {
  const b = new Uint8Array(32);
  crypto.getRandomValues(b);
  if (kind === "hex") return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
  return btoa(String.fromCharCode(...b));
}

function GenerateValue({ onValue, compact }: { onValue: (v: string) => void; compact?: boolean }) {
  const [open, setOpen] = useState(false);
  if (!open)
    return compact ? (
      <Button size="sm" variant="ghost" className="size-7" onClick={() => setOpen(true)} aria-label="Generate a random value" title="Generate a random value" icon={<Dices aria-hidden className="size-4" />} />
    ) : (
      <Button size="sm" variant="ghost" onClick={() => setOpen(true)}>
        Generate
      </Button>
    );
  if (compact)
    return (
      <span className="flex items-center">
        <Button size="sm" variant="ghost" className="h-7 px-2 text-[12px]" title="Random 32 bytes as base64" onClick={() => (onValue(randomValue("base64")), setOpen(false))}>
          Base64
        </Button>
        <Button size="sm" variant="ghost" className="h-7 px-2 text-[12px]" title="Random 32 bytes as hex" onClick={() => (onValue(randomValue("hex")), setOpen(false))}>
          Hex
        </Button>
      </span>
    );
  return (
    <span className="flex items-center gap-1 text-[12.5px] text-muted">
      Random:
      <Button size="sm" variant="ghost" onClick={() => (onValue(randomValue("base64")), setOpen(false))}>
        Base64
      </Button>
      <Button size="sm" variant="ghost" onClick={() => (onValue(randomValue("hex")), setOpen(false))}>
        Hex
      </Button>
    </span>
  );
}
/** Fills a path inside the site's storage folder (the rows of file and folder settings). Only fills the field; nothing is saved until Save. */
function UseStorage({ value, onValue, compact }: { value: string; onValue: (v: string) => void; compact?: boolean }) {
  return compact ? (
    <Button
      size="sm"
      variant="ghost"
      className="size-7"
      onClick={() => onValue(value)}
      aria-label="Use storage folder"
      title={`Use storage folder: ${value}`}
      icon={<FolderInput aria-hidden className="size-4" />}
    />
  ) : (
    <Button size="sm" variant="ghost" title={value} onClick={() => onValue(value)}>
      Use storage folder
    </Button>
  );
}

/** The site's storage folder: its path (copyable) and size. */
function StorageLine({ path, bytes, complete }: { path: string; bytes: number; complete: boolean }) {
  const [copied, setCopied] = useState(false);
  const code = useRef<HTMLElement>(null);
  const timer = useRef<number | undefined>(undefined);
  useEffect(() => () => window.clearTimeout(timer.current), []);

  async function copy() {
    try {
      await navigator.clipboard.writeText(path);
      setCopied(true);
      window.clearTimeout(timer.current);
      timer.current = window.setTimeout(() => setCopied(false), 2000);
    } catch {
      // No clipboard access (plain http on the LAN): select it instead.
      if (!code.current) return;
      const range = document.createRange();
      range.selectNodeContents(code.current);
      window.getSelection()?.removeAllRanges();
      window.getSelection()?.addRange(range);
    }
  }

  return (
    <section aria-label="Storage folder" className="flex flex-col gap-1 border-t border-line pt-5">
      <p className="flex items-start gap-1.5 text-[13.5px] text-muted">
        <FolderOpen aria-hidden className="mt-0.5 size-4 shrink-0" />
        <span>
          Files this site keeps between deploys go here.{" "}
          <span className="text-faint">{bytes === 0 ? "It's empty." : `It holds ${complete ? "" : "at least "}${formatBytes(bytes)}.`}</span>
        </span>
      </p>
      <div className="flex min-w-0 items-center gap-1 pl-5.5">
        <code ref={code} title="Every process of the site gets this path as NEXTSERVER_STORAGE." className="min-w-0 font-mono text-[13px] break-all text-text">
          {path}
        </code>
        <Button
          size="sm"
          variant="ghost"
          className="size-7 shrink-0"
          onClick={() => void copy()}
          aria-label={copied ? "Copied" : "Copy the path"}
          title={copied ? "Copied" : "Copy the path"}
          icon={copied ? <Check aria-hidden className="size-4 text-ok" /> : <Copy aria-hidden className="size-4" />}
        />
      </div>
    </section>
  );
}

const fileLabel = (f: { file: string; folder: string | null }) => (f.folder ? `${f.folder}/${f.file}` : f.file);

/** Env files in the site's folder with settings the site does not have yet. */
function EnvFilesOffer({ site, onImported }: { site: Site; onImported: (res: EnvImportResult) => void }) {
  const [busy, setBusy] = useState<"use" | "replace" | null>(null);
  const [error, setError] = useState<{ message: string; overwrite: boolean } | null>(null);
  const [result, setResult] = useState<EnvImportResult | null>(null);

  async function run(overwrite: boolean) {
    setBusy(overwrite ? "replace" : "use");
    setError(null);
    try {
      const res = await api.importEnvFiles(site.name, overwrite);
      onImported(res);
      setResult(overwrite ? { ...res, kept: [] } : res);
      storeSite(await api.site(site.name));
    } catch (e) {
      setError({ message: errorMessage(e), overwrite });
    } finally {
      setBusy(null);
    }
  }

  if (error) return <Problem message={error.message} action="Try again" onAction={() => void run(error.overwrite)} />;
  if (result) {
    const files = [...new Set(result.imported.map((i) => fileLabel(i)))];
    return (
      <Notice
        action={
          result.kept.length > 0 ? (
            <Button size="sm" busy={busy === "replace"} onClick={() => void run(true)}>
              Replace those too
            </Button>
          ) : (
            <Button size="sm" variant="ghost" onClick={() => setResult(null)}>
              OK
            </Button>
          )
        }
      >
        {result.imported.length === 0
          ? "Nothing new to add."
          : `Added ${result.imported.length} ${result.imported.length === 1 ? "setting" : "settings"} from ${files.join(", ")}.`}
        {result.kept.length > 0 && ` Kept your own value${result.kept.length === 1 ? "" : "s"} for ${result.kept.join(", ")}.`}
      </Notice>
    );
  }
  if (site.source.kind !== "folder" || site.envFiles.length === 0) return null;
  const list = site.envFiles.map((f) => `${fileLabel(f)} (${f.names} ${f.names === 1 ? "setting" : "settings"})`).join(", ");
  return (
    <Notice
      action={
        <Button size="sm" variant="primary" busy={busy === "use"} onClick={() => void run(false)}>
          Use these for this site
        </Button>
      }
    >
      The site's folder has env files with settings this site doesn't have yet: {list}.
    </Notice>
  );
}