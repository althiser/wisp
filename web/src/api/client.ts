import { transport, type EventSourceLike } from "./transport";
import type {
  CopyRemoteRequest,
  ElsewhereResult,
  FileInspect,
  PreviousAddress,
  RemoteInspect,
  RestoreFileRequest,
  UploadedDump,
} from "./pgelsewhere";
import type {
  ObjectDef,
  QueryRequest,
  QueryResponse,
  RoleInfo,
  RolePasswordResult,
  RowEditPreview,
  RowEditRequest,
  RowEditResult,
  SchemaOverview,
  TableDetails,
  TableRowsRequest,
  TableRowsResponse,
} from "./pgbrowser";
import type {
  BackupFileList,
  BackupFileRef,
  BackupPassword,
  BackupSettings,
  BackupSignin,
  BackupsOverview,
  BackupTest,
  Cloudflare,
  CloudflareDiagnostics,
  CloudflareRoutes,
  DisconnectResult,
  DomainHttps,
  DomainHttpsBody,
  Https,
  HttpsCertificate,
  HttpsPatch,
  ServerCertBody,
  SiteHttps,
  PublicHost,
  PurgeCacheResult,
  UpdateStatus,
  CreateSiteBody,
  Deploy,
  CommandCheck,
  GitHubTag,
  DockerPlanResponse,
  GitHubAccess,
  DockerStatus,
  DockerDatabase,
  Import,
  StartImportBody,
  IISStatus,
  IISSite,
  StartIISImportBody,
  RestoreBody,
  RestorePlan,
  RestoreSiteBody,
  SiteBackups,
  SiteBackupSettingsBody,
  EnablePostgresBody,
  Postgres,
  PostgresServer,
  PostgresServers,
  PostgresDatabases,
  MoveResult,
  ExtensionPack,
  PackPlan,
  Database,
  Redis,
  RequirementInstall,
  SiteRequirements,
  SiteDatabase,
  EnvList,
  EnvImportResult,
  EnvPatchResult,
  ExportSummary,
  GitHub,
  GitHubBranches,
  GitHubRepo,
  ImportPreview,
  Inspection,
  LogLine,
  ParsedEnv,
  ReleaseListItem,
  Session,
  Settings,
  Site,
  SiteRedirect,
  SiteStorage,
  SourceInput,
  SystemInfo,
  UpdateSiteBody,
} from "./types";

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly fields: Record<string, string> | null;

  constructor(status: number, code: string, message: string, fields: Record<string, string> | null = null) {
    super(message);
    this.status = status;
    this.code = code;
    this.fields = fields;
  }
}

const BASE = "/api";
let csrfToken = "";
const unauthListeners = new Set<() => void>();

/** Called when any request comes back 401 unauthenticated. */
export function onUnauthenticated(fn: () => void): () => void {
  unauthListeners.add(fn);
  return () => unauthListeners.delete(fn);
}

async function parseError(res: Response): Promise<ApiError> {
  try {
    const body = (await res.json()) as { error?: { code?: string; message?: string; fields?: Record<string, string> | null } };
    if (body.error?.code) {
      return new ApiError(res.status, body.error.code, body.error.message ?? "Something went wrong.", body.error.fields ?? null);
    }
  } catch {
    // fall through
  }
  if (res.status === 502 || res.status === 503 || res.status === 504) {
    return new ApiError(res.status, "unreachable", "NextServer isn't responding.");
  }
  return new ApiError(res.status, "internal", "Something went wrong.");
}

async function request<T>(method: string, path: string, body?: unknown, retried = false, signal?: AbortSignal): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (method !== "GET") headers["X-CSRF-Token"] = csrfToken;

  const t0 = performance.now();
  let res: Response;
  try {
    res = await transport().fetch(BASE + path, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      signal,
    });
  } catch (e) {
    if (e instanceof DOMException && e.name === "AbortError") {
      throw new ApiError(0, "cancelled", "Query stopped.");
    }
    throw new ApiError(0, "unreachable", "Can't reach NextServer.");
  }

  if (!res.ok) {
    const err = await parseError(res);
    if (err.code === "csrf_failed" && !retried) {
      await getSession();
      return request<T>(method, path, body, true, signal);
    }
    if (err.code === "unauthenticated") unauthListeners.forEach((fn) => fn());
    throw err;
  }
  if (res.status === 204) return undefined as T;
  const type = res.headers.get("Content-Type") ?? "";
  if (type.includes("application/json")) return mark((await res.json()) as T, t0);
  return (await res.text()) as T;
}

// When each response object's request was sent. Live events can overtake
// a response (a stop answers "stopping" after the "stopped" event already
// arrived), so the cache uses this to keep the newer event.
const sentAt = new WeakMap<object, number>();

function mark<T>(data: T, t0: number): T {
  if (data && typeof data === "object") {
    sentAt.set(data, t0);
    for (const k of ["site", "deploy", "cloudflare", "github"]) {
      const v = (data as Record<string, unknown>)[k];
      if (v && typeof v === "object") sentAt.set(v, t0);
    }
  }
  return data;
}

/** When the request that returned `o` was sent (performance.now()), if it came from the API. */
export function requestSentAt(o: object): number | undefined {
  return sentAt.get(o);
}

const get = <T>(path: string) => request<T>("GET", path);
const post = <T>(path: string, body: unknown = {}) => request<T>("POST", path, body);
const patch = <T>(path: string, body: unknown) => request<T>("PATCH", path, body);
const enc = encodeURIComponent;
const processParam = (process: string | null) => (process ? `&process=${enc(process)}` : "");

/** The live log stream of a site, optionally of one process ("web" or a background name). */
export const logStreamPath = (name: string, tail: number, process: string | null = null) =>
  `/sites/${enc(name)}/logs/stream?tail=${tail}${processParam(process)}`;

export async function getSession(): Promise<Session> {
  const s = await get<Session>("/session");
  csrfToken = s.csrfToken;
  return s;
}

async function withSession(p: Promise<Session>): Promise<Session> {
  const s = await p;
  csrfToken = s.csrfToken;
  return s;
}

export const api = {
  session: getSession,
  setup: (password: string) => withSession(post<Session>("/setup", { password })),
  login: (password: string) => withSession(post<Session>("/login", { password })),
  logout: () => post<void>("/logout"),
  changePassword: (current: string, next: string) => post<void>("/password", { current, new: next }),

  system: () => get<SystemInfo>("/system"),
  settings: () => get<Settings>("/settings"),
  updateSettings: (body: Partial<Omit<Settings, "logs">> & { logs?: Partial<Settings["logs"]> }) =>
    patch<Settings>("/settings", body),

  inspect: (source: SourceInput, rootDir: string | null = null) => post<Inspection>("/inspect", { source, rootDir }),
  parseEnv: (text: string) => post<ParsedEnv>("/env/parse", { text }),

  sites: () => get<{ sites: Site[] }>("/sites").then((r) => r.sites),
  site: (name: string) => get<Site>(`/sites/${enc(name)}`),
  createSite: (body: CreateSiteBody) => post<{ site: Site; deploy: Deploy }>("/sites", body),
  updateSite: (name: string, body: UpdateSiteBody) => patch<Site>(`/sites/${enc(name)}`, body),
  setSiteLabel: (name: string, body: { displayName?: string; group?: string }) =>
    request<Site>("PUT", `/sites/${enc(name)}/label`, body),
  setSiteRedirects: (name: string, redirects: Omit<SiteRedirect, "id">[]) =>
    request<Site>("PUT", `/sites/${enc(name)}/redirects`, { redirects }),
  renameGroup: (from: string, to: string) => post<void>("/site-groups/rename", { from, to }),
  deleteSite: (name: string, dropDatabase = false) =>
    request<void>("DELETE", `/sites/${enc(name)}`, { confirm: name, dropDatabase }),

  start: (name: string) => post<Site>(`/sites/${enc(name)}/start`),
  stop: (name: string) => post<Site>(`/sites/${enc(name)}/stop`),
  restart: (name: string) => post<Site>(`/sites/${enc(name)}/restart`),
  clearBuildCache: (name: string) => post<Site>(`/sites/${enc(name)}/clear-build-cache`),
  /** The site's storage folder (files kept between deploys) and its size. */
  storage: (name: string) => get<SiteStorage>(`/sites/${enc(name)}/storage`),
  /** Restarts one background process; the website and other processes are not touched. */
  restartProcess: (name: string, process: string) => post<Site>(`/sites/${enc(name)}/processes/${enc(process)}/restart`),
  /** Deploy latest; with tag, that tag (GitHub sites). */
  deploy: (name: string, tag?: string) => post<{ site: Site; deploy: Deploy }>(`/sites/${enc(name)}/deploy`, tag ? { tag } : {}),
  /** Try again: the latest deploy when it failed or was cancelled. */
  retryDeploy: (name: string, id: string) => post<{ site: Site; deploy: Deploy }>(`/sites/${enc(name)}/deploys/${enc(id)}/retry`),
  /** Where the release command and background processes would run, without saving. */
  checkCommands: (name: string, body: { releaseCommand?: string | null; releaseFolder?: string | null; backgroundProcesses?: { name?: string; folder?: string | null; command?: string }[] }) =>
    post<{ checks: CommandCheck[] }>(`/sites/${enc(name)}/check-commands`, body),
  redeploy: (name: string) => post<{ site: Site; deploy: Deploy }>(`/sites/${enc(name)}/redeploy`),
  rollback: (name: string, releaseId: string) =>
    post<{ site: Site; deploy: Deploy }>(`/sites/${enc(name)}/rollback`, { releaseId }),
  cancelDeploy: (name: string, id: string) => post<Deploy>(`/sites/${enc(name)}/deploys/${enc(id)}/cancel`),

  releases: (name: string) =>
    get<{ releases: ReleaseListItem[] }>(`/sites/${enc(name)}/releases`).then((r) => r.releases),
  deploys: (name: string, before?: number) =>
    get<{ deploys: Deploy[]; hasMore: boolean }>(
      `/sites/${enc(name)}/deploys?limit=20${before ? `&before=${before}` : ""}`,
    ),
  deployById: (name: string, id: string) => get<Deploy>(`/sites/${enc(name)}/deploys/${enc(id)}`),
  downloadDeployLog: (name: string, id: string) =>
    transport().download(`${BASE}/sites/${enc(name)}/deploys/${enc(id)}/log?download=1`),

  /** `process`: "web" for the website's lines, a background process name, or null for all. */
  tailLogs: (name: string, tail = 500, process: string | null = null) =>
    get<{ lines: LogLine[] }>(`/sites/${enc(name)}/logs?tail=${tail}${processParam(process)}`).then((r) => r.lines),
  searchLogs: (name: string, q: string, process: string | null = null) =>
    get<{ lines: LogLine[]; truncated: boolean }>(`/sites/${enc(name)}/logs?q=${enc(q)}&limit=1000${processParam(process)}`),
  downloadLogs: (name: string) => transport().download(`${BASE}/sites/${enc(name)}/logs/download`),

  env: (name: string) => get<EnvList>(`/sites/${enc(name)}/env`),
  revealEnv: (name: string, key: string) =>
    get<{ key: string; value: string }>(`/sites/${enc(name)}/env/${enc(key)}`).then((r) => r.value),
  patchEnv: (name: string, set: Record<string, string>, del: string[]) =>
    patch<EnvPatchResult>(`/sites/${enc(name)}/env`, { set, delete: del }),
  importEnvFiles: (name: string, overwrite = false) =>
    post<EnvImportResult>(`/sites/${enc(name)}/env/import-files`, { overwrite }),
  /** Replaces the example-file names the environment page hides. */
  setHiddenEnv: (name: string, names: string[]) => request<Site>("PUT", `/sites/${enc(name)}/env/hidden`, { names }),

  postgres: () => get<Postgres>("/postgres"),
  /** No body: the server reuses the defaults or the last attempt's values ("Check again", "Try again"). */
  enablePostgres: (body?: EnablePostgresBody) => request<Postgres>("POST", "/postgres/enable", body),
  disablePostgres: () => post<Postgres>("/postgres/disable"),
  restartPostgres: () => post<Postgres>("/postgres/restart"),
  movePostgres: (dataDir: string) => post<Postgres>("/postgres/move", { dataDir }),

  database: (name: string) => get<SiteDatabase>(`/sites/${enc(name)}/database`),
  /** With `replace`, the site's own value for envKey is replaced (else 409 variable_exists). */
  createDatabase: (name: string, envKey?: string, replace = false) =>
    post<SiteDatabase>(`/sites/${enc(name)}/database`, { ...(envKey ? { envKey } : {}), ...(replace ? { replace: true } : {}) }),
  /** The connection string. Callers keep it in local state only; never cache or log it. */
  databaseConnection: (name: string) =>
    get<{ url: string }>(`/sites/${enc(name)}/database/connection`).then((r) => r.url),
  dropDatabase: (name: string, confirm: string) => request<void>("DELETE", `/sites/${enc(name)}/database`, { confirm }),

  // PostgreSQL versions and extension packs (docs/api.md 10.5).
  postgresServers: () => get<PostgresServers>("/postgres/servers"),
  /** Installs and starts another major version (202; progress comes as postgres_server events). */
  installPostgresServer: (major: number, port?: number) => post<PostgresServer>("/postgres/servers", { major, ...(port ? { port } : {}) }),
  postgresServerAction: (major: number, action: "start" | "stop" | "restart") => post<PostgresServer>(`/postgres/servers/${major}/${action}`),
  removePostgresServer: (major: number) => request<void>("DELETE", `/postgres/servers/${major}`),
  postgresDatabases: () => get<PostgresDatabases>("/postgres/databases"),
  /** 409 restart_required until confirmRestart; 409 pack_missing or move_failed change nothing. */
  moveDatabase: (name: string, major: number, confirmRestart = false) =>
    post<MoveResult>(`/postgres/databases/${enc(name)}/move`, { major, ...(confirmRestart ? { confirmRestart: true } : {}) }),
  dropOldDatabase: (major: number, name: string, confirm: string) =>
    request<void>("DELETE", `/postgres/old-databases/${major}/${enc(name)}`, { confirm }),
  extensionPacks: (major?: number) => get<{ packs: ExtensionPack[] }>(`/postgres/packs${major ? `?major=${major}` : ""}`).then((r) => r.packs),
  /** pack: a pack ID, or an extension name for the database's version. */
  planPack: (database: string, pack: string) => get<PackPlan>(`/postgres/databases/${enc(database)}/packs/${enc(pack)}/plan`),
  installPack: (database: string, pack: string, confirmRestart = false) =>
    post<Database>(`/postgres/databases/${enc(database)}/packs`, { pack, ...(confirmRestart ? { confirmRestart: true } : {}) }),

  redis: (name: string) => get<Redis>(`/sites/${enc(name)}/redis`),
  enableRedis: (name: string, maxMemoryMB?: number) => post<Redis>(`/sites/${enc(name)}/redis`, maxMemoryMB ? { maxMemoryMB } : {}),
  disableRedis: (name: string, keepData: boolean) => request<Redis>("DELETE", `/sites/${enc(name)}/redis`, { keepData }),
  restartRedis: (name: string) => post<Redis>(`/sites/${enc(name)}/redis/restart`),
  setRedisMemory: (name: string, maxMemoryMB: number) => request<Redis>("PATCH", `/sites/${enc(name)}/redis`, { maxMemoryMB }),

  // What an app needs (docs/api.md 5.9).
  requirements: (name: string) => get<SiteRequirements>(`/sites/${enc(name)}/requirements`),
  checkRequirements: (name: string) => post<SiteRequirements>(`/sites/${enc(name)}/requirements/check`),
  setRequirementNotNeeded: (name: string, id: string, notNeeded: boolean) =>
    post<SiteRequirements>(`/sites/${enc(name)}/requirements/not-needed`, { id, notNeeded }),
  useAnotherServer: (name: string, id: string, address: string, setting?: string) =>
    post<SiteRequirements>(`/sites/${enc(name)}/requirements/use-server`, { id, address, setting: setting ?? null }),
  useDockerCommand: (name: string, id: string) => post<SiteRequirements>(`/sites/${enc(name)}/requirements/use-command`, { id }),
  installRequirement: (id: string) => post<RequirementInstall>("/requirements/install", { id }),
  requirementInstalls: () => get<{ installs: RequirementInstall[] }>("/requirements/installs"),

  backups: () => get<BackupsOverview>("/backups"),
  updateBackupSettings: (body: BackupSettings) => request<BackupSettings>("PUT", "/backups/settings", body),
  /** Runs inside the service; a failed test is { ok: false, error }, not an exception. */
  testBackupDestination: (destination: string) => post<BackupTest>("/backups/test", { destination }),
  /** The password is sent once and never comes back. */
  saveBackupSignin: (server: string, username: string, password: string) =>
    request<BackupSignin>("PUT", `/backups/signins/${enc(server)}`, { username, password }),
  deleteBackupSignin: (server: string) => request<void>("DELETE", `/backups/signins/${enc(server)}`),
  /** The password is sent once and never comes back. */
  setBackupPassword: (password: string) => request<BackupPassword>("PUT", "/backups/password", { password }),
  /** Reads a backup file anywhere the service can reach, for restoring it as a new site. */
  inspectBackup: (path: string, password?: string) => post<RestorePlan>("/backups/inspect", { path, ...(password ? { password } : {}) }),
  restoreSite: (body: RestoreSiteBody) => post<SiteBackups>("/backups/restore-site", body),
  siteBackups: (name: string) => get<SiteBackups>(`/sites/${enc(name)}/backups`),
  updateSiteBackupSettings: (name: string, body: SiteBackupSettingsBody) =>
    request<SiteBackups>("PUT", `/sites/${enc(name)}/backups/settings`, body),
  backUpNow: (name: string) => post<SiteBackups>(`/sites/${enc(name)}/backups`),
  backupFiles: (name: string) => get<BackupFileList>(`/sites/${enc(name)}/backups/files`),
  /** What a restore would do. Changes nothing. */
  restorePlan: (name: string, ref: BackupFileRef, password?: string) =>
    post<RestorePlan>(`/sites/${enc(name)}/backups/plan`, { ...ref, ...(password ? { password } : {}) }),
  restore: (name: string, ref: BackupFileRef, body: RestoreBody) =>
    post<SiteBackups>(`/sites/${enc(name)}/restore`, { ...ref, ...body }),

  cloudflare: () => get<Cloudflare>("/cloudflare"),
  /** A browser sign-in; `domain` to connect that domain again, `site` + `hostname` to make that name public once connected. */
  connectCloudflare: (body?: { domain?: string; site?: string; hostname?: string }) => post<Cloudflare>("/cloudflare/connect", body ?? {}),
  /** Check connection: read-only, no secrets. */
  cloudflareDiagnostics: () => get<CloudflareDiagnostics>("/cloudflare/diagnostics"),
  cancelCloudflareSignIn: () => post<Cloudflare>("/cloudflare/connect/cancel"),
  /** The token is sent once and never comes back. */
  saveCloudflareToken: (token: string) => post<Cloudflare>("/cloudflare/token", { token }),
  restartCloudflare: () => post<Cloudflare>("/cloudflare/restart"),
  updateCloudflare: () => post<Cloudflare>("/cloudflare/update"),
  disconnectCloudflare: () => post<DisconnectResult>("/cloudflare/disconnect"),
  dismissLeftover: (name: string) => request<void>("DELETE", `/cloudflare/leftovers/${enc(name)}`),
  cloudflareRoutes: () => get<CloudflareRoutes>("/cloudflare/routes"),
  publicHosts: (site: string) => get<{ hostnames: PublicHost[] }>(`/sites/${enc(site)}/public`),
  makePublic: (site: string, host: string, confirm?: string) =>
    post<PublicHost>(`/sites/${enc(site)}/public/${enc(host)}`, confirm ? { confirm } : {}),
  removePublic: (site: string, host: string) => request<PublicHost>("DELETE", `/sites/${enc(site)}/public/${enc(host)}`),
  checkPublic: (site: string, host: string) => post<PublicHost>(`/sites/${enc(site)}/public/${enc(host)}/check`),
  purgePublicCache: (site: string, host: string) => post<PurgeCacheResult>(`/sites/${enc(site)}/public/${enc(host)}/purge-cache`),

  updateStatus: () => get<UpdateStatus>("/system/update"),
  checkUpdate: () => post<UpdateStatus>("/system/update/check"),
  installUpdate: () => post<UpdateStatus>("/system/update/install"),

  https: () => get<Https>("/https"),
  /** Turning on, or a new port or address, binds first: a taken port is 409 port_in_use naming the holder. */
  updateHttps: (body: HttpsPatch) => patch<Https>("/https", body),
  /** Certificates in Local Computer, Personal (filtered to hostname when given). */
  storeCertificates: (hostname?: string) =>
    get<{ hostname: string; certificates: HttpsCertificate[] }>(
      hostname ? `/https/store-certificates?hostname=${enc(hostname)}` : "/https/store-certificates",
    ).then((r) => r.certificates),
  addServerCertificate: (body: ServerCertBody) => post<Https>("/https/certificates", body),
  removeServerCertificate: (id: string) => request<Https>("DELETE", `/https/certificates/${enc(id)}`),
  siteHttps: (site: string) => get<SiteHttps>(`/sites/${enc(site)}/https`),
  setSiteRedirect: (site: string, redirect: boolean) => patch<SiteHttps>(`/sites/${enc(site)}/https`, { redirect }),
  /** A PFX goes as base64 with its password; neither it nor a key is ever sent back. */
  setDomainHttps: (site: string, hostname: string, body: DomainHttpsBody) =>
    request<DomainHttps>("PUT", `/sites/${enc(site)}/https/${enc(hostname)}`, body),

  github: () => get<GitHub>("/github"),
  /** Starts the device sign-in, or starts it again with a new code. */
  connectGitHub: () => post<GitHub>("/github/connect"),
  cancelGitHubSignIn: () => post<GitHub>("/github/connect/cancel"),
  /** The token is sent once and never comes back. */
  saveGitHubToken: (token: string) => post<GitHub>("/github/token", { token }),
  refreshGitHub: () => post<GitHub>("/github/refresh"),
  disconnectGitHub: () => post<GitHub>("/github/disconnect"),
  githubRepos: () => get<{ repos: GitHubRepo[] }>("/github/repos").then((r) => r.repos),
  githubBranches: (owner: string, repo: string) => get<GitHubBranches>(`/github/repos/${enc(owner)}/${enc(repo)}/branches`),
  githubTags: (owner: string, repo: string, pattern: string) =>
    get<{ pattern: string; tags: GitHubTag[] }>(`/github/repos/${enc(owner)}/${enc(repo)}/tags?pattern=${encodeURIComponent(pattern)}`),

  exportSummary: () => get<ExportSummary>("/secrets/export"),
  /** Builds the encrypted file and saves it as a download. The passphrase is never kept. */
  exportSecrets: (passphrase: string) => postDownload("/secrets/export", { passphrase }, "nextserver-secrets.nxsecrets"),
  /** `file` is the export's bytes in base64. Changes nothing. */
  previewImport: (file: string, passphrase: string) => post<ImportPreview>("/secrets/import/preview", { file, passphrase }),
  applyImport: (file: string, passphrase: string) => post<ImportPreview>("/secrets/import", { file, passphrase }),

  /** Docker on this PC and its compose projects. Docker not running is a normal answer, not an error. */
  docker: () => get<DockerStatus>("/docker"),
  /** Scans one compose project (runs the database checks, a few seconds). Changes nothing. */
  dockerPlan: (project: string) => post<DockerPlanResponse>("/docker/plan", { project }),
  /** Checks a GitHub repo's access again for the review (after Connect GitHub or Choose your repos). */
  dockerGitHub: (repo: string, branch: string | null, commit: string | null) => post<GitHubAccess>("/docker/github", { repo, branch, commit }),
  imports: () => get<{ imports: Import[] }>("/imports").then((r) => r.imports),
  importById: (id: string) => get<Import>(`/imports/${enc(id)}`),
  startImport: (body: StartImportBody) => post<Import>("/imports", body),
  /** IIS and PM2 on this server: every IIS site's plan. No IIS is a normal answer (state not_installed). */
  iis: () => get<IISStatus>("/iis"),
  /** Plans one IIS site again (the review). */
  iisPlan: (site: string) => post<IISSite>("/iis/plan", { site }),
  startIISImport: (body: StartIISImportBody) => post<Import>("/imports", body),
  switchOver: (id: string, confirm: string) => post<Import>(`/imports/${enc(id)}/switch-over`, { confirm }),
  switchBack: (id: string) => post<Import>(`/imports/${enc(id)}/switch-back`),
  retryImport: (id: string) => post<Import>(`/imports/${enc(id)}/retry`),
  /** "Check again": checks a switched import's domains once more (waits for the checks). */
  checkImport: (id: string) => post<Import>(`/imports/${enc(id)}/check`),
  /** "Done with Docker" / "Done with IIS": forgets the record. Nothing in Docker, IIS, PM2 or NextServer changes. */
  doneWithDocker: (id: string) => post<void>(`/imports/${enc(id)}/done`),
  /** "Remove this import": deletes the site the import made and its database. Docker is not touched. */
  removeImport: (id: string, confirm: string) => request<void>("DELETE", `/imports/${enc(id)}`, { confirm }),
  /** The Docker container holding an imported site's database (404 when the site has no import record). */
  dockerDatabase: (name: string) => get<DockerDatabase>(`/sites/${enc(name)}/docker-database`),
  /** "Copy the database from Docker": copies it into the site's database again. Waits for the copy. */
  copyDockerDatabase: (name: string) => post<DockerDatabase>(`/sites/${enc(name)}/docker-database/copy`),

  // Database browser & standalone databases (SPEC section 23).
  createStandaloneDatabase: (name: string, server?: number) =>
    post<{ database: import("./types").PostgresDatabaseRow; url: string }>("/postgres/databases", { name, ...(server ? { server } : {}) }),
  deleteStandaloneDatabase: (name: string, confirm: string) =>
    request<{ deleted: boolean }>("DELETE", `/postgres/databases/${enc(name)}`, { confirm }),
  setDatabaseOffline: (name: string, offline: boolean) =>
    post<Database>(`/postgres/databases/${enc(name)}/offline`, { offline }),
  backupSingleDatabase: (name: string, format: "custom" | "sql" = "custom") =>
    postDownload(`/postgres/databases/${enc(name)}/backup`, { format }, `${name}.${format === "sql" ? "sql" : "dump"}`),
  dbOverview: (server: number, db: string, asAdmin: boolean) =>
    get<SchemaOverview>(`/postgres/servers/${server}/databases/${enc(db)}/overview${asAdmin ? "?asAdmin=1" : ""}`),
  dbTableDetails: (server: number, db: string, schema: string, table: string, asAdmin: boolean) =>
    get<TableDetails>(`/postgres/servers/${server}/databases/${enc(db)}/tables/${enc(schema)}/${enc(table)}${asAdmin ? "?asAdmin=1" : ""}`),
  dbTableRows: (server: number, db: string, schema: string, table: string, req: TableRowsRequest, asAdmin: boolean) =>
    post<TableRowsResponse>(`/postgres/servers/${server}/databases/${enc(db)}/tables/${enc(schema)}/${enc(table)}/rows${asAdmin ? "?asAdmin=1" : ""}`, req),
  dbPreviewRowEdit: (server: number, db: string, schema: string, table: string, req: RowEditRequest, asAdmin: boolean) =>
    post<RowEditPreview>(`/postgres/servers/${server}/databases/${enc(db)}/tables/${enc(schema)}/${enc(table)}/edit/preview${asAdmin ? "?asAdmin=1" : ""}`, req),
  dbApplyRowEdit: (server: number, db: string, schema: string, table: string, req: RowEditRequest, asAdmin: boolean) =>
    post<RowEditResult>(`/postgres/servers/${server}/databases/${enc(db)}/tables/${enc(schema)}/${enc(table)}/edit${asAdmin ? "?asAdmin=1" : ""}`, req),
  dbObjectDef: (server: number, db: string, kind: string, schema: string, name: string, asAdmin: boolean) =>
    get<ObjectDef>(`/postgres/servers/${server}/databases/${enc(db)}/objects/${enc(kind)}/${enc(schema)}/${enc(name)}${asAdmin ? "?asAdmin=1" : ""}`),
  dbExecuteQuery: (server: number, db: string, req: QueryRequest, asAdmin: boolean, signal?: AbortSignal) =>
    request<QueryResponse>("POST", `/postgres/servers/${server}/databases/${enc(db)}/query${asAdmin ? "?asAdmin=1" : ""}`, req, false, signal),
  dbListRoles: (server: number, db: string, asAdmin: boolean) =>
    get<{ roles: RoleInfo[] }>(`/postgres/servers/${server}/databases/${enc(db)}/roles${asAdmin ? "?asAdmin=1" : ""}`).then((r) => r.roles),
  dbCreateRole: (server: number, db: string, body: { name: string; password?: string; readOnly?: boolean }) =>
    post<RolePasswordResult>(`/postgres/servers/${server}/databases/${enc(db)}/roles`, body),
  dbResetRolePassword: (server: number, db: string, role: string, password?: string) =>
    post<RolePasswordResult>(`/postgres/servers/${server}/databases/${enc(db)}/roles/${enc(role)}/password`, { password: password ?? "" }),

  // Databases from elsewhere (SPEC section 24).
  inspectRemoteDatabase: (body: { remoteUrl?: string; siteName?: string; targetMajor?: number }) =>
    post<RemoteInspect>("/postgres/import/inspect-remote", body),
  copyRemoteDatabase: (body: CopyRemoteRequest) =>
    post<ElsewhereResult>("/postgres/import/copy-remote", body),
  uploadDumpFile: async (file: File): Promise<UploadedDump> => {
    const form = new FormData();
    form.append("file", file);
    let res: Response;
    try {
      res = await transport().fetch(BASE + "/postgres/import/upload", {
        method: "POST",
        headers: { Accept: "application/json", "X-CSRF-Token": csrfToken },
        body: form,
      });
    } catch {
      throw new ApiError(0, "unreachable", "Can't reach NextServer.");
    }
    if (!res.ok) {
      const err = await parseError(res);
      if (err.code === "unauthenticated") unauthListeners.forEach((fn) => fn());
      throw err;
    }
    return (await res.json()) as UploadedDump;
  },
  inspectDumpFile: (path: string, targetMajor?: number) =>
    post<FileInspect>("/postgres/import/inspect-file", { path, ...(targetMajor ? { targetMajor } : {}) }),
  restoreDumpFile: (body: RestoreFileRequest) =>
    post<ElsewhereResult>("/postgres/import/restore-file", body),
  sitePreviousDatabase: (site: string) =>
    get<PreviousAddress>(`/sites/${enc(site)}/database/previous`),
  switchBackPreviousDatabase: (site: string) =>
    post<{ switchedBack: boolean }>(`/sites/${enc(site)}/database/previous/switch-back`),
  forgetPreviousDatabase: (site: string) =>
    request<{ deleted: boolean }>("DELETE", `/sites/${enc(site)}/database/previous`),
};

/**
 * A POST whose answer is a file: saved through a temporary link with the
 * name from Content-Disposition. Errors come back as JSON like any other.
 */
async function postDownload(path: string, body: unknown, fallbackName: string): Promise<string> {
  let res: Response;
  try {
    res = await transport().fetch(BASE + path, {
      method: "POST",
      headers: { Accept: "application/octet-stream, application/json", "Content-Type": "application/json", "X-CSRF-Token": csrfToken },
      body: JSON.stringify(body),
    });
  } catch {
    throw new ApiError(0, "unreachable", "Can't reach NextServer.");
  }
  if (!res.ok) {
    const err = await parseError(res);
    if (err.code === "unauthenticated") unauthListeners.forEach((fn) => fn());
    throw err;
  }
  const cd = res.headers.get("Content-Disposition") ?? "";
  const m = /filename\*=UTF-8''([^;]+)|filename="?([^";]+)"?/i.exec(cd);
  const name = m ? decodeURIComponent(m[1] ?? m[2]!) : fallbackName;
  const blob = await res.blob();
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 10_000);
  return name;
}

// ---- Server-sent events -------------------------------------------------

export type StreamHandlers = Record<string, (data: unknown) => void> & {
  open?: () => void;
  error?: () => void;
};

/**
 * Opens an SSE stream and parses each named event's JSON payload.
 * EventSource reconnects by itself; `open` fires on every (re)connect.
 */
export function stream(path: string, handlers: StreamHandlers): () => void {
  let stopped = false;
  let es: EventSourceLike | null = null;
  let retry: number | undefined;

  const connect = () => {
    const source = transport().events(BASE + path);
    es = source;
    source.onopen = () => handlers.open?.();
    source.onerror = () => {
      handlers.error?.();
      // EventSource retries network drops itself, but gives up for good on
      // an HTTP error (401 after the session expired, 404, 5xx). Find out
      // whether we were signed out; otherwise try again shortly.
      if (source.readyState !== 2 || stopped) return;
      void getSession()
        .then((s) => {
          if (!s.authenticated) unauthListeners.forEach((fn) => fn());
        })
        .catch(() => {})
        .finally(() => {
          if (!stopped) retry = window.setTimeout(connect, 3000);
        });
    };
    for (const [name, fn] of Object.entries(handlers)) {
      if (name === "open" || name === "error") continue;
      source.addEventListener(name, (ev) => {
        try {
          fn(JSON.parse(ev.data));
        } catch {
          // ignore malformed events
        }
      });
    }
  };

  connect();
  return () => {
    stopped = true;
    window.clearTimeout(retry);
    es?.close();
  };
}

export function errorMessage(e: unknown): string {
  if (e instanceof ApiError) return e.message;
  return "Something went wrong.";
}
