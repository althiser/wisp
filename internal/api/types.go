package api

import (
	"encoding/json"
	"time"

	"nextserver/internal/requirements"
)

// Time is a timestamp in the contract's format: RFC 3339 UTC with
// milliseconds. The zero Time encodes as null, so nullable timestamps need
// no pointer.
type Time struct{ time.Time }

// T wraps t; a zero t means null.
func T(t time.Time) Time { return Time{t} }

const timeLayout = "2006-01-02T15:04:05.000Z07:00"

// MarshalJSON implements json.Marshaler.
func (t Time) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return []byte("null"), nil
	}
	return []byte(`"` + t.UTC().Format(timeLayout) + `"`), nil
}

// UnmarshalJSON implements json.Unmarshaler (used by tests and the fake).
func (t *Time) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		t.Time = time.Time{}
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return err
	}
	t.Time = v
	return nil
}

// Enumerations from docs/api.md. Values are plain strings so later phases
// can add members without changing types.
const (
	TypeNextJS = "nextjs"
	TypeNode   = "node"
	TypeStatic = "static"

	KindFolder = "folder"
	KindGitHub = "github"

	StateStopped   = "stopped"
	StateStarting  = "starting"
	StateRunning   = "running"
	StateStopping  = "stopping"
	StateCrashed   = "crashed"
	StateDeploying = "deploying"

	DeployQueued    = "queued"
	DeployRunning   = "running"
	DeploySucceeded = "succeeded"
	DeployFailed    = "failed"
	DeployCancelled = "cancelled"

	StepPending   = "pending"
	StepRunning   = "running"
	StepSucceeded = "succeeded"
	StepFailed    = "failed"
	StepCancelled = "cancelled"

	TriggerCreate   = "create"
	TriggerManual   = "manual"
	TriggerRedeploy = "redeploy"
	TriggerRollback = "rollback"
	// TriggerRetry is "Try again" of a failed deploy (docs/api.md 6.2).
	TriggerRetry = "retry"

	StreamOut    = "out"
	StreamErr    = "err"
	StreamSystem = "system"
)

// Commit is a fetched Git commit.
type Commit struct {
	SHA         string `json:"sha"`
	Message     string `json:"message"`
	Author      string `json:"author"`
	CommittedAt Time   `json:"committedAt"`
}

// Source is a site's code source as stored: {kind:"folder", path} or
// {kind:"github", url, branch}. Only the fields of its kind are encoded.
type Source struct {
	Kind   string
	Path   string // folder
	URL    string // github
	Branch string // github; resolved branch name
	// TagPattern (a site's source) is the tag pattern it follows, ""
	// when it follows its branch; Tag (a deploy's source) the tag it
	// deployed.
	TagPattern string
	Tag        string
}

// MarshalJSON implements json.Marshaler.
func (s Source) MarshalJSON() ([]byte, error) { return json.Marshal(s.fields(nil, false)) }

func (s Source) fields(c *Commit, withCommit bool) map[string]any {
	m := map[string]any{"kind": s.Kind}
	switch s.Kind {
	case KindFolder:
		m["path"] = s.Path
	default:
		m["url"] = s.URL
		m["branch"] = s.Branch
		if withCommit {
			m["tag"] = nullable(s.Tag)
		} else {
			m["tagPattern"] = nullable(s.TagPattern)
		}
	}
	if withCommit {
		m["commit"] = c
	}
	return m
}

// SourceWithCommit is a Source plus the commit it resolved to (deploys and
// inspections). Commit is nil for folders and before fetch.
type SourceWithCommit struct {
	Source
	Commit *Commit
}

// MarshalJSON implements json.Marshaler.
func (s SourceWithCommit) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.Source.fields(s.Commit, true))
}

// SourceInput is a source in a request. For github, URL is already
// normalised to https://github.com/<owner>/<repo> by the API, and a branch
// given in the URL (/tree/<branch>) has been moved into Branch. A nil Branch
// means the repo's default branch.
type SourceInput struct {
	// TagPattern (github): follow the newest matching tag ("" the branch).
	TagPattern string
	Kind       string
	Path       string
	URL        string
	Branch     *string
}

// SiteConfig holds every overridable value (docs/api.md 5.1).
type SiteConfig struct {
	RootDir        *string `json:"rootDir"`
	InstallCommand string  `json:"installCommand"`
	BuildCommand   *string `json:"buildCommand"`
	StartCommand   *string `json:"startCommand"`
	ReleaseCommand *string `json:"releaseCommand"`
	// ReleaseFolder is where the release command runs: null = automatic,
	// "." = the top folder, else a folder (docs/api.md 5.1).
	ReleaseFolder *string `json:"releaseFolder"`
	OutputDir     *string `json:"outputDir"`
	NodeVersion   string  `json:"nodeVersion"`
	HealthPath    string  `json:"healthPath"`
	// BackgroundProcesses are the site's background processes (5.7).
	BackgroundProcesses []BackgroundProcess `json:"backgroundProcesses"`
	// AutoDeploy: a push to the tracked branch deploys (GitHub sources).
	AutoDeploy bool `json:"autoDeploy"`
	// CopyAllFiles: a local-folder deploy copies every file instead of
	// sharing unchanged asset files with the last deploy.
	CopyAllFiles bool `json:"copyAllFiles"`
	// LegacyOpenSSL: builds and the app run with Node's legacy OpenSSL
	// provider ("Older build tools").
	LegacyOpenSSL bool `json:"legacyOpenSSL"`
	// Standalone: a Next.js site with the detected start command starts
	// from its standalone build ("Start from the standalone build").
	Standalone bool `json:"standalone"`
	// LiveFolder: a static site from a local folder with no build command
	// is served straight from that folder, so new files are live at once
	// ("Serve live from this folder"; docs/api.md 5.1).
	LiveFolder bool `json:"liveFolder"`
}

// BackgroundProcess is one background process of a site (docs/api.md 5.1).
type BackgroundProcess struct {
	Name    string  `json:"name"`
	Folder  *string `json:"folder"`
	Command string  `json:"command"`
}

// SiteProcess is one process of a site (docs/api.md 5.1 "processes").
type SiteProcess struct {
	Name        string  `json:"name"`
	Kind        string  `json:"kind"` // web | background
	State       string  `json:"state"`
	PID         *int    `json:"pid"`
	StartedAt   Time    `json:"startedAt"`
	Restarts    int     `json:"restarts"`
	MemoryBytes int64   `json:"memoryBytes"`
	CPUPercent  float64 `json:"cpuPercent"`
	LastError   *string `json:"lastError"`
	Crash       *Crash  `json:"crash"`
}

// SiteWarning flags a background process in trouble.
type SiteWarning struct {
	Code    string `json:"code"` // background_crashed | background_restarting
	Process string `json:"process"`
	Message string `json:"message"`
}

// Release is a built release.
type Release struct {
	ID        string  `json:"id"`
	Number    int     `json:"number"`
	Commit    *Commit `json:"commit"`
	CreatedAt Time    `json:"createdAt"`
	// StandaloneBuilt (site.release only): this release's build made a
	// Next.js standalone server. Left out when false.
	StandaloneBuilt bool `json:"standaloneBuilt,omitempty"`
	// LiveFolder (site.release only): the folder this release serves live
	// (a live-folder site), else null. Rolling back is not possible then.
	LiveFolder *string `json:"liveFolder"`
}

// ReleaseItem is a release in the releases list.
type ReleaseItem struct {
	Release
	Current bool `json:"current"`
}

// Process describes a running site process.
type Process struct {
	PID         int     `json:"pid"`
	Port        int     `json:"port"`
	StartedAt   Time    `json:"startedAt"`
	MemoryBytes int64   `json:"memoryBytes"`
	CPUPercent  float64 `json:"cpuPercent"`
	Restarts    int     `json:"restarts"`
}

// Crash is set while a site is crashed or in restart backoff.
type Crash struct {
	ExitCode *int `json:"exitCode"`
	At       Time `json:"at"`
	Count    int  `json:"count"`
	RetryAt  Time `json:"retryAt"`
	// Suggestions: a site process's crash only (docs/api.md 6.1).
	Suggestions []Suggestion `json:"suggestions,omitempty"`
}

// Suggestion is what a failed deploy's log or a crashed process's last
// output says, by rule (docs/api.md 6.1, SPEC section 21).
type Suggestion struct {
	Code      string  `json:"code"`
	Line      string  `json:"line"`
	Message   string  `json:"message"`
	Action    string  `json:"action"`
	Setting   *string `json:"setting"`
	Address   *string `json:"address"`
	Database  bool    `json:"database"`
	Extension *string `json:"extension"`
	Program   *string `json:"program"`
	Path      *string `json:"path"`
	Command   *string `json:"command"`
	BuiltWith *string `json:"builtWith"`
	Node      *string `json:"node"`
}

// DeployStall says the start has shown no progress for a minute
// (docs/api.md 6.1).
type DeployStall struct {
	Since   Time     `json:"since"`
	Message string   `json:"message"`
	Lines   []string `json:"lines"`
	Spinner *string  `json:"spinner"`
}

// Pending says a saved change is not live yet.
type Pending struct {
	Action  string   `json:"action"`  // restart | rebuild
	Reasons []string `json:"reasons"` // env | settings
}

// DeploySummary is the short deploy form embedded in a Site.
type DeploySummary struct {
	ID            string  `json:"id"`
	Number        int     `json:"number"`
	Status        string  `json:"status"`
	Trigger       string  `json:"trigger"`
	Step          *string `json:"step"`
	FailedStep    *string `json:"failedStep"`
	QueuePosition *int    `json:"queuePosition"`
	StartedAt     Time    `json:"startedAt"`
	FinishedAt    Time    `json:"finishedAt"`
}

// Site is the whole site object (docs/api.md 5.1).
// SiteRedirect is one redirect or reverse-proxy rule configured on a site.
type SiteRedirect struct {
	ID     int64  `json:"id"`
	Host   string `json:"host"`
	From   string `json:"from"`
	To     string `json:"to"`
	Status int    `json:"status"`
}

type Site struct {
	Name           string         `json:"name"`
	DisplayName    string         `json:"displayName"`
	Group          string         `json:"group"`
	Redirects      []SiteRedirect `json:"redirects"`
	Type           string         `json:"type"`
	State          string         `json:"state"`
	StateChangedAt Time           `json:"stateChangedAt"`
	Serving        bool           `json:"serving"`
	LocalURL       string         `json:"localUrl"`
	Domains        []string       `json:"domains"`
	Source         Source         `json:"source"`
	Workspace      bool           `json:"workspace"` // rootDir is an app of a workspace
	Config         SiteConfig     `json:"config"`
	Release        *Release       `json:"release"`
	Process        *Process       `json:"process"`
	Crash          *Crash         `json:"crash"`
	Processes      []SiteProcess  `json:"processes"`
	Warning        *SiteWarning   `json:"warning"`
	ActiveDeploy   *DeploySummary `json:"activeDeploy"`
	LastDeploy     *DeploySummary `json:"lastDeploy"`
	Pending        *Pending       `json:"pending"`
	// AutoDeploy is a GitHub site's auto-deploy watch (section 12.3); null
	// for folder sources.
	AutoDeploy *AutoDeploy `json:"autoDeploy"`
	// Alert is a failed automatic deploy, until a deploy succeeds.
	Alert *SiteAlert `json:"alert"`
	// ProjectEnv: the project's example file line by line (docs/api.md
	// 5.1), null when it has none; EnvFiles: real env files with names the
	// site has no value for.
	ProjectEnv *ProjectEnv   `json:"projectEnv"`
	EnvFiles   []EnvFileInfo `json:"envFiles"`
	// Redis is the site's Redis summary (docs/api.md 5.1, 10.4).
	Redis SiteRedis `json:"redis"`
	// Import is the site's import from Docker while its record is kept
	// (docs/api.md 5.1, 15), else null.
	Import *ImportSummary `json:"import"`
	// SuggestedRepo is the GitHub repo a folder site imported from Docker
	// was cloned from (docs/api.md 5.1), else null.
	SuggestedRepo *RepoLink `json:"suggestedRepo"`
	// CommandChecks say where the release command and background processes
	// run and whether their scripts are there (docs/api.md 5.1).
	CommandChecks []CommandCheck `json:"commandChecks"`
	CreatedAt     Time           `json:"createdAt"`
}

// CommandCheck is where a release command or background process runs and
// whether its package scripts are there (docs/api.md 5.1).
type CommandCheck struct {
	Command   string  `json:"command"` // release | background
	Process   *string `json:"process"`
	Folder    string  `json:"folder"`
	Auto      bool    `json:"auto"`
	Note      *string `json:"note"`
	Problem   *string `json:"problem"`
	FixFolder *string `json:"fixFolder"`
}

// CommandFix is the folder a release command or background process finds
// its scripts in (deploy error script_missing).
type CommandFix struct {
	Command string  `json:"command"`
	Process *string `json:"process"`
	Folder  string  `json:"folder"`
}

// DeployRetry says what "Try again" does (docs/api.md 6.1).
type DeployRetry struct {
	ResumeStep *string `json:"resumeStep"`
}

// DeployRef names a deploy.
type DeployRef struct {
	ID     string `json:"id"`
	Number int    `json:"number"`
}

// RepoLink is a GitHub repo and branch.
type RepoLink struct {
	Repo   string  `json:"repo"`
	Branch *string `json:"branch"`
}

// AutoDeploy is a GitHub site's auto-deploy state.
type AutoDeploy struct {
	State     string  `json:"state"` // on | paused | off
	Message   *string `json:"message"`
	CheckedAt Time    `json:"checkedAt"`
	Head      *string `json:"head"`
	// Tag is the newest matching tag a site following tags saw.
	Tag *string `json:"tag"`
}

// SiteAlert is a failed automatic deploy.
type SiteAlert struct {
	Code     string  `json:"code"` // auto_deploy_failed
	DeployID string  `json:"deployId"`
	Number   int     `json:"number"`
	Step     *string `json:"step"`
	Message  string  `json:"message"`
	Commit   *Commit `json:"commit"`
	At       Time    `json:"at"`
}

// Step is one deploy step.
type Step struct {
	Name       string  `json:"name"`
	Status     string  `json:"status"`
	StartedAt  Time    `json:"startedAt"`
	FinishedAt Time    `json:"finishedAt"`
	DurationMs *int64  `json:"durationMs"`
	Detail     *string `json:"detail"`
}

// DeployError is set on a failed deploy.
type DeployError struct {
	Code    string  `json:"code"`
	Step    *string `json:"step"`
	Message string  `json:"message"`
	// Output is the last lines the new version printed (start, health).
	Output []string `json:"output"`
	// Unreachable is the service Output says the new version could not
	// reach, else nil (docs/api.md 6.1).
	Unreachable *Unreachable `json:"unreachable"`
	// MissingPath is a path from a Linux or Docker setup the build, release
	// command or new version could not use, else nil (docs/api.md 6.1).
	MissingPath *MissingPath `json:"missingPath"`
	// NativeBuild says the install failed compiling native modules, else
	// nil (docs/api.md 6.1).
	NativeBuild *NativeBuild `json:"nativeBuild"`
	// CommandFix is the folder the release command or a background process
	// finds its scripts in (script_missing), else nil.
	CommandFix *CommandFix `json:"commandFix"`
	// Suggestions are what the log says, by rule ([] when none).
	Suggestions []Suggestion `json:"suggestions"`
}

// NativeBuild is an install that failed compiling native modules
// (node-gyp): which packages, the Node version, and an older LTS to try.
type NativeBuild struct {
	Packages       []string `json:"packages"`
	NodeVersion    *string  `json:"nodeVersion"`
	TryNode        *string  `json:"tryNode"`
	NoPython       bool     `json:"noPython"`
	NoVisualStudio bool     `json:"noVisualStudio"`
}

// MissingPath is a Linux or Docker path (/data/assets) an app could not
// use. Path is only ever such a path; Value is a path inside the site's
// storage folder that Setting can be set to.
type MissingPath struct {
	Path    string  `json:"path"`
	Folder  bool    `json:"folder"`
	Setting *string `json:"setting"`
	// Set: Setting has a value of the site's own.
	Set   bool    `json:"set"`
	Value *string `json:"value"`
}

// Storage is a site's storage folder (docs/api.md 5.8).
type Storage struct {
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Files    int64  `json:"files"`
	Complete bool   `json:"complete"`
}

// Unreachable is a service a new version could not reach: never a
// setting's value, only the host, port and the setting's name.
type Unreachable struct {
	Kind       string  `json:"kind"`    // database | redis | other
	Product    *string `json:"product"` // postgres | mysql | mongodb | redis, or null
	Host       string  `json:"host"`
	Port       *int    `json:"port"`
	Setting    *string `json:"setting"`
	ThisPC     bool    `json:"thisPc"`
	Reason     string  `json:"reason"` // refused | timeout | not_found | unknown
	DockerOnly bool    `json:"dockerOnly"`
}

// RollbackRef names the release a rollback re-activates.
type RollbackRef struct {
	ReleaseID string `json:"releaseId"`
	Number    int    `json:"number"`
}

// Deploy is the whole deploy object (docs/api.md 6.1).
type Deploy struct {
	ID            string           `json:"id"`
	Site          string           `json:"site"`
	Number        int              `json:"number"`
	Trigger       string           `json:"trigger"`
	Status        string           `json:"status"`
	Source        SourceWithCommit `json:"source"`
	ReleaseID     *string          `json:"releaseId"`
	RollbackOf    *RollbackRef     `json:"rollbackOf"`
	QueuePosition *int             `json:"queuePosition"`
	CreatedAt     Time             `json:"createdAt"`
	StartedAt     Time             `json:"startedAt"`
	FinishedAt    Time             `json:"finishedAt"`
	DurationMs    *int64           `json:"durationMs"`
	Steps         []Step           `json:"steps"`
	Error         *DeployError     `json:"error"`
	// Retry is set when "Try again" is offered (docs/api.md 6.1);
	// ResumedFrom names the deploy whose build this one reused.
	Retry       *DeployRetry `json:"retry"`
	ResumedFrom *DeployRef   `json:"resumedFrom"`
	// ImportID is the import the deploy is part of, else nil; Stall says
	// the start has shown no progress for a minute, else nil.
	ImportID *string      `json:"importId"`
	Stall    *DeployStall `json:"stall"`
}

// Finished reports whether the deploy reached a final status.
func (d Deploy) Finished() bool {
	switch d.Status {
	case DeploySucceeded, DeployFailed, DeployCancelled:
		return true
	}
	return false
}

// Problem is one inspection finding.
type Problem struct {
	Code     string `json:"code"`
	Blocking bool   `json:"blocking"`
	Message  string `json:"message"`
}

// Inspection is the result of inspecting a source (docs/api.md 4).
type Inspection struct {
	Source                SourceWithCommit `json:"source"`
	Type                  *string          `json:"type"`
	PackageManager        string           `json:"packageManager"`
	PackageManagerVersion *string          `json:"packageManagerVersion"`
	NodeVersion           string           `json:"nodeVersion"`
	NodeVersionFrom       string           `json:"nodeVersionFrom"`
	RootDir               *string          `json:"rootDir"`
	InstallCommand        string           `json:"installCommand"`
	BuildCommand          *string          `json:"buildCommand"`
	StartCommand          *string          `json:"startCommand"`
	OutputDir             *string          `json:"outputDir"`
	HealthPath            string           `json:"healthPath"`
	EnvKeys               []string         `json:"envKeys"`
	EnvHints              []EnvHint        `json:"envHints"`
	EnvFiles              []EnvFileInfo    `json:"envFiles"`
	Problems              []Problem        `json:"problems"`
	// Workspace is set when the source top is a pnpm or npm workspace;
	// RootDir is then the chosen app.
	Workspace *Workspace `json:"workspace"`
	// NeedsRedis: the project uses Redis (docs/api.md 4); RedisReason names
	// why (a client package such as "bullmq", or "REDIS_URL").
	NeedsRedis  bool    `json:"needsRedis"`
	RedisReason *string `json:"redisReason"`
	// RepoSize is a GitHub repo's size from its file list (docs/api.md 4);
	// null for folders or when GitHub's list is too long to read at once.
	RepoSize *RepoSize `json:"repoSize"`
	// BuildCommandFrom is "package.json" when buildCommand is the
	// workspace top's own build script, else null; PackageBuildCommand is
	// then the per-package command (docs/api.md 4, SPEC section 21).
	BuildCommandFrom    *string `json:"buildCommandFrom"`
	PackageBuildCommand *string `json:"packageBuildCommand"`
	// Requirements are what the app needs, checked against this server
	// (docs/api.md 5.9).
	Requirements []requirements.Line `json:"requirements"`
}

// RepoSize is how big a GitHub repo's files are and, over 1 GB, a plain
// warning (not blocking) naming the folders that make it big
// (docs/api.md 4).
type RepoSize struct {
	Bytes   int64        `json:"bytes"`
	Files   int          `json:"files"`
	Folders []FolderSize `json:"folders"`
	Warning *string      `json:"warning"`
}

// FolderSize is a repo folder (relative, forward slashes) and its bytes.
type FolderSize struct {
	Folder string `json:"folder"`
	Bytes  int64  `json:"bytes"`
}

// Workspace describes a workspace source (docs/api.md 4).
type Workspace struct {
	Turbo bool           `json:"turbo"`
	Apps  []WorkspaceApp `json:"apps"` // best guess first; may be empty
	// Background are the background process candidates (docs/api.md 4).
	Background []BackgroundCandidate `json:"background"`
}

// WorkspaceApp is a workspace package that can run as a site.
type WorkspaceApp struct {
	Name    string `json:"name"`
	Folder  string `json:"folder"`
	Type    string `json:"type"`
	Website bool   `json:"website"`
}

// BackgroundCandidate is a workspace package that could run as a
// background process.
type BackgroundCandidate struct {
	Name      string `json:"name"`
	Folder    string `json:"folder"`
	Process   string `json:"process"`
	Suggested bool   `json:"suggested"`
}

// BlockingProblem returns the first blocking problem, if any.
func (i Inspection) BlockingProblem() *Problem {
	for k := range i.Problems {
		if i.Problems[k].Blocking {
			return &i.Problems[k]
		}
	}
	return nil
}

// LogLine is one log line.
type LogLine struct {
	Time   Time   `json:"time"`
	Stream string `json:"stream"` // out | err | system
	// Process is the background process the line belongs to; nil for the
	// website and the whole site.
	Process *string `json:"process"`
	Text    string  `json:"text"`
}

// EnvVar is a variable's metadata. Values never appear in lists.
type EnvVar struct {
	Key       string `json:"key"`
	BuildTime bool   `json:"buildTime"`
	UpdatedAt Time   `json:"updatedAt"`
}

// EnvList is the response of GET /api/sites/{name}/env.
type EnvList struct {
	Vars    []EnvVar `json:"vars"`
	Pending *Pending `json:"pending"`
}

// EnvHint is a variable a project's example files list, for the add-site
// form (docs/api.md section 4).
type EnvHint struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Example     string `json:"example"`
}

// ProjectEnv is the project's example file line by line (docs/api.md 5.1).
type ProjectEnv struct {
	File   string              `json:"file"`
	Lines  []EnvLine           `json:"lines"`
	Others []ProjectEnvSection `json:"others"`
}

// ProjectEnvSection is another example file with the variables File does
// not list.
type ProjectEnvSection struct {
	File  string    `json:"file"`
	Lines []EnvLine `json:"lines"`
}

// EnvLine is one line of an example file. In JSON a comment has only
// kind and text, a blank line only kind, a variable the other fields.
type EnvLine struct {
	Kind     string `json:"kind"`
	Text     string `json:"text,omitempty"`
	Name     string `json:"name,omitempty"`
	Example  string `json:"example,omitempty"`
	Comment  string `json:"comment,omitempty"`
	Set      bool   `json:"set,omitempty"`
	Asked    bool   `json:"asked,omitempty"`
	Hidden   bool   `json:"hidden,omitempty"`
	Provided bool   `json:"provided,omitempty"`
}

// MarshalJSON writes the fields of the line's kind.
func (l EnvLine) MarshalJSON() ([]byte, error) {
	switch l.Kind {
	case "comment":
		return json.Marshal(struct {
			Kind string `json:"kind"`
			Text string `json:"text"`
		}{l.Kind, l.Text})
	case "variable":
		return json.Marshal(struct {
			Kind     string `json:"kind"`
			Name     string `json:"name"`
			Example  string `json:"example"`
			Comment  string `json:"comment"`
			Set      bool   `json:"set"`
			Asked    bool   `json:"asked"`
			Hidden   bool   `json:"hidden"`
			Provided bool   `json:"provided"`
		}{l.Kind, l.Name, l.Example, l.Comment, l.Set, l.Asked, l.Hidden, l.Provided})
	}
	return json.Marshal(struct {
		Kind string `json:"kind"`
	}{l.Kind})
}

// EnvFileInfo is a real env file of a folder source.
type EnvFileInfo struct {
	File   string  `json:"file"`
	Folder *string `json:"folder"`
	Names  int     `json:"names"`
}

// EnvImported says which file an imported value came from.
type EnvImported struct {
	Name   string  `json:"name"`
	File   string  `json:"file"`
	Folder *string `json:"folder"`
}

// EnvImportResult is the response of POST /api/sites/{name}/env/import-files.
type EnvImportResult struct {
	EnvList
	RebuildKeys []string      `json:"rebuildKeys"`
	Imported    []EnvImported `json:"imported"`
	Kept        []string      `json:"kept"`
}

// EnvPatchResult is the response of PATCH /api/sites/{name}/env.
type EnvPatchResult struct {
	EnvList
	RebuildKeys []string `json:"rebuildKeys"`
}

// Tool is an installed portable tool.
type Tool struct {
	Name      string   `json:"name"`
	Version   string   `json:"version"`
	SizeBytes int64    `json:"sizeBytes"`
	UsedBy    []string `json:"usedBy"`
}

// Download is a tool download in progress (or recently failed).
type Download struct {
	Name          string  `json:"name"`
	Version       string  `json:"version"`
	ReceivedBytes int64   `json:"receivedBytes"`
	TotalBytes    *int64  `json:"totalBytes"`
	State         string  `json:"state"` // downloading | verifying | extracting | failed
	Error         *string `json:"error"`
}

// System is the response of GET /api/system and the "system" event.
type System struct {
	Version   string     `json:"version"`
	StartedAt Time       `json:"startedAt"`
	ProxyPort int        `json:"proxyPort"`
	Proxy     ProxyState `json:"proxy"`
	AdminPort int        `json:"adminPort"`
	Tools     []Tool     `json:"tools"`
	Downloads []Download `json:"downloads"`
}

// LogSettings are the app-log rotation settings.
type LogSettings struct {
	MaxFileMB int `json:"maxFileMB"`
	KeepFiles int `json:"keepFiles"`
}

// ProxyState is the sites (proxy) listener's state, in System and
// Settings. Reason, HeldBy and SuggestedPort are null while it listens;
// HeldBy is also null when the program could not be found.
type ProxyState struct {
	Port          int     `json:"port"`
	Listening     bool    `json:"listening"`
	Reason        *string `json:"reason"` // in_use | not_allowed | failed
	HeldBy        *string `json:"heldBy"`
	SuggestedPort *int    `json:"suggestedPort"`
}

// Settings is the response of GET/PATCH /api/settings.
type Settings struct {
	ProxyPort int         `json:"proxyPort"`
	Proxy     ProxyState  `json:"proxy"`
	AdminPort int         `json:"adminPort"`
	Logs      LogSettings `json:"logs"`
}

// SettingsPatch is a validated PATCH /api/settings body; nil means
// unchanged. The API has already checked ranges and that the resulting
// ports differ; the backend checks that a new port can be bound.
type SettingsPatch struct {
	ProxyPort *int
	AdminPort *int
	MaxFileMB *int
	KeepFiles *int
}

// SiteStats is one entry of the "stats" event.
type SiteStats struct {
	Name        string         `json:"name"`
	MemoryBytes int64          `json:"memoryBytes"`
	CPUPercent  float64        `json:"cpuPercent"`
	Processes   []ProcessStats `json:"processes"`
}

// ProcessStats is one process in a stats entry ("web" is the website).
type ProcessStats struct {
	Name        string  `json:"name"`
	MemoryBytes int64   `json:"memoryBytes"`
	CPUPercent  float64 `json:"cpuPercent"`
}

// Stats is the "stats" event payload.
type Stats struct {
	Sites []SiteStats `json:"sites"`
}

// SiteDeleted is the "site.deleted" event payload.
type SiteDeleted struct {
	Name string `json:"name"`
}

// ---- normalisation: lists are [] never null --------------------------------

func nz[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (s Site) normalized() Site {
	s.Domains = nz(s.Domains)
	s.Redirects = nz(s.Redirects)
	if p := s.ProjectEnv; p != nil {
		c := *p
		c.Lines, c.Others = nz(c.Lines), nz(c.Others)
		for i := range c.Others {
			c.Others[i].Lines = nz(c.Others[i].Lines)
		}
		s.ProjectEnv = &c
	}
	s.EnvFiles = nz(s.EnvFiles)
	s.Processes = nz(s.Processes)
	s.Config.BackgroundProcesses = nz(s.Config.BackgroundProcesses)
	s.CommandChecks = nz(s.CommandChecks)
	if s.Pending != nil {
		p := *s.Pending
		p.Reasons = nz(p.Reasons)
		s.Pending = &p
	}
	return s
}

func (d Deploy) normalized() Deploy {
	d.Steps = nz(d.Steps)
	if d.Error != nil {
		e := *d.Error
		e.Output = nz(e.Output)
		d.Error = &e
	}
	return d
}

func (i Inspection) normalized() Inspection {
	i.EnvKeys = nz(i.EnvKeys)
	i.EnvHints = nz(i.EnvHints)
	i.EnvFiles = nz(i.EnvFiles)
	i.Problems = nz(i.Problems)
	if i.Workspace != nil {
		w := *i.Workspace
		w.Apps = nz(w.Apps)
		w.Background = nz(w.Background)
		i.Workspace = &w
	}
	return i
}

func (s System) normalized() System {
	s.Tools = nz(s.Tools)
	for k := range s.Tools {
		s.Tools[k].UsedBy = nz(s.Tools[k].UsedBy)
	}
	s.Downloads = nz(s.Downloads)
	return s
}

func (e EnvList) normalized() EnvList {
	e.Vars = nz(e.Vars)
	if e.Pending != nil {
		p := *e.Pending
		p.Reasons = nz(p.Reasons)
		e.Pending = &p
	}
	return e
}

// normalizeEvent fixes up known payload types before encoding.
func normalizeEvent(data any) any {
	switch v := data.(type) {
	case Site:
		return v.normalized()
	case *Site:
		return v.normalized()
	case Deploy:
		return v.normalized()
	case *Deploy:
		return v.normalized()
	case System:
		return v.normalized()
	case *System:
		return v.normalized()
	case Stats:
		v.Sites = nz(v.Sites)
		for k := range v.Sites {
			v.Sites[k].Processes = nz(v.Sites[k].Processes)
		}
		return v
	}
	return data
}

// nullable encodes "" as null.
func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
