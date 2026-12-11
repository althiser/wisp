package api

import (
	"context"
)

// Backend is everything the admin API needs from the runtime engine. One
// method per operation in docs/api.md. The API has already authenticated
// the caller and validated syntax (name and key formats, ranges, URL shape,
// path shape); the backend owns semantics (existence, uniqueness, state
// rules, inspection).
//
// Errors: return an *[Error] (see the constructors in errors.go) for every
// outcome the contract names: not_found, name_taken, domain_taken,
// invalid_state, deploy_in_progress, no_release, port_in_use,
// source_problem, invalid_input. Any other error becomes a generic 500
// whose details are logged (so never put a secret value in an error).
//
// Sinks passed to the streaming methods never block and are safe to call
// from any goroutine; their arguments are encoded before the call returns,
// so the backend may reuse them afterwards. After the returned cancel
// function returns, the backend must not call the sink again; cancel must
// be safe to call more than once.
type Backend interface {
	// System and settings.
	System(ctx context.Context) (System, error)
	Settings(ctx context.Context) (Settings, error)
	UpdateSettings(ctx context.Context, p SettingsPatch) (Settings, error)

	// Inspect reads a source without storing anything. Source problems are
	// reported in Inspection.Problems, not as errors. The API bounds the
	// call with a 15 second context.
	Inspect(ctx context.Context, src SourceInput, rootDir *string) (Inspection, error)

	// Sites.
	ListSites(ctx context.Context) ([]Site, error) // any order; the API sorts
	GetSite(ctx context.Context, name string) (Site, error)
	// CreateSite re-inspects the source (422 source_problem on a blocking
	// problem), creates the site in state deploying and queues its first
	// deploy (trigger create).
	CreateSite(ctx context.Context, req CreateSiteRequest) (Site, Deploy, error)
	// UpdateSite applies a partial update. Type-dependent rules (clearing
	// startCommand on a non-static site, outputDir on a static site) are
	// the backend's: invalid_input with fields["config.startCommand"] or
	// fields["config.outputDir"].
	UpdateSite(ctx context.Context, name string, req UpdateSiteRequest) (Site, error)
	// SetSiteLabel changes a site's display name and group (nil = keep);
	// the site's name does not change.
	SetSiteLabel(ctx context.Context, name string, displayName, group *string) (Site, error)
	// SetSiteRedirects replaces a site's redirect and reverse-proxy rules
	// and applies them immediately.
	SetSiteRedirects(ctx context.Context, name string, rules []SiteRedirect) (Site, error)
	// RenameGroup renames a group of sites ("" ungroups them).
	RenameGroup(ctx context.Context, from, to string) error
	// DeleteSite removes the site in any state and emits site.deleted.
	// With dropDatabase the site's database is dropped first (section 10.2);
	// otherwise it is kept.
	DeleteSite(ctx context.Context, name string, dropDatabase bool) error
	// SiteStorage returns the site's storage folder and its size (section
	// 5.8).
	SiteStorage(ctx context.Context, name string) (Storage, error)

	// SiteAction runs start, stop, restart or clear-build-cache
	// (ActionStart...).
	SiteAction(ctx context.Context, name string, action string) (Site, error)
	// RestartProcess restarts one background process (docs/api.md 5.4):
	// not_found if the site has none of that name, invalid_state while
	// deploying or stopping, no_release without a release.
	RestartProcess(ctx context.Context, name, process string) (Site, error)
	// Deploy starts a deploy: Trigger is TriggerManual, TriggerRedeploy or
	// TriggerRollback (then ReleaseID is set).
	Deploy(ctx context.Context, name string, req DeployRequest) (Site, Deploy, error)
	CancelDeploy(ctx context.Context, name, deployID string) (Deploy, error)
	// RetryDeploy tries the site's latest deploy again when it failed or
	// was cancelled (docs/api.md 6.2): invalid_state otherwise.
	RetryDeploy(ctx context.Context, name, deployID string) (Site, Deploy, error)
	// CheckCommands checks a release command and background processes as
	// they would be saved against the current release (docs/api.md 5.2).
	CheckCommands(ctx context.Context, name string, req CommandCheckRequest) ([]CommandCheck, error)

	// Releases and deploys.
	ListReleases(ctx context.Context, name string) ([]ReleaseItem, error) // newest first
	// ListDeploys returns up to limit deploys numbered below before (0 = no
	// bound), newest first, and whether older ones exist.
	ListDeploys(ctx context.Context, name string, limit, before int) ([]Deploy, bool, error)
	GetDeploy(ctx context.Context, name, deployID string) (Deploy, error)
	// DeployLog calls fn for each line of the deploy's log, oldest first,
	// and stops early if fn returns an error (returning that error).
	DeployLog(ctx context.Context, name, deployID string, fn func(LogLine) error) error
	// FollowDeploy returns the deploy and its log so far, then reports
	// later changes to sink until cancel. If the deploy has already
	// finished, Finished is true, sink is never called and cancel may be
	// nil. Otherwise the backend must call sink.End exactly once after the
	// final Deploy update and the last log line. The snapshot and the start
	// of the subscription must be atomic: no line may be lost or repeated.
	FollowDeploy(ctx context.Context, name, deployID string, sink DeploySink) (DeploySnapshot, func(), error)

	// Logs. process filters the lines (docs/api.md 7): "" all, "web" the
	// website's, else that background process's.
	TailLogs(ctx context.Context, name string, n int, process string) ([]LogLine, error) // oldest first
	// SearchLogs returns the newest limit lines containing q
	// (case-insensitive) across current and rotated files, oldest first,
	// and whether more matches were left out.
	SearchLogs(ctx context.Context, name, q string, limit int, process string) ([]LogLine, bool, error)
	// ExportLogs calls fn for every line of every kept app log file,
	// oldest first; it stops early if fn returns an error.
	ExportLogs(ctx context.Context, name string, fn func(LogLine) error) error
	// FollowLogs returns the last tail lines (tail may be 0) and then feeds
	// new lines to sink until cancel. Snapshot and subscription must be
	// atomic, as for FollowDeploy.
	FollowLogs(ctx context.Context, name string, tail int, process string, sink LogSink) ([]LogLine, func(), error)

	// Environment variables.
	ListEnv(ctx context.Context, name string) (EnvList, error) // any order; the API sorts
	// RevealEnv returns one value; not_found if the key does not exist.
	RevealEnv(ctx context.Context, name, key string) (string, error)
	// PatchEnv applies set and delete atomically (keys never overlap).
	// Setting a key to its current value is not a change.
	PatchEnv(ctx context.Context, name string, set map[string]string, del []string) (EnvPatchResult, error)
	// ImportEnvFiles copies the values of a folder site's env files into its
	// variables, keeping values it already has unless overwrite
	// (invalid_state for GitHub sites, not_found when there are none).
	ImportEnvFiles(ctx context.Context, name string, overwrite bool) (EnvImportResult, error)
	// SetHiddenEnv replaces the example-file names the environment page
	// hides (names valid; the backend drops names not in the example
	// file, set or supplied by NextServer) and returns the site.
	SetHiddenEnv(ctx context.Context, name string, names []string) (Site, error)

	// Subscribe feeds dashboard events (EventSite, EventSiteDeleted,
	// EventStats, EventDeploy, EventSystem) to sink until cancel.
	Subscribe(ctx context.Context, sink EventSink) (func(), error)

	// Managed PostgreSQL (section 10); events EventPostgres and
	// EventDatabase go through Subscribe.
	PostgresBackend

	// Database backups (section 10.3); EventBackup goes through Subscribe.
	BackupsBackend

	// Per-site Redis (section 10.4); EventRedis goes through Subscribe.
	RedisBackend

	// Cloudflare Tunnel (section 11); EventCloudflare and EventPublic go
	// through Subscribe.
	CloudflareBackend

	// GitHub connection (section 12); EventGitHub goes through Subscribe.
	GitHubBackend

	// Secrets export and import (section 13).
	TransferBackend

	// Import from Docker (section 15); EventImport and EventImportDeleted
	// go through Subscribe.
	ImportsBackend

	// HTTPS on this server (section 11a); EventHTTPS goes through Subscribe.
	HTTPSBackend

	// What an app needs (section 5.9).
	RequirementsBackend

	// Self-update from GitHub Releases; EventUpdate goes through Subscribe.
	UpdateBackend
}

// Site actions for [Backend.SiteAction].
const (
	ActionStart   = "start"
	ActionStop    = "stop"
	ActionRestart = "restart"
	// ActionClearBuildCache deletes the site's saved build work; not while
	// a deploy is queued or running (invalid_state).
	ActionClearBuildCache = "clear-build-cache"
)

// Event names on GET /api/events.
const (
	EventHello       = "hello"
	EventSite        = "site"         // Site
	EventSiteDeleted = "site.deleted" // SiteDeleted
	EventStats       = "stats"        // Stats
	EventDeploy      = "deploy"       // Deploy
	EventSystem      = "system"       // System
)

// EventSink receives dashboard events. Neither method blocks.
type EventSink interface {
	Send(name string, data any)
	// Lost tells the stream that the backend skipped events (its own
	// buffer overflowed). The stream then ends, so the client reconnects
	// and reloads (docs/api.md section 9).
	Lost()
}

// LogSink receives live log lines. Neither method blocks.
type LogSink interface {
	Lines(lines ...LogLine)
	// Dropped reports lines the backend itself lost (for example a full
	// subscription buffer in package logs). They are still in the files.
	Dropped(n int)
}

// DeploySink receives live deploy updates. No method blocks.
type DeploySink interface {
	Deploy(d Deploy)
	Lines(lines ...LogLine)
	End()
}

// DeploySnapshot is the starting point of a deploy stream.
type DeploySnapshot struct {
	Deploy   Deploy
	Lines    []LogLine
	Finished bool
}

// ConfigValue is one optional field of a config override. Set false means
// "not given". Value nil means "clear" (the request had null or "").
type ConfigValue struct {
	Set   bool
	Value *string
}

// ConfigPatch is a partial config (create overrides, update changes).
// HealthPath cleared means reset to "/" (already applied by the API:
// a cleared healthPath arrives as Set with Value "/").
type ConfigPatch struct {
	RootDir        ConfigValue
	InstallCommand ConfigValue
	BuildCommand   ConfigValue
	StartCommand   ConfigValue
	ReleaseCommand ConfigValue
	// ReleaseFolder: Set with Value nil = automatic; "." the top folder.
	ReleaseFolder ConfigValue
	// CheckCommands, if false, saves commands whose scripts the current
	// release lacks.
	CheckCommands *bool
	OutputDir     ConfigValue
	NodeVersion   ConfigValue
	HealthPath    ConfigValue
	// BackgroundProcesses, if not nil, replaces the whole list.
	BackgroundProcesses *[]BackgroundProcessInput
	// AutoDeploy, if not nil, turns automatic deploys on or off.
	AutoDeploy *bool
	// CopyAllFiles, if not nil, turns "Copy every file on each deploy" on
	// or off.
	CopyAllFiles *bool
	// LegacyOpenSSL, if not nil, turns "Older build tools" on or off.
	LegacyOpenSSL *bool
	// Standalone, if not nil, turns "Start from the standalone build" on
	// or off.
	Standalone *bool
	// LiveFolder, if not nil, turns "Serve live from this folder" on or
	// off (static sites from a folder with no build command).
	LiveFolder *bool
}

// BackgroundProcessInput is one validated background process of a request;
// "" fields take defaults on create (docs/api.md 5.2).
type BackgroundProcessInput struct {
	Name    string
	Folder  string
	Command string
}

// CreateSiteRequest is a validated POST /api/sites body. Domains are
// lowercased and de-duplicated; Env is never nil.
type CreateSiteRequest struct {
	Name    string
	Source  SourceInput
	Domains []string
	Env     map[string]string
	Config  ConfigPatch
	// ImportEnvFiles: also store the values of the folder's env files
	// (Env wins for a name in both).
	ImportEnvFiles bool
	// Redis: turn on a Redis server for the site (section 10.4).
	Redis bool
	// NotNeeded are requirement IDs marked Not needed before the site
	// exists (section 5.9).
	NotNeeded []string
}

// UpdateSiteRequest is a validated PATCH /api/sites/{name} body; nil means
// unchanged.
type UpdateSiteRequest struct {
	Domains *[]string
	Source  *SourceInput
	Config  ConfigPatch
}

// DeployRequest selects the kind of deploy.
type DeployRequest struct {
	Trigger   string // TriggerManual | TriggerRedeploy | TriggerRollback
	ReleaseID string // rollback target
	// Tag, for TriggerManual on a GitHub site, deploys that tag.
	Tag string
}

// CommandCheckRequest is a validated POST /api/sites/{name}/check-commands
// body; nil members take the saved value.
type CommandCheckRequest struct {
	ReleaseCommand      *string
	ReleaseFolder       *string // "" automatic, "." the top folder
	BackgroundProcesses *[]BackgroundProcessInput
}
