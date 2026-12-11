// Types for the Phase 1 admin API. Source of truth: docs/api.md.

export type SiteType = "nextjs" | "node" | "static";
export type SiteState = "stopped" | "starting" | "running" | "stopping" | "crashed" | "deploying";
export type DeployStatus = "queued" | "running" | "succeeded" | "failed" | "cancelled";
/** skipped: a resumed deploy reused that step's work ("Reused from deploy #14"). */
export type StepStatus = "pending" | "running" | "succeeded" | "failed" | "cancelled" | "skipped";
export type StepName = "fetch" | "install" | "build" | "release" | "start" | "health" | "swap" | "background" | "drain" | "prune";
export type DeployTrigger = "create" | "manual" | "redeploy" | "rollback" | "push" | "import" | "retry" | (string & {});
export type PackageManager = "pnpm" | "npm";

export interface Session {
  setupRequired: boolean;
  authenticated: boolean;
  csrfToken: string;
}

export interface Commit {
  sha: string;
  message: string;
  author: string;
  committedAt: string;
}

export type SourceInput =
  | { kind: "folder"; path: string }
  | { kind: "github"; url: string; branch: string | null; tagPattern?: string | null };

export type Source =
  | { kind: "folder"; path: string }
  /** tagPattern: the site follows the newest tag matching it (null: its branch). On a deploy's source, tag is the tag deployed. */
  | { kind: "github"; url: string; branch: string; tagPattern?: string | null; tag?: string | null };

/** Where a release command or background process runs, and whether its scripts and node files are there (docs/api.md 5.1). */
export interface CommandCheck {
  command: "release" | "background";
  process: string | null;
  /** Where it runs ("" the top folder; with a problem, where it is set to run). */
  folder: string;
  /** The release command's folder is automatic. */
  auto: boolean;
  note: string | null;
  problem: string | null;
  /** The one folder that has what it needs, when exactly one does. */
  fixFolder: string | null;
}

/** A tag matching a pattern (docs/api.md 12.1). */
export interface GitHubTag {
  name: string;
  sha: string;
  committedAt: string;
}

export interface SiteConfig {
  rootDir: string | null;
  installCommand: string;
  buildCommand: string | null;
  startCommand: string | null;
  releaseCommand: string | null;
  /** Where the release command runs: null automatic, "." the top folder, else a folder. */
  releaseFolder?: string | null;
  outputDir: string | null;
  nodeVersion: string;
  healthPath: string;
  /** In order; [] when there are none. Not for static sites. */
  backgroundProcesses: BackgroundProcessConfig[];
  /** A push to the tracked branch deploys the site. Always false for folders. */
  autoDeploy: boolean;
  /** Folder sources: copy every file on each deploy instead of sharing unchanged assets with the last one. */
  copyAllFiles: boolean;
  /** "Older build tools": builds and the app run with Node's legacy OpenSSL provider. */
  legacyOpenSSL: boolean;
  /** "Start from the standalone build": a Next.js site with the detected start command runs node server.js instead of next start. */
  standalone: boolean;
  /** "Serve live from this folder": a static site from a folder with no build command is served straight from the folder, so new files are live without deploying. */
  liveFolder: boolean;
}

/** null for folder sources. */
export interface AutoDeploy {
  state: "on" | "paused" | "off";
  /** Why it is paused, or (while on) that the last check failed. */
  message: string | null;
  checkedAt: string | null;
  head: string | null;
  /** The newest matching tag a site following tags saw. */
  tag?: string | null;
}

/** A failed automatic deploy, until a deploy succeeds. */
export interface SiteAlert {
  code: "auto_deploy_failed" | (string & {});
  deployId: string;
  number: number;
  step: StepName | null;
  message: string;
  commit: Commit | null;
  at: string;
}

export interface BackgroundProcessConfig {
  name: string;
  /** Relative to the top of the source; null or "" = the top. */
  folder: string | null;
  command: string;
}

/** As sent in a create body: name and command may be left out (server fills them). */
export interface BackgroundProcessInput {
  name?: string;
  folder: string | null;
  command?: string;
}

export type ProcessState = "stopped" | "starting" | "running" | "stopping" | "crashed";

/** One process of a site: the website ("web") first, then each background process. */
export interface SiteProcess {
  name: string;
  kind: "web" | "background";
  state: ProcessState;
  pid: number | null;
  startedAt: string | null;
  restarts: number;
  memoryBytes: number | null;
  cpuPercent: number | null;
  /** Last line written before it last exited; background processes only. */
  lastError: string | null;
  crash: CrashInfo | null;
}

export interface SiteWarning {
  code: "background_crashed" | "background_restarting" | (string & {});
  process: string;
  message: string;
}

export interface Release {
  id: string;
  number: number;
  commit: Commit | null;
  createdAt: string;
  /** site.release only: this release's build made a Next.js standalone server. Left out when false. */
  standaloneBuilt?: boolean;
  /** site.release only: the folder this release serves live (a live-folder site), else null. */
  liveFolder?: string | null;
}

export interface ProcessInfo {
  pid: number;
  port: number;
  startedAt: string;
  memoryBytes: number;
  cpuPercent: number;
  restarts: number;
}

export interface CrashInfo {
  exitCode: number | null;
  at: string;
  count: number;
  retryAt: string | null;
  /** A site process's crash: what its last output says, by rule (docs/api.md 6.1). */
  suggestions?: Suggestion[];
}

/**
 * What a failed deploy's log or a crashed process's last output says, by
 * rule (docs/api.md 6.1, SPEC section 21). Never a setting's value.
 */
export interface Suggestion {
  code: "unreachable" | "extension" | "program" | "not_built" | "native_build";
  /** The log line that matched. */
  line: string;
  message: string;
  action: "open_setting" | "requirements" | "use_docker_command" | "build_settings" | "node_version";
  setting: string | null;
  address: string | null;
  database: boolean;
  extension: string | null;
  program: string | null;
  path: string | null;
  /** use_docker_command: the build command Docker used. */
  command: string | null;
  builtWith: string | null;
  node: string | null;
}

/** The start has shown no progress (no output, or only spinner frames) for a minute (docs/api.md 6.1). */
export interface DeployStall {
  /** When it last showed progress. */
  since: string;
  message: string;
  /** The last lines that were not spinner frames. */
  lines: string[];
  /** The spinner's message without its frames. */
  spinner: string | null;
}

export interface DeploySummary {
  id: string;
  number: number;
  status: DeployStatus;
  trigger: DeployTrigger;
  step: StepName | null;
  failedStep: StepName | null;
  queuePosition: number | null;
  startedAt: string | null;
  finishedAt: string | null;
}

export interface Pending {
  action: "restart" | "rebuild";
  reasons: ("env" | "settings" | "redis")[];
}

export interface SiteRedirect {
  id?: number;
  host: string;
  from: string;
  to: string;
  status: number;
}

export interface Site {
  name: string;
  displayName?: string;
  group?: string;
  redirects?: SiteRedirect[];
  type: SiteType;
  state: SiteState;
  stateChangedAt: string;
  serving: boolean;
  localUrl: string;
  domains: string[];
  source: Source;
  /** config.rootDir is an app of a pnpm or npm workspace. */
  workspace: boolean;
  config: SiteConfig;
  release: Release | null;
  process: ProcessInfo | null;
  crash: CrashInfo | null;
  /** Every process; [] for static. */
  processes: SiteProcess[];
  warning: SiteWarning | null;
  activeDeploy: DeploySummary | null;
  lastDeploy: DeploySummary | null;
  pending: Pending | null;
  autoDeploy: AutoDeploy | null;
  alert: SiteAlert | null;
  /** The project's example file, line by line; null when it has none. */
  projectEnv: ProjectEnv | null;
  /** Real env files in a folder source with names the site has no value for. */
  envFiles: EnvFileInfo[];
  /** The site's Redis in short (docs/api.md 5.1, 10.4). */
  redis: SiteRedisSummary;
  /** The site's import from Docker while NextServer keeps its record (section 15); null otherwise. */
  import: ImportSummary | null;
  /** A folder site imported from Docker: the GitHub repo its folder was cloned from, to link for automatic deploys (section 5.1). */
  suggestedRepo: { repo: string; branch: string | null } | null;
  /** Where the release command and background processes run, checked against the current release ([] without one). */
  commandChecks?: CommandCheck[];
  createdAt: string;
}

export interface SiteRedisSummary {
  /** "off" when not turned on, else Redis.state. */
  state: RedisState;
  /** The project uses Redis; reason names why ("bullmq", "REDIS_URL"). */
  needed: boolean;
  reason: string | null;
  /** The site has its own REDIS_URL variable, which wins. */
  ownUrl: boolean;
  /** Used memory is near the cap. */
  full: boolean;
}

/** A variable an example file (.env.example and similar) lists, for the add-site form. `example` is a hint, never a value. */
export interface EnvHint {
  name: string;
  /** Its trailing comment, else the comment lines right above it. */
  description: string;
  example: string;
}

/** The project's example file as the environment page shows it (docs/api.md 5.1). */
export interface ProjectEnv {
  /** Relative to the project top, e.g. ".env.production.example". */
  file: string;
  lines: EnvLine[];
  /** Other example files, each with only the variables not listed before it. */
  others: { file: string; lines: EnvLine[] }[];
}

export type EnvLine = { kind: "comment"; text: string } | { kind: "blank" } | EnvVarLine;

export interface EnvVarLine {
  kind: "variable";
  name: string;
  /** The value written in the file: a placeholder hint, never filled in. */
  example: string;
  /** Trailing comment on the variable's line. */
  comment: string;
  /** The site has a value. */
  set: boolean;
  /** The app named it in its last lines before a failed deploy stopped it. */
  asked: boolean;
  /** Hidden by the user (only while it has no value). */
  hidden: boolean;
  /** NextServer sets it (NODE_ENV, PORT, HOSTNAME, reserved names, DATABASE_URL with a managed database, REDIS_URL while Redis is on). */
  provided: boolean;
}

export interface EnvFileInfo {
  file: string;
  /** Folder relative to the project top; null for the top. */
  folder: string | null;
  /** How many of its names the site has no value for (in an inspection: all). */
  names: number;
}

export interface DeployStep {
  name: StepName;
  status: StepStatus;
  startedAt: string | null;
  finishedAt: string | null;
  durationMs: number | null;
  detail: string | null;
}

export interface DeployError {
  code: string;
  step: StepName | null;
  message: string;
  /** Last lines the new version printed before it stopped (start and health failures). */
  output: string[];
  /** A service those lines say the app could not reach (docs/api.md 6.1); never a setting's value. */
  unreachable?: Unreachable | null;
  /** A path from a Linux or Docker setup the build, release command or app could not use (docs/api.md 6.1). */
  missingPath?: MissingPath | null;
  /** The install could not compile native modules (node-gyp) for this Node version (docs/api.md 6.1). */
  nativeBuild?: NativeBuild | null;
  /** script_missing: the folder the release command or a background process finds its scripts or files in. */
  commandFix?: { command: "release" | "background"; process: string | null; folder: string } | null;
  /** What the log says, by rule (at most 3); [] when nothing matched. */
  suggestions?: Suggestion[];
}

/** An install that failed compiling native modules: which packages, and an older Node LTS to try. */
export interface NativeBuild {
  packages: string[];
  nodeVersion: string | null;
  /** The newest LTS major below nodeVersion's, e.g. "24"; null when none. */
  tryNode: string | null;
  noPython: boolean;
  noVisualStudio: boolean;
}

/** A Linux or Docker path (/data/assets) the app could not use, and what its setting can be set to instead. */
export interface MissingPath {
  /** The Linux-style path (the setting's when one matched). */
  path: string;
  /** A folder, else a file. */
  folder: boolean;
  /** The site's setting that holds the path (its own value, or the example file's when it has none). */
  setting: string | null;
  /** The setting has a value of the site's own: replacing it needs a confirmation. */
  set: boolean;
  /** A path inside the site's storage folder the setting can be set to; null without a setting. */
  value: string | null;
}

/** The site's storage folder: files it keeps between deploys (docs/api.md 5.8). */
export interface SiteStorage {
  path: string;
  bytes: number;
  files: number;
  /** False when counting stopped early (a very large folder): bytes and files are a lower bound. */
  complete: boolean;
}

/** A service a new version could not reach: host and port, and the setting that points there when known. */
export interface Unreachable {
  kind: "database" | "redis" | "other";
  product: "postgres" | "mysql" | "mongodb" | "redis" | null;
  host: string;
  port: number | null;
  /** The site's setting whose address this is. */
  setting: string | null;
  /** The host is this PC. */
  thisPc: boolean;
  reason: "refused" | "timeout" | "not_found" | "unknown";
  /** The address looks like one that only works inside the project's own Docker setup. */
  dockerOnly: boolean;
}

export interface Deploy {
  id: string;
  site: string;
  number: number;
  trigger: DeployTrigger;
  status: DeployStatus;
  source: (Source & { commit: Commit | null });
  releaseId: string | null;
  rollbackOf: { releaseId: string; number: number } | null;
  queuePosition: number | null;
  createdAt: string;
  startedAt: string | null;
  finishedAt: string | null;
  durationMs: number | null;
  steps: DeployStep[];
  error: DeployError | null;
  /** Set on the site's latest deploy when it failed or was cancelled: "Try again"; resumeStep when it resumes after its build. */
  retry?: { resumeStep: "release" | "start" | null } | null;
  /** The deploy whose built release this one reused. */
  resumedFrom?: { id: string; number: number } | null;
  /** The import this deploy is part of (trigger import, while the site's import is kept). */
  importId?: string | null;
  /** The start has shown no progress for a minute; kept when the health check then failed. */
  stall?: DeployStall | null;
}

export interface ReleaseListItem extends Release {
  current: boolean;
}

export interface Problem {
  code: string;
  blocking: boolean;
  message: string;
}

export interface Inspection {
  source: Source & { commit: Commit | null };
  type: SiteType | null;
  packageManager: PackageManager;
  packageManagerVersion: string | null;
  nodeVersion: string;
  nodeVersionFrom: "nvmrc" | "engines" | "default";
  rootDir: string | null;
  installCommand: string;
  buildCommand: string | null;
  startCommand: string | null;
  outputDir: string | null;
  healthPath: string;
  envKeys: string[];
  envHints: EnvHint[];
  envFiles: EnvFileInfo[];
  problems: Problem[];
  /** Set when the source is a workspace; rootDir is then the chosen app. */
  workspace: Workspace | null;
  /** The project uses Redis; redisReason names why. */
  needsRedis: boolean;
  redisReason: string | null;
  /** GitHub: the repo's size from its file list; null for folders or when the list is too long to read at once. */
  repoSize?: RepoSize | null;
  /** "package.json" when buildCommand is the workspace top's own build script; packageBuildCommand is then the per-package one (Advanced). */
  buildCommandFrom?: string | null;
  packageBuildCommand?: string | null;
  /** What this app needs, checked against this server (docs/api.md 5.9). */
  requirements?: RequirementLine[];
}

/** How big a GitHub repo's files are (docs/api.md 4). */
export interface RepoSize {
  bytes: number;
  files: number;
  /** The folders the warning names, largest first (relative, no trailing slash). */
  folders: { folder: string; bytes: number }[];
  /** A plain note (not blocking) when the repo is over 1 GB, else null. */
  warning: string | null;
}

export interface Workspace {
  turbo: boolean;
  /** Best guess first. May be empty. */
  apps: WorkspaceApp[];
  /** Packages that could run next to the website. May be empty. */
  background: BackgroundCandidate[];
}

export interface WorkspaceApp {
  name: string;
  folder: string;
  type: SiteType;
  /** Built with a web framework; when any app has it, only those are offered as the website. */
  website: boolean;
}

export interface BackgroundCandidate {
  name: string;
  folder: string;
  /** The process name a site would give it. */
  process: string;
  suggested: boolean;
}

export interface LogLine {
  time: string;
  stream: "out" | "err" | "system";
  /** The background process that wrote it (or a system line is about); null for the website. */
  process?: string | null;
  text: string;
}

export interface EnvVar {
  key: string;
  buildTime: boolean;
  updatedAt: string;
}

export interface EnvList {
  vars: EnvVar[];
  pending: Pending | null;
}

export interface EnvPatchResult extends EnvList {
  rebuildKeys: string[];
}

export interface EnvImportResult extends EnvPatchResult {
  imported: { name: string; file: string; folder: string | null }[];
  /** Names the site already had a value for, left unchanged. */
  kept: string[];
}

export interface ParsedEnv {
  vars: { key: string; value: string }[];
  invalid: { line: number; reason: string }[];
}

export interface Tool {
  name: string;
  version: string;
  sizeBytes: number;
  usedBy: string[];
}

export interface Download {
  name: string;
  version: string;
  receivedBytes: number;
  totalBytes: number | null;
  state: "downloading" | "verifying" | "extracting" | "failed";
  error?: string;
}

/** The sites (proxy) listener. reason, heldBy and suggestedPort are null while it listens. */
export interface ProxyState {
  port: number;
  listening: boolean;
  reason: "in_use" | "not_allowed" | "failed" | null;
  heldBy: string | null;
  suggestedPort: number | null;
}

export interface SystemInfo {
  version: string;
  startedAt: string;
  proxyPort: number;
  proxy: ProxyState;
  adminPort: number;
  tools: Tool[];
  downloads: Download[];
}

export interface Settings {
  proxyPort: number;
  proxy: ProxyState;
  adminPort: number;
  logs: { maxFileMB: number; keepFiles: number };
}

export interface CreateSiteBody {
  name: string;
  source: SourceInput;
  domains: string[];
  env: Record<string, string>;
  config: Partial<Omit<SiteConfig, "backgroundProcesses">> & { backgroundProcesses?: BackgroundProcessInput[] };
  /** Also store the values of the folder's env files (env wins for a name in both). */
  importEnvFiles?: boolean;
  /** Turn on a Redis server for the site. */
  redis?: boolean;
  /** Requirement IDs marked Not needed before the site exists (docs/api.md 5.9). */
  notNeeded?: string[];
}

export interface UpdateSiteBody {
  domains?: string[];
  source?: SourceInput;
  config?: Partial<SiteConfig>;
}

// ---- PostgreSQL (section 10) --------------------------------------------

export type PostgresState =
  | "off"
  | "installing"
  | "runtime_missing"
  | "initializing"
  | "starting"
  | "running"
  | "stopping"
  | "crashed"
  | "failed"
  | "moving";

export type PostgresStep = "download" | "verify" | "extract" | "init" | "start" | "move";

export interface PostgresProgress {
  step: PostgresStep;
  /** Only during download. */
  receivedBytes: number | null;
  totalBytes: number | null;
}

export interface Postgres {
  state: PostgresState;
  version: string | null;
  port: number | null;
  dataDir: string | null;
  defaults: { dataDir: string; port: number };
  progress: PostgresProgress | null;
  runtime: { downloadUrl: string; missing: string[] } | null;
  error: { code: string; message: string } | null;
  startedAt: string | null;
  restarts: number;
  crash: CrashInfo | null;
}

export interface EnablePostgresBody {
  dataDir?: string;
  port?: number;
}

export interface Database {
  name: string;
  role: string;
  envKey: string;
  sizeBytes: number | null;
  connections: number | null;
  measuredAt: string | null;
  createdAt: string;
  /** The PostgreSQL major version it lives on (section 10.5). */
  server?: number;
  /** Extension pack IDs installed in it. */
  packs?: string[];
  /** True when the database has been taken offline (datallowconn = false). */
  offline?: boolean;
}

// ---- PostgreSQL versions and extension packs (section 10.5) -------------

export interface PostgresServer extends Postgres {
  major: number;
  default: boolean;
  service: string;
  /** Measurements: null until measured; events carry none (keep the last). */
  diskBytes: number | null;
  memoryBytes: number | null;
  connections: number | null;
  databases: number;
  packs: string[];
}

export interface PostgresServers {
  servers: PostgresServer[];
  available: { major: number; version: string }[];
}

export interface PostgresDatabaseRow extends Database {
  site: string | null;
}

export interface OldDatabase {
  name: string;
  server: number;
  movedTo: number;
  site: string | null;
  movedAt: string;
}

export interface PostgresDatabases {
  databases: PostgresDatabaseRow[];
  oldCopies: OldDatabase[];
}

export interface MoveResult {
  database: Database;
  from: number;
  to: number;
  site: string | null;
}

export interface ExtensionPack {
  id: string;
  name: string;
  extension: string;
  extensions: string[];
  version: string;
  major: number;
  sizeBytes: number;
  /** Loads at server start (the server restarts once). */
  preload: boolean;
  license: { name: string; url: string; summary: string };
  /** The download's host, e.g. github.com. */
  source: string;
}

export interface PackPlan {
  pack: ExtensionPack;
  database: string;
  server: number;
  restartNeeded: boolean;
  /** Sites that lose their database while the server restarts. */
  sites: string[];
  installed: boolean;
}

/** Cached per site; the wrapper (not the nullable database) is what responses and events replace. */
export interface SiteDatabase {
  database: Database | null;
}

export interface DatabaseEvent {
  site: string;
  database: Database | null;
}

// ---- Redis (section 10.4) -----------------------------------------------

export type RedisState = "off" | "stopped" | "installing" | "starting" | "running" | "stopping" | "crashed" | "failed";

export interface Redis {
  state: RedisState;
  version: string | null;
  port: number | null;
  maxMemoryBytes: number;
  usedMemoryBytes: number | null;
  keys: number | null;
  measuredAt: string | null;
  /** Used memory is 90 % of the cap or more; writes fail when it is full. */
  full: boolean;
  envKey: string;
  /** The site has its own REDIS_URL, which wins. */
  ownUrl: boolean;
  /** Off, with earlier data kept. */
  dataKept: boolean;
  needed: boolean;
  reason: string | null;
  progress: { step: "download" | "verify" | "extract"; receivedBytes: number | null; totalBytes: number | null } | null;
  error: { code: string; message: string } | null;
  startedAt: string | null;
  restarts: number;
  crash: CrashInfo | null;
  createdAt: string | null;
}

export interface RedisEvent {
  site: string;
  redis: Redis;
}

// ---- Backups (section 10.3) ---------------------------------------------

export type BackupScheduleKind = "off" | "daily" | "hours" | "weekly";

export interface BackupSchedule {
  kind: BackupScheduleKind;
  /** "HH:MM" local time; daily and weekly. */
  at: string | null;
  /** 1–168; "hours" only. */
  hours: number | null;
  /** 0 Sunday … 6 Saturday; weekly only. */
  days: number[] | null;
}

export interface BackupSettings {
  schedule: BackupSchedule;
  destination: string;
  keep: number;
}

/** A site's own settings; null uses the default. */
export interface BackupOverride {
  schedule: BackupSchedule | null;
  destination: string | null;
  keep: number | null;
}

/** Body of PUT /sites/{name}/backups/settings. */
export interface SiteBackupSettingsBody extends BackupOverride {
  includeStorage?: boolean;
}

export interface BackupProblem {
  code: string;
  message: string;
}

/** What a backup file can hold; `site` (the configuration) is in every one. */
export type BackupPart = "database" | "redis" | "settings" | "storage" | "site";

export type BackupRunKind = "scheduled" | "manual" | "safety" | "restore";

export interface PartResult {
  part: BackupPart;
  status: "restored" | "failed" | "skipped";
  message: string | null;
}

export interface BackupRun {
  id: string;
  kind: BackupRunKind;
  status: "running" | "succeeded" | "failed";
  file: string | null;
  destination: string;
  sizeBytes: number | null;
  durationMs: number | null;
  startedAt: string;
  finishedAt: string | null;
  error: BackupProblem | null;
  /** The backup's parts; empty while running and for a restore. */
  parts: BackupPart[];
  /** Plain sentences. */
  warnings: string[];
  /** Restore failures: what the database is like now. */
  databaseState: "unchanged" | "missing" | null;
  safetyFile: string | null;
  /** Restore only: one per chosen part. */
  partResults: PartResult[] | null;
}

export type BackupStep =
  // backup
  | "redis"
  | "dump"
  | "settings"
  | "storage"
  | "pack"
  | "check"
  | "connect"
  | "copy"
  | "retention"
  // restore
  | "fetch"
  | "stop"
  | "safety"
  | "database"
  | "site"
  | "start";

export interface BackupActive {
  kind: "scheduled" | "manual" | "restore";
  status: "queued" | "running";
  step: BackupStep | null;
  file: string | null;
  /** Restore only: the chosen parts. */
  parts?: BackupPart[] | null;
  startedAt: string | null;
}

/** What a site has now (docs/api.md 10.3). */
export interface BackupContents {
  /** The database's name, or null. */
  database: string | null;
  redis: boolean;
  /** How many settings (environment variables) it has. */
  settings: number;
  storage: { bytes: number; files: number; complete: boolean };
}

export interface SiteBackups {
  site: string;
  settings: BackupSettings;
  override: BackupOverride;
  includeStorage: boolean;
  contents: BackupContents;
  /** No database, no Redis, no settings, no stored files. */
  empty: boolean;
  passwordSet: boolean;
  nextAt: string | null;
  active: BackupActive | null;
  lastSuccess: BackupRun | null;
  /** The newest backup, when it failed. */
  failing: BackupRun | null;
  network: { server: string; signedIn: boolean; username: string | null } | null;
  destinationError: string | null;
  runs: BackupRun[];
}

export interface BackupSignin {
  server: string;
  username: string;
}

export interface BackupPassword {
  set: boolean;
  setAt: string | null;
  minLength: number;
}

export interface BackupsOverview {
  settings: BackupSettings;
  defaults: BackupSettings;
  signins: BackupSignin[];
  password: BackupPassword;
  sites: SiteBackups[];
}

export interface BackupFile {
  name: string;
  kind: BackupRunKind;
  createdAt: string;
  sizeBytes: number;
  /** "site": a .nsbackup file; "database": an older .dump of the database. */
  format: "site" | "database";
  parts: BackupPart[];
  /** How many warnings the backup recorded. */
  warnings: number;
  /** null: no settings in it; false: made with an earlier backup password. */
  keyMatches: boolean | null;
}

export interface RestorePlanSettings {
  state: "ready" | "password_needed" | "wrong_password";
  earlierPassword: boolean;
  add: string[];
  replace: string[];
  unchanged: number;
}

export interface RestorePlan {
  file: string;
  path: string;
  createdAt: string;
  site: string;
  nextServerVersion: string | null;
  sizeBytes: number;
  parts: { part: BackupPart; sizeBytes: number | null; files: number | null }[];
  settings: RestorePlanSettings | null;
  siteChanges: { field: string; from: string; to: string }[];
  warnings: string[];
  source: { kind: "folder" | "github"; location: string; available: boolean | null } | null;
  /** New-site plans only. */
  nameTaken: boolean | null;
}

/** Which file a site restore reads: one of its list, or a full path. */
export type BackupFileRef = { file: string } | { path: string };

export interface RestoreBody {
  parts: BackupPart[];
  password?: string;
  confirm: string;
}

export interface RestoreSiteBody {
  path: string;
  name: string;
  parts: BackupPart[];
  password?: string;
}

export interface BackupFileList {
  files: BackupFile[];
  error: BackupProblem | null;
}

export interface BackupTest {
  ok: boolean;
  error: BackupProblem | null;
}

export interface StatsEvent {
  sites: {
    name: string;
    memoryBytes: number;
    cpuPercent: number;
    /** Every running process, website ("web") first. */
    processes?: { name: string; memoryBytes: number; cpuPercent: number }[];
  }[];
}

// ---- Cloudflare Tunnel (section 11) -------------------------------------

export type CloudflareState =
  | "off"
  | "installing"
  | "signing_in"
  | "creating"
  | "starting"
  | "connected"
  | "reconnecting"
  | "crashed"
  | "failed";

export type CloudflareMethod = "signin" | "token";

export interface CloudflareSignIn {
  /** null for the first second or two. */
  url: string | null;
  startedAt: string;
  expiresAt: string;
  /** A domain is being added to a working tunnel. */
  adding: boolean;
  /** The domain the user must pick (connecting it again), else null. */
  domain: string | null;
  /** Started from a site's hostname: made public when the new domain covers it. */
  site: string | null;
  hostname: string | null;
}

/** A Cloudflare failure: one plain sentence, Cloudflare's own text in details, and what the UI offers. */
export interface CloudflareProblem {
  code: string;
  message: string;
  details: string | null;
  /** "reconnect": sign in again for `domain`; "settings": open Settings, Internet. */
  action: "reconnect" | "settings" | null;
  domain: string | null;
}

export interface CloudflareCheck {
  result: "yes" | "no" | "unknown" | "skipped";
  detail: string | null;
}

export interface CloudflareDiagnostics {
  checkedAt: string;
  method: CloudflareMethod | null;
  state: CloudflareState;
  version: string | null;
  tunnelId: string | null;
  tunnelAccountId: string | null;
  connections: number | null;
  token: CloudflareCheck | null;
  domains: {
    name: string;
    zoneId: string;
    certZoneId: string | null;
    certAccountId: string | null;
    zoneAccountId: string | null;
    zoneStatus: string | null;
    signedInAt: string | null;
    certIssuedAt: string | null;
    certExpiresAt: string | null;
    sameAccount: CloudflareCheck;
    readZone: CloudflareCheck;
    listRecords: CloudflareCheck;
    editRecords: CloudflareCheck;
    seesTunnel: CloudflareCheck;
  }[];
  logFile: string;
  /** The whole report as plain text, to copy. */
  text: string;
}

export interface CloudflareRecord {
  hostname: string;
  site: string | null;
  domain: string;
}

export interface Leftover {
  kind: "record" | "tunnel";
  name: string;
  site: string | null;
  dashboardUrl: string;
}

export interface Cloudflare {
  state: CloudflareState;
  method: CloudflareMethod | null;
  version: string | null;
  pinnedVersion: string;
  updateAvailable: boolean;
  tunnel: { id: string; name: string } | null;
  domains: { name: string; addedAt: string }[];
  target: string;
  progress: { step: "download" | "verify" | "extract"; receivedBytes: number | null; totalBytes: number | null } | null;
  signIn: CloudflareSignIn | null;
  connections: number | null;
  connectedAt: string | null;
  restarts: number;
  crash: CrashInfo | null;
  error: CloudflareProblem | null;
  records: CloudflareRecord[];
  leftovers: Leftover[];
}

export interface DisconnectResult {
  cloudflare: Cloudflare;
  removed: string[];
  left: Leftover[];
  tunnelDeleted: boolean;
}

export type PublicHostState =
  | "none"
  | "available"
  | "conflict"
  | "creating"
  | "checking"
  | "public"
  | "unreachable"
  | "removing"
  | "failed";

export interface ExistingRecord {
  type: string | null;
  content: string | null;
  proxied: boolean | null;
}

export interface PublicHost {
  hostname: string;
  domain: string | null;
  state: PublicHostState;
  existing: ExistingRecord[] | null;
  confirm: string | null;
  createdAt: string | null;
  checkedAt: string | null;
  error: CloudflareProblem | null;
  /** The zone's SSL/TLS page in Cloudflare (Always Use HTTPS) while NextServer has a record for the name. */
  httpsSettingsUrl: string | null;
  /** The zone's first public hostname: show the Always Use HTTPS tip here. */
  httpsTip: boolean;
  /** What answers for the name at Cloudflare right now ("available" only); null when nothing does or it couldn't be read. */
  coveredBy: CoveredBy | null;
  /** The name just passed its first check: show the "can take a minute" line once. */
  liveTip: boolean;
}

/** A Cloudflare tunnel that isn't NextServer's; name and service are null when they couldn't be read. */
export interface OtherTunnel {
  id: string;
  name: string | null;
  /** The service its rule sends the name to (remotely-managed tunnels only). */
  service: string | null;
}

/** The record that answers for a name: the exact record or the closest wildcard. */
export interface CoveredBy {
  name: string;
  wildcard: boolean;
  type: string;
  content: string;
  proxied: boolean;
  /** A CNAME to NextServer's own tunnel. */
  thisTunnel: boolean;
  /** Set for a CNAME to another tunnel. */
  tunnel: OtherTunnel | null;
}

/** GET /api/cloudflare/routes. */
export interface CloudflareRoutes {
  checkedAt: string;
  tunnel: { id: string; name: string };
  names: {
    hostname: string;
    domain: string;
    site: string | null;
    createdByNextServer: boolean;
    /** NextServer made the record, but Cloudflare no longer has it. */
    missing: boolean;
  }[];
  elsewhere: {
    hostname: string;
    domain: string;
    type: string;
    content: string;
    wildcard: boolean;
    tunnel: OtherTunnel | null;
  }[];
  unreadable: { domain: string; message: string }[];
}

export interface PublicEvent {
  site: string;
  hostnames: PublicHost[];
}

// ---- HTTPS on this server (section 11a) ---------------------------------

export type HttpsSource = "none" | "store" | "file" | "acme";
export type HttpsDomainState = "none" | "ok" | "pending" | "expiring" | "expired" | "missing" | "failed";

export interface HttpsCertificate {
  /** SHA-1, upper-case hex, as Windows shows it. */
  thumbprint: string;
  subject: string;
  issuer: string;
  notBefore: string;
  notAfter: string;
  names: string[];
  friendlyName: string | null;
}

export interface DomainHttps {
  site: string;
  hostname: string;
  source: HttpsSource;
  /** ServerCertificate ID when covered automatically by a server-level certificate. */
  certId?: string | null;
  followRenewals: boolean;
  certificate: HttpsCertificate | null;
  /** Automatic only: when renewal is due. */
  renewsAt: string | null;
  state: HttpsDomainState;
  /** The one status line: "HTTPS: Windows certificate store (CN=…, issued by …), expires 2027-03-03". */
  line: string;
  problem: string | null;
}

export interface ServerHttpsCertificate {
  id: string;
  source: "store" | "file";
  followRenewals: boolean;
  certificate: HttpsCertificate | null;
  state: HttpsDomainState;
  problem: string | null;
  domains: string[];
}

export interface HttpsAlert {
  site: string;
  hostname: string;
  code: "expiring" | "expired" | "missing" | "failed" | (string & {});
  message: string;
  expiresAt: string | null;
}

export interface HttpsProblem {
  code: "in_use" | "not_allowed" | "failed" | (string & {});
  message: string;
  heldBy: string | null;
  iisSites: string[];
  sslBindings: string[];
}

export interface HttpsAcme {
  /** Shown in status lines: "Let's Encrypt", "Let's Encrypt staging" or the directory's host. */
  ca: string;
  email: string | null;
  directoryUrl: string | null;
  staging: boolean;
  /** The extra root's subject. */
  trustedRoot: string | null;
  eabKeyId: string | null;
  eabSet: boolean;
}

export interface Https {
  enabled: boolean;
  port: number;
  /** One IP address of this server, or null for all addresses. */
  address: string | null;
  addresses: string[];
  listening: boolean;
  problem: HttpsProblem | null;
  firewall: { state: "off" | "added" | "failed"; message: string | null };
  acme: HttpsAcme;
  certificates: ServerHttpsCertificate[];
  domains: DomainHttps[];
  sites: { name: string; redirect: boolean }[];
  alerts: HttpsAlert[];
}

export interface HttpsPatch {
  enabled?: boolean;
  port?: number;
  /** null: all addresses. */
  address?: string | null;
  acme?: Partial<{ email: string; directoryUrl: string; staging: boolean; trustedRoot: string; eabKeyId: string; eabHmac: string }>;
}

export type ServerCertBody =
  | { source: "store"; thumbprint: string; followRenewals: boolean }
  | { source: "file"; pfx: string; password: string }
  | { source: "file"; certificatePem: string; keyPem: string };

export type DomainHttpsBody =
  | { source: "none" }
  | { source: "acme" }
  | ServerCertBody;

export interface SiteHttps {
  site: string;
  redirect: boolean;
  enabled: boolean;
  listening: boolean;
  port: number;
  domains: DomainHttps[];
  alerts: HttpsAlert[];
}

// ---- GitHub (section 12) ------------------------------------------------

export type GitHubState = "off" | "signing_in" | "connected" | "needs_signin";

export interface GitHubSignIn {
  userCode: string;
  verificationUri: string;
  startedAt: string;
  expiresAt: string;
  intervalMs: number;
}

export interface GitHubInstallation {
  id: number;
  account: string;
  accountType: "User" | "Organization" | (string & {});
  selection: "all" | "selected";
  manageUrl: string;
  suspended: boolean;
}

export interface GitHub {
  state: GitHubState;
  method: "app" | "token" | null;
  account: { login: string; name: string | null } | null;
  connectedAt: string | null;
  signIn: GitHubSignIn | null;
  installations: GitHubInstallation[];
  repoCount: number | null;
  reposCheckedAt: string | null;
  reposLoading: boolean;
  installUrl: string;
  rateLimit: { limited: boolean; resetAt: string | null; remaining: number | null; limit: number | null };
  error: { code: string; message: string; url: string | null } | null;
}

export interface GitHubRepo {
  owner: string;
  name: string;
  fullName: string;
  url: string;
  private: boolean;
  defaultBranch: string;
  pushedAt: string | null;
}

export interface GitHubBranches {
  defaultBranch: string;
  branches: string[];
}

// ---- Secrets export and import (section 13) -----------------------------

export interface ExportSummary {
  sites: number;
  variables: number;
  includes: string[];
  excludes: string[];
  minPassphrase: number;
}

export interface ImportPreview {
  createdAt: string;
  sites: { name: string; exists: boolean; add: string[]; overwrite: string[]; unchanged: string[]; skip: string[] }[];
  items: {
    kind: "github_token" | "cloudflare_token" | "network_signin" | "https_certificate" | (string & {});
    name: string;
    action: "add" | "overwrite" | "unchanged" | "skip" | "failed";
    reason: string | null;
  }[];
  applied: boolean;
}

// ---- Import from Docker (section 15) -------------------------------------
// Plans leave empty optional fields out (rather than null); lists are always present.

export type DockerState = "running" | "not_running" | "not_answering" | "access_denied" | "too_old" | "error" | "unavailable" | (string & {});
export type ImportVerdict = "importable" | "needs_repo" | "cannot_import" | (string & {});

export interface DockerContainer {
  id: string;
  name: string;
  service?: string;
  image: string;
  state: string;
  status: string;
  restartPolicy?: string;
  ports: string[];
}

export interface DockerProject {
  project: string;
  containers: DockerContainer[];
  running: number;
  verdict: ImportVerdict;
  reason: string;
  web?: string;
}

export interface DockerStatus {
  state: DockerState;
  message: string | null;
  version: string | null;
  apiVersion: string | null;
  overview: { projects: DockerProject[]; standalone: DockerContainer[] } | null;
}

export interface PlanService {
  service: string;
  container: string;
  containerId: string;
  image: string;
  state: string;
  restartPolicy: string;
  ports: string[] | null;
  command: string;
  commandFrom: "compose" | "image" | "container" | (string & {});
  replicas: number;
  /** Background and release: where the command will run ("" the top folder), how it was chosen, and the review's line. */
  folder?: string;
  folderFrom?: "working_dir" | "scripts" | "files" | "app" | (string & {});
  folderNote?: string;
}

export type SettingDecision = "kept" | "replaced" | "dropped" | "attention";
export type SettingReplace = "database" | "redis" | "storage_path" | "database_user" | "database_password" | "database_name" | "database_port";

export interface PlanSetting {
  name: string;
  decision: SettingDecision | (string & {});
  replace?: SettingReplace | (string & {});
  form?: string;
  volume?: string;
  subPath?: string;
  reason?: string;
  message?: string;
}

export interface PlanDatabase {
  container: string;
  containerId: string;
  project?: string;
  service?: string;
  image: string;
  setting: string;
  host: string;
  /** Set when the setting names the database by address: the host port the container publishes (host is then host:port). */
  publishedPort?: number;
  name: string;
  user: string;
  settingUser?: string;
  shared: boolean;
  serverVersion?: string;
  serverMajor?: number;
  managedMajor?: number;
  sizeBytes: number;
  extensions: string[] | null;
  missingExtensions: string[] | null;
  verdict: "ok" | "cannot_import" | "check_failed" | "not_checked" | (string & {});
  reason?: string;
}

/** A postgres setting naming a server by address that no Postgres container on this PC publishes (docs/api.md 15.1). */
export interface PlanDatabaseAddress {
  setting: string;
  /** host:port */
  address: string;
  form: "url" | "host_port" | "host" | (string & {});
  /** A container that publishes that port but isn't PostgreSQL. */
  container?: string;
  /** A host setting's user, password, name and port settings, by name. */
  parts?: Record<string, string>;
  message: string;
}

export interface PlanVolume {
  name: string;
  containerId: string;
  service: string;
  destination: string;
  /** -1 when Docker doesn't know. */
  sizeBytes: number;
  copy: boolean;
  settings: string[] | null;
}

export interface PlanStop {
  container: string;
  containerId: string;
  service: string;
  role: "web" | "background" | "database" | "redis" | (string & {});
  state: string;
  restartPolicy: string;
}

export interface Plan {
  project: string;
  verdict: ImportVerdict;
  reason: string;
  name: string;
  source: {
    kind: "github" | "folder" | "";
    repo?: string;
    branch?: string;
    commit?: string;
    rootDir?: string;
    path?: string;
    from?: "git_clone" | "git_url" | "build_folder" | (string & {});
    buildFolder?: string;
    reason?: string;
  };
  detect?: {
    type: SiteType | "";
    rootDir: string;
    packageManager: string;
    nodeVersion: string;
    /** Where nodeVersion came from; dockerfile: the project pins none, so the import uses the web service's Dockerfile's node image. */
    nodeVersionFrom?: "nvmrc" | "engines" | "dockerfile" | "default" | (string & {});
    /** The Dockerfile nodeVersion was read from (dockerfile only). */
    dockerfile?: string;
    installCommand: string;
    buildCommand: string;
    startCommand: string;
    /** Where a command came from: "dockerfile", "package.json" (the workspace top's build script), absent: detected. */
    installCommandFrom?: CommandFrom;
    buildCommandFrom?: CommandFrom;
    /** What detection chose instead (offered under Advanced). */
    detectedInstallCommand?: string;
    detectedBuildCommand?: string;
    /** The image's start command, for comparison. */
    dockerStart?: string;
    outputDir?: string;
    redis?: string;
    problems: { code: string; blocking: boolean; message: string }[] | null;
  };
  web?: PlanService;
  webAlternatives: string[] | null;
  background: PlanService[] | null;
  release?: PlanService;
  settings: PlanSetting[] | null;
  domains: { host: string; from: string; key?: string; path?: string }[] | null;
  database?: PlanDatabase;
  databaseAddress?: PlanDatabaseAddress;
  redis?: { container: string; containerId: string; project?: string; service?: string; settings: string[] | null; shared: boolean };
  volumes: PlanVolume[] | null;
  stop: PlanStop[] | null;
  attention: { kind: string; service?: string; setting?: string; message: string }[] | null;
  /** What this app needs (docs/api.md 5.9). */
  requirements?: RequirementLine[] | null;
  missing: ("repo" | "branch" | (string & {}))[] | null;
  containers: unknown[] | null;
  fingerprint: string;
}

export type ImportState =
  | "importing"
  | "import_failed"
  | "imported"
  | "switching"
  | "port_busy"
  | "switch_failed"
  | "switched"
  | "switching_back"
  | "switch_back_failed"
  | (string & {});

export type ImportAction = "retry" | "remove" | "switch_over" | "switch_back" | "done" | "check" | (string & {});

export interface ImportError {
  code: "changed" | "interrupted" | "docker" | "port_busy" | "step_failed" | "deploy_failed" | "github" | (string & {});
  message: string;
  step: string;
}

export interface ImportStep {
  name: string;
  label: string;
  status: "pending" | "running" | "done" | "skipped" | "failed" | (string & {});
  message: string | null;
  /** The deploy step's deploy (trigger import) once it is queued; null for other steps. */
  deployId?: string | null;
}

export type ImportKind = "docker" | "iis";

export interface ImportSummary {
  id: string;
  /** "docker" or "iis" (absent from older servers: docker). */
  kind?: ImportKind;
  state: ImportState;
  step: string | null;
  error: ImportError | null;
  actions: ImportAction[];
  /** What Switch over stops: "<container> (<role>)", or "PM2 app shop (PM2 of svc-web)" and "IIS site Shop". */
  stops: string[];
}

export interface ImportSwitch {
  containers: { id: string; name: string; role: string; restartPolicy: string; wasRunning: boolean; stopped: boolean; policyChanged: boolean; ports: number[] | null }[];
  domains: string[] | null;
  /** `wildcard`: the name had no record of its own and this wildcard covered it; NextServer created a record (Switch back deletes it). */
  dns: { hostname: string; originalTarget: string; repointed: boolean; restored: boolean; wildcard?: string | null }[] | null;
  hints: string[] | null;
  /** The last checks of the domains under a connected Cloudflare domain (section 15.3, `reach`). */
  checks?: ImportNameCheck[] | null;
  /** A checked domain did not reach NextServer. */
  warning?: boolean;
  /** What Switch over changed in PM2, IIS and HTTPS on this server (imports from IIS; null for Docker). */
  iis?: IISSwitch | null;
}

export interface IISSwitch {
  pm2: { name: string; home: string; wasOnline: boolean; stopped: boolean } | null;
  site: { name: string; serverAutoStart: boolean; state: string; autoStartChanged: boolean; stopped: boolean } | null;
  https: { wasEnabled: boolean; port: number; address: string | null; changed: boolean } | null;
  certificates: string[] | null;
}

export interface ImportNameCheck {
  hostname: string;
  ok: boolean;
  code: "tunnel_down" | "other_server" | "not_nextserver" | "unreachable" | (string & {}) | null;
  message: string | null;
  details: string | null;
  checkedAt: string | null;
}

export interface Import {
  id: string;
  /** "docker" or "iis"; an IIS import's plan is in `iis` and `plan` is null. */
  kind?: ImportKind;
  /** The compose project, or the IIS site's name. */
  project: string;
  site: string;
  state: ImportState;
  step: string | null;
  steps: ImportStep[];
  error: ImportError | null;
  plan: Plan | null;
  iis?: IISPlan | null;
  choices: {
    name: string;
    source: ImportSource;
    repo: string | null;
    branch: string | null;
    tagPattern?: string | null;
    volumes: Record<string, boolean>;
    withoutDatabase: boolean;
    emptyDatabase?: boolean;
    domains: string[] | null;
    /** IIS: the folder's .env files' values were added. */
    importEnvFiles?: boolean;
  };
  switch: ImportSwitch | null;
  skipped: string[] | null;
  previous: string[] | null;
  actions: ImportAction[];
  createdAt: string;
  updatedAt: string;
}

export interface DockerPlanResponse {
  plan: Plan;
  nameTaken: boolean;
  import: ImportSummary | null;
  /** The access check of a GitHub source; null unless plan.source.kind is "github". */
  github: GitHubAccess | null;
}

export type ImportSource = "github" | "folder";

/** Whether an import can deploy from a GitHub repo and watch it (docs/api.md 15.1). */
export interface GitHubAccess {
  /** branch_missing: the repo can be read but the branch no longer exists on GitHub. */
  state: "ok" | "not_signed_in" | "no_access" | "not_found" | "branch_missing" | "error" | (string & {});
  message: string | null;
  installUrl: string | null;
  /** The code can be fetched now (ok, or a public repo while not signed in). */
  canDeploy: boolean;
  repo: string;
  branch: string | null;
  branchHead: string | null;
  localCommit: string | null;
  relation: "same" | "local_behind" | "local_ahead_or_different" | "unknown" | (string & {});
  /** The repo's default branch once the repo could be read, else null. */
  defaultBranch?: string | null;
  /** The size of branchHead's files, with a warning over 1 GB; null when unknown. */
  repoSize?: RepoSize | null;
}

export interface StartImportBody {
  project: string;
  fingerprint: string;
  name: string;
  /** Left out: GitHub when it can be read now, else the server asks for a choice. */
  source?: ImportSource;
  repo: string | null;
  branch: string | null;
  /** Follow tags matching this instead of the branch (null: the branch). */
  tagPattern?: string | null;
  volumes: Record<string, boolean>;
  withoutDatabase: boolean;
  /** Set up an empty database in place of plan.databaseAddress (false: keep the address). */
  emptyDatabase?: boolean;
  domains: string[];
  /** Requirement IDs marked Not needed on the review (docs/api.md 5.9). */
  notNeeded?: string[];
}

/** GET /api/sites/{name}/docker-database: the Docker container that holds the site's database. */
export interface DockerDatabase {
  database: PlanDatabase | null;
  address: PlanDatabaseAddress | null;
}

// ---- Import from IIS (section 15a) ---------------------------------------

export type IISState = "ok" | "not_installed" | "error" | "unavailable" | (string & {});
export type IISKind = "node" | "static" | "unsupported" | (string & {});

export interface PM2Home {
  path: string;
  user?: string;
  profile?: string;
  machine?: boolean;
}

/** How pm2 is run for a PM2 home: pm2.cmd and where it was found. */
export interface PM2Command {
  path: string;
  how: string;
}

export interface PM2HomeInfo extends PM2Home {
  apps: string[];
  command?: PM2Command | null;
  problem?: string;
}

export interface IISBinding {
  protocol: "http" | "https" | (string & {});
  /** Left out: all addresses. */
  ip?: string;
  port: number;
  host?: string;
  sni?: boolean;
  thumbprint?: string;
  store?: string;
}

export interface IISCertificate {
  /** Left out: a binding with no host name; used for the typed names it covers. */
  hostname?: string;
  thumbprint: string;
  store?: string;
  subject?: string;
  issuer?: string;
  notAfter?: string;
  names?: string[];
  found: boolean;
  problem?: string;
}

export interface IISSetting {
  name: string;
  decision: "kept" | "dropped" | (string & {});
  reason?: "machine" | "windows" | "pm2" | "port" | "nextserver" | "invalid" | (string & {});
  secret?: boolean;
}

export interface IISConflict {
  site: string;
  port: number;
  address?: string;
  bindings: string[];
  importing?: boolean;
}

/** One IIS site's plan (docs/api.md 15a.1). Empty optional fields are left out. */
export interface IISPlan {
  site: string;
  siteId: number;
  name: string;
  kind: IISKind;
  reason?: string;
  serverAutoStart: boolean;
  physicalPath: string;
  bindings: IISBinding[];
  domains: string[];
  anyName: string[];
  upstream?: { rule: string; url: string; host: string; port: number; local: boolean };
  pm2?: {
    name: string;
    id: number;
    home: PM2Home;
    cwd: string;
    script: string;
    command: string;
    status?: string;
    matchedBy: "env" | "args" | "listener" | (string & {});
    pm2?: PM2Command;
  };
  source?: { path: string; repo?: string; branch?: string; commit?: string };
  detect?: {
    type?: string;
    rootDir?: string;
    packageManager?: string;
    nodeVersion?: string;
    installCommand?: string;
    buildCommand?: string;
    startCommand?: string;
    buildCommandFrom?: CommandFrom;
    detectedBuildCommand?: string;
    outputDir?: string;
    problems: { code: string; blocking: boolean; message: string }[];
  };
  /** What this app needs (docs/api.md 5.9). */
  requirements?: RequirementLine[];
  settings: IISSetting[];
  envFiles: { file: string; folder?: string; names: number }[];
  https?: { port: number; address?: string };
  certificates: IISCertificate[];
  ports: { protocol: "http" | "https" | (string & {}); port: number; address?: string }[];
  conflicts: IISConflict[];
  attention: { kind: string; message: string }[];
  fingerprint: string;
}

export interface IISSite {
  plan: IISPlan;
  nameTaken: boolean;
  import: ImportSummary | null;
}

/** GET /api/iis. */
export interface IISStatus {
  state: IISState;
  message: string | null;
  sites: IISSite[];
  pm2: PM2HomeInfo[];
  problems: string[];
}

/** POST /api/imports with kind "iis". */
export interface StartIISImportBody {
  kind: "iis";
  site: string;
  fingerprint: string;
  name: string;
  domains: string[];
  importEnvFiles: boolean;
  notNeeded?: string[];
}

// ---- What an app needs (section 5.9) ------------------------------------

export type CommandFrom = "dockerfile" | "package.json" | (string & {});

export type RequirementKind =
  | "extension"
  | "service"
  | "native"
  | "platform"
  | "program"
  | "browser"
  | "node"
  | "command"
  | "package"
  | (string & {});

export type RequirementState = "ready" | "provide" | "install" | "another_server" | "cant_run" | "not_needed";

export type RequirementActionKind =
  | "winget"
  | "download"
  | "redis"
  | "database"
  | "postgres"
  | "pack"
  | "use_server"
  | "command"
  | "check"
  | (string & {});

export interface RequirementAction {
  kind: RequirementActionKind;
  label: string;
  wingetId?: string;
  /** winget: the full command line, shown before it runs. command: Docker's command. */
  command?: string;
  url?: string;
  pack?: string;
  setting?: string;
}

export interface RequirementLine {
  id: string;
  kind: RequirementKind;
  name: string;
  title: string;
  setting?: string;
  address?: string;
  version?: string;
  command?: string;
  packages?: string[];
  detail?: string;
  evidence: { file: string; line?: number; text?: string }[];
  state: RequirementState;
  message: string;
  found?: string;
  action: RequirementAction | null;
  useServer: boolean;
  blocking: boolean;
  path?: string;
}

export interface RequirementInstall {
  wingetId: string;
  title: string;
  command: string;
  state: "running" | "done" | "failed";
  output: string;
  exitCode: number | null;
  message: string | null;
  startedAt: string | null;
  finishedAt: string | null;
}

export interface SiteRequirements {
  requirements: RequirementLine[];
  open: number;
  blocking: number;
  installs: RequirementInstall[];
}

// ---- Self-update --------------------------------------------------------

export type UpdateState =
  | "idle"
  | "checking"
  | "up_to_date"
  | "available"
  | "downloading"
  | "verifying"
  | "installing"
  | "failed";

export interface UpdateRelease {
  version: string;
  tag: string;
  releaseUrl: string;
  publishedAt: string | null;
  notes: string | null;
  sizeBytes: number;
  hasBinary: boolean;
}

export interface UpdateProgress {
  step: "download" | "verify" | "install" | (string & {});
  receivedBytes: number | null;
  totalBytes: number | null;
}

export interface UpdateStatus {
  currentVersion: string;
  repo: string | null;
  state: UpdateState;
  checkedAt: string | null;
  latest: UpdateRelease | null;
  progress: UpdateProgress | null;
  error: string | null;
  canInstall: boolean;
}

export interface PurgeCacheResult {
  purged: boolean;
  hostname: string;
}
