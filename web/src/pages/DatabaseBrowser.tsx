import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Link } from "wouter";
import {
  AlertTriangle,
  ArrowDown,
  ArrowLeft,
  ArrowUp,
  ChevronRight,
  Code2,
  Copy,
  Database,
  Download,
  Filter,
  History,
  KeyRound,
  Layers,
  Play,
  Plus,
  RefreshCw,
  ShieldAlert,
  Square,
  Table2,
  Trash2,
  Users,
  X,
} from "lucide-react";
import { api, ApiError } from "../api/client";
import type {
  ColumnFilter,
  ObjectDef,
  QueryResponse,
  RoleInfo,
  RolePasswordResult,
  RowEditRequest,
  SchemaOverview,
  StatementResult,
  TableDetails,
  TableRowsResponse,
} from "../api/pgbrowser";
import { Button, Card, Input, LoadError, Notice, Problem, Skeleton, cx } from "../components/ui";
import { Dialog } from "../components/overlay";
import { formatBytes } from "../lib/format";
import { useAction } from "../lib/useAction";

type TopTab = "browse" | "sql" | "users";
type TableSubTab = "data" | "columns" | "indexes" | "constraints" | "sql";

type SelectedObject =
  | { kind: "table"; schema: string; name: string }
  | { kind: "view" | "materialized_view" | "sequence" | "trigger"; schema: string; name: string }
  | { kind: "function" | "procedure"; schema: string; name: string; label: string }
  | { kind: "extensions" };

interface HistoryEntry {
  sql: string;
  at: string;
  durationMs: number;
  ok: boolean;
}

const HISTORY_MAX = 40;

function historyKey(server: number, db: string) {
  return `ns:sql-history:${server}:${db}`;
}

function loadHistory(server: number, db: string): HistoryEntry[] {
  try {
    const raw = localStorage.getItem(historyKey(server, db));
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    return Array.isArray(parsed) ? parsed : [];
  } catch {
    return [];
  }
}

function saveHistory(server: number, db: string, list: HistoryEntry[]) {
  try {
    localStorage.setItem(historyKey(server, db), JSON.stringify(list.slice(0, HISTORY_MAX)));
  } catch {
    // ignore storage quota errors
  }
}

/** Main Database Browser & Query Tool page: /databases/:server/:database */
export function DatabaseBrowser({ server, database }: { server: number; database: string }) {
  const [tab, setTab] = useState<TopTab>("browse");
  const [allowChanges, setAllowChanges] = useState(false);
  const [asAdmin, setAsAdmin] = useState(false);
  const [overview, setOverview] = useState<SchemaOverview | null>(null);
  const [overviewErr, setOverviewErr] = useState<string | null>(null);
  const [loadingOverview, setLoadingOverview] = useState(true);
  const [selected, setSelected] = useState<SelectedObject | null>(null);
  const [sidebarOpen, setSidebarOpen] = useState(false);
  const [sqlDraft, setSqlDraft] = useState("");

  const loadOverview = useCallback(async () => {
    setLoadingOverview(true);
    setOverviewErr(null);
    try {
      const ov = await api.dbOverview(server, database, asAdmin);
      setOverview(ov);
      setSelected((prev) => {
        if (prev) return prev;
        const firstSchema = ov.schemas[0];
        if (firstSchema?.tables[0]) return { kind: "table", schema: firstSchema.name, name: firstSchema.tables[0].name };
        return null;
      });
    } catch (e) {
      setOverviewErr(e instanceof Error ? e.message : "Couldn't open this database.");
    } finally {
      setLoadingOverview(false);
    }
  }, [server, database, asAdmin]);

  useEffect(() => {
    void loadOverview();
  }, [loadOverview]);

  const openInSql = (sql: string) => {
    setSqlDraft(sql);
    setTab("sql");
  };

  return (
    <div className="flex flex-col gap-4">
      {allowChanges && (
        <div role="status" className="-mx-4 -mt-6 mb-1 flex flex-wrap items-center justify-between gap-2 bg-bad px-4 py-2 text-sm font-medium text-white sm:-mx-6 sm:-mt-10 sm:px-6">
          <div className="flex items-center gap-2">
            <AlertTriangle aria-hidden className="size-4 shrink-0" />
            <span>Changes are allowed on this page until you close or leave it. DROP and TRUNCATE still ask first.</span>
          </div>
          <button
            type="button"
            className="rounded-control bg-white/15 px-2.5 py-1 text-xs font-semibold text-white hover:bg-white/25"
            onClick={() => setAllowChanges(false)}
          >
            Return to read-only
          </button>
        </div>
      )}

      {/* Header */}
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <Link href="/settings" className="mb-1 inline-flex items-center gap-1 text-xs font-medium text-muted hover:text-text">
            <ArrowLeft aria-hidden className="size-3.5" />
            Settings · Database
          </Link>
          <div className="flex items-center gap-2">
            <Database aria-hidden className="size-5 text-accent-text" />
            <h1 className="font-mono text-xl font-semibold tracking-tight">{database}</h1>
            <span className="rounded-pill bg-subtle px-2 py-0.5 text-xs font-medium text-muted">PostgreSQL {server}</span>
          </div>
        </div>

        {/* Safety switches */}
        <div className="flex flex-wrap items-center gap-3">
          <label className="flex cursor-pointer items-center gap-2 rounded-control border border-line bg-surface px-3 py-1.5 text-xs font-medium">
            <input
              type="checkbox"
              className="accent-bad"
              checked={allowChanges}
              onChange={(e) => setAllowChanges(e.target.checked)}
            />
            <span className={allowChanges ? "text-bad" : "text-text"}>Allow changes</span>
          </label>
          <label
            className="flex cursor-pointer items-center gap-2 rounded-control border border-line bg-surface px-3 py-1.5 text-xs font-medium"
            title="Connect as the postgres superuser instead of this database's own login."
          >
            <input type="checkbox" checked={asAdmin} onChange={(e) => setAsAdmin(e.target.checked)} />
            <span>Run as administrator</span>
          </label>
          <Button size="sm" variant="ghost" icon={<RefreshCw aria-hidden className="size-3.5" />} onClick={() => void loadOverview()}>
            Refresh
          </Button>
        </div>
      </div>

      {asAdmin && (
        <Notice>Running as administrator (the postgres superuser) instead of this database's own login.</Notice>
      )}

      {/* Mode tabs */}
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line">
        <div className="flex gap-1" role="tablist" aria-label="Database tools">
          <TabBtn active={tab === "browse"} onClick={() => setTab("browse")} icon={<Table2 aria-hidden className="size-4" />}>
            Browse
          </TabBtn>
          <TabBtn active={tab === "sql"} onClick={() => setTab("sql")} icon={<Code2 aria-hidden className="size-4" />}>
            SQL
          </TabBtn>
          <TabBtn active={tab === "users"} onClick={() => setTab("users")} icon={<Users aria-hidden className="size-4" />}>
            Users
          </TabBtn>
        </div>
        {tab === "browse" && (
          <Button size="sm" variant="ghost" className="mb-1 lg:hidden" onClick={() => setSidebarOpen((v) => !v)}>
            {sidebarOpen ? "Hide objects" : "Schema objects"}
          </Button>
        )}
      </div>

      {overviewErr && (
        <LoadError message={overviewErr} onRetry={() => void loadOverview()} />
      )}

      {/* Browse mode */}
      {tab === "browse" && !overviewErr && (
        <div className="grid gap-4 lg:grid-cols-[240px_minmax(0,1fr)]">
          <aside className={cx("rounded-card border border-line bg-surface p-3", !sidebarOpen && "hidden lg:block")}>
            {loadingOverview && !overview ? (
              <Skeleton className="h-48" />
            ) : overview ? (
              <SchemaSidebar
                overview={overview}
                selected={selected}
                onSelect={(obj) => {
                  setSelected(obj);
                  setSidebarOpen(false);
                }}
              />
            ) : null}
          </aside>

          <div className="min-w-0">
            {!selected ? (
              <Card className="p-8 text-center text-sm text-muted">
                {overview && overview.schemas.every((s) => s.tables.length === 0)
                  ? "This database has no tables yet. Open the SQL tab to create one."
                  : "Pick a table, view, function, sequence, trigger, or extension from the sidebar."}
              </Card>
            ) : selected.kind === "table" ? (
              <TableView
                key={`${selected.schema}.${selected.name}.${asAdmin}`}
                server={server}
                database={database}
                schema={selected.schema}
                table={selected.name}
                allowChanges={allowChanges}
                asAdmin={asAdmin}
                onOpenSql={openInSql}
              />
            ) : selected.kind === "extensions" ? (
              <ExtensionsView extensions={overview?.extensions ?? []} />
            ) : (
              <ObjectDefView
                key={`${selected.kind}.${selected.schema}.${selected.name}.${asAdmin}`}
                server={server}
                database={database}
                kind={selected.kind}
                schema={selected.schema}
                name={selected.name}
                label={selected.kind === "function" || selected.kind === "procedure" ? selected.label : selected.name}
                asAdmin={asAdmin}
                onOpenSql={openInSql}
              />
            )}
          </div>
        </div>
      )}

      {/* SQL mode */}
      {tab === "sql" && (
        <SqlWorkspace
          server={server}
          database={database}
          allowChanges={allowChanges}
          asAdmin={asAdmin}
          initialSql={sqlDraft}
          onSchemaMayHaveChanged={() => void loadOverview()}
        />
      )}

      {/* Users mode */}
      {tab === "users" && (
        <UsersWorkspace server={server} database={database} asAdmin={asAdmin} />
      )}
    </div>
  );
}

function TabBtn({ active, onClick, icon, children }: { active: boolean; onClick: () => void; icon: ReactNode; children: ReactNode }) {
  return (
    <button
      type="button"
      role="tab"
      aria-selected={active}
      onClick={onClick}
      className={cx(
        "-mb-px inline-flex items-center gap-1.5 border-b-2 px-3 py-2 text-sm font-medium transition-colors",
        active ? "border-accent text-text" : "border-transparent text-muted hover:text-text",
      )}
    >
      {icon}
      {children}
    </button>
  );
}

// ---- Sidebar ---------------------------------------------------------------

function SchemaSidebar({
  overview,
  selected,
  onSelect,
}: {
  overview: SchemaOverview;
  selected: SelectedObject | null;
  onSelect: (o: SelectedObject) => void;
}) {
  const [filter, setFilter] = useState("");
  const q = filter.trim().toLowerCase();
  const match = (s: string) => !q || s.toLowerCase().includes(q);
  const isSel = (k: string, sch: string, name: string) =>
    selected != null && selected.kind === k && "schema" in selected && selected.schema === sch && selected.name === name;

  return (
    <div className="flex flex-col gap-3">
      <Input
        aria-label="Filter objects"
        placeholder="Filter objects…"
        value={filter}
        onChange={(e) => setFilter(e.target.value)}
        className="h-8 text-xs"
      />
      <div className="flex max-h-[70vh] flex-col gap-3 overflow-y-auto pr-1 text-xs">
        {overview.schemas.map((s) => {
          const tables = s.tables.filter((t) => match(t.name));
          const views = s.views.filter(match);
          const mviews = s.materializedViews.filter(match);
          const funcs = s.functions.filter((f) => match(f.name));
          const seqs = s.sequences.filter(match);
          const trigs = s.triggers.filter((t) => match(t.name) || match(t.table));
          if (q && !tables.length && !views.length && !mviews.length && !funcs.length && !seqs.length && !trigs.length) {
            return null;
          }
          return (
            <details key={s.name} open>
              <summary className="flex cursor-pointer select-none items-center gap-1 font-semibold text-text">
                <Layers aria-hidden className="size-3.5 text-muted" />
                {s.name}
              </summary>
              <div className="mt-1.5 flex flex-col gap-2 pl-2">
                {tables.length > 0 && (
                  <ObjGroup title={`Tables (${tables.length})`}>
                    {tables.map((t) => (
                      <SidebarItem
                        key={t.name}
                        active={isSel("table", s.name, t.name)}
                        onClick={() => onSelect({ kind: "table", schema: s.name, name: t.name })}
                        badge={t.estimatedRows > 0 ? t.estimatedRows.toLocaleString() : undefined}
                      >
                        {t.name}
                      </SidebarItem>
                    ))}
                  </ObjGroup>
                )}
                {views.length > 0 && (
                  <ObjGroup title={`Views (${views.length})`}>
                    {views.map((v) => (
                      <SidebarItem
                        key={v}
                        active={isSel("view", s.name, v)}
                        onClick={() => onSelect({ kind: "view", schema: s.name, name: v })}
                      >
                        {v}
                      </SidebarItem>
                    ))}
                  </ObjGroup>
                )}
                {mviews.length > 0 && (
                  <ObjGroup title={`Materialized views (${mviews.length})`}>
                    {mviews.map((v) => (
                      <SidebarItem
                        key={v}
                        active={isSel("materialized_view", s.name, v)}
                        onClick={() => onSelect({ kind: "materialized_view", schema: s.name, name: v })}
                      >
                        {v}
                      </SidebarItem>
                    ))}
                  </ObjGroup>
                )}
                {funcs.length > 0 && (
                  <ObjGroup title={`Functions (${funcs.length})`}>
                    {funcs.map((f) => (
                      <SidebarItem
                        key={f.oid}
                        active={isSel(f.kind, s.name, String(f.oid))}
                        onClick={() => onSelect({ kind: f.kind, schema: s.name, name: String(f.oid), label: `${f.name}(${f.arguments})` })}
                      >
                        {f.name}({f.arguments})
                      </SidebarItem>
                    ))}
                  </ObjGroup>
                )}
                {seqs.length > 0 && (
                  <ObjGroup title={`Sequences (${seqs.length})`}>
                    {seqs.map((sq) => (
                      <SidebarItem
                        key={sq}
                        active={isSel("sequence", s.name, sq)}
                        onClick={() => onSelect({ kind: "sequence", schema: s.name, name: sq })}
                      >
                        {sq}
                      </SidebarItem>
                    ))}
                  </ObjGroup>
                )}
                {trigs.length > 0 && (
                  <ObjGroup title={`Triggers (${trigs.length})`}>
                    {trigs.map((tg) => (
                      <SidebarItem
                        key={`${tg.table}.${tg.name}`}
                        active={isSel("trigger", s.name, `${tg.table}.${tg.name}`)}
                        onClick={() => onSelect({ kind: "trigger", schema: s.name, name: `${tg.table}.${tg.name}` })}
                      >
                        {tg.name} <span className="text-faint">on {tg.table}</span>
                      </SidebarItem>
                    ))}
                  </ObjGroup>
                )}
              </div>
            </details>
          );
        })}

        <div className="border-t border-line pt-2">
          <SidebarItem
            active={selected?.kind === "extensions"}
            onClick={() => onSelect({ kind: "extensions" })}
            badge={String(overview.extensions.length)}
          >
            Extensions
          </SidebarItem>
        </div>
      </div>
    </div>
  );
}

function ObjGroup({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div>
      <p className="mb-0.5 text-[11px] font-medium uppercase tracking-wide text-faint">{title}</p>
      <ul className="flex flex-col gap-0.5">{children}</ul>
    </div>
  );
}

function SidebarItem({
  active,
  onClick,
  badge,
  children,
}: {
  active: boolean;
  onClick: () => void;
  badge?: string;
  children: ReactNode;
}) {
  return (
    <li>
      <button
        type="button"
        onClick={onClick}
        className={cx(
          "flex w-full items-center justify-between gap-2 rounded-control px-2 py-1 text-left font-mono text-xs transition-colors",
          active ? "bg-accent/15 font-semibold text-accent-text" : "text-text hover:bg-subtle",
        )}
      >
        <span className="truncate">{children}</span>
        {badge && <span className="shrink-0 font-sans text-[11px] text-faint">{badge}</span>}
      </button>
    </li>
  );
}

// ---- Table view (Data, Columns, Indexes, Constraints, SQL) -----------------

function TableView({
  server,
  database,
  schema,
  table,
  allowChanges,
  asAdmin,
  onOpenSql,
}: {
  server: number;
  database: string;
  schema: string;
  table: string;
  allowChanges: boolean;
  asAdmin: boolean;
  onOpenSql: (sql: string) => void;
}) {
  const [subTab, setSubTab] = useState<TableSubTab>("data");
  const [details, setDetails] = useState<TableDetails | null>(null);
  const [rowsData, setRowsData] = useState<TableRowsResponse | null>(null);
  const [page, setPage] = useState(1);
  const [sortCol, setSortCol] = useState("");
  const [sortDir, setSortDir] = useState<"asc" | "desc">("asc");
  const [filters, setFilters] = useState<ColumnFilter[]>([]);
  const [showFilterBar, setShowFilterBar] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);

  // Row selection & editing
  const [selectedRows, setSelectedRows] = useState<Set<number>>(new Set());
  const [editingCell, setEditingCell] = useState<{ rowIdx: number; col: string; value: string; isNull: boolean } | null>(null);
  const [addingRow, setAddingRow] = useState(false);
  const [pendingEdit, setPendingEdit] = useState<{ req: RowEditRequest; previewSql: string } | null>(null);
  const act = useAction();

  const loadDetails = useCallback(async () => {
    const d = await api.dbTableDetails(server, database, schema, table, asAdmin);
    setDetails(d);
    return d;
  }, [server, database, schema, table, asAdmin]);

  const loadRows = useCallback(async () => {
    setLoading(true);
    setErr(null);
    setSelectedRows(new Set());
    try {
      const r = await api.dbTableRows(
        server,
        database,
        schema,
        table,
        { page, pageSize: 100, sortCol: sortCol || undefined, sortDir, filters },
        asAdmin,
      );
      setRowsData(r);
    } catch (e) {
      setErr(e instanceof Error ? e.message : "Couldn't load rows.");
    } finally {
      setLoading(false);
    }
  }, [server, database, schema, table, page, sortCol, sortDir, filters, asAdmin]);

  useEffect(() => {
    void loadDetails().catch((e) => setErr(e instanceof Error ? e.message : "Couldn't load table."));
  }, [loadDetails]);

  useEffect(() => {
    void loadRows();
  }, [loadRows]);

  const hasPK = (details?.primaryKey.length ?? 0) > 0;
  const canEdit = allowChanges && hasPK;

  const rowKey = (row: unknown[]): Record<string, unknown> => {
    const cols = rowsData?.columns ?? [];
    const key: Record<string, unknown> = {};
    for (const pk of details?.primaryKey ?? []) {
      const idx = cols.findIndex((c) => c.name === pk);
      if (idx >= 0) key[pk] = row[idx];
    }
    return key;
  };

  const requestPreview = async (req: RowEditRequest) => {
    await act.run("preview", async () => {
      const prev = await api.dbPreviewRowEdit(server, database, schema, table, req, asAdmin);
      setPendingEdit({ req, previewSql: prev.sql });
    });
  };

  const confirmPendingEdit = async () => {
    if (!pendingEdit) return;
    await act.run("apply", async () => {
      await api.dbApplyRowEdit(server, database, schema, table, { ...pendingEdit.req, allowChanges: true }, asAdmin);
      setPendingEdit(null);
      setEditingCell(null);
      setAddingRow(false);
      await loadRows();
    });
  };

  const toggleSort = (col: string) => {
    if (sortCol === col) {
      setSortDir((d) => (d === "asc" ? "desc" : "asc"));
    } else {
      setSortCol(col);
      setSortDir("asc");
    }
    setPage(1);
  };

  const totalLabel = rowsData?.totalRows != null
    ? `${rowsData.totalExact ? "" : "~"}${rowsData.totalRows.toLocaleString()} rows`
    : null;

  return (
    <Card className="overflow-hidden">
      {/* Table header */}
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-3">
        <div className="flex flex-wrap items-baseline gap-2">
          <h2 className="font-mono text-sm font-semibold">
            {schema}.{table}
          </h2>
          {totalLabel && <span className="text-xs text-muted">{totalLabel}</span>}
          {details && details.sizeBytes > 0 && <span className="text-xs text-faint">{formatBytes(details.sizeBytes)}</span>}
        </div>
        <div className="flex flex-wrap items-center gap-1.5">
          {subTab === "data" && (
            <>
              <Button size="sm" variant="ghost" icon={<Filter aria-hidden className="size-3.5" />} onClick={() => setShowFilterBar((v) => !v)}>
                Filter{filters.length > 0 ? ` (${filters.length})` : ""}
              </Button>
              {canEdit && (
                <Button size="sm" variant="secondary" icon={<Plus aria-hidden className="size-3.5" />} onClick={() => setAddingRow(true)}>
                  Add row
                </Button>
              )}
              {canEdit && selectedRows.size > 0 && (
                <Button
                  size="sm"
                  variant="danger"
                  icon={<Trash2 aria-hidden className="size-3.5" />}
                  onClick={() => {
                    const keys = Array.from(selectedRows).map((i) => rowKey(rowsData!.rows[i]!));
                    void requestPreview({ op: "delete", keys });
                  }}
                >
                  Delete ({selectedRows.size})
                </Button>
              )}
            </>
          )}
          <Button
            size="sm"
            variant="ghost"
            onClick={() => onOpenSql(`SELECT * FROM "${schema}"."${table}" LIMIT 100;`)}
          >
            Query in SQL
          </Button>
        </div>
      </div>

      {/* Sub-tabs */}
      <div className="flex gap-1 overflow-x-auto border-b border-line px-4 text-xs">
        {(["data", "columns", "indexes", "constraints", "sql"] as TableSubTab[]).map((t) => (
          <button
            key={t}
            type="button"
            onClick={() => setSubTab(t)}
            className={cx(
              "-mb-px border-b-2 px-3 py-2 font-medium capitalize",
              subTab === t ? "border-accent text-text" : "border-transparent text-muted hover:text-text",
            )}
          >
            {t === "sql" ? "SQL" : t}
          </button>
        ))}
      </div>

      {err && <div className="p-4"><Problem message={err} /></div>}
      {act.error && <div className="p-4"><Problem message={act.error.message} /></div>}

      {/* Data tab */}
      {subTab === "data" && (
        <div>
          {showFilterBar && details && (
            <FilterBar
              columns={details.columns.map((c) => c.name)}
              filters={filters}
              onChange={(next) => {
                setFilters(next);
                setPage(1);
              }}
            />
          )}
          {allowChanges && !hasPK && (
            <div className="border-b border-line bg-subtle/50 px-4 py-2 text-xs text-muted">
              This table has no primary key, so rows can't be edited in the grid. Use the SQL tab instead.
            </div>
          )}
          {loading && !rowsData ? (
            <div className="p-4"><Skeleton className="h-48" /></div>
          ) : rowsData ? (
            <>
              <div className="overflow-x-auto">
                <table className="w-full border-collapse text-left font-mono text-xs">
                  <thead>
                    <tr className="border-b border-line bg-subtle/60 text-muted">
                      {canEdit && (
                        <th className="w-8 px-2 py-2">
                          <input
                            type="checkbox"
                            aria-label="Select all rows on page"
                            checked={rowsData.rows.length > 0 && selectedRows.size === rowsData.rows.length}
                            onChange={(e) => {
                              if (e.target.checked) setSelectedRows(new Set(rowsData.rows.map((_, i) => i)));
                              else setSelectedRows(new Set());
                            }}
                          />
                        </th>
                      )}
                      {rowsData.columns.map((col) => (
                        <th key={col.name} className="whitespace-nowrap px-3 py-2 font-semibold">
                          <button
                            type="button"
                            className="inline-flex items-center gap-1 hover:text-text"
                            onClick={() => toggleSort(col.name)}
                          >
                            {col.name}
                            {details?.primaryKey.includes(col.name) && <span className="text-[10px] text-accent-text">PK</span>}
                            {sortCol === col.name && (sortDir === "asc" ? <ArrowUp className="size-3" /> : <ArrowDown className="size-3" />)}
                          </button>
                        </th>
                      ))}
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-line">
                    {rowsData.rows.length === 0 ? (
                      <tr>
                        <td colSpan={rowsData.columns.length + (canEdit ? 1 : 0)} className="px-4 py-8 text-center font-sans text-muted">
                          No rows match.
                        </td>
                      </tr>
                    ) : (
                      rowsData.rows.map((row, ri) => (
                        <tr key={ri} className={cx("hover:bg-subtle/40", selectedRows.has(ri) && "bg-accent/5")}>
                          {canEdit && (
                            <td className="px-2 py-1.5">
                              <input
                                type="checkbox"
                                aria-label={`Select row ${ri + 1}`}
                                checked={selectedRows.has(ri)}
                                onChange={(e) => {
                                  const next = new Set(selectedRows);
                                  if (e.target.checked) next.add(ri);
                                  else next.delete(ri);
                                  setSelectedRows(next);
                                }}
                              />
                            </td>
                          )}
                          {row.map((val, ci) => {
                            const col = rowsData.columns[ci]!;
                            return (
                              <td
                                key={col.name}
                                className={cx(
                                  "max-w-[320px] truncate px-3 py-1.5",
                                  canEdit && "cursor-pointer hover:bg-accent/10",
                                  val === null && "italic text-faint",
                                )}
                                title={val === null ? "NULL" : String(val)}
                                onDoubleClick={() => {
                                  if (!canEdit) return;
                                  setEditingCell({
                                    rowIdx: ri,
                                    col: col.name,
                                    value: val === null ? "" : String(val),
                                    isNull: val === null,
                                  });
                                }}
                              >
                                {val === null ? "NULL" : String(val)}
                              </td>
                            );
                          })}
                        </tr>
                      ))
                    )}
                  </tbody>
                </table>
              </div>
              <div className="flex items-center justify-between border-t border-line px-4 py-2.5 text-xs text-muted">
                <span>
                  Page {rowsData.page} · {rowsData.rows.length} rows shown
                  {canEdit && " · Double-click any cell to edit"}
                </span>
                <div className="flex items-center gap-2">
                  <Button size="sm" variant="ghost" disabled={page <= 1} onClick={() => setPage((p) => Math.max(1, p - 1))}>
                    Previous
                  </Button>
                  <Button size="sm" variant="ghost" disabled={!rowsData.hasMore} onClick={() => setPage((p) => p + 1)}>
                    Next
                  </Button>
                </div>
              </div>
            </>
          ) : null}
        </div>
      )}

      {/* Columns tab */}
      {subTab === "columns" && details && (
        <div className="overflow-x-auto">
          <table className="w-full border-collapse text-left text-xs">
            <thead>
              <tr className="border-b border-line bg-subtle/60 text-muted">
                <th className="px-4 py-2">Column</th>
                <th className="px-4 py-2">Type</th>
                <th className="px-4 py-2">Nullable</th>
                <th className="px-4 py-2">Default</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-line font-mono">
              {details.columns.map((c) => (
                <tr key={c.name}>
                  <td className="px-4 py-2 font-medium">
                    {c.name}
                    {c.isPrimaryKey && <span className="ml-1.5 rounded bg-accent/15 px-1 py-0.5 font-sans text-[10px] text-accent-text">PK</span>}
                  </td>
                  <td className="px-4 py-2 text-muted">{c.type}</td>
                  <td className="px-4 py-2 font-sans">{c.nullable ? "Yes" : "No"}</td>
                  <td className="px-4 py-2 text-muted">{c.default ?? "—"}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {/* Indexes tab */}
      {subTab === "indexes" && details && (
        <ul className="divide-y divide-line p-4 text-xs">
          {details.indexes.length === 0 && <li className="text-muted">No indexes.</li>}
          {details.indexes.map((idx) => (
            <li key={idx.name} className="py-2.5 first:pt-0 last:pb-0">
              <div className="flex items-center gap-2 font-mono font-medium">
                <span>{idx.name}</span>
                {idx.primary && <span className="rounded bg-accent/15 px-1.5 py-0.5 font-sans text-[10px] text-accent-text">Primary</span>}
                {idx.unique && !idx.primary && <span className="rounded bg-subtle px-1.5 py-0.5 font-sans text-[10px] text-muted">Unique</span>}
              </div>
              <pre className="mt-1 overflow-x-auto font-mono text-[11.5px] text-muted">{idx.definition}</pre>
            </li>
          ))}
        </ul>
      )}

      {/* Constraints tab */}
      {subTab === "constraints" && details && (
        <ul className="divide-y divide-line p-4 text-xs">
          {details.constraints.length === 0 && <li className="text-muted">No constraints.</li>}
          {details.constraints.map((c) => (
            <li key={c.name} className="py-2.5 first:pt-0 last:pb-0">
              <div className="flex items-center gap-2 font-mono font-medium">
                <span>{c.name}</span>
                <span className="rounded bg-subtle px-1.5 py-0.5 font-sans text-[10px] capitalize text-muted">{c.type}</span>
              </div>
              <pre className="mt-1 overflow-x-auto font-mono text-[11.5px] text-muted">{c.definition}</pre>
            </li>
          ))}
        </ul>
      )}

      {/* SQL definition tab */}
      {subTab === "sql" && details && (
        <div className="p-4">
          <pre className="overflow-x-auto rounded-control bg-subtle p-3 font-mono text-xs">{details.sql}</pre>
        </div>
      )}

      {/* Edit cell dialog */}
      {editingCell && rowsData && (
        <Dialog open title={`Edit ${editingCell.col}`} onClose={() => setEditingCell(null)} footer={null}>
          <div className="flex flex-col gap-3">
            <label className="flex items-center gap-2 text-xs">
              <input
                type="checkbox"
                checked={editingCell.isNull}
                onChange={(e) => setEditingCell({ ...editingCell, isNull: e.target.checked })}
              />
              Set to NULL
            </label>
            {!editingCell.isNull && (
              <textarea
                rows={4}
                className="w-full rounded-control border border-line-strong bg-surface p-2 font-mono text-xs"
                value={editingCell.value}
                onChange={(e) => setEditingCell({ ...editingCell, value: e.target.value })}
              />
            )}
            <div className="flex justify-end gap-2">
              <Button variant="ghost" onClick={() => setEditingCell(null)}>Cancel</Button>
              <Button
                variant="primary"
                busy={act.busy === "preview"}
                onClick={() => {
                  const row = rowsData.rows[editingCell.rowIdx]!;
                  void requestPreview({
                    op: "update",
                    key: rowKey(row),
                    values: { [editingCell.col]: editingCell.isNull ? null : editingCell.value },
                  });
                }}
              >
                Review SQL
              </Button>
            </div>
          </div>
        </Dialog>
      )}

      {/* Add row dialog */}
      {addingRow && details && (
        <AddRowDialog
          columns={details.columns}
          busy={act.busy === "preview"}
          onClose={() => setAddingRow(false)}
          onSubmit={(values) => void requestPreview({ op: "insert", values })}
        />
      )}

      {/* Review SQL before running */}
      {pendingEdit && (
        <Dialog open title="Review SQL before running" onClose={() => setPendingEdit(null)} footer={null}>
          <div className="flex flex-col gap-3">
            <p className="text-sm text-muted">NextServer will run this SQL:</p>
            <pre className="max-h-60 overflow-auto whitespace-pre-wrap rounded-control border border-line bg-subtle p-3 font-mono text-xs">
              {pendingEdit.previewSql}
            </pre>
            {act.error && <Problem message={act.error.message} />}
            <div className="flex justify-end gap-2">
              <Button variant="ghost" onClick={() => setPendingEdit(null)} disabled={act.busy === "apply"}>Cancel</Button>
              <Button variant="primary" busy={act.busy === "apply"} onClick={() => void confirmPendingEdit()}>
                Run SQL
              </Button>
            </div>
          </div>
        </Dialog>
      )}
    </Card>
  );
}

function FilterBar({
  columns,
  filters,
  onChange,
}: {
  columns: string[];
  filters: ColumnFilter[];
  onChange: (next: ColumnFilter[]) => void;
}) {
  const [col, setCol] = useState(columns[0] ?? "");
  const [op, setOp] = useState<ColumnFilter["op"]>("contains");
  const [val, setVal] = useState("");
  const needsValue = op !== "is_null" && op !== "not_null";

  return (
    <div className="flex flex-col gap-2 border-b border-line bg-subtle/40 px-4 py-2.5 text-xs">
      <form
        className="flex flex-wrap items-center gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          if (!col || (needsValue && !val)) return;
          onChange([...filters, { column: col, op, value: needsValue ? val : "" }]);
          setVal("");
        }}
      >
        <select className="h-8 rounded-control border border-line-strong bg-surface px-2" value={col} onChange={(e) => setCol(e.target.value)}>
          {columns.map((c) => <option key={c} value={c}>{c}</option>)}
        </select>
        <select className="h-8 rounded-control border border-line-strong bg-surface px-2" value={op} onChange={(e) => setOp(e.target.value as ColumnFilter["op"])}>
          <option value="contains">contains</option>
          <option value="eq">=</option>
          <option value="neq">!=</option>
          <option value="gt">&gt;</option>
          <option value="lt">&lt;</option>
          <option value="is_null">is NULL</option>
          <option value="not_null">is not NULL</option>
        </select>
        {needsValue && (
          <Input className="h-8 w-44 text-xs" placeholder="Value…" value={val} onChange={(e) => setVal(e.target.value)} />
        )}
        <Button size="sm" type="submit" variant="secondary">Add filter</Button>
      </form>
      {filters.length > 0 && (
        <div className="flex flex-wrap gap-1.5">
          {filters.map((f, i) => (
            <span key={i} className="inline-flex items-center gap-1 rounded-pill border border-line bg-surface px-2 py-0.5 font-mono">
              {f.column} {f.op} {f.value}
              <button type="button" aria-label="Remove filter" onClick={() => onChange(filters.filter((_, j) => j !== i))}>
                <X className="size-3" />
              </button>
            </span>
          ))}
        </div>
      )}
    </div>
  );
}

function AddRowDialog({
  columns,
  busy,
  onClose,
  onSubmit,
}: {
  columns: TableDetails["columns"];
  busy: boolean;
  onClose: () => void;
  onSubmit: (values: Record<string, unknown>) => void;
}) {
  const [vals, setVals] = useState<Record<string, string>>({});
  return (
    <Dialog open title="Add row" onClose={onClose} footer={null}>
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          const out: Record<string, unknown> = {};
          for (const c of columns) {
            const v = vals[c.name];
            if (v !== undefined && v !== "") out[c.name] = v;
          }
          onSubmit(out);
        }}
      >
        <div className="flex max-h-80 flex-col gap-2.5 overflow-y-auto pr-1">
          {columns.map((c) => (
            <label key={c.name} className="flex flex-col gap-1 text-xs">
              <span className="font-mono font-medium">
                {c.name} <span className="font-normal text-muted">({c.type}{c.default ? `, default ${c.default}` : ""})</span>
              </span>
              <Input
                mono
                placeholder={c.default ? "Leave blank for default" : c.nullable ? "Leave blank for NULL" : "Required"}
                value={vals[c.name] ?? ""}
                onChange={(e) => setVals({ ...vals, [c.name]: e.target.value })}
              />
            </label>
          ))}
        </div>
        <div className="flex justify-end gap-2">
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          <Button type="submit" variant="primary" busy={busy}>Review SQL</Button>
        </div>
      </form>
    </Dialog>
  );
}

// ---- Other object definitions & extensions ---------------------------------

function ObjectDefView({
  server,
  database,
  kind,
  schema,
  name,
  label,
  asAdmin,
  onOpenSql,
}: {
  server: number;
  database: string;
  kind: string;
  schema: string;
  name: string;
  label: string;
  asAdmin: boolean;
  onOpenSql: (sql: string) => void;
}) {
  const [def, setDef] = useState<ObjectDef | null>(null);
  const [err, setErr] = useState<string | null>(null);
  useEffect(() => {
    setDef(null);
    setErr(null);
    api.dbObjectDef(server, database, kind, schema, name, asAdmin).then(setDef, (e) => setErr(e instanceof Error ? e.message : "Couldn't load definition."));
  }, [server, database, kind, schema, name, asAdmin]);

  return (
    <Card className="p-4">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <div>
          <span className="text-xs uppercase tracking-wide text-faint">{kind.replace("_", " ")}</span>
          <h2 className="font-mono text-sm font-semibold">{schema}.{label}</h2>
        </div>
        {def && (
          <div className="flex gap-1.5">
            <Button size="sm" variant="ghost" icon={<Copy className="size-3.5" />} onClick={() => void navigator.clipboard.writeText(def.definition)}>
              Copy
            </Button>
            <Button size="sm" variant="secondary" onClick={() => onOpenSql(def.definition)}>
              Open in SQL
            </Button>
          </div>
        )}
      </div>
      {err ? <Problem message={err} /> : !def ? <Skeleton className="h-32" /> : (
        <pre className="overflow-x-auto whitespace-pre-wrap rounded-control bg-subtle p-3 font-mono text-xs">{def.definition}</pre>
      )}
    </Card>
  );
}

function ExtensionsView({ extensions }: { extensions: SchemaOverview["extensions"] }) {
  return (
    <Card className="overflow-hidden">
      <div className="border-b border-line px-4 py-3">
        <h2 className="text-sm font-semibold">Installed extensions ({extensions.length})</h2>
      </div>
      <div className="overflow-x-auto">
        <table className="w-full border-collapse text-left text-xs">
          <thead>
            <tr className="border-b border-line bg-subtle/60 text-muted">
              <th className="px-4 py-2">Extension</th>
              <th className="px-4 py-2">Version</th>
              <th className="px-4 py-2">Schema</th>
              <th className="px-4 py-2">Description</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line">
            {extensions.map((ex) => (
              <tr key={ex.name}>
                <td className="px-4 py-2 font-mono font-medium">{ex.name}</td>
                <td className="px-4 py-2 font-mono text-muted">{ex.version}</td>
                <td className="px-4 py-2 font-mono text-muted">{ex.schema}</td>
                <td className="px-4 py-2 text-muted">{ex.comment || "—"}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </Card>
  );
}

// ---- SQL Workspace ---------------------------------------------------------

const SQL_KEYWORDS = /\b(SELECT|FROM|WHERE|JOIN|LEFT|RIGHT|INNER|OUTER|FULL|CROSS|ON|GROUP|BY|HAVING|ORDER|ASC|DESC|LIMIT|OFFSET|INSERT|INTO|VALUES|UPDATE|SET|DELETE|CREATE|ALTER|DROP|TRUNCATE|TABLE|VIEW|MATERIALIZED|INDEX|SCHEMA|DATABASE|EXTENSION|FUNCTION|PROCEDURE|TRIGGER|SEQUENCE|ROLE|USER|GRANT|REVOKE|BEGIN|COMMIT|ROLLBACK|TRANSACTION|AS|AND|OR|NOT|NULL|IS|IN|EXISTS|LIKE|ILIKE|CASE|WHEN|THEN|ELSE|END|DISTINCT|UNION|ALL|WITH|RETURNING|PRIMARY|KEY|FOREIGN|REFERENCES|UNIQUE|CHECK|DEFAULT|CASCADE|RESTRICT|TRUE|FALSE)\b/gi;

function highlightSql(src: string): ReactNode[] {
  const parts: ReactNode[] = [];
  const tokenRe = /(--[^\n]*|\/\*[\s\S]*?\*\/|'(?:''|[^'])*'|\b\d+(?:\.\d+)?\b)/g;
  let last = 0;
  let m: RegExpExecArray | null;
  let k = 0;
  while ((m = tokenRe.exec(src)) !== null) {
    if (m.index > last) {
      parts.push(...highlightKeywords(src.slice(last, m.index), () => k++));
    }
    const tok = m[0];
    if (tok.startsWith("--") || tok.startsWith("/*")) {
      parts.push(<span key={k++} className="text-faint italic">{tok}</span>);
    } else if (tok.startsWith("'")) {
      parts.push(<span key={k++} className="text-ok">{tok}</span>);
    } else {
      parts.push(<span key={k++} className="text-accent-text">{tok}</span>);
    }
    last = m.index + tok.length;
  }
  if (last < src.length) {
    parts.push(...highlightKeywords(src.slice(last), () => k++));
  }
  return parts;
}

function highlightKeywords(chunk: string, nextKey: () => number): ReactNode[] {
  const out: ReactNode[] = [];
  let last = 0;
  SQL_KEYWORDS.lastIndex = 0;
  let m: RegExpExecArray | null;
  while ((m = SQL_KEYWORDS.exec(chunk)) !== null) {
    if (m.index > last) out.push(chunk.slice(last, m.index));
    out.push(<span key={nextKey()} className="font-semibold text-accent-text">{m[0]}</span>);
    last = m.index + m[0].length;
  }
  if (last < chunk.length) out.push(chunk.slice(last));
  return out;
}

/** Extracts the semicolon-delimited statement containing caretPos, or full text. */
function statementAtCursor(text: string, selStart: number, selEnd: number): string {
  if (selEnd > selStart) return text.slice(selStart, selEnd).trim();
  // Find surrounding semicolons (simple boundary scan)
  let start = 0;
  let end = text.length;
  for (let i = selStart - 1; i >= 0; i--) {
    if (text[i] === ";") {
      start = i + 1;
      break;
    }
  }
  for (let i = selStart; i < text.length; i++) {
    if (text[i] === ";") {
      end = i + 1;
      break;
    }
  }
  const slice = text.slice(start, end).trim();
  return slice || text.trim();
}

function SqlWorkspace({
  server,
  database,
  allowChanges,
  asAdmin,
  initialSql,
  onSchemaMayHaveChanged,
}: {
  server: number;
  database: string;
  allowChanges: boolean;
  asAdmin: boolean;
  initialSql: string;
  onSchemaMayHaveChanged: () => void;
}) {
  const [sql, setSql] = useState(initialSql || "SELECT current_database(), current_user, version();");
  const [limit, setLimit] = useState(1000);
  const [timeoutSec, setTimeoutSec] = useState(60);
  const [running, setRunning] = useState(false);
  const [resp, setResp] = useState<QueryResponse | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [confirmDestructive, setConfirmDestructive] = useState<{ sql: string; message: string } | null>(null);
  const [history, setHistory] = useState<HistoryEntry[]>(() => loadHistory(server, database));
  const [showHistory, setShowHistory] = useState(false);
  const abortRef = useRef<AbortController | null>(null);
  const taRef = useRef<HTMLTextAreaElement | null>(null);

  useEffect(() => {
    if (initialSql) setSql(initialSql);
  }, [initialSql]);

  const execute = async (toRun: string, confirmed = false) => {
    const trimmed = toRun.trim();
    if (!trimmed) return;
    abortRef.current?.abort();
    const ctrl = new AbortController();
    abortRef.current = ctrl;
    setRunning(true);
    setErr(null);
    try {
      const r = await api.dbExecuteQuery(
        server,
        database,
        { sql: trimmed, allowChanges, confirmDestructive: confirmed, limit, timeoutSec },
        asAdmin,
        ctrl.signal,
      );
      setResp(r);
      const ok = r.results.every((x) => !x.error);
      const nextHist = [{ sql: trimmed, at: new Date().toISOString(), durationMs: r.durationMs, ok }, ...history.filter((h) => h.sql !== trimmed)].slice(0, HISTORY_MAX);
      setHistory(nextHist);
      saveHistory(server, database, nextHist);
      if (allowChanges && ok) onSchemaMayHaveChanged();
    } catch (e) {
      if (e instanceof ApiError && e.code === "confirm_destructive") {
        setConfirmDestructive({ sql: trimmed, message: e.message });
      } else {
        setErr(e instanceof Error ? e.message : "Query failed.");
      }
    } finally {
      setRunning(false);
      abortRef.current = null;
    }
  };

  const runCurrent = () => {
    const el = taRef.current;
    if (el) {
      void execute(statementAtCursor(sql, el.selectionStart, el.selectionEnd));
    } else {
      void execute(sql);
    }
  };

  const highlighted = useMemo(() => highlightSql(sql + "\n"), [sql]);

  return (
    <div className="flex flex-col gap-4">
      <Card className="overflow-hidden">
        {/* Toolbar */}
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line bg-subtle/40 px-4 py-2.5">
          <div className="flex flex-wrap items-center gap-2">
            {!running ? (
              <Button size="sm" variant="primary" icon={<Play aria-hidden className="size-3.5" />} onClick={runCurrent}>
                Run (Ctrl+Enter)
              </Button>
            ) : (
              <Button size="sm" variant="danger" icon={<Square aria-hidden className="size-3.5" />} onClick={() => abortRef.current?.abort()}>
                Stop
              </Button>
            )}
            <Button size="sm" variant="secondary" disabled={running} onClick={() => void execute(sql)}>
              Run all
            </Button>
            <Button size="sm" variant="ghost" icon={<History aria-hidden className="size-3.5" />} onClick={() => setShowHistory((v) => !v)}>
              History ({history.length})
            </Button>
          </div>
          <div className="flex flex-wrap items-center gap-3 text-xs text-muted">
            <label className="flex items-center gap-1.5">
              <span>Row limit</span>
              <input
                type="number"
                min={1}
                max={10000}
                className="h-7 w-20 rounded-control border border-line-strong bg-surface px-2 font-mono text-text"
                value={limit}
                onChange={(e) => setLimit(Number(e.target.value) || 1000)}
              />
            </label>
            <label className="flex items-center gap-1.5">
              <span>Timeout (s)</span>
              <input
                type="number"
                min={1}
                max={600}
                className="h-7 w-16 rounded-control border border-line-strong bg-surface px-2 font-mono text-text"
                value={timeoutSec}
                onChange={(e) => setTimeoutSec(Number(e.target.value) || 60)}
              />
            </label>
          </div>
        </div>

        {/* Highlighted SQL editor */}
        <div className="relative min-h-[180px] bg-surface font-mono text-[13px] leading-6">
          <pre
            aria-hidden
            className="pointer-events-none m-0 min-h-[180px] whitespace-pre-wrap break-words p-4 text-text"
          >
            {highlighted}
          </pre>
          <textarea
            ref={taRef}
            aria-label="SQL query"
            spellCheck={false}
            value={sql}
            onChange={(e) => setSql(e.target.value)}
            onKeyDown={(e) => {
              if ((e.ctrlKey || e.metaKey) && e.key === "Enter") {
                e.preventDefault();
                runCurrent();
              }
            }}
            className="absolute inset-0 h-full w-full resize-y bg-transparent p-4 font-mono text-[13px] leading-6 text-transparent caret-text outline-none selection:bg-accent/25"
          />
        </div>
      </Card>

      {showHistory && (
        <Card className="p-3">
          <div className="mb-2 flex items-center justify-between">
            <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">Query history (saved in this browser)</h3>
            {history.length > 0 && (
              <button
                type="button"
                className="text-xs text-muted hover:text-text"
                onClick={() => {
                  setHistory([]);
                  saveHistory(server, database, []);
                }}
              >
                Clear
              </button>
            )}
          </div>
          {history.length === 0 ? (
            <p className="text-xs text-muted">No queries run yet.</p>
          ) : (
            <ul className="flex max-h-56 flex-col divide-y divide-line overflow-y-auto text-xs">
              {history.map((h, i) => (
                <li key={i} className="flex items-start justify-between gap-2 py-2">
                  <button
                    type="button"
                    className="min-w-0 flex-1 truncate text-left font-mono hover:text-accent-text"
                    onClick={() => setSql(h.sql)}
                  >
                    {h.sql}
                  </button>
                  <span className="shrink-0 text-[11px] text-faint">{h.durationMs} ms</span>
                </li>
              ))}
            </ul>
          )}
        </Card>
      )}

      {err && <Problem message={err} />}

      {resp && resp.results.map((r, idx) => (
        <StatementResultCard key={idx} result={r} index={idx} total={resp.results.length} />
      ))}

      {confirmDestructive && (
        <Dialog open title="Confirm destructive statement" onClose={() => setConfirmDestructive(null)} footer={null}>
          <div className="flex flex-col gap-3">
            <div className="flex items-start gap-2 rounded-control border border-bad-line bg-bad-soft p-3 text-sm text-bad">
              <ShieldAlert className="mt-0.5 size-4 shrink-0" />
              <p>{confirmDestructive.message}</p>
            </div>
            <pre className="max-h-48 overflow-auto whitespace-pre-wrap rounded-control bg-subtle p-3 font-mono text-xs">{confirmDestructive.sql}</pre>
            <div className="flex justify-end gap-2">
              <Button variant="ghost" onClick={() => setConfirmDestructive(null)}>Cancel</Button>
              <Button
                variant="danger"
                onClick={() => {
                  const s = confirmDestructive.sql;
                  setConfirmDestructive(null);
                  void execute(s, true);
                }}
              >
                Run anyway
              </Button>
            </div>
          </div>
        </Dialog>
      )}
    </div>
  );
}

function StatementResultCard({ result, index, total }: { result: StatementResult; index: number; total: number }) {
  const exportCsv = () => {
    const esc = (v: unknown) => {
      if (v === null || v === undefined) return "";
      const s = String(v);
      return /[",\r\n]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
    };
    const header = result.columns.map((c) => esc(c.name)).join(",");
    const body = result.rows.map((row) => row.map(esc).join(",")).join("\r\n");
    const blob = new Blob([header + "\r\n" + body], { type: "text/csv;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `query-result-${index + 1}.csv`;
    a.click();
    window.setTimeout(() => URL.revokeObjectURL(url), 5000);
  };

  return (
    <Card className="overflow-hidden">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line bg-subtle/40 px-4 py-2 text-xs">
        <div className="flex flex-wrap items-center gap-2 text-muted">
          {total > 1 && <span className="font-semibold text-text">Result {index + 1}</span>}
          {result.commandTag && <span className="font-mono">{result.commandTag}</span>}
          <span>{result.columns.length > 0 ? `${result.rows.length} rows` : `${result.rowsAffected} affected`}</span>
          <span>{result.durationMs} ms</span>
          {result.truncated && <span className="rounded-pill bg-warn-soft px-2 py-0.5 font-medium text-warn">Truncated at row limit</span>}
        </div>
        {result.columns.length > 0 && (
          <Button size="sm" variant="ghost" icon={<Download className="size-3.5" />} onClick={exportCsv}>
            Export CSV
          </Button>
        )}
      </div>
      {result.error ? (
        <div className="flex flex-col gap-1 p-4 text-xs text-bad">
          <p className="font-semibold">{result.error.message}</p>
          {result.error.detail && <p className="text-muted">Detail: {result.error.detail}</p>}
          {result.error.hint && <p className="text-muted">Hint: {result.error.hint}</p>}
        </div>
      ) : result.columns.length === 0 ? (
        <div className="px-4 py-3 text-xs text-muted">Done ({result.rowsAffected} rows affected).</div>
      ) : (
        <div className="max-h-[420px] overflow-auto">
          <table className="w-full border-collapse text-left font-mono text-xs">
            <thead className="sticky top-0 bg-subtle">
              <tr className="border-b border-line text-muted">
                {result.columns.map((c, i) => (
                  <th key={i} className="whitespace-nowrap px-3 py-2 font-semibold">{c.name}</th>
                ))}
              </tr>
            </thead>
            <tbody className="divide-y divide-line">
              {result.rows.map((row, ri) => (
                <tr key={ri} className="hover:bg-subtle/40">
                  {row.map((val, ci) => (
                    <td key={ci} className={cx("max-w-[320px] truncate px-3 py-1.5", val === null && "italic text-faint")} title={val === null ? "NULL" : String(val)}>
                      {val === null ? "NULL" : String(val)}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </Card>
  );
}

// ---- Users Workspace -------------------------------------------------------

function UsersWorkspace({ server, database, asAdmin }: { server: number; database: string; asAdmin: boolean }) {
  const [roles, setRoles] = useState<RoleInfo[] | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [newName, setNewName] = useState("");
  const [readOnly, setReadOnly] = useState(true);
  const [shownPassword, setShownPassword] = useState<RolePasswordResult | null>(null);
  const act = useAction();

  const load = useCallback(async () => {
    setErr(null);
    try {
      setRoles(await api.dbListRoles(server, database, asAdmin));
    } catch (e) {
      setErr(e instanceof Error ? e.message : "Couldn't list roles.");
    }
  }, [server, database, asAdmin]);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <div className="flex flex-col gap-4">
      {shownPassword && (
        <Card className="border-ok-line bg-ok-soft p-4 text-sm">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <p className="font-semibold">Password for <code className="font-mono">{shownPassword.role}</code> (shown once)</p>
              <code className="mt-1 block break-all font-mono text-xs">{shownPassword.password}</code>
            </div>
            <div className="flex gap-2">
              <Button size="sm" variant="secondary" icon={<Copy className="size-3.5" />} onClick={() => void navigator.clipboard.writeText(shownPassword.password)}>
                Copy
              </Button>
              <Button size="sm" variant="ghost" onClick={() => setShownPassword(null)}>Dismiss</Button>
            </div>
          </div>
        </Card>
      )}

      <div className="flex items-center justify-between">
        <h2 className="text-sm font-semibold">Login roles on PostgreSQL {server}</h2>
        {!creating && (
          <Button size="sm" icon={<Plus className="size-3.5" />} onClick={() => setCreating(true)}>
            Create login
          </Button>
        )}
      </div>

      {creating && (
        <Card className="p-4">
          <form
            className="flex flex-col gap-3"
            onSubmit={(e) => {
              e.preventDefault();
              void act.run("create-role", async () => {
                const res = await api.dbCreateRole(server, database, { name: newName.trim(), readOnly });
                setShownPassword(res);
                setNewName("");
                setCreating(false);
                await load();
              });
            }}
          >
            <div className="grid gap-3 sm:grid-cols-2">
              <label className="flex flex-col gap-1 text-xs">
                <span className="font-medium">Login name</span>
                <Input mono placeholder="readonly_user" value={newName} onChange={(e) => setNewName(e.target.value)} />
              </label>
              <label className="flex flex-col gap-1 text-xs">
                <span className="font-medium">Access to {database}</span>
                <select
                  className="h-9 rounded-control border border-line-strong bg-surface px-3 text-sm"
                  value={readOnly ? "ro" : "rw"}
                  onChange={(e) => setReadOnly(e.target.value === "ro")}
                >
                  <option value="ro">Read-only (SELECT)</option>
                  <option value="rw">Read and write (SELECT, INSERT, UPDATE, DELETE)</option>
                </select>
              </label>
            </div>
            {act.error && <Problem message={act.error.message} />}
            <div className="flex gap-2">
              <Button size="sm" type="submit" variant="primary" busy={act.busy === "create-role"} disabled={!newName.trim()}>
                Create login
              </Button>
              <Button size="sm" variant="ghost" onClick={() => setCreating(false)}>Cancel</Button>
            </div>
          </form>
        </Card>
      )}

      {err ? (
        <Problem message={err} />
      ) : !roles ? (
        <Skeleton className="h-32" />
      ) : (
        <Card className="overflow-hidden">
          <div className="overflow-x-auto">
            <table className="w-full border-collapse text-left text-xs">
              <thead>
                <tr className="border-b border-line bg-subtle/60 text-muted">
                  <th className="px-4 py-2">Role</th>
                  <th className="px-4 py-2">Owns</th>
                  <th className="px-4 py-2">Member of</th>
                  <th className="px-4 py-2 text-right">Actions</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-line">
                {roles.map((r) => (
                  <tr key={r.name}>
                    <td className="px-4 py-2.5 font-mono font-medium">
                      {r.name}
                      {r.superuser && <span className="ml-1.5 rounded bg-bad-soft px-1.5 py-0.5 font-sans text-[10px] text-bad">superuser</span>}
                    </td>
                    <td className="max-w-xs truncate px-4 py-2.5 text-muted" title={r.owns.join(", ")}>
                      {r.owns.length ? r.owns.slice(0, 4).join(", ") + (r.owns.length > 4 ? ` (+${r.owns.length - 4})` : "") : "—"}
                    </td>
                    <td className="px-4 py-2.5 text-muted">{r.memberOf.length ? r.memberOf.join(", ") : "—"}</td>
                    <td className="px-4 py-2.5 text-right">
                      {r.name !== "postgres" && (
                        <Button
                          size="sm"
                          variant="ghost"
                          icon={<KeyRound className="size-3.5" />}
                          busy={act.busy === `pw:${r.name}`}
                          onClick={() =>
                            void act.run(`pw:${r.name}`, async () => {
                              setShownPassword(await api.dbResetRolePassword(server, database, r.name));
                            })
                          }
                        >
                          Reset password
                        </Button>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Card>
      )}
    </div>
  );
}

export { ChevronRight };
