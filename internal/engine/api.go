package engine

// This file is the engine's whole public contract: the method set of
// *Engine (listed here, implemented in the other files) and every type the
// HTTP layer serialises. JSON tags follow docs/api.md exactly, so the API
// adapter can encode these values directly; field comments name the
// docs/api.md section.
//
// Construction and lifecycle
//
//	New(Options) (*Engine, error)
//	(*Engine).Start(ctx) error            recover interrupted deploys, bind the proxy (a taken port is not an error), start enabled sites
//	(*Engine).Close(ctx) error            cancel deploys, stop every site gracefully, close the proxy
//
// System and settings (section 3)
//
//	System(ctx) System                    proxy state, installed tools, downloads in progress
//	ProxyPort() int                       the configured port, listening or not
//	Proxy() ProxyState                    port, whether it listens, why not, who holds it, a free port to suggest
//	SetProxyPort(ctx, port) error         rebinds at once; *Error port_in_use (state unchanged)
//	ConfiguredProxyPort(ctx) int          the port Start binds (override, setting, 80)
//	LogSettings() (maxFileMB, keepFiles)
//	SetLogSettings(ctx, *maxFileMB, *keepFiles) error   saved; open app logs follow at next rotation
//
// Source inspection (section 4)
//
//	Inspect(ctx, InspectRequest) (Inspection, error)
//
// Sites (section 5)
//
//	ListSites(ctx) ([]Site, error)
//	GetSite(ctx, name) (Site, error)
//	CreateSite(ctx, CreateSiteRequest) (Site, Deploy, error)
//	UpdateSite(ctx, name, UpdateSiteRequest) (Site, error)
//	DeleteSite(ctx, name, confirm) error
//	StartSite / StopSite / RestartSite(ctx, name) (Site, error)
//	DeploySite / RedeploySite(ctx, name) (Site, Deploy, error)
//	RollbackSite(ctx, name, releaseID) (Site, Deploy, error)
//	ListReleases(ctx, name) ([]Release, error)
//	ClearBuildCache(ctx, name) (Site, error)   not while deploying
//	SiteStorage(ctx, name) (Storage, error)    the storage folder's path and size (storage.go)
//	RestartProcess(ctx, name, process) (Site, error)   one background process
//	GitHubChanged()                       the GitHub connection changed: refresh auto-deploy states, poll now
//
// Deploys (section 6)
//
//	ListDeploys(ctx, name, limit, beforeNumber) ([]Deploy, hasMore bool, error)
//	GetDeploy(ctx, name, deployID) (Deploy, error)
//	CancelDeploy(ctx, name, deployID) (Deploy, error)
//	DeployLog(ctx, name, deployID) (DeployLog, error)   lines so far, live follow, download name
//	FollowDeploy(ctx, name, deployID) (Deploy, []logs.Line, <-chan DeployUpdate, stop func(), error)
//
// Logs (section 7)
//
//	AppLog(name) (*logs.Log, error)      Tail, Search, Follow on the site's app log
//	ExportAppLog(ctx, name, fn) error     every kept file, oldest first (download)
//
// Environment variables (section 8)
//
//	ListEnv(ctx, name) (EnvList, error)
//	RevealEnv(ctx, name, key) (string, error)
//	PatchEnv(ctx, name, EnvPatch) (EnvList, rebuildKeys []string, error)
//	ParseEnv(text) ParsedEnv              (package function)
//
// Redis (section 10.4; redis.go)
//
//	GetRedis(ctx, name) (Redis, error)
//	EnableRedis(ctx, name, maxMemoryMB) (Redis, error)   download, port, password, start in the background
//	DisableRedis(ctx, name, keepData) (Redis, error)
//	RestartRedis(ctx, name) (Redis, error)
//	SetRedisMemory(ctx, name, maxMemoryMB) (Redis, error)
//
// Events (section 9.1)
//
//	Subscribe(buffer int) *Subscription   typed Event values; a subscriber that falls
//	                                      behind is dropped (its channel closes)
//
// Errors are *Error with a Code from docs/api.md's table; anything else is
// "internal".

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"nextserver/internal/deploy"
)

// Time is a timestamp that encodes as RFC 3339 UTC with milliseconds
// ("2026-11-14T09:30:12.512Z"); the zero value encodes as null.
type Time struct{ time.Time }

// T wraps a time.Time.
func T(t time.Time) Time { return Time{t} }

// MarshalJSON implements json.Marshaler.
func (t Time) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return []byte("null"), nil
	}
	return []byte(`"` + t.UTC().Format("2006-01-02T15:04:05.000Z") + `"`), nil
}

// ---- errors ----

// Error codes (docs/api.md section 1, "Errors").
const (
	CodeInvalidInput     = "invalid_input"
	CodeNotFound         = "not_found"
	CodeNameTaken        = "name_taken"
	CodeDomainTaken      = "domain_taken"
	CodeInvalidState     = "invalid_state"
	CodeDeployInProgress = "deploy_in_progress"
	CodeNoRelease        = "no_release"
	CodePortInUse        = "port_in_use"
	CodeSourceProblem    = "source_problem"
	CodeInternal         = "internal"
)

// Error is a failure the API reports with a code, one plain sentence and,
// for invalid input, per-field sentences (keys are request field paths such
// as "source.url" or "env.API_KEY").
type Error struct {
	Code    string
	Message string
	Fields  map[string]string
	Err     error // cause, for logs only
}

func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s (%v)", e.Code, e.Message, e.Err)
	}
	return e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.Err }

// AsError returns err as *Error, wrapping anything else as internal.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Message: "Something went wrong. Details are in the service log.", Err: err}
}

func errf(code, msg string) *Error { return &Error{Code: code, Message: msg} }

func fieldErr(code, field, msg string) *Error {
	return &Error{Code: code, Message: msg, Fields: map[string]string{field: msg}}
}

// ---- shared ----

// Commit is a fetched commit.
type Commit struct {
	SHA         string `json:"sha"`
	Message     string `json:"message"`
	Author      string `json:"author"`
	CommittedAt Time   `json:"committedAt"`
}

// SourceRef is a site's or deploy's source: {kind:"folder", path} or
// {kind:"github", url, branch}; with Commit set to include "commit" (deploys
// and inspection, where it may be null).
type SourceRef struct {
	Kind   string // "folder" or "github"
	Path   string
	URL    string
	Branch string // "" encodes as null
	// TagPattern (sites) encodes as tagPattern, null when the site follows
	// its branch; Tag (deploys, WithCommit) is the tag deployed, or null.
	TagPattern string
	Tag        string
	// WithCommit adds the "commit" member (Commit nil encodes as null).
	WithCommit bool
	Commit     *Commit
}

// MarshalJSON implements json.Marshaler.
func (s SourceRef) MarshalJSON() ([]byte, error) {
	m := map[string]any{"kind": s.Kind}
	if s.Kind == "folder" {
		m["path"] = s.Path
	} else {
		m["url"] = s.URL
		m["branch"] = nullStr(s.Branch)
		if s.WithCommit {
			m["tag"] = nullStr(s.Tag)
		} else {
			m["tagPattern"] = nullStr(s.TagPattern)
		}
	}
	if s.WithCommit {
		m["commit"] = s.Commit
	}
	return json.Marshal(m)
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ---- system (section 3) ----

// Tool is an installed portable tool.
type Tool struct {
	Name      string   `json:"name"`
	Version   string   `json:"version"`
	SizeBytes int64    `json:"sizeBytes"`
	UsedBy    []string `json:"usedBy"`
}

// Download is a tool download in progress (or failed within 10 minutes).
type Download struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	ReceivedBytes int64  `json:"receivedBytes"`
	TotalBytes    *int64 `json:"totalBytes"`
	State         string `json:"state"` // downloading | verifying | extracting | failed
	Error         string `json:"error,omitempty"`
}

// System is the engine's part of GET /api/system (the API adds version,
// startedAt and adminPort).
type System struct {
	ProxyPort int        `json:"proxyPort"`
	Proxy     ProxyState `json:"proxy"`
	Tools     []Tool     `json:"tools"`
	Downloads []Download `json:"downloads"`
}

// ProxyState is the sites listener's state (section 3).
type ProxyState struct {
	Port      int    `json:"port"`
	Listening bool   `json:"listening"`
	Reason    string `json:"reason,omitempty"` // in_use | not_allowed | failed, when not listening
	// HeldBy names the program holding the port, when not listening and
	// it could be found.
	HeldBy string `json:"heldBy,omitempty"`
	// SuggestedPort is a port the proxy could bind now, when not listening
	// (0 if none of the candidates is free).
	SuggestedPort int `json:"suggestedPort,omitempty"`
}

// ---- inspection (section 4) ----

// SourceInput is a source in a request.
type SourceInput struct {
	Kind   string `json:"kind"`   // "folder" or "github"
	Path   string `json:"path"`   // folder
	URL    string `json:"url"`    // github
	Branch string `json:"branch"` // github; "" = default branch
	// TagPattern (github): follow the newest tag matching this glob
	// instead of the branch ("" = follow the branch).
	TagPattern string `json:"tagPattern"`
}

// InspectRequest is POST /api/inspect.
type InspectRequest struct {
	Source  SourceInput `json:"source"`
	RootDir string      `json:"rootDir"`
}

// Problem is a source problem.
type Problem struct {
	Code     string `json:"code"`
	Blocking bool   `json:"blocking"`
	Message  string `json:"message"`
}

// Inspection is the response of POST /api/inspect.
type Inspection struct {
	Source                SourceRef `json:"source"`
	Type                  *string   `json:"type"`
	PackageManager        *string   `json:"packageManager"`
	PackageManagerVersion *string   `json:"packageManagerVersion"`
	NodeVersion           *string   `json:"nodeVersion"`
	NodeVersionFrom       *string   `json:"nodeVersionFrom"`
	RootDir               *string   `json:"rootDir"`
	InstallCommand        *string   `json:"installCommand"`
	BuildCommand          *string   `json:"buildCommand"`
	StartCommand          *string   `json:"startCommand"`
	OutputDir             *string   `json:"outputDir"`
	HealthPath            string    `json:"healthPath"`
	EnvKeys               []string  `json:"envKeys"`
	// EnvHints describe EnvKeys (what the example files say about them).
	EnvHints []EnvHint `json:"envHints"`
	// EnvFiles are the real env files of a folder source ([] for GitHub).
	EnvFiles []EnvFileInfo `json:"envFiles"`
	Problems []Problem     `json:"problems"`
	// Workspace is set when the source top is a pnpm or npm workspace;
	// RootDir is then the chosen app (the best guess unless asked for).
	Workspace *WorkspaceInfo `json:"workspace"`
	// NeedsRedis: the project uses Redis (SPEC section 9a); RedisReason
	// names why (a client package such as "bullmq", or "REDIS_URL").
	NeedsRedis  bool    `json:"needsRedis"`
	RedisReason *string `json:"redisReason"`
	// RepoSize is a GitHub repo's size from its file list (nil for
	// folders, or when GitHub's list could not be read in one request).
	RepoSize *RepoSize `json:"repoSize"`
	// BuildCommandFrom is "package.json" when BuildCommand is the
	// workspace top's own build script (SPEC section 21), else nil;
	// PackageBuildCommand is then the detected per-package command.
	BuildCommandFrom    *string `json:"buildCommandFrom"`
	PackageBuildCommand *string `json:"packageBuildCommand"`
	// Requirements are what the app needs (SPEC section 21), checked
	// against this server.
	Requirements []RequirementLine `json:"requirements"`
}

// RepoSize is how big a GitHub repo's files are and, over 1 GB, a
// warning (not blocking) naming the folders that make it big.
type RepoSize struct {
	Bytes   int64        `json:"bytes"`
	Files   int          `json:"files"`
	Folders []FolderSize `json:"folders"`
	Warning *string      `json:"warning"`
}

// FolderSize is a folder of a repo (relative, forward slashes) and its
// bytes.
type FolderSize struct {
	Folder string `json:"folder"`
	Bytes  int64  `json:"bytes"`
}

// WorkspaceInfo describes a workspace source (section 4).
type WorkspaceInfo struct {
	Turbo bool           `json:"turbo"`
	Apps  []WorkspaceApp `json:"apps"` // best guess first; may be empty
	// Background are the background process candidates (not RootDir).
	Background []BackgroundCandidate `json:"background"`
}

// WorkspaceApp is a workspace package that can run as a site.
type WorkspaceApp struct {
	Name   string `json:"name"`
	Folder string `json:"folder"`
	Type   string `json:"type"`
	// Website: built with a web framework (detect.WebFrameworkDeps).
	Website bool `json:"website"`
}

// BackgroundCandidate is a workspace package that could run as a
// background process next to the website (section 4).
type BackgroundCandidate struct {
	Name      string `json:"name"`
	Folder    string `json:"folder"`
	Process   string `json:"process"`
	Suggested bool   `json:"suggested"`
}

// BackgroundProcess is one background process in a site's config (section
// 5.1); Folder nil is the top of the source.
type BackgroundProcess struct {
	Name    string  `json:"name"`
	Folder  *string `json:"folder"`
	Command string  `json:"command"`
}

// BackgroundProcessInput is one background process in a request; ""
// fields take defaults on create (name from the folder, "<pm> start").
type BackgroundProcessInput struct {
	Name    string
	Folder  string
	Command string
}

// SiteProcess is one process of a site (section 5.1 "processes").
type SiteProcess struct {
	Name        string  `json:"name"`
	Kind        string  `json:"kind"` // "web" or "background"
	State       string  `json:"state"`
	PID         *int    `json:"pid"`
	StartedAt   Time    `json:"startedAt"`
	Restarts    int     `json:"restarts"`
	MemoryBytes uint64  `json:"memoryBytes"`
	CPUPercent  float64 `json:"cpuPercent"`
	LastError   *string `json:"lastError"`
	Crash       *Crash  `json:"crash"`
}

// SiteWarning flags a background process in trouble (section 5.1).
type SiteWarning struct {
	Code    string `json:"code"` // background_crashed | background_restarting
	Process string `json:"process"`
	Message string `json:"message"`
}

// Warning codes.
const (
	WarningBackgroundCrashed    = "background_crashed"
	WarningBackgroundRestarting = "background_restarting"
)

// Process kinds and the website's process name.
const (
	KindWeb        = "web"
	KindBackground = "background"
	WebProcess     = "web"
)

// ---- sites (section 5) ----

// Config holds a site's overridable values (section 5.1 "config.*").
type Config struct {
	RootDir        *string `json:"rootDir"`
	InstallCommand *string `json:"installCommand"`
	BuildCommand   *string `json:"buildCommand"`
	StartCommand   *string `json:"startCommand"`
	ReleaseCommand *string `json:"releaseCommand"`
	// ReleaseFolder is where the release command runs: nil = automatic
	// (the app folder, else the top folder, else the one workspace package
	// that defines its scripts), "." = the top folder, else a folder.
	ReleaseFolder *string `json:"releaseFolder"`
	OutputDir     *string `json:"outputDir"`
	NodeVersion   *string `json:"nodeVersion"`
	HealthPath    string  `json:"healthPath"`
	// BackgroundProcesses are the site's background processes ([] if none).
	BackgroundProcesses []BackgroundProcess `json:"backgroundProcesses"`
	// AutoDeploy: a push to the tracked branch deploys (GitHub sources;
	// always false for folders).
	AutoDeploy bool `json:"autoDeploy"`
	// CopyAllFiles: a deploy of a local folder copies every file instead
	// of sharing unchanged asset files with the last deploy.
	CopyAllFiles bool `json:"copyAllFiles"`
	// LegacyOpenSSL: builds and the app run with Node's legacy OpenSSL
	// provider ("Older build tools"; SPEC section 7).
	LegacyOpenSSL bool `json:"legacyOpenSSL"`
	// Standalone: a Next.js site with the detected start command starts
	// from its standalone build instead of next start ("Start from the
	// standalone build"; SPEC section 7).
	Standalone bool `json:"standalone"`
	// LiveFolder: a static site from a local folder with no build command
	// is served straight from that folder ("Serve live from this folder";
	// SPEC section 7, "Live folder").
	LiveFolder bool `json:"liveFolder"`
}

// EnvHint is a variable the project's example files list, for the add-site
// form (section 4 "envHints"). Example is a hint only, never a value;
// Description is its trailing comment, else the comment lines right above
// it.
type EnvHint struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Example     string `json:"example"`
}

// ProjectEnv is the project's example file as the environment page shows
// it (section 5.1 "projectEnv").
type ProjectEnv struct {
	// File is the example file, relative to the source top.
	File  string    `json:"file"`
	Lines []EnvLine `json:"lines"`
	// Others are the other example files with the variables File does not
	// list.
	Others []ProjectEnvSection `json:"others"`
}

// ProjectEnvSection is another example file's extra variables.
type ProjectEnvSection struct {
	File  string    `json:"file"`
	Lines []EnvLine `json:"lines"`
}

// Line kinds (EnvLine.Kind).
const (
	EnvLineComment  = "comment"
	EnvLineBlank    = "blank"
	EnvLineVariable = "variable"
)

// EnvLine is one line of an example file: a comment (Text), a blank line,
// or a variable (the other fields).
type EnvLine struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
	Name string `json:"name"`
	// Example is the value written in the file (a hint only); Comment the
	// trailing comment on its line.
	Example string `json:"example"`
	Comment string `json:"comment"`
	// Set: the site has a value. Asked: the last failed deploy's app
	// output named it. Hidden: the user hid it (only while not set).
	// Provided: NextServer sets it (NODE_ENV, PORT, HOSTNAME, reserved
	// names, DATABASE_URL with a managed database, REDIS_URL while the
	// site's Redis is on).
	Set      bool `json:"set"`
	Asked    bool `json:"asked"`
	Hidden   bool `json:"hidden"`
	Provided bool `json:"provided"`
}

// EnvFileInfo is a real env file of a folder source (section 5.1
// "envFiles"): Names counts its variables (in a site: those the site has
// no value for).
type EnvFileInfo struct {
	File   string  `json:"file"`
	Folder *string `json:"folder"`
	Names  int     `json:"names"`
}

// EnvImported says where an imported value came from.
type EnvImported struct {
	Name   string  `json:"name"`
	File   string  `json:"file"`
	Folder *string `json:"folder"`
}

// EnvImportResult is POST /api/sites/{name}/env/import-files.
type EnvImportResult struct {
	EnvList
	RebuildKeys []string      `json:"rebuildKeys"`
	Imported    []EnvImported `json:"imported"`
	// Kept are names the site already had a value for, left unchanged.
	Kept []string `json:"kept"`
}

// ConfigInput is a partial config in a request: nil = not given, "" =
// clear.
type ConfigInput struct {
	RootDir        *string `json:"rootDir"`
	InstallCommand *string `json:"installCommand"`
	BuildCommand   *string `json:"buildCommand"`
	StartCommand   *string `json:"startCommand"`
	ReleaseCommand *string `json:"releaseCommand"`
	// ReleaseFolder, if not nil, sets the release command's folder in
	// store form: "" automatic, "." the top folder, else a folder.
	ReleaseFolder *string `json:"-"`
	// CheckCommands, if false, saves a release command or background
	// process whose scripts are not in the current release's code.
	CheckCommands *bool   `json:"-"`
	OutputDir     *string `json:"outputDir"`
	NodeVersion   *string `json:"nodeVersion"`
	HealthPath    *string `json:"healthPath"`
	// BackgroundProcesses, if not nil, replaces the whole list.
	BackgroundProcesses *[]BackgroundProcessInput `json:"-"`
	// AutoDeploy, if not nil, turns automatic deploys on or off (GitHub
	// sources; on by default for them).
	AutoDeploy *bool `json:"-"`
	// CopyAllFiles, if not nil, turns "Copy every file on each deploy" on
	// or off (used by the next deploy).
	CopyAllFiles *bool `json:"-"`
	// LegacyOpenSSL, if not nil, turns "Older build tools" on or off.
	LegacyOpenSSL *bool `json:"-"`
	// Standalone, if not nil, turns "Start from the standalone build" on
	// or off (used by the next start).
	Standalone *bool `json:"-"`
	// LiveFolder, if not nil, turns "Serve live from this folder" on or
	// off; a change takes effect at once (a deploy is queued).
	LiveFolder *bool `json:"-"`
}

// ReleaseRef is the site's served release.
type ReleaseRef struct {
	ID        string  `json:"id"`
	Number    int64   `json:"number"`
	Commit    *Commit `json:"commit"`
	CreatedAt Time    `json:"createdAt"`
	// StandaloneBuilt: the build of this release made a Next.js standalone
	// server (output: "standalone").
	StandaloneBuilt bool `json:"standaloneBuilt"`
	// LiveFolder is the folder this release serves live (a live-folder
	// site; files there are served as they are), else nil.
	LiveFolder *string `json:"liveFolder"`
}

// Process describes the site's process.
type Process struct {
	PID         int     `json:"pid"`
	Port        int     `json:"port"`
	StartedAt   Time    `json:"startedAt"`
	MemoryBytes uint64  `json:"memoryBytes"`
	CPUPercent  float64 `json:"cpuPercent"`
	Restarts    int     `json:"restarts"`
}

// Crash describes repeated failures.
type Crash struct {
	ExitCode int  `json:"exitCode"`
	At       Time `json:"at"`
	Count    int  `json:"count"`
	RetryAt  Time `json:"retryAt"`
	// Suggestions are what a site process's last output says (SPEC 21);
	// left out elsewhere.
	Suggestions []deploy.Suggestion `json:"suggestions,omitempty"`
}

// DeploySummary is the short form of a deploy in a Site.
type DeploySummary struct {
	ID            string  `json:"id"`
	Number        int64   `json:"number"`
	Status        string  `json:"status"`
	Trigger       string  `json:"trigger"`
	Step          *string `json:"step"`
	FailedStep    *string `json:"failedStep"`
	QueuePosition *int    `json:"queuePosition"`
	StartedAt     Time    `json:"startedAt"`
	FinishedAt    Time    `json:"finishedAt"`
}

// Pending is a saved change that is not live yet (section 5.6).
type Pending struct {
	Action  string   `json:"action"`  // "restart" or "rebuild"
	Reasons []string `json:"reasons"` // "env", "settings"
}

// Site states (section 5.3).
const (
	StateStopped   = "stopped"
	StateStarting  = "starting"
	StateRunning   = "running"
	StateStopping  = "stopping"
	StateCrashed   = "crashed"
	StateDeploying = "deploying"
)

// SiteRedirect is one redirect or reverse-proxy rule configured on a site.
type SiteRedirect struct {
	ID     int64  `json:"id"`
	Host   string `json:"host"`
	From   string `json:"from"`
	To     string `json:"to"`
	Status int    `json:"status"`
}

// Site is the site object (section 5.1).
type Site struct {
	Name           string         `json:"name"`
	// DisplayName is the friendly name shown in the UI ("" = Name);
	// Group is the heading the site sits under in the list ("" = none).
	DisplayName    string         `json:"displayName"`
	Group          string         `json:"group"`
	Redirects      []SiteRedirect `json:"redirects"`
	Type           string         `json:"type"`
	State          string         `json:"state"`
	StateChangedAt Time           `json:"stateChangedAt"`
	Serving        bool           `json:"serving"`
	LocalURL       string         `json:"localUrl"`
	Domains        []string       `json:"domains"`
	Source         SourceRef      `json:"source"`
	Workspace      bool           `json:"workspace"`
	Config         Config         `json:"config"`
	Release        *ReleaseRef    `json:"release"`
	Process        *Process       `json:"process"`
	Crash          *Crash         `json:"crash"`
	Processes      []SiteProcess  `json:"processes"`
	Warning        *SiteWarning   `json:"warning"`
	ActiveDeploy   *DeploySummary `json:"activeDeploy"`
	LastDeploy     *DeploySummary `json:"lastDeploy"`
	Pending        *Pending       `json:"pending"`
	// AutoDeploy is the auto-deploy watch of a GitHub site (nil for
	// folders).
	AutoDeploy *AutoDeployStatus `json:"autoDeploy"`
	// Alert is set after a failed automatic deploy until a deploy succeeds.
	Alert *SiteAlert `json:"alert"`
	// ProjectEnv is the project's example file line by line with what the
	// site has for each variable; nil when the project has none.
	ProjectEnv *ProjectEnv `json:"projectEnv"`
	// EnvFiles are the real env files in a folder source with names the
	// site has no value for; [] if none.
	EnvFiles []EnvFileInfo `json:"envFiles"`
	// Redis is the site's Redis summary (section 5.1 "redis").
	Redis SiteRedis `json:"redis"`
	// Import is the site's import from Docker while NextServer keeps its
	// record (docs/api.md 15), else nil.
	Import *ImportSummary `json:"import"`
	// SuggestedRepo is the GitHub repo a folder site imported from Docker
	// was cloned from: the site page offers to change the source to it
	// for automatic deploys. nil for GitHub sources and other sites.
	SuggestedRepo *RepoLink `json:"suggestedRepo"`
	// CommandChecks say where the release command and each background
	// process run and whether their scripts are there, checked against
	// the current release ([] without one; commands.go).
	CommandChecks []CommandCheck `json:"commandChecks"`
	CreatedAt     Time           `json:"createdAt"`
}

// RepoLink is a GitHub repo and branch (Branch nil when not known).
type RepoLink struct {
	Repo   string  `json:"repo"`
	Branch *string `json:"branch"`
}

// Auto-deploy states.
const (
	AutoDeployOn     = "on"     // polling the branch
	AutoDeployPaused = "paused" // on, but GitHub can't be polled now (Message says why)
	AutoDeployOff    = "off"    // turned off for this site
)

// AutoDeployStatus says whether pushes deploy the site.
type AutoDeployStatus struct {
	State string `json:"state"`
	// Message is a plain sentence when paused, or when the last check
	// failed ("on", retrying with backoff); else nil.
	Message *string `json:"message"`
	// CheckedAt is the last successful check of the branch.
	CheckedAt Time `json:"checkedAt"`
	// Commit is the branch head last seen (40 hex), or nil; for a site
	// following tags, the newest matching tag's commit, and Tag its name.
	Head *string `json:"head"`
	Tag  *string `json:"tag"`
}

// Alert codes.
const AlertAutoDeployFailed = "auto_deploy_failed"

// SiteAlert flags a failed automatic deploy (cleared by the next
// successful deploy).
type SiteAlert struct {
	Code     string  `json:"code"`
	DeployID string  `json:"deployId"`
	Number   int64   `json:"number"`
	Step     *string `json:"step"`
	Message  string  `json:"message"`
	Commit   *Commit `json:"commit"`
	At       Time    `json:"at"`
}

// CreateSiteRequest is POST /api/sites.
type CreateSiteRequest struct {
	Name    string            `json:"name"`
	Source  SourceInput       `json:"source"`
	Domains []string          `json:"domains"`
	Env     map[string]string `json:"env"`
	Config  ConfigInput       `json:"config"`
	// ImportEnvFiles copies the values of the folder's real env files into
	// the site's variables (values in Env win).
	ImportEnvFiles bool `json:"importEnvFiles"`
	// Redis turns on a Redis server for the site (SPEC section 9a).
	Redis bool `json:"redis"`
	// NotNeeded are requirement IDs the user marked Not needed before the
	// site existed (SPEC section 21); one that can't run on Windows blocks
	// the site otherwise.
	NotNeeded []string `json:"notNeeded"`
}

// UpdateSiteRequest is PATCH /api/sites/{name}; nil members are not
// changed.
type UpdateSiteRequest struct {
	Domains *[]string    `json:"domains"`
	Source  *SourceInput `json:"source"`
	Config  ConfigInput  `json:"config"`
}

// Release is a kept release (section 5.5).
type Release struct {
	ID        string  `json:"id"`
	Number    int64   `json:"number"`
	Commit    *Commit `json:"commit"`
	CreatedAt Time    `json:"createdAt"`
	Current   bool    `json:"current"`
}

// ---- deploys (section 6) ----

// DeployStep is one step of a deploy.
type DeployStep struct {
	Name       string  `json:"name"`
	Status     string  `json:"status"`
	StartedAt  Time    `json:"startedAt"`
	FinishedAt Time    `json:"finishedAt"`
	DurationMs *int64  `json:"durationMs"`
	Detail     *string `json:"detail"`
}

// DeployError explains a failed deploy.
type DeployError struct {
	Code    string `json:"code"`
	Step    string `json:"step"`
	Message string `json:"message"`
	// Output is the last lines the new version printed ([] if none).
	Output []string `json:"output"`
	// Unreachable is the service Output says the new version could not
	// reach (host, port and setting name only), else nil.
	Unreachable *deploy.Unreachable `json:"unreachable"`
	// MissingPath is a path from a Linux or Docker setup the build, release
	// command or new version could not use, else nil.
	MissingPath *deploy.MissingPath `json:"missingPath"`
	// NativeBuild says the install failed compiling native modules, else
	// nil.
	NativeBuild *deploy.NativeBuild `json:"nativeBuild"`
	// CommandFix is the folder the release command or a background process
	// finds its scripts in (script_missing), else nil.
	CommandFix *deploy.CommandFix `json:"commandFix"`
	// Suggestions are what the log says, by rule (SPEC 21), else [].
	Suggestions []deploy.Suggestion `json:"suggestions"`
}

// RollbackOf names a rollback's target.
type RollbackOf struct {
	ReleaseID string `json:"releaseId"`
	Number    int64  `json:"number"`
}

// Deploy is the deploy object (section 6.1).
type Deploy struct {
	ID            string       `json:"id"`
	Site          string       `json:"site"`
	Number        int64        `json:"number"`
	Trigger       string       `json:"trigger"`
	Status        string       `json:"status"`
	Source        SourceRef    `json:"source"`
	ReleaseID     *string      `json:"releaseId"`
	RollbackOf    *RollbackOf  `json:"rollbackOf"`
	QueuePosition *int         `json:"queuePosition"`
	CreatedAt     Time         `json:"createdAt"`
	StartedAt     Time         `json:"startedAt"`
	FinishedAt    Time         `json:"finishedAt"`
	DurationMs    *int64       `json:"durationMs"`
	Steps         []DeployStep `json:"steps"`
	Error         *DeployError `json:"error"`
	// Retry is set on the site's latest deploy when it failed or was
	// cancelled: "Try again" (POST .../retry) is offered. ResumeStep is
	// the step it resumes at when the failed deploy kept its built release
	// (release, start), else nil (it builds again).
	Retry *DeployRetry `json:"retry"`
	// ResumedFrom is the deploy whose built release this one reused
	// (its fetch, install and build steps are "skipped"), else nil.
	ResumedFrom *DeployRef `json:"resumedFrom"`
	// ImportID is the import this deploy is part of (trigger import, while
	// the site's import record is kept), else nil.
	ImportID *string `json:"importId"`
	// Stall is set while the start has shown no progress for a minute
	// (kept when the health check then failed), else nil.
	Stall *deploy.StallNote `json:"stall"`
}

// DeployRetry says what "Try again" does (docs/api.md 6.1).
type DeployRetry struct {
	ResumeStep *string `json:"resumeStep"`
}

// DeployRef names a deploy.
type DeployRef struct {
	ID     string `json:"id"`
	Number int64  `json:"number"`
}

// Finished reports whether the deploy has ended.
func (d Deploy) Finished() bool {
	return d.Status == "succeeded" || d.Status == "failed" || d.Status == "cancelled"
}

// ---- environment (section 8) ----

// EnvVar is one variable without its value.
type EnvVar struct {
	Key       string `json:"key"`
	BuildTime bool   `json:"buildTime"`
	UpdatedAt Time   `json:"updatedAt"`
}

// EnvList is GET /api/sites/{name}/env.
type EnvList struct {
	Vars    []EnvVar `json:"vars"`
	Pending *Pending `json:"pending"`
}

// EnvPatch is PATCH /api/sites/{name}/env.
type EnvPatch struct {
	Set    map[string]string `json:"set"`
	Delete []string          `json:"delete"`
}

// KeyValue is a parsed variable.
type KeyValue struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// InvalidLine is a .env line that could not be used.
type InvalidLine struct {
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

// ParsedEnv is POST /api/env/parse.
type ParsedEnv struct {
	Vars    []KeyValue    `json:"vars"`
	Invalid []InvalidLine `json:"invalid"`
}

// ---- events (section 9.1) ----

// EventKind names an event; the values are the SSE event names.
type EventKind string

// Event kinds.
const (
	EventSite        EventKind = "site"
	EventSiteDeleted EventKind = "site.deleted"
	EventStats       EventKind = "stats"
	EventDeploy      EventKind = "deploy"
	EventSystem      EventKind = "system"
)

// SiteStat is one entry of a stats event.
type SiteStat struct {
	Name        string        `json:"name"`
	MemoryBytes uint64        `json:"memoryBytes"`
	CPUPercent  float64       `json:"cpuPercent"`
	Processes   []ProcessStat `json:"processes"`
}

// ProcessStat is one process of a stats entry ("web" is the website).
type ProcessStat struct {
	Name        string  `json:"name"`
	MemoryBytes uint64  `json:"memoryBytes"`
	CPUPercent  float64 `json:"cpuPercent"`
}

// Event is a state change. Exactly one payload matches Kind: Site (site),
// Name (site.deleted), Stats (stats), Deploy (deploy), System (system).
// Data returns the SSE data object.
type Event struct {
	Kind   EventKind
	Site   *Site
	Name   string
	Stats  []SiteStat
	Deploy *Deploy
	System *System
	// Redis is a site's Redis object (EventRedis; Name is the site).
	Redis *Redis
	// Import is an import from Docker (EventImport); for
	// EventImportDeleted only its ID is set.
	Import *Import
}

// Data returns the event's JSON payload as docs/api.md section 9.1
// defines it.
func (e Event) Data() any {
	switch e.Kind {
	case EventSite:
		return e.Site
	case EventSiteDeleted:
		return map[string]string{"name": e.Name}
	case EventStats:
		return map[string]any{"sites": e.Stats}
	case EventDeploy:
		return e.Deploy
	case EventSystem:
		return e.System
	case EventRedis:
		return map[string]any{"site": e.Name, "redis": e.Redis}
	case EventImport:
		return e.Import
	case EventImportDeleted:
		if e.Import == nil {
			return nil
		}
		return map[string]string{"id": e.Import.ID}
	}
	return nil
}
