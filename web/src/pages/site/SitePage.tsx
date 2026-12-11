import { useMemo, useState } from "react";
import { Link, Route, Switch, useLocation, useSearch } from "wouter";
import { ArrowLeft, ArrowUpRight, Layers, Pencil, TriangleAlert } from "lucide-react";
import { useDomainAddress, useSite, useSites } from "../../api/queries";
import type { Site } from "../../api/types";
import { ButtonLink, LoadError, Notice, Skeleton, StatusLabel, cx } from "../../components/ui";
import { SiteLabelDialog, siteTitle } from "../../components/SiteLabelDialog";
import { displayUrl, useNow } from "../../lib/format";
import { siteStatus } from "../../lib/status";
import { Overview } from "./Overview";
import { Deploys } from "./Deploys";
import { DeployDetail } from "./DeployDetail";
import { Logs } from "./Logs";
import { Environment } from "./Environment";
import { SiteSettings } from "./SiteSettings";
import { Database } from "./Database";
import { Backups } from "./Backups";
import { ImportBanner } from "../../components/ImportBanner";

const tabs = [
  { path: "/", label: "Overview" },
  { path: "/deploys", label: "Deploys" },
  { path: "/logs", label: "Logs" },
  { path: "/environment", label: "Environment" },
  { path: "/database", label: "Database" },
  { path: "/backups", label: "Backups" },
  { path: "/settings", label: "Settings" },
];

export function SitePage({ name }: { name: string }) {
  const site = useSite(name);

  if (!site.data) {
    if (site.error?.code === "not_found") {
      return (
        <div className="flex flex-col items-center gap-4 py-24 text-center">
          <h1 className="text-xl font-semibold">There's no site called “{name}”</h1>
          <Link href="~/" className="text-sm font-medium text-accent-text hover:underline">
            Go to your sites
          </Link>
        </div>
      );
    }
    if (site.error) return <LoadError message={site.error.message} onRetry={() => void site.reload()} />;
    return (
      <div aria-label="Loading site">
        <Skeleton className="mb-6 h-4 w-16" />
        <Skeleton className="mb-3 h-8 w-48" />
        <Skeleton className="mb-10 h-4 w-72" />
        <Skeleton className="h-40 w-full" />
      </div>
    );
  }

  return (
    <div>
      <SiteHeader site={site.data} />
      {site.data.import && <ImportBanner site={site.data} />}
      {site.data.source.kind === "folder" && site.data.suggestedRepo && <LinkRepoNotice site={site.data} />}
      <TabBar />
      <div className="pt-6 sm:pt-8">
        <Switch>
          <Route path="/">
            <Overview site={site.data} />
          </Route>
          <Route path="/deploys">
            <Deploys site={site.data} />
          </Route>
          <Route path="/deploys/:id">{(p) => <DeployDetail site={site.data!} id={p.id} />}</Route>
          <Route path="/logs">
            <Logs site={site.data} />
          </Route>
          <Route path="/environment">
            <Environment site={site.data} />
          </Route>
          <Route path="/database">
            <Database site={site.data} />
          </Route>
          <Route path="/backups">
            <Backups site={site.data} />
          </Route>
          <Route path="/settings">
            <SiteSettings site={site.data} />
          </Route>
          <Route>
            <p className="py-16 text-center text-muted">Page not found.</p>
          </Route>
        </Switch>
      </div>
    </div>
  );
}

/** A folder site imported from Docker whose folder is a clone of a GitHub repo: offer to deploy from the repo instead. */
function LinkRepoNotice({ site }: { site: Site }) {
  const [loc] = useLocation();
  const search = useSearch();
  const s = site.suggestedRepo!;
  // Settings, opened from here, says the rest.
  if (loc === "/settings" && new URLSearchParams(search).has("link")) return null;
  return (
    <div className="mt-5">
      <Notice
        action={
          <ButtonLink href="/settings?link" size="sm" variant="primary">
            Link
          </ButtonLink>
        }
      >
        Link {s.repo}
        {s.branch ? ` (${s.branch})` : ""} for automatic deploys
      </Notice>
    </div>
  );
}

function SiteHeader({ site }: { site: Site }) {
  const now = useNow(1000);
  const status = siteStatus(site, now);
  const domainAddress = useDomainAddress();
  const sites = useSites();
  const [editingLabel, setEditingLabel] = useState(false);

  const existingGroups = useMemo(
    () =>
      Array.from(new Set((sites.data ?? []).map((s) => s.group?.trim()).filter((g): g is string => !!g))).sort((a, b) =>
        a.localeCompare(b),
      ),
    [sites.data],
  );

  const title = siteTitle(site);
  const hasCustomName = title !== site.name;

  // name.localhost as it is; a public domain as https://name; any other
  // domain as its address on this PC (with the sites port when not 80).
  const urls = [{ url: site.localUrl, public: false, local: false }, ...site.domains.map((d) => ({ ...domainAddress(d), local: true }))].map((a) => ({
    ...a,
    local: a.local && !a.public,
  }));
  return (
    <header>
      <div className="mb-4 flex flex-wrap items-center gap-2">
        <Link href="~/" className="inline-flex items-center gap-1.5 rounded-control text-sm font-medium text-muted hover:text-text">
          <ArrowLeft aria-hidden className="size-4" />
          Sites
        </Link>
        {site.group && (
          <>
            <span className="text-faint">/</span>
            <button
              type="button"
              onClick={() => setEditingLabel(true)}
              className="inline-flex items-center gap-1.5 rounded-full border border-line bg-subtle px-2.5 py-0.5 text-[12.5px] font-medium text-muted transition-colors hover:border-line-strong hover:text-text"
            >
              <Layers aria-hidden className="size-3 text-accent-text" />
              {site.group}
            </button>
          </>
        )}
      </div>
      <div className="flex flex-wrap items-baseline gap-x-3 gap-y-1">
        <h1 className="break-all text-2xl font-semibold sm:text-[28px]">{title}</h1>
        {hasCustomName && (
          <span className="rounded bg-subtle px-2 py-0.5 font-mono text-[13px] text-faint">{site.name}</span>
        )}
        <button
          type="button"
          onClick={() => setEditingLabel(true)}
          title="Rename or group site"
          className="inline-flex items-center gap-1 rounded-control px-2 py-1 text-[12.5px] font-medium text-muted transition-colors hover:bg-subtle hover:text-text"
        >
          <Pencil aria-hidden className="size-3.5" />
          <span>{site.group ? "Rename" : "Rename / Group"}</span>
        </button>
        <StatusLabel tone={status.tone} className="text-[15px]">
          {status.label}
        </StatusLabel>
      </div>
      {status.line && (
        <p className={cx("mt-1.5 flex items-center gap-1.5 text-[14.5px]", status.alert ? "font-medium text-bad" : "text-muted")}>
          {status.alert && <TriangleAlert aria-hidden className="size-4 shrink-0" />}
          {status.line}
        </p>
      )}
      <ul className="mt-3 flex flex-wrap gap-x-5 gap-y-1">
        {urls.map((u) => (
          <li key={u.url} className="flex items-baseline gap-1.5">
            <a
              href={u.url}
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex items-center gap-1 text-[14.5px] font-medium text-accent-text hover:underline break-all"
            >
              {u.public ? u.url : displayUrl(u.url)}
              <ArrowUpRight aria-hidden className="size-3.5 shrink-0" />
            </a>
            {u.local && <span className="text-[12.5px] text-faint">On this PC</span>}
          </li>
        ))}
      </ul>
      <SiteLabelDialog
        site={site}
        existingGroups={existingGroups}
        open={editingLabel}
        onClose={() => setEditingLabel(false)}
      />
    </header>
  );
}

function TabBar() {
  const [loc] = useLocation();
  const active = (p: string) => (p === "/" ? loc === "/" || loc === "" : loc === p || loc.startsWith(p + "/"));
  return (
    // On a phone the seven tabs sit in two rows of four columns (all
    // visible, no sideways scrolling); from sm up they sit side by side at
    // their natural width.
    <nav aria-label="Site" className="mt-6 border-b border-line">
      <ul className="grid grid-cols-4 sm:flex sm:justify-start sm:gap-1">
        {tabs.map((t) => (
          <li key={t.path} className="min-w-0">
            <Link
              href={t.path}
              aria-current={active(t.path) ? "page" : undefined}
              className={cx(
                "relative -mb-px flex h-10 w-full items-center justify-center whitespace-nowrap rounded-t-control px-0.5 text-[13px] font-medium transition-colors min-[400px]:text-sm sm:inline-flex sm:h-11 sm:w-auto sm:px-3",
                active(t.path)
                  ? "text-text after:absolute after:inset-x-1 after:bottom-0 after:h-0.5 after:rounded-full after:bg-accent sm:after:inset-x-2"
                  : "text-muted hover:text-text",
              )}
            >
              {t.label}
            </Link>
          </li>
        ))}
      </ul>
    </nav>
  );
}
