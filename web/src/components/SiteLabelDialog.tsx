import { useEffect, useState, type FormEvent } from "react";
import { Check, Folder, Layers, Plus, Trash2, X } from "lucide-react";
import { api, errorMessage } from "../api/client";
import { storeSite } from "../api/queries";
import type { Site } from "../api/types";
import { Dialog } from "./overlay";
import { Button, Field, Input, cx } from "./ui";

/** Returns the friendly display title for a site (falls back to technical name). */
export function siteTitle(site: Pick<Site, "name" | "displayName">): string {
  const d = site.displayName?.trim();
  return d ? d : site.name;
}

/** Detects a short environment tag (prod, stg, dev) from a site name or display name, if obvious. */
export function detectEnvBadge(site: Pick<Site, "name" | "displayName">): { label: string; tone: "prod" | "stg" | "dev" } | null {
  const raw = `${site.name} ${site.displayName ?? ""}`.toLowerCase();
  if (/(?:^|[-_\s(])(prod|production)(?:$|[-_\s)])/.test(raw)) return { label: "PROD", tone: "prod" };
  if (/(?:^|[-_\s(])(stg|stage|staging)(?:$|[-_\s)])/.test(raw)) return { label: "STG", tone: "stg" };
  if (/(?:^|[-_\s(])(dev|development)(?:$|[-_\s)])/.test(raw)) return { label: "DEV", tone: "dev" };
  return null;
}

/** Modal to rename a site (friendly display name) and assign it to an umbrella group container. */
export function SiteLabelDialog({
  site,
  existingGroups,
  open,
  onClose,
}: {
  site: Site | null;
  existingGroups: string[];
  open: boolean;
  onClose: () => void;
}) {
  const [displayName, setDisplayName] = useState("");
  const [group, setGroup] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (open && site) {
      setDisplayName(site.displayName ?? "");
      setGroup(site.group ?? "");
      setError(null);
    }
  }, [open, site]);

  if (!site) return null;

  async function save(e?: FormEvent) {
    e?.preventDefault();
    if (!site || busy) return;
    setBusy(true);
    setError(null);
    try {
      const updated = await api.setSiteLabel(site.name, {
        displayName: displayName.trim(),
        group: group.trim(),
      });
      storeSite(updated);
      onClose();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog
      open={open}
      onClose={() => !busy && onClose()}
      title="Rename & group site"
      footer={
        <>
          <Button variant="secondary" disabled={busy} onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" busy={busy} onClick={() => void save()}>
            Save
          </Button>
        </>
      }
    >
      <form onSubmit={(e) => void save(e)} className="flex flex-col gap-4">
        {error && <p className="rounded-control border border-bad-line bg-bad-soft px-3 py-2 text-[13.5px] text-bad">{error}</p>}

        <Field
          label="Display name"
          hint={`Shown across NextServer. The internal site ID (${site.name}) and ${site.name}.localhost stay unchanged.`}
        >
          {(p) => (
            <Input
              {...p}
              autoFocus
              placeholder={site.name}
              maxLength={60}
              value={displayName}
              onChange={(e) => setDisplayName(e.target.value)}
            />
          )}
        </Field>

        <Field
          label="Group container"
          hint="Put related environments (such as dev, staging, and prod) under one umbrella container on the Sites list."
        >
          {(p) => (
            <div className="flex flex-col gap-2.5">
              <div className="relative">
                <Input
                  {...p}
                  placeholder="e.g. Client Apps, Production..."
                  maxLength={60}
                  value={group}
                  onChange={(e) => setGroup(e.target.value)}
                />
                {group && (
                  <button
                    type="button"
                    aria-label="Clear group"
                    onClick={() => setGroup("")}
                    className="absolute inset-y-0 right-2.5 my-auto flex size-6 items-center justify-center rounded-full text-faint hover:bg-subtle hover:text-text"
                  >
                    <X aria-hidden className="size-3.5" />
                  </button>
                )}
              </div>

              {existingGroups.length > 0 && (
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="mr-1 text-[12px] text-faint">Existing:</span>
                  {existingGroups.map((g) => {
                    const active = group.trim().toLowerCase() === g.toLowerCase();
                    return (
                      <button
                        key={g}
                        type="button"
                        onClick={() => setGroup(active ? "" : g)}
                        className={cx(
                          "inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-[12.5px] font-medium transition-colors",
                          active
                            ? "border-accent bg-accent-soft text-accent-text"
                            : "border-line bg-subtle text-muted hover:border-line-strong hover:text-text",
                        )}
                      >
                        <Folder aria-hidden className="size-3" />
                        {g}
                      </button>
                    );
                  })}
                </div>
              )}
            </div>
          )}
        </Field>
      </form>
    </Dialog>
  );
}

/** Modal to rename an existing umbrella group or ungroup its sites. */
export function RenameGroupDialog({
  groupName,
  open,
  onClose,
  onDone,
}: {
  groupName: string | null;
  open: boolean;
  onClose: () => void;
  onDone: () => void;
}) {
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (open && groupName) {
      setName(groupName);
      setError(null);
    }
  }, [open, groupName]);

  if (!groupName) return null;

  async function save(e?: FormEvent) {
    e?.preventDefault();
    if (!groupName || busy) return;
    const trimmed = name.trim();
    if (!trimmed) {
      setError("Enter a group name, or use Ungroup to remove the container.");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      await api.renameGroup(groupName, trimmed);
      onDone();
      onClose();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog
      open={open}
      onClose={() => !busy && onClose()}
      title="Rename group"
      footer={
        <>
          <Button variant="secondary" disabled={busy} onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" busy={busy} onClick={() => void save()}>
            Save
          </Button>
        </>
      }
    >
      <form onSubmit={(e) => void save(e)} className="flex flex-col gap-4">
        {error && <p className="rounded-control border border-bad-line bg-bad-soft px-3 py-2 text-[13.5px] text-bad">{error}</p>}
        <Field label="Group name">
          {(p) => <Input {...p} autoFocus maxLength={60} value={name} onChange={(e) => setName(e.target.value)} />}
        </Field>
      </form>
    </Dialog>
  );
}

/** Modal to quickly create, edit, or delete a group and check which sites belong in it. */
export function OrganizeGroupsDialog({
  sites,
  initialGroup,
  initialSelectedSite,
  open,
  onClose,
  onDeleted,
}: {
  sites: Site[];
  initialGroup?: string;
  initialSelectedSite?: string;
  open: boolean;
  onClose: () => void;
  onDeleted?: (groupName: string) => void;
}) {
  const existingGroups = Array.from(new Set(sites.map((s) => s.group?.trim()).filter((g): g is string => !!g))).sort((a, b) =>
    a.localeCompare(b),
  );
  const [creatingNew, setCreatingNew] = useState(false);
  const [group, setGroup] = useState("");
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!open) return;
    if (initialGroup) {
      setCreatingNew(false);
      setGroup(initialGroup);
      setSelected(
        new Set(
          sites.filter((s) => (s.group ?? "").toLowerCase() === initialGroup.toLowerCase()).map((s) => s.name),
        ),
      );
    } else if (initialSelectedSite) {
      setCreatingNew(true);
      setGroup("");
      setSelected(new Set([initialSelectedSite]));
    } else if (existingGroups.length > 0) {
      const g = existingGroups[0]!;
      setCreatingNew(false);
      setGroup(g);
      setSelected(
        new Set(sites.filter((s) => (s.group ?? "").toLowerCase() === g.toLowerCase()).map((s) => s.name)),
      );
    } else {
      setCreatingNew(true);
      setGroup("");
      setSelected(new Set());
    }
    setError(null);
  }, [open, initialGroup, initialSelectedSite]);

  function pickGroup(g: string) {
    setCreatingNew(false);
    setGroup(g);
    setSelected(
      new Set(
        g
          ? sites.filter((s) => (s.group ?? "").toLowerCase() === g.toLowerCase()).map((s) => s.name)
          : [],
      ),
    );
    setError(null);
  }

  function startNewGroup() {
    setCreatingNew(true);
    setGroup("");
    setSelected(initialSelectedSite ? new Set([initialSelectedSite]) : new Set());
    setError(null);
  }

  function toggleSite(name: string) {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(name)) next.delete(name);
      else next.add(name);
      return next;
    });
  }

  const matchedExisting = existingGroups.find((g) => g.toLowerCase() === group.trim().toLowerCase()) ?? null;

  async function deleteGroup() {
    if (!matchedExisting || busy) return;
    setBusy(true);
    setError(null);
    try {
      await api.renameGroup(matchedExisting, "");
      for (const s of sites) {
        if ((s.group ?? "").toLowerCase() === matchedExisting.toLowerCase()) {
          storeSite({ ...s, group: "" });
        }
      }
      onDeleted?.(matchedExisting);
      onClose();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  async function save(e?: FormEvent) {
    e?.preventDefault();
    const targetGroup = group.trim();
    if (!targetGroup) {
      setError("Enter a group name (for example, Production).");
      return;
    }
    if (selected.size === 0 && !matchedExisting) {
      setError("Select at least one site to put in this group.");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      for (const s of sites) {
        const inTarget = (s.group ?? "").toLowerCase() === targetGroup.toLowerCase();
        const shouldBeIn = selected.has(s.name);
        if (shouldBeIn && s.group !== targetGroup) {
          const updated = await api.setSiteLabel(s.name, { group: targetGroup });
          storeSite(updated);
        } else if (!shouldBeIn && inTarget) {
          const updated = await api.setSiteLabel(s.name, { group: "" });
          storeSite(updated);
        }
      }
      onClose();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog
      open={open}
      onClose={() => !busy && onClose()}
      title={creatingNew ? "Create site group" : "Manage site groups"}
      wide
      footer={
        <div className="flex w-full items-center justify-between gap-2">
          <div>
            {matchedExisting && !creatingNew && (
              <Button
                variant="danger"
                size="sm"
                icon={<Trash2 aria-hidden className="size-3.5" />}
                busy={busy}
                onClick={() => void deleteGroup()}
              >
                Delete group
              </Button>
            )}
          </div>
          <div className="flex items-center gap-2">
            <Button variant="secondary" disabled={busy} onClick={onClose}>
              Cancel
            </Button>
            <Button variant="primary" busy={busy} onClick={() => void save()}>
              {creatingNew ? "Create group" : "Save group"}
            </Button>
          </div>
        </div>
      }
    >
      <form onSubmit={(e) => void save(e)} className="flex flex-col gap-4">
        {error && <p className="rounded-control border border-bad-line bg-bad-soft px-3 py-2 text-[13.5px] text-bad">{error}</p>}

        {existingGroups.length > 0 && (
          <div className="flex flex-wrap items-center gap-1.5">
            {existingGroups.map((g) => {
              const active = !creatingNew && group.trim().toLowerCase() === g.toLowerCase();
              return (
                <button
                  key={g}
                  type="button"
                  onClick={() => pickGroup(g)}
                  className={cx(
                    "inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-[12.5px] font-medium transition-colors",
                    active
                      ? "border-accent bg-accent-soft text-accent-text"
                      : "border-line bg-subtle text-muted hover:border-line-strong hover:text-text",
                  )}
                >
                  <Layers aria-hidden className="size-3" />
                  {g}
                </button>
              );
            })}
            <button
              type="button"
              onClick={startNewGroup}
              className={cx(
                "inline-flex items-center gap-1 rounded-full border border-dashed px-2.5 py-1 text-[12.5px] font-medium transition-colors",
                creatingNew
                  ? "border-accent bg-accent-soft text-accent-text"
                  : "border-line-strong text-muted hover:border-accent hover:text-text",
              )}
            >
              <Plus aria-hidden className="size-3" />
              New group
            </button>
          </div>
        )}

        <Field
          label="Group name"
          hint="Bundle related sites (such as dev, staging, and prod) under one collapsible container. You can also drag and drop sites directly on the Sites page."
        >
          {(p) => (
            <Input
              {...p}
              autoFocus
              placeholder="e.g. Client Apps, Production..."
              maxLength={60}
              value={group}
              onChange={(e) => setGroup(e.target.value)}
            />
          )}
        </Field>

        <div>
          <div className="mb-2 flex items-center justify-between text-[13.5px] font-medium text-text">
            <span>Sites in this group</span>
            <span className="text-[12px] font-normal text-muted tabular-nums">{selected.size} selected</span>
          </div>
          <ul className="max-h-64 divide-y divide-line overflow-y-auto rounded-control border border-line bg-surface">
            {sites.map((s) => {
              const checked = selected.has(s.name);
              const otherGroup =
                s.group && s.group.toLowerCase() !== group.trim().toLowerCase() ? s.group : null;
              return (
                <li key={s.name}>
                  <button
                    type="button"
                    onClick={() => toggleSite(s.name)}
                    className={cx(
                      "flex w-full items-center gap-3 px-3.5 py-2.5 text-left text-[14px] transition-colors hover:bg-subtle",
                      checked && "bg-accent-soft/40",
                    )}
                  >
                    <span
                      className={cx(
                        "flex size-4 shrink-0 items-center justify-center rounded-[4px] border transition-colors",
                        checked ? "border-accent bg-accent text-white" : "border-line-strong bg-surface",
                      )}
                    >
                      {checked && <Check aria-hidden className="size-3 stroke-[2.5]" />}
                    </span>
                    <div className="min-w-0 flex-1">
                      <div className="flex items-center gap-2">
                        <span className="truncate font-medium text-text">{siteTitle(s)}</span>
                        {s.displayName && (
                          <span className="truncate font-mono text-[12px] text-faint">{s.name}</span>
                        )}
                      </div>
                    </div>
                    {otherGroup && (
                      <span className="shrink-0 rounded-full border border-line bg-subtle px-2 py-0.5 text-[11.5px] text-muted">
                        In {otherGroup}
                      </span>
                    )}
                  </button>
                </li>
              );
            })}
          </ul>
        </div>
      </form>
    </Dialog>
  );
}

/** Small badge for PROD / STG / DEV environments. */
export function EnvBadge({ env }: { env: { label: string; tone: "prod" | "stg" | "dev" } }) {
  const styles = {
    prod: "border-ok-line bg-ok-soft text-ok",
    stg: "border-warn-line bg-warn-soft text-warn",
    dev: "border-line bg-subtle text-muted",
  }[env.tone];
  return (
    <span className={cx("shrink-0 rounded-[5px] border px-1.5 py-0.5 text-[10.5px] font-semibold tracking-wider", styles)}>
      {env.label}
    </span>
  );
}
