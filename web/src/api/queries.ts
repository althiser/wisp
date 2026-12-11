import { useEffect, useState } from "react";
import { api, requestSentAt, stream } from "./client";
import { getData, invalidate, setData, useQuery } from "./store";
import { storePostgresServer } from "./pgversions";
import type { PostgresServer } from "./types";
import type { BackupsOverview, Cloudflare, GitHub, Https, Import, SiteBackups, DatabaseEvent, Deploy, Postgres, PublicEvent, PublicHost, Redis, RedisEvent, Site, SiteDatabase, StatsEvent, SystemInfo, UpdateStatus } from "./types";

// Cache keys, in one place.
export const keys = {
  sites: "sites",
  site: (n: string) => `site:${n}`,
  deploys: (n: string) => `deploys:${n}`,
  deploy: (id: string) => `deploy:${id}`,
  releases: (n: string) => `releases:${n}`,
  env: (n: string) => `env:${n}`,
  system: "system",
  update: "update",
  settings: "settings",
  postgres: "postgres",
  database: (n: string) => `database:${n}`,
  redis: (n: string) => `redis:${n}`,
  storage: (n: string) => `storage:${n}`,
  backups: "backups",
  siteBackups: (n: string) => `backups:${n}`,
  backupFiles: (n: string) => `backupfiles:${n}`,
  cloudflare: "cloudflare",
  https: "https",
  publicHosts: (n: string) => `public:${n}`,
  github: "github",
  githubRepos: "github:repos",
  githubBranches: (fullName: string) => `github:branches:${fullName}`,
  exportSummary: "secrets:export",
  docker: "docker",
  iis: "iis",
  imports: "imports",
  importById: (id: string) => `import:${id}`,
};

export const useSites = () => useQuery(keys.sites, api.sites);
export const useSite = (name: string) => useQuery(keys.site(name), () => api.site(name));
/** A site that may not exist yet; null name: not asked for. */
export const useSiteIf = (name: string | null) => useQuery(name ? keys.site(name) : null, () => api.site(name!));
export const useDeploys = (name: string) => useQuery(keys.deploys(name), () => api.deploys(name));
export const useDeploy = (name: string, id: string) => useQuery(keys.deploy(id), () => api.deployById(name, id));
export const useReleases = (name: string) => useQuery(keys.releases(name), () => api.releases(name));
export const useEnv = (name: string) => useQuery(keys.env(name), () => api.env(name));
export const useSystem = () => useQuery(keys.system, api.system);
export const useUpdateStatus = () => useQuery(keys.update, api.updateStatus);
export const useSettings = () => useQuery(keys.settings, api.settings);
export const usePostgres = () => useQuery(keys.postgres, api.postgres);
export const useDatabase = (name: string) => useQuery(keys.database(name), () => api.database(name));
export const useRedis = (name: string) => useQuery(keys.redis(name), () => api.redis(name));
/** The site's storage folder and its size; null name: not asked for yet. */
export const useStorage = (name: string | null) => useQuery(name ? keys.storage(name) : null, () => api.storage(name!));
export const useBackups = () => useQuery(keys.backups, api.backups);
export const useSiteBackups = (name: string | null) => useQuery(name ? keys.siteBackups(name) : null, () => api.siteBackups(name!));
export const useCloudflare = () => useQuery(keys.cloudflare, api.cloudflare);
export const usePublicHosts = (name: string | null) =>
  useQuery(name ? keys.publicHosts(name) : null, () => api.publicHosts(name!).then((r) => r.hostnames));
export const useHttps = () => useQuery(keys.https, api.https);
export const useGitHub = () => useQuery(keys.github, api.github);
/** Only asked for while GitHub is connected (409 otherwise). */
export const useGitHubRepos = (enabled: boolean) => useQuery(enabled ? keys.githubRepos : null, api.githubRepos);
export const useGitHubBranches = (fullName: string | null) =>
  useQuery(fullName ? keys.githubBranches(fullName) : null, () => {
    const [owner, repo] = fullName!.split("/");
    return api.githubBranches(owner!, repo!);
  });
export const useDocker = () => useQuery(keys.docker, api.docker);
export const useImports = () => useQuery(keys.imports, api.imports);
export const useIIS = () => useQuery(keys.iis, api.iis);
/** One import; `null` once its record was forgotten (Done with Docker, Remove this import). */
export const useImport = (id: string | null) => useQuery<Import | null>(id ? keys.importById(id) : null, () => api.importById(id!));
export const useBackupFiles = (name: string | null) => useQuery(name ? keys.backupFiles(name) : null, () => api.backupFiles(name!));

export interface DomainAddress {
  url: string;
  /** Public through Cloudflare (https, no port), else the address on this PC / the local network. */
  public: boolean;
}

/**
 * Address of a custom domain. A name NextServer made public through
 * Cloudflare is https://name: Cloudflare serves it on 443 and the tunnel
 * reaches the sites port whatever it is. Any other name is the address on
 * this PC, with the sites port when it isn't 80.
 */
export function useDomainAddress(): (domain: string) => DomainAddress {
  const port = useSystem().data?.proxyPort ?? 80;
  const records = useCloudflare().data?.records;
  return (d) => {
    const h = d.toLowerCase().replace(/\.$/, "");
    if (records?.some((r) => r.hostname === h)) return { url: `https://${h}`, public: true };
    return { url: `http://${h}${port === 80 ? "" : `:${port}`}`, public: false };
  };
}

/** The sites port, when it isn't 80 (null while unknown or 80). */
export function useOddProxyPort(): number | null {
  const port = useSystem().data?.proxyPort;
  return port && port !== 80 ? port : null;
}

// When the last live event for each site and deploy arrived. A response to
// a request sent before that is older than what the event said.
const lastEvent = new Map<string, number>();

function overtaken(key: string, o: object): boolean {
  const sent = requestSentAt(o);
  const ev = lastEvent.get(key);
  return sent !== undefined && ev !== undefined && ev >= sent;
}

/** Put a site object everywhere it is cached. */
export function storeSite(site: Site, fromEvent = false): void {
  const key = keys.site(site.name);
  if (fromEvent) lastEvent.set(key, performance.now());
  else if (overtaken(key, site)) return;
  setData(key, site);
  setData<Site[]>(keys.sites, (list) => {
    if (!list) return list;
    const i = list.findIndex((s) => s.name === site.name);
    if (i === -1) return [...list, site].sort((a, b) => a.name.localeCompare(b.name));
    const next = list.slice();
    next[i] = site;
    return next;
  });
}

export function storeDeploy(d: Deploy, fromEvent = false): void {
  if (fromEvent) lastEvent.set(keys.deploy(d.id), performance.now());
  else if (overtaken(keys.deploy(d.id), d)) return;
  const before = getData<Deploy>(keys.deploy(d.id));
  setData(keys.deploy(d.id), d);
  // A finished deploy can add or prune releases (rollback targets).
  if (d.status === "succeeded" && before?.status !== "succeeded") invalidate(keys.releases(d.site));
  setData<{ deploys: Deploy[]; hasMore: boolean }>(keys.deploys(d.site), (page) => {
    if (!page) return page;
    const i = page.deploys.findIndex((x) => x.id === d.id);
    if (i === -1) return { ...page, deploys: [d, ...page.deploys].sort((a, b) => b.number - a.number) };
    const deploys = page.deploys.slice();
    deploys[i] = d;
    return { ...page, deploys };
  });
}

/** The built-in database server's state, from an event or an action's response. */
export function storePostgres(p: Postgres, fromEvent = false): void {
  if (fromEvent) lastEvent.set(keys.postgres, performance.now());
  else if (overtaken(keys.postgres, p)) return;
  setData(keys.postgres, p);
}

/** The Cloudflare connection, from an event or an action's response. */
export function storeCloudflare(c: Cloudflare, fromEvent = false): void {
  if (fromEvent) lastEvent.set(keys.cloudflare, performance.now());
  else if (overtaken(keys.cloudflare, c)) return;
  setData(keys.cloudflare, c);
}

/** The GitHub connection, from an event or an action's response. A newly read repository list is fetched again. */
export function storeGitHub(g: GitHub, fromEvent = false): void {
  if (fromEvent) lastEvent.set(keys.github, performance.now());
  else if (overtaken(keys.github, g)) return;
  const before = getData<GitHub>(keys.github);
  setData(keys.github, g);
  if (g.state !== "connected") setData(keys.githubRepos, undefined);
  else if (before?.state !== "connected" || before.reposCheckedAt !== g.reposCheckedAt) invalidate(keys.githubRepos);
}

/** All of a site's public hostnames (from an event). */
export function storePublicHosts(site: string, hostnames: PublicHost[]): void {
  lastEvent.set(keys.publicHosts(site), performance.now());
  setData(keys.publicHosts(site), hostnames);
  invalidate(keys.cloudflare);
}

/** One hostname from an action's response, unless an event already said something newer. */
export function storePublicHost(site: string, h: PublicHost): void {
  if (overtaken(keys.publicHosts(site), h)) return;
  setData<PublicHost[]>(keys.publicHosts(site), (list) => list?.map((x) => (x.hostname === h.hostname ? h : x)));
  if (h.state === "public" || h.state === "checking" || h.state === "available") invalidate(keys.cloudflare);
}

/** A site's database (or null). `value` is the response wrapper, so it can be checked against newer events. */
export function storeDatabase(site: string, value: SiteDatabase, fromEvent = false): void {
  const key = keys.database(site);
  if (fromEvent) lastEvent.set(key, performance.now());
  else if (overtaken(key, value)) return;
  setData(key, value);
}

/** A site's Redis, from an event or an action's response. */
export function storeRedis(site: string, r: Redis, fromEvent = false): void {
  const key = keys.redis(site);
  if (fromEvent) lastEvent.set(key, performance.now());
  else if (overtaken(key, r)) return;
  setData(key, r);
}

/** A site's backup state, from an event or an action's response; also kept in the overview. */
export function storeSiteBackups(d: SiteBackups, fromEvent = false): void {
  const key = keys.siteBackups(d.site);
  if (fromEvent) lastEvent.set(key, performance.now());
  else if (overtaken(key, d)) return;
  const before = getData<SiteBackups>(key);
  setData(key, d);
  setData<BackupsOverview>(keys.backups, (o) => {
    if (!o) return o;
    // The overview carries 5 runs per site.
    const short = { ...d, runs: d.runs.slice(0, 5) };
    const i = o.sites.findIndex((x) => x.site === d.site);
    const sites = o.sites.slice();
    if (i === -1) sites.push(short);
    else sites[i] = short;
    return { ...o, sites, password: { ...o.password, set: d.passwordSet } };
  });
  // A finished job may have added or removed files at the destination.
  if (before?.active && !d.active) invalidate(keys.backupFiles(d.site));
  // A finished restore may have changed the site's settings, database, Redis and storage.
  if (before?.active?.kind === "restore" && !d.active) {
    invalidate(keys.env(d.site));
    invalidate(keys.database(d.site));
    invalidate(keys.redis(d.site));
    invalidate(keys.storage(d.site));
  }
  // The backup password was set or changed: which files match it changes too.
  if (before && before.passwordSet !== d.passwordSet) invalidate(keys.backupFiles(d.site));
}

/** An import from an event or an action's response; also kept in the list. */
export function storeImport(i: Import, fromEvent = false): void {
  const key = keys.importById(i.id);
  if (fromEvent) lastEvent.set(key, performance.now());
  else if (overtaken(key, i)) return;
  setData(key, i);
  setData<Import[]>(keys.imports, (list) => {
    if (!list) return list;
    const k = list.findIndex((x) => x.id === i.id);
    if (k === -1) return [...list, i];
    const next = list.slice();
    next[k] = i;
    return next;
  });
}

/** The import's record was forgotten: screens showing it see `null`. */
export function forgetImport(id: string): void {
  lastEvent.set(keys.importById(id), performance.now());
  setData<Import | null>(keys.importById(id), null);
  setData<Import[]>(keys.imports, (list) => list?.filter((x) => x.id !== id));
}

function removeSite(name: string): void {
  setData<Site[]>(keys.sites, (list) => list?.filter((s) => s.name !== name));
  setData(keys.site(name), undefined);
  setData(keys.database(name), undefined);
  setData(keys.redis(name), undefined);
  setData(keys.publicHosts(name), undefined);
  setData(keys.siteBackups(name), undefined);
  setData<BackupsOverview>(keys.backups, (o) => (o ? { ...o, sites: o.sites.filter((s) => s.site !== name) } : o));
}

function applyStats(ev: StatsEvent): void {
  const patchOne = (s: Site): Site => {
    const st = ev.sites.find((x) => x.name === s.name);
    if (!st) return s;
    const process = s.process ? { ...s.process, memoryBytes: st.memoryBytes, cpuPercent: st.cpuPercent } : s.process;
    // Only running processes are listed; the others keep their numbers (null/0).
    const processes = st.processes?.length && s.processes?.length
      ? s.processes.map((p) => {
          const n = st.processes!.find((x) => x.name === p.name);
          return n ? { ...p, memoryBytes: n.memoryBytes, cpuPercent: n.cpuPercent } : p;
        })
      : s.processes;
    if (process === s.process && processes === s.processes) return s;
    return { ...s, process, processes };
  };
  setData<Site[]>(keys.sites, (list) => list?.map(patchOne));
  for (const st of ev.sites) {
    const s = getData<Site>(keys.site(st.name));
    if (s) setData(keys.site(st.name), patchOne(s));
  }
}

/**
 * Subscribes to /api/events for as long as the signed-in app is mounted.
 * Returns whether the connection is currently down (after a grace period),
 * so the shell can say so.
 */
export function useLiveEvents(): boolean {
  const [down, setDown] = useState(false);

  useEffect(() => {
    let timer: number | undefined;
    let first = true;
    const close = stream("/events", {
      open: () => {
        window.clearTimeout(timer);
        timer = undefined;
        setDown(false);
        // Nothing is replayed, so refresh whatever is on screen after a gap.
        if (!first) invalidate();
        first = false;
      },
      error: () => {
        if (timer === undefined) timer = window.setTimeout(() => setDown(true), 4000);
      },
      site: (d) => storeSite(d as Site, true),
      "site.deleted": (d) => removeSite((d as { name: string }).name),
      stats: (d) => applyStats(d as StatsEvent),
      deploy: (d) => storeDeploy(d as Deploy, true),
      system: (d) => setData(keys.system, d as SystemInfo),
      update: (d) => setData(keys.update, d as UpdateStatus),
      postgres: (d) => storePostgres(d as Postgres, true),
      postgres_server: (d) => storePostgresServer(d as PostgresServer),
      database: (d) => {
        const e = d as DatabaseEvent;
        storeDatabase(e.site, { database: e.database }, true);
        if (!e.database) invalidate(keys.backups);
      },
      backup: (d) => storeSiteBackups(d as SiteBackups, true),
      redis: (d) => {
        const e = d as RedisEvent;
        storeRedis(e.site, e.redis, true);
      },
      cloudflare: (d) => storeCloudflare(d as Cloudflare, true),
      github: (d) => storeGitHub(d as GitHub, true),
      https: (d) => setData(keys.https, d as Https),
      import: (d) => storeImport(d as Import, true),
      "import.deleted": (d) => forgetImport((d as { id: string }).id),
      public: (d) => {
        const e = d as PublicEvent;
        storePublicHosts(e.site, e.hostnames);
      },
    });
    return () => {
      window.clearTimeout(timer);
      close();
    };
  }, []);

  return down;
}
