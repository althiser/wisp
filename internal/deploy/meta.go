package deploy

import (
	"encoding/json"
	"time"

	"nextserver/internal/detect"
	"nextserver/internal/source"
)

// Step names (docs/api.md section 6.1).
const (
	StepFetch   = "fetch"
	StepInstall = "install"
	StepBuild   = "build"
	StepRelease = "release"
	StepStart   = "start"
	StepHealth  = "health"
	StepSwap    = "swap"
	// StepBackground stops the old background processes and starts the new
	// ones (sites with background processes only).
	StepBackground = "background"
	StepDrain      = "drain"
	StepPrune      = "prune"
)

// StepStatus is the state of one step.
type StepStatus string

// Step statuses.
const (
	StepPending   StepStatus = "pending"
	StepRunning   StepStatus = "running"
	StepSucceeded StepStatus = "succeeded"
	StepFailed    StepStatus = "failed"
	StepCancelled StepStatus = "cancelled"
	// StepSkipped: a resumed deploy reused this step's work from the
	// deploy it resumes (fetch, install, build; the release command too
	// when a later step had failed).
	StepSkipped StepStatus = "skipped"
)

// Deploy error codes (docs/api.md section 6.1).
const (
	ErrFetchFailed        = "fetch_failed"
	ErrSourceProblem      = "source_problem"
	ErrToolDownloadFailed = "tool_download_failed"
	ErrInstallFailed      = "install_failed"
	ErrLockfileMismatch   = "lockfile_mismatch"
	ErrBuildFailed        = "build_failed"
	ErrReleaseFailed      = "release_failed"
	ErrStartFailed        = "start_failed"
	ErrHealthFailed       = "health_failed"
	ErrSwapFailed         = "swap_failed"
	ErrInterrupted        = "interrupted"
)

// Step is one pipeline step.
type Step struct {
	Name       string     `json:"name"`
	Status     StepStatus `json:"status"`
	StartedAt  time.Time  `json:"startedAt,omitzero"`
	FinishedAt time.Time  `json:"finishedAt,omitzero"`
	Detail     string     `json:"detail,omitempty"`
}

// ErrorInfo explains a failed deploy.
type ErrorInfo struct {
	Code    string `json:"code"`
	Step    string `json:"step"`
	Message string `json:"message"`
	// Output is the last lines the new version printed before it exited or
	// failed its health check (oldest first), else nil.
	Output []string `json:"output,omitempty"`
	// Unreachable is the service Output says the new version could not
	// reach (FindUnreachable), else nil.
	Unreachable *Unreachable `json:"unreachable,omitempty"`
	// MissingPath is a path from a Linux or Docker setup the build, the
	// release command or the new version could not use (FindMissingPath),
	// else nil.
	MissingPath *MissingPath `json:"missingPath,omitempty"`
	// NativeBuild says the install failed compiling native modules
	// (FindNativeBuild), else nil.
	NativeBuild *NativeBuild `json:"nativeBuild,omitempty"`
	// CommandFix is the folder the release command or a background process
	// finds its scripts in, for a script_missing failure where exactly one
	// folder has them (preflight.go), else nil.
	CommandFix *CommandFix `json:"commandFix,omitempty"`
	// Suggestions are what the failed step's output or the new version's
	// last lines say, read by Suggest (at most MaxSuggestions), else nil.
	Suggestions []Suggestion `json:"suggestions,omitempty"`
}

// SourceInfo is the source a deploy fetched (or will fetch).
type SourceInfo struct {
	Kind   source.Kind `json:"kind"`
	Path   string      `json:"path,omitempty"`
	URL    string      `json:"url,omitempty"`
	Owner  string      `json:"owner,omitempty"`
	Repo   string      `json:"repo,omitempty"`
	Branch string      `json:"branch,omitempty"`
	// Tag is the tag deployed (a site following tags), else "".
	Tag    string         `json:"tag,omitempty"`
	Commit *source.Commit `json:"commit,omitempty"`
}

// ResumeRef names a failed deploy, its built release (0 when it kept
// none) and the step it failed at.
type ResumeRef struct {
	DeployID  int64  `json:"deployId"`
	Number    int64  `json:"number"`
	ReleaseID int64  `json:"releaseId,omitempty"`
	Step      string `json:"step,omitempty"`
}

// RollbackRef names the release a rollback re-activates.
type RollbackRef struct {
	ReleaseID int64 `json:"releaseId"`
	Number    int64 `json:"number"`
}

// Meta is the deploy row's Meta JSON.
type Meta struct {
	Steps      []Step       `json:"steps"`
	Error      *ErrorInfo   `json:"error,omitempty"`
	Source     SourceInfo   `json:"source"`
	RollbackOf *RollbackRef `json:"rollbackOf,omitempty"`
	// FromRelease is the release a redeploy rebuilds.
	FromRelease int64 `json:"fromRelease,omitempty"`
	// RetryOf is the failed deploy a retry tries again (TriggerRetry, or
	// an import's Try again), and ResumedFrom is set once the retry reused
	// its built release instead of building again.
	RetryOf     *ResumeRef `json:"retryOf,omitempty"`
	ResumedFrom *ResumeRef `json:"resumedFrom,omitempty"`
	// BuildStartedAt is when the deploy left the queue (pending changes made
	// before it are covered by a successful deploy).
	BuildStartedAt time.Time `json:"buildStartedAt,omitzero"`
	Finished       bool      `json:"finished"`
	// EnvChecked is set once the fetched code was read: EnvExample is then
	// its example file (detect.Result.EnvExample, nil if none) and
	// EnvNeeded the names of it the site must set itself, set or not.
	EnvChecked bool               `json:"envChecked,omitempty"`
	EnvExample *detect.EnvExample `json:"envExample,omitempty"`
	EnvNeeded  []string           `json:"envNeeded,omitempty"`
	// EnvFiles are the real env files of the fetched code (names only).
	EnvFiles []detect.EnvFile `json:"envFiles,omitempty"`
	// Redis is why the fetched code needs a Redis server
	// (detect.Result.Redis), set with EnvChecked; "" if it does not.
	Redis string `json:"redis,omitempty"`
	// Stall is set while the started version has shown no progress for
	// StallAfter before it answered (and kept when the health check then
	// fails); nil otherwise.
	Stall *StallNote `json:"stall,omitempty"`
}

// Step returns a pointer to the named step, or nil.
func (m *Meta) Step(name string) *Step {
	for i := range m.Steps {
		if m.Steps[i].Name == name {
			return &m.Steps[i]
		}
	}
	return nil
}

// Running returns the running step's name, or "".
func (m *Meta) Running() string {
	for _, s := range m.Steps {
		if s.Status == StepRunning {
			return s.Name
		}
	}
	return ""
}

// Clone returns a deep copy.
func (m Meta) Clone() Meta {
	c := m
	c.Steps = append([]Step(nil), m.Steps...)
	if m.Error != nil {
		e := *m.Error
		e.Output = append([]string(nil), m.Error.Output...)
		if u := m.Error.Unreachable; u != nil {
			uc := *u
			e.Unreachable = &uc
		}
		if p := m.Error.MissingPath; p != nil {
			pc := *p
			e.MissingPath = &pc
		}
		e.Suggestions = append([]Suggestion(nil), m.Error.Suggestions...)
		c.Error = &e
	}
	c.EnvNeeded = append([]string(nil), m.EnvNeeded...) // EnvExample is never changed in place
	c.EnvFiles = append([]detect.EnvFile(nil), m.EnvFiles...)
	if m.Source.Commit != nil {
		cm := *m.Source.Commit
		c.Source.Commit = &cm
	}
	if m.Stall != nil {
		st := *m.Stall
		st.Lines = append([]string(nil), m.Stall.Lines...)
		c.Stall = &st
	}
	if m.RollbackOf != nil {
		r := *m.RollbackOf
		c.RollbackOf = &r
	}
	if m.RetryOf != nil {
		r := *m.RetryOf
		c.RetryOf = &r
	}
	if m.ResumedFrom != nil {
		r := *m.ResumedFrom
		c.ResumedFrom = &r
	}
	return c
}

// ParseMeta decodes a deploy's Meta ("" gives an empty Meta).
func ParseMeta(s string) Meta {
	var m Meta
	if s != "" {
		json.Unmarshal([]byte(s), &m)
	}
	return m
}

func (m Meta) encode() string {
	b, _ := json.Marshal(m)
	return string(b)
}

// ReleaseMeta is the release row's Meta JSON.
type ReleaseMeta struct {
	// Number is the number of the deploy that built the release.
	Number      int64      `json:"number"`
	Source      SourceInfo `json:"source"`
	Type        string     `json:"type"`
	RootDir     string     `json:"rootDir,omitempty"`
	OutputDir   string     `json:"outputDir,omitempty"`
	PnpmVersion string     `json:"pnpmVersion,omitempty"`
	// Workspace: RootDir is an app of a workspace at the release top;
	// install and build ran at the top.
	Workspace bool `json:"workspace,omitempty"`
	// Standalone is the Next.js standalone server (server.js) the build
	// produced and prepared, relative to the release folder with forward
	// slashes; "" when there is none (SPEC section 7, "Next.js specifics").
	Standalone string `json:"standalone,omitempty"`
	// BuildInputs are what the build depended on (resume.go), recorded
	// once the build succeeded; a retry resumes after the build only when
	// they are unchanged. Values are plain settings or hashes, never a
	// setting's value.
	BuildInputs map[string]string `json:"buildInputs,omitempty"`
	// Live is set on a release of a live-folder site (SPEC section 7,
	// "Live folder"): the absolute folder it serves, inside the site's
	// source folder. The release's own folder is then an empty
	// placeholder under the site's releases folder, so pruning and
	// cleanup only ever delete that placeholder. A live release can't be
	// rolled back to or rebuilt from.
	Live string `json:"live,omitempty"`
}

// ParseReleaseMeta decodes a release's Meta.
func ParseReleaseMeta(s string) ReleaseMeta {
	var m ReleaseMeta
	if s != "" {
		json.Unmarshal([]byte(s), &m)
	}
	return m
}

func (m ReleaseMeta) encode() string {
	b, _ := json.Marshal(m)
	return string(b)
}
