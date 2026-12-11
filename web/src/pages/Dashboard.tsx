import { useEffect, useMemo, useState, type DragEvent, type FormEvent } from "react";
import { Link } from "wouter";
import {
  ChevronDown,
  ChevronRight,
  Cloud,
  DatabaseBackup,
  Folder,
  FolderPlus,
  GripVertical,
  Layers,
  Pencil,
  Plus,
  Rocket,
  Trash2,
  TriangleAlert,
  X,
} from "lucide-react";
import { api } from "../api/client";
import { storeSite, useBackups, useCloudflare, useDomainAddress, useSites } from "../api/queries";
import type { Cloudflare, Site } from "../api/types";
import { ActionMenu, type ActionMenuItem } from "../components/ActionMenu";
import { Button, ButtonLink, Card, Input, LoadError, Skeleton, StatusDot, cx, toneText } from "../components/ui";
import { displayUrl, useNow } from "../lib/format";
import { alertLine, siteStatus, versionLabel, type Tone } from "../lib/status";
import { HttpsAlerts } from "../components/HttpsAlerts";
import {
  EnvBadge,
  OrganizeGroupsDialog,
  RenameGroupDialog,
  SiteLabelDialog,
  detectEnvBadge,
  siteTitle,
} from "../components/SiteLabelDialog";

const COLLAPSED_STORAGE_KEY = "ns.dashboard.collapsedGroups";

function loadCollapsedGroups(): Record<string, boolean> {
  try {
    const raw = localStorage.getItem(COLLAPSED_STORAGE_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      const out: Record<string, boolean> = {};
      for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
        if (typeof v === "boolean") out[k] = v;
      }
      return out;
    }
  } catch {
    // Private mode or corrupt JSON.
  }
  return {};
}

function saveCollapsedGroups(map: Record<string, boolean>): void {
  try {
    localStorage.setItem(COLLAPSED_STORAGE_KEY, JSON.stringify(map));
  } catch {
    // Private mode: keep in memory only.
  }
}

type DropTarget = { kind: "group"; name: string } | { kind: "ungroup" } | { kind: "new" } | null;

export function Dashboard() {
  const sites = useSites();
  const now = useNow(1000);

  const [editingSite, setEditingSite] = useState<Site | null>(null);
  const [renamingGroup, setRenamingGroup] = useState<string | null>(null);
  const [organizingGroup, setOrganizingGroup] = useState<{ open: boolean; initial?: string; initialSite?: string }>({
    open: false,
  });
  const [collapsed, setCollapsed] = useState<Record<string, boolean>>(loadCollapsedGroups);
  // Empty draft groups created inline so the user can immediately drag sites into them.
  const [draftGroups, setDraftGroups] = useState<string[]>([]);
  const [addingGroup, setAddingGroup] = useState(false);
  const [newGroupName, setNewGroupName] = useState("");
  const [draggingSite, setDraggingSite] = useState<string | null>(null);
  const [dropTarget, setDropTarget] = useState<DropTarget>(null);

  useEffect(() => {
    saveCollapsedGroups(collapsed);
  }, [collapsed]);

  const allSites = sites.data ?? [];
  const persistedGroups = useMemo(
    () =>
      Array.from(new Set(allSites.map((s) => s.group?.trim()).filter((g): g is string => !!g))).sort((a, b) =>
        a.localeCompare(b),
      ),
    [allSites],
  );

  // Drop drafts once a real site has been assigned to them.
  useEffect(() => {
    if (draftGroups.length === 0) return;
    const lowerPersisted = new Set(persistedGroups.map((g) => g.toLowerCase()));
    const remaining = draftGroups.filter((d) => !lowerPersisted.has(d.toLowerCase()));
    if (remaining.length !== draftGroups.length) setDraftGroups(remaining);
  }, [persistedGroups, draftGroups]);

  const existingGroups = useMemo(() => {
    const seen = new Map<string, string>();
    for (const g of persistedGroups) seen.set(g.toLowerCase(), g);
    for (const d of draftGroups) {
      if (!seen.has(d.toLowerCase())) seen.set(d.toLowerCase(), d);
    }
    return Array.from(seen.values()).sort((a, b) => a.localeCompare(b));
  }, [persistedGroups, draftGroups]);

  if (sites.error && !sites.data) return <LoadError message={sites.error.message} onRetry={() => void sites.reload()} />;

  if (sites.data && sites.data.length === 0) return <EmptyDashboard />;

  // Problems first, then alphabetical by display title.
  const rows = allSites
    .map((site) => ({ site, status: siteStatus(site, now) }))
    .sort((a, b) => Number(b.status.alert) - Number(a.status.alert) || siteTitle(a.site).localeCompare(siteTitle(b.site)));

  const groupedMap = new Map<string, typeof rows>();
  for (const d of draftGroups) {
    groupedMap.set(d, []);
  }
  const ungrouped: typeof rows = [];
  for (const r of rows) {
    const g = r.site.group?.trim();
    if (g) {
      const list = groupedMap.get(g) ?? [];
      list.push(r);
      groupedMap.set(g, list);
    } else {
      ungrouped.push(r);
    }
  }

  const groups = Array.from(groupedMap.entries())
    .map(([name, items]) => ({
      name,
      items,
      isDraft: items.length === 0,
      hasAlert: items.some((i) => i.status.alert),
      onlineCount: items.filter((i) => i.status.tone === "ok").length,
    }))
    .sort((a, b) => Number(b.hasAlert) - Number(a.hasAlert) || a.name.localeCompare(b.name));

  const draggedSiteObj = draggingSite ? allSites.find((s) => s.name === draggingSite) ?? null : null;

  function toggleCollapse(groupName: string) {
    setCollapsed((prev) => ({ ...prev, [groupName]: !prev[groupName] }));
  }

  function createDraftGroup(e: FormEvent) {
    e.preventDefault();
    const trimmed = newGroupName.trim();
    if (!trimmed) return;
    if (!existingGroups.some((g) => g.toLowerCase() === trimmed.toLowerCase())) {
      setDraftGroups((prev) => [...prev, trimmed]);
    }
    setCollapsed((prev) => ({ ...prev, [trimmed]: false }));
    setNewGroupName("");
    setAddingGroup(false);
  }

  async function quickAssignGroup(site: Site, targetGroup: string) {
    const trimmed = targetGroup.trim();
    if ((site.group ?? "").trim() === trimmed) return;
    // Optimistically update the site in the local store for instant drag-and-drop feedback.
    storeSite({ ...site, group: trimmed });
    try {
      const updated = await api.setSiteLabel(site.name, { group: trimmed });
      storeSite(updated);
    } catch {
      void sites.reload();
    }
  }

  async function deleteGroup(groupName: string, isDraft: boolean) {
    setDraftGroups((prev) => prev.filter((g) => g.toLowerCase() !== groupName.toLowerCase()));
    setCollapsed((prev) => {
      if (!(groupName in prev)) return prev;
      const next = { ...prev };
      delete next[groupName];
      return next;
    });
    if (isDraft) return;
    try {
      await api.renameGroup(groupName, "");
      for (const s of allSites) {
        if ((s.group ?? "").toLowerCase() === groupName.toLowerCase()) {
          storeSite({ ...s, group: "" });
        }
      }
      void sites.reload();
    } catch {
      void sites.reload();
    }
  }

  function startDrag(siteName: string, e: DragEvent) {
    setDraggingSite(siteName);
    e.dataTransfer.effectAllowed = "move";
    e.dataTransfer.setData("text/plain", siteName);
  }

  function endDrag() {
    setDraggingSite(null);
    setDropTarget(null);
  }

  function handleDropOnGroup(groupName: string, e: DragEvent) {
    e.preventDefault();
    const siteName = e.dataTransfer.getData("text/plain") || draggingSite;
    endDrag();
    if (!siteName) return;
    const site = allSites.find((s) => s.name === siteName);
    if (site) void quickAssignGroup(site, groupName);
  }

  function handleDropUngroup(e: DragEvent) {
    e.preventDefault();
    const siteName = e.dataTransfer.getData("text/plain") || draggingSite;
    endDrag();
    if (!siteName) return;
    const site = allSites.find((s) => s.name === siteName);
    if (site && site.group) void quickAssignGroup(site, "");
  }

  function handleDropNewGroup(e: DragEvent) {
    e.preventDefault();
    const siteName = e.dataTransfer.getData("text/plain") || draggingSite;
    endDrag();
    if (!siteName) return;
    setOrganizingGroup({ open: true, initialSite: siteName });
  }

  return (
    <div>
      <div className="mb-6 flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold">Sites</h1>
        <div className="flex flex-wrap items-center gap-2">
          {allSites.length >= 1 && (
            <Button
              variant="secondary"
              icon={<FolderPlus aria-hidden className="size-4" />}
              onClick={() => setAddingGroup((v) => !v)}
            >
              New group
            </Button>
          )}
          {allSites.length >= 2 && existingGroups.length > 0 && (
            <Button
              variant="ghost"
              icon={<Layers aria-hidden className="size-4" />}
              onClick={() => setOrganizingGroup({ open: true })}
            >
              Manage groups
            </Button>
          )}
          <ButtonLink href="/sites/new" variant="primary" icon={<Plus aria-hidden className="size-4" />}>
            Add site
          </ButtonLink>
        </div>
      </div>

      {addingGroup && (
        <form
          onSubmit={createDraftGroup}
          className="mb-4 flex flex-wrap items-center gap-2 rounded-card border border-line bg-surface px-4 py-3 shadow-card ns-fade-in"
        >
          <FolderPlus aria-hidden className="size-4 shrink-0 text-accent-text" />
          <Input
            autoFocus
            className="min-w-[12rem] flex-1"
            placeholder="Group name (e.g. Production, Client Apps)…"
            maxLength={60}
            value={newGroupName}
            onChange={(e) => setNewGroupName(e.target.value)}
          />
          <Button type="submit" size="sm" variant="primary" disabled={!newGroupName.trim()}>
            Create group
          </Button>
          <Button
            type="button"
            size="sm"
            variant="ghost"
            onClick={() => {
              setAddingGroup(false);
              setNewGroupName("");
            }}
          >
            Cancel
          </Button>
        </form>
      )}

      <DeployAlerts sites={allSites} />
      <BackupAlerts />
      <HttpsAlerts />
      <TunnelStatus />

      {!sites.data ? (
        <Card className="overflow-hidden">
          <ul aria-label="Loading sites">
            {[0, 1, 2].map((i) => (
              <li key={i} className="flex items-center gap-4 border-t border-line px-5 py-5 first:border-t-0">
                <Skeleton className="size-2.5 rounded-full" />
                <Skeleton className="h-4 w-32" />
                <Skeleton className="ml-auto h-4 w-40" />
              </li>
            ))}
          </ul>
        </Card>
      ) : groups.length === 0 ? (
        <div className="flex flex-col gap-4">
          <Card className="overflow-hidden">
            <ul>
              {rows.map(({ site, status }) => (
                <SiteRow
                  key={site.name}
                  site={site}
                  status={status}
                  existingGroups={existingGroups}
                  dragging={draggingSite === site.name}
                  onDragStart={(e) => startDrag(site.name, e)}
                  onDragEnd={endDrag}
                  onEdit={() => setEditingSite(site)}
                  onQuickGroup={(g) => void quickAssignGroup(site, g)}
                />
              ))}
            </ul>
          </Card>

          {draggingSite && (
            <div
              onDragOver={(e) => {
                e.preventDefault();
                e.dataTransfer.dropEffect = "move";
                setDropTarget({ kind: "new" });
              }}
              onDragLeave={() => setDropTarget((t) => (t?.kind === "new" ? null : t))}
              onDrop={handleDropNewGroup}
              className={cx(
                "flex items-center justify-center gap-2 rounded-card border-2 border-dashed px-4 py-5 text-[13.5px] font-medium transition-colors",
                dropTarget?.kind === "new"
                  ? "border-accent bg-accent-soft/40 text-accent-text"
                  : "border-line-strong bg-subtle/40 text-muted",
              )}
            >
              <FolderPlus aria-hidden className="size-4" />
              Drop here to create a new group
            </div>
          )}
        </div>
      ) : (
        <div className="flex flex-col gap-5">
          {groups.map((g) => {
            const isCollapsed = !!collapsed[g.name];
            const isDropOver = dropTarget?.kind === "group" && dropTarget.name === g.name;
            const menuItems: ActionMenuItem[] = [
              {
                label: "Add or remove sites…",
                icon: <Layers aria-hidden className="size-3.5 text-muted" />,
                onClick: () => setOrganizingGroup({ open: true, initial: g.name }),
              },
              ...(g.isDraft
                ? []
                : [
                    {
                      label: "Rename group…",
                      icon: <Pencil aria-hidden className="size-3.5 text-muted" />,
                      onClick: () => setRenamingGroup(g.name),
                    },
                  ]),
              { kind: "divider" },
              {
                label: "Delete group",
                icon: <Trash2 aria-hidden className="size-3.5" />,
                tone: "danger",
                onClick: () => void deleteGroup(g.name, g.isDraft),
              },
            ];
            return (
              <div
                key={g.name}
                onDragOver={(e) => {
                  e.preventDefault();
                  e.dataTransfer.dropEffect = "move";
                  if (dropTarget?.kind !== "group" || dropTarget.name !== g.name) {
                    setDropTarget({ kind: "group", name: g.name });
                  }
                }}
                onDragLeave={(e) => {
                  if (!e.currentTarget.contains(e.relatedTarget as Node | null)) {
                    setDropTarget((t) => (t?.kind === "group" && t.name === g.name ? null : t));
                  }
                }}
                onDrop={(e) => handleDropOnGroup(g.name, e)}
              >
                <Card
                  className={cx(
                    "overflow-hidden transition-all",
                    isDropOver && "ring-2 ring-accent bg-accent-soft/15",
                  )}
                >
                <div
                  className={cx(
                    "flex items-center justify-between gap-2 bg-subtle/60 px-4 py-2.5 sm:px-5",
                    !isCollapsed && "border-b border-line",
                  )}
                >
                  <button
                    type="button"
                    onClick={() => toggleCollapse(g.name)}
                    aria-expanded={!isCollapsed}
                    className="flex min-w-0 flex-1 items-center gap-2.5 text-left"
                  >
                    {isCollapsed ? (
                      <ChevronRight aria-hidden className="size-4 shrink-0 text-muted" />
                    ) : (
                      <ChevronDown aria-hidden className="size-4 shrink-0 text-muted" />
                    )}
                    <Layers aria-hidden className="size-4 shrink-0 text-accent-text" />
                    <span className="truncate text-[15px] font-semibold text-text">{g.name}</span>
                    <span className="shrink-0 rounded-full border border-line bg-surface px-2 py-0.5 text-[11.5px] font-medium text-muted tabular-nums">
                      {g.items.length} {g.items.length === 1 ? "site" : "sites"}
                    </span>
                    {g.onlineCount > 0 && (
                      <span className="hidden items-center gap-1.5 text-[12px] text-muted sm:inline-flex">
                        <StatusDot tone="ok" />
                        {g.onlineCount} online
                      </span>
                    )}
                    {isDropOver && (
                      <span className="ml-auto shrink-0 rounded-full bg-accent px-2.5 py-0.5 text-[11.5px] font-medium text-white">
                        Drop to move here
                      </span>
                    )}
                  </button>
                  <div className="flex shrink-0 items-center gap-1">
                    <Button
                      size="sm"
                      variant="ghost"
                      icon={<Plus aria-hidden className="size-3.5" />}
                      aria-label={`Add sites to ${g.name}`}
                      title={`Add or remove sites in ${g.name}`}
                      onClick={() => setOrganizingGroup({ open: true, initial: g.name })}
                    />
                    <ActionMenu label={`Actions for ${g.name}`} variant="ghost" items={menuItems} />
                  </div>
                </div>
                {!isCollapsed &&
                  (g.items.length === 0 ? (
                    <div className="flex flex-col items-center justify-center gap-2 px-5 py-7 text-center text-[13.5px] text-muted">
                      <p>Drag sites here, or choose sites to add to this group.</p>
                      <Button
                        size="sm"
                        variant="secondary"
                        icon={<Plus aria-hidden className="size-3.5" />}
                        onClick={() => setOrganizingGroup({ open: true, initial: g.name })}
                      >
                        Add sites
                      </Button>
                    </div>
                  ) : (
                    <ul>
                      {g.items.map(({ site, status }) => (
                        <SiteRow
                          key={site.name}
                          site={site}
                          status={status}
                          inGroup
                          existingGroups={existingGroups}
                          dragging={draggingSite === site.name}
                          onDragStart={(e) => startDrag(site.name, e)}
                          onDragEnd={endDrag}
                          onEdit={() => setEditingSite(site)}
                          onQuickGroup={(grp) => void quickAssignGroup(site, grp)}
                        />
                      ))}
                    </ul>
                  ))}
                </Card>
              </div>
            );
          })}

          {(ungrouped.length > 0 || (draggingSite && !!draggedSiteObj?.group)) && (
            <div
              onDragOver={(e) => {
                e.preventDefault();
                e.dataTransfer.dropEffect = "move";
                if (dropTarget?.kind !== "ungroup") setDropTarget({ kind: "ungroup" });
              }}
              onDragLeave={(e) => {
                if (!e.currentTarget.contains(e.relatedTarget as Node | null)) {
                  setDropTarget((t) => (t?.kind === "ungroup" ? null : t));
                }
              }}
              onDrop={handleDropUngroup}
            >
              <div className="mb-2 flex items-center justify-between px-1">
                <h2 className="text-[13px] font-semibold tracking-wide text-muted uppercase">Other sites</h2>
                {dropTarget?.kind === "ungroup" && (
                  <span className="text-[12px] font-medium text-accent-text">Drop to remove from group</span>
                )}
              </div>
              {ungrouped.length > 0 ? (
                <Card
                  className={cx(
                    "overflow-hidden transition-all",
                    dropTarget?.kind === "ungroup" && "ring-2 ring-accent bg-accent-soft/15",
                  )}
                >
                  <ul>
                    {ungrouped.map(({ site, status }) => (
                      <SiteRow
                        key={site.name}
                        site={site}
                        status={status}
                        existingGroups={existingGroups}
                        dragging={draggingSite === site.name}
                        onDragStart={(e) => startDrag(site.name, e)}
                        onDragEnd={endDrag}
                        onEdit={() => setEditingSite(site)}
                        onQuickGroup={(g) => void quickAssignGroup(site, g)}
                      />
                    ))}
                  </ul>
                </Card>
              ) : (
                <div
                  className={cx(
                    "flex items-center justify-center gap-2 rounded-card border-2 border-dashed px-4 py-5 text-[13.5px] font-medium transition-colors",
                    dropTarget?.kind === "ungroup"
                      ? "border-accent bg-accent-soft/40 text-accent-text"
                      : "border-line-strong bg-subtle/40 text-muted",
                  )}
                >
                  <X aria-hidden className="size-4" />
                  Drop here to remove from group
                </div>
              )}
            </div>
          )}

          {draggingSite && (
            <div
              onDragOver={(e) => {
                e.preventDefault();
                e.dataTransfer.dropEffect = "move";
                setDropTarget({ kind: "new" });
              }}
              onDragLeave={() => setDropTarget((t) => (t?.kind === "new" ? null : t))}
              onDrop={handleDropNewGroup}
              className={cx(
                "flex items-center justify-center gap-2 rounded-card border-2 border-dashed px-4 py-5 text-[13.5px] font-medium transition-colors",
                dropTarget?.kind === "new"
                  ? "border-accent bg-accent-soft/40 text-accent-text"
                  : "border-line-strong bg-subtle/40 text-muted",
              )}
            >
              <FolderPlus aria-hidden className="size-4" />
              Drop here to create a new group
            </div>
          )}
        </div>
      )}

      <SiteLabelDialog
        site={editingSite}
        existingGroups={existingGroups}
        open={!!editingSite}
        onClose={() => setEditingSite(null)}
      />

      <RenameGroupDialog
        groupName={renamingGroup}
        open={!!renamingGroup}
        onClose={() => setRenamingGroup(null)}
        onDone={() => void sites.reload()}
      />

      <OrganizeGroupsDialog
        sites={allSites}
        initialGroup={organizingGroup.initial}
        initialSelectedSite={organizingGroup.initialSite}
        open={organizingGroup.open}
        onClose={() => setOrganizingGroup({ open: false })}
        onDeleted={(name) => {
          setDraftGroups((prev) => prev.filter((g) => g.toLowerCase() !== name.toLowerCase()));
          setCollapsed((prev) => {
            if (!(name in prev)) return prev;
            const next = { ...prev };
            delete next[name];
            return next;
          });
        }}
      />
    </div>
  );
}

function SiteRow({
  site,
  status,
  inGroup,
  existingGroups,
  dragging,
  onDragStart,
  onDragEnd,
  onEdit,
  onQuickGroup,
}: {
  site: Site;
  status: ReturnType<typeof siteStatus>;
  inGroup?: boolean;
  existingGroups: string[];
  dragging?: boolean;
  onDragStart: (e: DragEvent) => void;
  onDragEnd: () => void;
  onEdit: () => void;
  onQuickGroup: (group: string) => void;
}) {
  const domainAddress = useDomainAddress();
  // A public domain first (https, no port); else the first domain on this PC; else name.localhost.
  const addresses = site.domains.map(domainAddress);
  const best = addresses.find((a) => a.public) ?? addresses[0];
  const address = best ? best.url : site.localUrl;
  const onThisPC = !!best && !best.public;
  const title = siteTitle(site);
  const hasCustomName = title !== site.name;
  const envBadge = inGroup ? detectEnvBadge(site) : null;

  const menuItems: ActionMenuItem[] = [
    {
      label: "Rename & group…",
      icon: <Pencil aria-hidden className="size-3.5 text-muted" />,
      onClick: onEdit,
    },
  ];
  const otherGroups = existingGroups.filter((g) => g.toLowerCase() !== (site.group ?? "").toLowerCase());
  if (otherGroups.length > 0 || site.group) {
    menuItems.push({ kind: "divider" });
    for (const g of otherGroups.slice(0, 6)) {
      menuItems.push({
        label: `Move to ${g}`,
        icon: <Folder aria-hidden className="size-3.5 text-muted" />,
        onClick: () => onQuickGroup(g),
      });
    }
    if (site.group) {
      menuItems.push({
        label: "Remove from group",
        icon: <X aria-hidden className="size-3.5 text-muted" />,
        onClick: () => onQuickGroup(""),
      });
    }
  }

  return (
    <li
      draggable
      onDragStart={onDragStart}
      onDragEnd={onDragEnd}
      className={cx(
        "group relative grid grid-cols-[auto_1fr_auto_auto] items-center gap-x-3 gap-y-1 border-t border-line px-4 py-4 first:border-t-0 transition-colors hover:bg-subtle sm:grid-cols-[auto_minmax(0,1.3fr)_minmax(0,1fr)_6.5rem_2rem_1rem] sm:px-5",
        status.alert && "bg-bad-soft hover:bg-bad-soft",
        dragging && "opacity-50",
      )}
    >
      {status.alert && <span aria-hidden className="absolute inset-y-0 left-0 w-[3px] bg-bad" />}
      <span
        aria-hidden
        title="Drag to move into a group"
        className="relative z-10 -ml-1 flex cursor-grab items-center text-faint opacity-50 transition-opacity group-hover:opacity-100 active:cursor-grabbing"
      >
        <GripVertical className="size-4" />
      </span>
      <div className="min-w-0">
        <div className="flex items-center gap-2.5">
          <StatusDot tone={status.tone} />
          <Link
            href={`/sites/${site.name}`}
            className="truncate text-[15px] font-semibold text-text after:absolute after:inset-0 after:content-[''] focus-visible:outline-offset-4"
          >
            {title}
          </Link>
          {envBadge && <EnvBadge env={envBadge} />}
          {hasCustomName && (
            <span className="hidden shrink-0 rounded bg-subtle px-1.5 py-0.5 font-mono text-[11.5px] text-faint sm:inline">
              {site.name}
            </span>
          )}
          <span className={cx("shrink-0 text-[13px] font-medium", toneText[status.tone])}>{status.label}</span>
          {site.import && <ImportMarker state={site.import.state} kind={site.import.kind} />}
        </div>
        {status.line && (
          <p className={cx("mt-1 flex items-center gap-1.5 truncate pl-5 text-[13.5px]", status.alert ? "font-medium text-bad" : "text-muted")}>
            {status.alert && <TriangleAlert aria-hidden className="size-3.5 shrink-0" />}
            <span className="truncate">{status.line}</span>
          </p>
        )}
      </div>
      <a
        href={address}
        target="_blank"
        rel="noopener noreferrer"
        className="relative z-10 col-span-4 min-w-0 truncate pl-10 text-[13.5px] text-muted hover:text-accent-text hover:underline sm:col-span-1 sm:pl-0"
      >
        {displayUrl(address)}
        {onThisPC && <span className="ml-1.5 text-[12px] text-faint">On this PC</span>}
      </a>
      <span className="hidden text-right text-[13px] text-faint tabular-nums sm:block">
        {site.release ? versionLabel(site.release.number) : "—"}
      </span>
      <div className="relative z-10 col-start-3 row-start-1 sm:col-start-auto sm:row-start-auto">
        <ActionMenu label={`Options for ${title}`} variant="ghost" items={menuItems} />
      </div>
      <ChevronRight aria-hidden className="col-start-4 row-start-1 size-4 text-faint transition-transform group-hover:translate-x-0.5 sm:col-start-auto sm:row-start-auto" />
    </li>
  );
}

/** A small note on a site NextServer is importing from Docker or IIS, until "Done with Docker" or "Done with IIS". */
function ImportMarker({ state, kind }: { state: string; kind?: string }) {
  const from = kind === "iis" ? "IIS" : "Docker";
  const stuck = ["import_failed", "port_busy", "switch_failed", "switch_back_failed"].includes(state);
  return (
    <span className={cx("hidden shrink-0 text-[12px] sm:inline", stuck ? "font-medium text-bad" : "text-faint")}>
      {stuck ? `Import from ${from} stopped` : `Imported from ${from}`}
    </span>
  );
}

/** One line per site whose automatic deploy failed, linking to that deploy's log. Gone once a deploy succeeds. */
function DeployAlerts({ sites }: { sites: Site[] }) {
  const failing = sites.filter((s) => s.alert);
  if (failing.length === 0) return null;
  return (
    <ul className="mb-4 flex flex-col gap-2" aria-label="Automatic deploy problems">
      {failing.map((s) => (
        <li key={s.name} className="relative flex items-center gap-3 rounded-card border border-bad-line bg-bad-soft px-4 py-3">
          <Rocket aria-hidden className="size-4 shrink-0 text-bad" />
          <p className="min-w-0 flex-1 text-[14px] text-bad">
            <Link href={`/sites/${s.name}/deploys/${s.alert!.deployId}`} className="font-semibold after:absolute after:inset-0 after:content-[''] hover:underline">
              {siteTitle(s)}: {alertLine(s)}
            </Link>
            <span className="text-bad"> · {s.alert!.message}</span>
          </p>
          <ChevronRight aria-hidden className="size-4 shrink-0 text-bad" />
        </li>
      ))}
    </ul>
  );
}

/** One line per site whose newest backup failed, linking to its Backups tab. */
function BackupAlerts() {
  const backups = useBackups();
  const failing = (backups.data?.sites ?? []).filter((d) => d.failing && !d.active).sort((a, b) => a.site.localeCompare(b.site));
  if (failing.length === 0) return null;
  return (
    <ul className="mb-4 flex flex-col gap-2" aria-label="Backup problems">
      {failing.map((d) => (
        <li key={d.site} className="relative flex items-center gap-3 rounded-card border border-bad-line bg-bad-soft px-4 py-3">
          <DatabaseBackup aria-hidden className="size-4 shrink-0 text-bad" />
          <p className="min-w-0 flex-1 text-[14px] text-bad">
            <Link href={`/sites/${d.site}/backups`} className="font-semibold after:absolute after:inset-0 after:content-[''] hover:underline">
              Backup of {d.site} failed
            </Link>
            <span className="text-bad"> · {d.failing!.error?.message}</span>
          </p>
          <ChevronRight aria-hidden className="size-4 shrink-0 text-bad" />
        </li>
      ))}
    </ul>
  );
}

const tunnelWords: Partial<Record<Cloudflare["state"], [Tone, string]>> = {
  connected: ["ok", "Online through Cloudflare"],
  reconnecting: ["busy", "Reconnecting to Cloudflare"],
  starting: ["busy", "Connecting to Cloudflare"],
  creating: ["busy", "Connecting to Cloudflare"],
  installing: ["busy", "Connecting to Cloudflare"],
  crashed: ["bad", "Cloudflare connection stopped"],
  failed: ["bad", "Cloudflare connection failed"],
};

/** One line about the tunnel, only once Cloudflare is set up. */
function TunnelStatus() {
  const cf = useCloudflare();
  const c = cf.data;
  if (!c?.method) return null;
  const [tone, label] = tunnelWords[c.state] ?? (["idle", "Cloudflare"] as [Tone, string]);
  return (
    <div className="relative mb-4 flex items-center gap-3 rounded-card border border-line bg-surface px-4 py-3">
      <Cloud aria-hidden className="size-4 shrink-0 text-muted" />
      <p className="min-w-0 flex-1 truncate text-[14px]">
        <Link href="/settings" className={cx("font-medium after:absolute after:inset-0 after:content-[''] hover:underline", toneText[tone])}>
          <StatusDot tone={tone} className="mr-2 align-middle" />
          {label}
        </Link>
        {c.domains.length > 0 && <span className="text-muted"> · {c.domains.map((d) => d.name).join(", ")}</span>}
      </p>
      <ChevronRight aria-hidden className="size-4 shrink-0 text-faint" />
    </div>
  );
}

function EmptyDashboard() {
  return (
    <div className="flex flex-col items-center py-24 text-center sm:py-32">
      <h1 className="text-2xl font-semibold">Add your first site</h1>
      <p className="mt-2 text-[15px] text-muted">A folder on this PC or a GitHub link.</p>
      <ButtonLink href="/sites/new" variant="primary" size="lg" className="mt-8" icon={<Plus aria-hidden className="size-4" />}>
        Add site
      </ButtonLink>
    </div>
  );
}
