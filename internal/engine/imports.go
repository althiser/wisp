//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"nextserver/internal/docker"
	"nextserver/internal/dockerimport"
	"nextserver/internal/iisimport"
	"nextserver/internal/source"
	"nextserver/internal/store"
)

// Import from Docker (SPEC section 14, "Import" and "Switch over"). The
// scan is package dockerimport's; this file keeps the record of each
// import, runs the import job and Switch over / Switch back
// (importjob.go, switchover.go), and copies data (importcopy.go).
//
// # State machine
//
// A record is made when the user confirms the review (StartImport); the
// scan and the review themselves keep nothing.
//
//	importing ──ok──▶ imported ──Switch over──▶ switching ──ok──▶ switched ──Done with Docker──▶ (record forgotten)
//	    │                │  ▲                      │  │                │
//	    ▼ fails          │  │ ok                   │  └─port taken─▶ port_busy
//	import_failed        │  └──── switching_back ◀─┴── Switch back ────┘  (from switch_failed, port_busy, switched)
//	 │ Try again ▶ importing                 │ fails
//	 │ Remove this import ▶ (site, database and record removed; Docker untouched)
//	                                         ▼
//	                                switch_back_failed ── Try again ▶ switching_back
//	                                                   └─ Switch over ▶ switching
//
// switch_failed and port_busy offer Try again (resume Switch over at the
// step that stopped) and Switch back. imported also offers Remove this
// import. Every step is idempotent and its result is saved before the next
// one starts, so Try again resumes. A job cut off by a service stop is
// left in importing, switching or switching_back; the next start marks it
// import_failed, switch_failed or switch_back_failed with error code
// "interrupted" and the step it was on. Nothing is retried on its own.
//
// The record never holds a setting value or a password: the plan holds
// names only, and the values are read again from the live containers
// (dockerimport.Scanner.Values) by each job that needs them, and kept in
// memory only.

// Import states (docs/api.md 15).
const (
	ImportImporting        = "importing"
	ImportFailed           = "import_failed"
	ImportImported         = "imported"
	ImportSwitching        = "switching"
	ImportPortBusy         = "port_busy"
	ImportSwitchFailed     = "switch_failed"
	ImportSwitched         = "switched"
	ImportSwitchingBack    = "switching_back"
	ImportSwitchBackFailed = "switch_back_failed"
)

// Import actions, as the record offers them (Import.Actions).
const (
	ActionRetry      = "retry"
	ActionRemove     = "remove"
	ActionSwitchOver = "switch_over"
	ActionSwitchBack = "switch_back"
	ActionDone       = "done"
	// ActionCheck (Check again) runs the domain checks of a switched
	// import again; offered when Switch over checked any name.
	ActionCheck = "check"
)

// Import error codes (Import.Error.Code).
const (
	ImportErrChanged     = "changed"       // the Docker site changed since the review
	ImportErrInterrupted = "interrupted"   // NextServer stopped during the step
	ImportErrDocker      = "docker"        // Docker could not be reached or refused
	ImportErrPortBusy    = "port_busy"     // the sites port stayed taken
	ImportErrStep        = "step_failed"   // the step failed; Message says why
	ImportErrDeploy      = "deploy_failed" // the import's deploy failed
	ImportErrGitHub      = "github"        // the GitHub repo can't be read; Message says why
)

// API error codes for imports (docs/api.md 1).
const (
	// CodeDocker: Docker could not be reached or refused a request.
	CodeDocker = "docker_error"
	// CodeDockerChanged: the Docker site changed since it was reviewed.
	CodeDockerChanged = "docker_changed"
)

// EventImport carries an import (Event.Import); EventImportDeleted its ID
// after Done with Docker or Remove this import.
const (
	EventImport        EventKind = "import"
	EventImportDeleted EventKind = "import.deleted"
)

// ImportDocker is the engine client as imports use it: the scan's reads
// and read-only commands, archive reads and the three changes Switch over
// and Switch back make (package docker; the app adapts *docker.Client).
type ImportDocker interface {
	dockerimport.Docker
	Version(ctx context.Context) (docker.Version, error)
	// Archive streams path in the container as tar.
	Archive(ctx context.Context, containerID, path string) (io.ReadCloser, error)
	Stop(ctx context.Context, id string, grace time.Duration) error
	Start(ctx context.Context, id string) error
	UpdateRestartPolicy(ctx context.Context, id string, p docker.RestartPolicy) error
}

// ImportDatabase is the managed PostgreSQL as imports use it (package
// postgres through the app).
type ImportDatabase interface {
	// Managed returns the managed server's major version and the
	// extensions its build ships (nil when unknown: not checked).
	Managed() (major int, extensions []string)
	// Running reports whether the server accepts connections.
	Running() bool
	// HasDatabase reports whether the site has a database.
	HasDatabase(ctx context.Context, site string) (bool, error)
	// Create makes the site's database and sets envKey on the site to its
	// connection string, replacing a value the site has.
	Create(ctx context.Context, site, envKey string) error
	// URL is the site's connection string; Port the server's port.
	URL(ctx context.Context, site string) (string, error)
	Port() int
	// CheckArchive checks a custom-format dump with pg_restore --list.
	CheckArchive(ctx context.Context, file string) error
	// Restore replaces the site's database with the dump (restored into a
	// new database first, swapped in when complete).
	Restore(ctx context.Context, site, file string) error
	// Drop drops the site's database, if it has one.
	Drop(ctx context.Context, site string) error
}

// ImportDNS is the Cloudflare part of Switch over (package tunnel through
// the app). Every method may be called while Cloudflare is not connected.
type ImportDNS interface {
	// ForeignTunnelRecord reports whether hostname's DNS record is one
	// CNAME to another Cloudflare tunnel (<id>.cfargotunnel.com, not
	// NextServer's) in a domain NextServer is connected to, and its target.
	ForeignTunnelRecord(ctx context.Context, hostname string) (target string, ok bool, err error)
	// Repoint replaces that record (still pointing at target) with
	// NextServer's own record for site.
	Repoint(ctx context.Context, site, hostname, target string) error
	// Restore removes NextServer's record for hostname and puts back a
	// CNAME to target.
	Restore(ctx context.Context, site, hostname, target string) error
	// Connected reports whether hostname is under a domain connected to
	// Cloudflare (with NextServer's tunnel): only those are routed and
	// checked (SPEC section 19).
	Connected(hostname string) bool
	// WildcardOnly reports whether hostname has no DNS record of its own
	// and a wildcard record ("*.<parent>") that does not send it to
	// NextServer's tunnel covers it; wildcard is that record's name and
	// content its target. Read-only.
	WildcardOnly(ctx context.Context, hostname string) (wildcard, content string, ok bool, err error)
	// Route creates NextServer's record for hostname (one of site's
	// domains) on its tunnel, never replacing a record.
	Route(ctx context.Context, site, hostname string) error
	// Unroute removes the record Route made (nothing else).
	Unroute(ctx context.Context, site, hostname string) error
	// Check fetches hostname's identity path through Cloudflare once
	// (SPEC section 16): nil when this NextServer answered.
	Check(ctx context.Context, hostname string) *NameProblem
	// SiteChanged says the site's domains are now domains (records of
	// removed ones go).
	SiteChanged(site string, domains []string)
}

// ImportGitHub is the GitHub connection as imports use it (package github
// through the app).
type ImportGitHub interface {
	// RepoAccess checks whether repo (owner/repo) and branch (if given)
	// can be read with the current connection, and how localCommit (if
	// given) relates to the branch head, without downloading anything.
	// Failures are reported in the answer, never as an error.
	RepoAccess(ctx context.Context, repo, branch, localCommit string) GitHubAccess
}

// GitHub access states (GitHubAccess.State, docs/api.md 15.1).
const (
	AccessOK          = "ok"
	AccessNotSignedIn = "not_signed_in"
	AccessNoAccess    = "no_access"
	AccessNotFound    = "not_found"
	// AccessBranchMissing: the repo can be read but the branch is gone
	// from GitHub; DefaultBranch says what to offer instead.
	AccessBranchMissing = "branch_missing"
	AccessError         = "error"
)

// How the Docker site's commit relates to the branch head.
const (
	RelationSame        = "same"
	RelationLocalBehind = "local_behind"
	RelationLocalAhead  = "local_ahead_or_different"
	RelationUnknown     = "unknown"
)

// GitHubAccess is whether an import can deploy from the plan's GitHub repo
// and watch it (docs/api.md 15.1, the plan's "github").
type GitHubAccess struct {
	State string `json:"state"`
	// Message is one plain sentence ("" when ok and nothing needs saying).
	Message string `json:"message"`
	// InstallURL is where the repos the app may read are chosen ("" when
	// that does not help).
	InstallURL string `json:"installUrl"`
	// CanDeploy: the code can be fetched now (ok, or a public repo while
	// NextServer isn't signed in).
	CanDeploy   bool   `json:"canDeploy"`
	Repo        string `json:"repo"`
	Branch      string `json:"branch"`
	BranchHead  string `json:"branchHead"`
	LocalCommit string `json:"localCommit"`
	Relation    string `json:"relation"`
	// DefaultBranch is the repo's default branch when the repo could be
	// read ("" otherwise).
	DefaultBranch string `json:"defaultBranch"`
	// RepoSize is the size of BranchHead's files, with a warning over 1 GB
	// (nil when the code can't be fetched now or the list can't be read).
	RepoSize *RepoSize `json:"repoSize"`
}

// ImportDeps is what imports need besides the engine.
type ImportDeps struct {
	// GitHub checks a GitHub source's access. nil: not checked (imports
	// from GitHub go ahead and fail at their deploy if the repo can't be
	// read).
	GitHub ImportGitHub
	// Docker returns the shared engine client. nil: import is not
	// available.
	Docker func() (ImportDocker, error)
	// Database is the managed PostgreSQL. nil: databases can't be copied.
	Database ImportDatabase
	// DNS is Cloudflare. nil: domains are attached without DNS changes.
	DNS ImportDNS
	// FS and Inspect override the scan's file reads and build-folder
	// inspection (tests). WSLDistros are passed to the scan.
	FS         dockerimport.FS
	Inspect    dockerimport.Inspector
	WSLDistros []string
	// PortWait bounds the wait for the sites port after the stop (default
	// 30 s, SPEC section 14); PortPoll is the interval (default 1 s).
	PortWait, PortPoll time.Duration
	// StopGrace is how long a container may take to stop (default 10 s).
	StopGrace time.Duration
	// CheckWait bounds how long Switch over checks each name until it
	// reaches NextServer (default 60 s); CheckPoll is the interval
	// (default 5 s).
	CheckWait, CheckPoll time.Duration
	// IIS is Import from IIS (iisimports.go). nil: not available.
	IIS *IISDeps
}

// NameProblem is why a name did not reach NextServer (the codes of
// docs/api.md 11.2: tunnel_down, other_server, not_nextserver,
// unreachable).
type NameProblem struct {
	Code    string
	Message string
	Details string
}

// ---- API objects (docs/api.md 15) ----

// DockerStatus is GET /api/docker.
type DockerStatus struct {
	// State: running, not_running, not_answering, access_denied, too_old,
	// error, unavailable (this NextServer has no Docker support).
	State      string                 `json:"state"`
	Message    *string                `json:"message"`
	Version    *string                `json:"version"`
	APIVersion *string                `json:"apiVersion"`
	Overview   *dockerimport.Overview `json:"overview"`
}

// DockerPlan is POST /api/docker/plan.
type DockerPlan struct {
	Plan dockerimport.Plan `json:"plan"`
	// NameTaken: a site of the plan's name exists.
	NameTaken bool `json:"nameTaken"`
	// Import is this project's import NextServer keeps, if any.
	Import *ImportSummary `json:"import"`
	// GitHub is the access check of the plan's GitHub source (nil unless
	// the source is a GitHub repo and GitHub can be checked).
	GitHub *GitHubAccess `json:"github"`
}

// Import sources (ImportChoices.Source).
const (
	ImportFromGitHub = "github"
	ImportFromFolder = "folder"
)

// ImportChoices are the user's answers on the review screen.
type ImportChoices struct {
	Name string `json:"name"`
	// Source is where the site's code comes from: "github" or "folder"
	// (the build folder, with the repo kept as a suggested link). ""
	// in records made before the choice existed: the plan's source.
	Source string `json:"source,omitempty"`
	// Repo (owner/repo) and Branch fill in what the plan is missing;
	// Branch also replaces the plan's branch (one gone from GitHub).
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	// TagPattern makes the GitHub site follow tags matching it instead of
	// the branch ("" = the branch, the default).
	TagPattern string `json:"tagPattern,omitempty"`
	// SuggestBranchMissing: from the folder, the plan's branch no longer
	// exists on GitHub and the repo's default branch was not known, so
	// the suggested link names no branch.
	SuggestBranchMissing bool `json:"suggestBranchMissing,omitempty"`
	// Volumes overrides the plan's copy choice per volume name.
	Volumes map[string]bool `json:"volumes"`
	// NotNeeded are requirement IDs the user marked Not needed on the
	// review (SPEC section 21); they don't block the import and the site
	// keeps them acknowledged.
	NotNeeded []string `json:"notNeeded,omitempty"`
	// WithoutDatabase imports without copying the database.
	WithoutDatabase bool `json:"withoutDatabase"`
	// EmptyDatabase sets up an empty database for a plan whose postgres
	// setting names a server by address that no container on this PC
	// publishes (Plan.DatabaseAddress, SPEC section 20); the setting then
	// points at it. false keeps the address.
	EmptyDatabase bool `json:"emptyDatabase,omitempty"`
	// Domains are the site's domains, attached at Switch over (nil: the
	// plan's).
	Domains []string `json:"domains"`
	// ImportEnvFiles (IIS) copies the values of the folder's .env files
	// into the site's settings, below the PM2 app's own.
	ImportEnvFiles bool `json:"importEnvFiles,omitempty"`
}

// StartImportRequest is POST /api/imports.
type StartImportRequest struct {
	Project     string
	Fingerprint string
	Choices     ImportChoices
}

// ImportStep is one step of the current job.
type ImportStep struct {
	Name    string  `json:"name"`
	Label   string  `json:"label"`
	Status  string  `json:"status"` // pending, running, done, skipped, failed
	Message *string `json:"message"`
	// DeployID is the deploy step's deploy (trigger import) once it is
	// queued; nil for other steps.
	DeployID *string `json:"deployId"`
}

// ImportError is why a job stopped.
type ImportError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Step    string `json:"step"`
}

// ImportContainer is a container Switch over stopped (or will stop).
type ImportContainer struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Role          string `json:"role"`
	RestartPolicy string `json:"restartPolicy"`
	WasRunning    bool   `json:"wasRunning"`
	Stopped       bool   `json:"stopped"`
	PolicyChanged bool   `json:"policyChanged"`
	Ports         []int  `json:"ports"`
}

// ImportDNSChange is a DNS record Switch over repointed, or created for a
// name only a wildcard covered (Wildcard set; Switch back deletes it).
type ImportDNSChange struct {
	Hostname       string `json:"hostname"`
	OriginalTarget string `json:"originalTarget"`
	Repointed      bool   `json:"repointed"`
	Restored       bool   `json:"restored"`
	// Wildcard is the wildcard record ("*.example.com") that answered for
	// the name before NextServer created a record of its own; nil for a
	// repointed record.
	Wildcard *string `json:"wildcard"`
}

// ImportNameCheck is whether a domain reached NextServer after Switch
// over (SPEC section 19).
type ImportNameCheck struct {
	Hostname string `json:"hostname"`
	OK       bool   `json:"ok"`
	// Code and Message say why not (nil when OK): tunnel_down,
	// other_server, not_nextserver or unreachable.
	Code      *string `json:"code"`
	Message   *string `json:"message"`
	Details   *string `json:"details"`
	CheckedAt Time    `json:"checkedAt"`
}

// ImportSwitch is what Switch over changed.
type ImportSwitch struct {
	Containers []ImportContainer `json:"containers"`
	Domains    []string          `json:"domains"`
	DNS        []ImportDNSChange `json:"dns"`
	// Hints are the DNS or proxy changes the user makes by hand.
	Hints []string `json:"hints"`
	// Checks are the last checks of the domains under a connected
	// Cloudflare domain; Warning is true when one did not reach NextServer.
	Checks  []ImportNameCheck `json:"checks"`
	Warning bool              `json:"warning"`
	// IIS is what Switch over changed in IIS, PM2 and HTTPS on this server
	// (imports from IIS only).
	IIS *IISSwitch `json:"iis"`
}

// Import is one import (docs/api.md 15).
type Import struct {
	ID string `json:"id"`
	// Kind is "docker" or "iis".
	Kind    string       `json:"kind"`
	Project string       `json:"project"`
	Site    string       `json:"site"`
	State   string       `json:"state"`
	Step    *string      `json:"step"`
	Steps   []ImportStep `json:"steps"`
	Error   *ImportError `json:"error"`
	// Plan is a Docker import's plan, IIS an IIS import's (the other nil).
	Plan      *dockerimport.Plan `json:"plan"`
	IIS       *iisimport.Plan    `json:"iis"`
	Choices   ImportChoices      `json:"choices"`
	Switch    *ImportSwitch      `json:"switch"`
	Skipped   []string           `json:"skipped"`
	Previous  []string           `json:"previous"`
	Actions   []string           `json:"actions"`
	CreatedAt Time               `json:"createdAt"`
	UpdatedAt Time               `json:"updatedAt"`
}

// ImportSummary is the site object's "import".
type ImportSummary struct {
	ID      string       `json:"id"`
	Kind    string       `json:"kind"`
	State   string       `json:"state"`
	Step    *string      `json:"step"`
	Error   *ImportError `json:"error"`
	Actions []string     `json:"actions"`
	// Stops are what Switch over stops: containers ("name (role)"), or the
	// PM2 app and the IIS site.
	Stops []string `json:"stops"`
}

// ---- stored JSON ----

type stepRec struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
	// DeployID is the deploy step's deploy, once it is queued.
	DeployID string `json:"deployId,omitempty"`
}

type progressRec struct {
	Kind            string            `json:"kind"` // import, switch_over, switch_back
	Steps           []stepRec         `json:"steps"`
	SiteCreated     bool              `json:"siteCreated,omitempty"`
	DatabaseCreated bool              `json:"databaseCreated,omitempty"`
	SiteStopped     bool              `json:"siteStopped,omitempty"` // Switch over stopped the site for its copies
	Folders         map[string]string `json:"folders,omitempty"`     // volume -> storage subfolder
	Skipped         []string          `json:"skipped,omitempty"`
	Previous        []string          `json:"previous,omitempty"`
}

type switchRec struct {
	Containers []switchCtr `json:"containers"`
	Domains    []string    `json:"domains"`
	DNS        []dnsRec    `json:"dns"`
	Hints      []string    `json:"hints"`
	Checks     []checkRec  `json:"checks,omitempty"`
	// IIS is what Switch over changed for an import from IIS.
	IIS *iisSwitchRec `json:"iis,omitempty"`
}

type checkRec struct {
	Hostname  string    `json:"hostname"`
	OK        bool      `json:"ok"`
	Code      string    `json:"code,omitempty"`
	Message   string    `json:"message,omitempty"`
	Details   string    `json:"details,omitempty"`
	CheckedAt time.Time `json:"checkedAt"`
}

type switchCtr struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Role          string `json:"role"`
	Policy        string `json:"policy"`
	PolicyRetries int    `json:"policyRetries,omitempty"`
	Recorded      bool   `json:"recorded"` // Policy and WasRunning were read
	WasRunning    bool   `json:"wasRunning"`
	Stopped       bool   `json:"stopped"`
	PolicySet     bool   `json:"policySet"`
	Ports         []int  `json:"ports,omitempty"`
}

type dnsRec struct {
	Hostname  string `json:"hostname"`
	Target    string `json:"target"`
	Repointed bool   `json:"repointed"`
	Restored  bool   `json:"restored"`
	// Wildcard: the name had no record of its own and this wildcard
	// covered it; Switch over created NextServer's record (Repointed) and
	// Switch back deletes it. Target is the wildcard's content.
	Wildcard string `json:"wildcard,omitempty"`
}

// importRec is a stored import, decoded.
type importRec struct {
	row      store.Import
	plan     dockerimport.Plan
	iis      *iisimport.Plan // an import from IIS (row.Kind "iis")
	choices  ImportChoices
	progress progressRec
	sw       switchRec
}

func decodeImport(r store.Import) (*importRec, error) {
	x := &importRec{row: r}
	if r.Kind == ImportKindIIS {
		x.iis = &iisimport.Plan{}
		if err := json.Unmarshal([]byte(r.Plan), x.iis); err != nil {
			return nil, fmt.Errorf("import %d: plan: %w", r.ID, err)
		}
	} else if err := json.Unmarshal([]byte(r.Plan), &x.plan); err != nil {
		return nil, fmt.Errorf("import %d: plan: %w", r.ID, err)
	}
	if r.Choices != "" {
		if err := json.Unmarshal([]byte(r.Choices), &x.choices); err != nil {
			return nil, fmt.Errorf("import %d: choices: %w", r.ID, err)
		}
	}
	if r.Progress != "" {
		if err := json.Unmarshal([]byte(r.Progress), &x.progress); err != nil {
			return nil, fmt.Errorf("import %d: progress: %w", r.ID, err)
		}
	}
	if r.Switch != "" {
		if err := json.Unmarshal([]byte(r.Switch), &x.sw); err != nil {
			return nil, fmt.Errorf("import %d: switch: %w", r.ID, err)
		}
	}
	return x, nil
}

func (x *importRec) encode() store.Import {
	r := x.row
	b, _ := json.Marshal(x.choices)
	r.Choices = string(b)
	b, _ = json.Marshal(x.progress)
	r.Progress = string(b)
	b, _ = json.Marshal(x.sw)
	r.Switch = string(b)
	return r
}

// ---- steps ----

// Steps of each job, in order.
var (
	importSteps     = []string{"check", "site", "database", "redis", "volumes", "deploy"}
	switchOverSteps = []string{"check", "stop_app", "database", "volumes", "stop_data", "restart_policy", "port", "domains", "reach"}
	switchBackSteps = []string{"domains", "restart_policy", "start"}
)

var stepLabels = map[string]string{
	"check":          "Check the Docker site",
	"site":           "Create the site",
	"database":       "Copy the database",
	"redis":          "Turn on Redis",
	"volumes":        "Copy the files",
	"deploy":         "Build and start",
	"stop_app":       "Stop the app's containers",
	"stop_data":      "Stop the database and Redis containers",
	"restart_policy": "Keep the containers stopped",
	"port":           "Wait for the sites port",
	"domains":        "Move the domains",
	"reach":          "Check the domains reach NextServer",
	"start":          "Start the containers",
}

func stepLabel(name string) string {
	if l, ok := stepLabels[name]; ok {
		return l
	}
	return name
}

func newSteps(names []string) []stepRec {
	out := make([]stepRec, len(names))
	for i, n := range names {
		out[i] = stepRec{Name: n, Status: "pending"}
	}
	return out
}

func (x *importRec) step(name string) *stepRec {
	for i := range x.progress.Steps {
		if x.progress.Steps[i].Name == name {
			return &x.progress.Steps[i]
		}
	}
	return nil
}

func (x *importRec) stepDone(name string) bool {
	s := x.step(name)
	return s != nil && (s.Status == "done" || s.Status == "skipped")
}

// startJob sets up the record for a job of kind: a fresh list of steps,
// or (resume) the old one with its finished steps kept.
func (x *importRec) startJob(kind, state string, names []string, resume bool) {
	if !resume || x.progress.Kind != kind || len(x.progress.Steps) == 0 {
		x.progress.Kind = kind
		x.progress.Steps = newSteps(names)
	} else {
		for i := range x.progress.Steps {
			if s := &x.progress.Steps[i]; s.Status == "failed" || s.Status == "running" {
				s.Status, s.Message = "pending", ""
			}
		}
	}
	x.row.State, x.row.Step, x.row.ErrorCode, x.row.Error = state, "", "", ""
}

// actions are what the record offers in its state.
func importActions(state, errCode string) []string {
	switch state {
	case ImportFailed:
		if errCode == ImportErrChanged {
			return []string{ActionRemove}
		}
		return []string{ActionRetry, ActionRemove}
	case ImportImported:
		return []string{ActionSwitchOver, ActionRemove}
	case ImportPortBusy, ImportSwitchFailed:
		return []string{ActionRetry, ActionSwitchBack}
	case ImportSwitched:
		return []string{ActionSwitchBack, ActionDone}
	case ImportSwitchBackFailed:
		return []string{ActionRetry, ActionSwitchOver}
	}
	return []string{}
}

func (x *importRec) view() Import {
	r := x.row
	v := Import{ID: idStr(r.ID), Kind: x.kind(), Project: r.Project, Site: r.Site, State: r.State, Choices: x.choices,
		Steps: []ImportStep{}, Skipped: append([]string{}, x.progress.Skipped...), Previous: append([]string{}, x.progress.Previous...),
		Actions: importActions(r.State, r.ErrorCode), CreatedAt: T(r.CreatedAt), UpdatedAt: T(r.UpdatedAt)}
	if x.iis != nil {
		v.IIS = x.iis
	} else {
		p := x.plan
		v.Plan = &p
	}
	if r.State == ImportSwitched && len(x.sw.Checks) > 0 {
		v.Actions = append(v.Actions, ActionCheck)
	}
	if v.Choices.Domains == nil {
		v.Choices.Domains = []string{}
	}
	if v.Choices.Volumes == nil {
		v.Choices.Volumes = map[string]bool{}
	}
	if r.Step != "" {
		s := r.Step
		v.Step = &s
	}
	for _, s := range x.progress.Steps {
		v.Steps = append(v.Steps, ImportStep{Name: s.Name, Label: stepLabel(s.Name), Status: s.Status, Message: nullStr(s.Message),
			DeployID: nullStr(s.DeployID)})
	}
	if r.ErrorCode != "" {
		v.Error = &ImportError{Code: r.ErrorCode, Message: r.Error, Step: r.Step}
	}
	if len(x.sw.Containers) > 0 || len(x.sw.Domains) > 0 || len(x.sw.DNS) > 0 || len(x.sw.Hints) > 0 || len(x.sw.Checks) > 0 || x.sw.IIS != nil {
		sw := &ImportSwitch{Containers: []ImportContainer{}, Domains: append([]string{}, x.sw.Domains...), DNS: []ImportDNSChange{},
			Hints: append([]string{}, x.sw.Hints...), Checks: []ImportNameCheck{}}
		for _, c := range x.sw.Checks {
			sw.Checks = append(sw.Checks, ImportNameCheck{Hostname: c.Hostname, OK: c.OK, Code: nullStr(c.Code), Message: nullStr(c.Message),
				Details: nullStr(c.Details), CheckedAt: T(c.CheckedAt)})
			if !c.OK {
				sw.Warning = true
			}
		}
		for _, c := range x.sw.Containers {
			sw.Containers = append(sw.Containers, ImportContainer{ID: c.ID, Name: c.Name, Role: c.Role, RestartPolicy: c.Policy,
				WasRunning: c.WasRunning, Stopped: c.Stopped, PolicyChanged: c.PolicySet, Ports: append([]int{}, c.Ports...)})
		}
		for _, d := range x.sw.DNS {
			sw.DNS = append(sw.DNS, ImportDNSChange{Hostname: d.Hostname, OriginalTarget: d.Target, Repointed: d.Repointed, Restored: d.Restored,
				Wildcard: nullStr(d.Wildcard)})
		}
		sw.IIS = x.sw.IIS.view()
		v.Switch = sw
	}
	return v
}

// kind is the record's kind ("docker" for rows made before kinds).
func (x *importRec) kind() string {
	if x.row.Kind == ImportKindIIS {
		return ImportKindIIS
	}
	return ImportKindDocker
}

func (x *importRec) summary() *ImportSummary {
	v := x.view()
	s := &ImportSummary{ID: v.ID, Kind: v.Kind, State: v.State, Step: v.Step, Error: v.Error, Actions: v.Actions, Stops: []string{}}
	if x.iis != nil {
		s.Stops = iisStops(*x.iis)
		return s
	}
	for _, c := range x.plan.Stop {
		s.Stops = append(s.Stops, c.Container+" ("+c.Role+")")
	}
	return s
}

// ---- the importer ----

// importer runs import jobs: at most one per import (and so per site).
type importer struct {
	deps   ImportDeps
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	running map[int64]bool
	closed  bool
}

func newImporter(d ImportDeps) *importer {
	if d.PortWait <= 0 {
		d.PortWait = 30 * time.Second
	}
	if d.PortPoll <= 0 {
		d.PortPoll = time.Second
	}
	if d.StopGrace <= 0 {
		d.StopGrace = 10 * time.Second
	}
	if d.CheckWait <= 0 {
		d.CheckWait = 60 * time.Second
	}
	if d.CheckPoll <= 0 {
		d.CheckPoll = 5 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &importer{deps: d, ctx: ctx, cancel: cancel, running: map[int64]bool{}}
}

func (im *importer) close() {
	im.mu.Lock()
	im.closed = true
	im.mu.Unlock()
	im.cancel()
	im.wg.Wait()
}

// stopping reports whether jobs are being cut off by a shutdown.
func (im *importer) stopping() bool { return im.ctx.Err() != nil }

// claim marks import id as running; false if a job runs for it already.
func (im *importer) claim(id int64) bool {
	im.mu.Lock()
	defer im.mu.Unlock()
	if im.closed || im.running[id] {
		return false
	}
	im.running[id] = true
	return true
}

func (im *importer) busy(id int64) bool {
	im.mu.Lock()
	defer im.mu.Unlock()
	return im.running[id]
}

// run starts job for a claimed import in the background.
func (im *importer) run(id int64, job func(ctx context.Context)) {
	im.wg.Add(1)
	go func() {
		defer im.wg.Done()
		defer func() {
			im.mu.Lock()
			delete(im.running, id)
			im.mu.Unlock()
		}()
		job(im.ctx)
	}()
}

// docker returns the engine client, or a refusal.
func (e *Engine) importDocker() (ImportDocker, error) {
	if e.imp.deps.Docker == nil {
		return nil, errf(CodeInvalidState, "Import from Docker isn't available in this NextServer.")
	}
	d, err := e.imp.deps.Docker()
	if err != nil {
		return nil, &Error{Code: CodeDocker, Message: "NextServer couldn't open Docker's engine.", Err: err}
	}
	return d, nil
}

func (e *Engine) scanner(d ImportDocker) (*dockerimport.Scanner, error) {
	o := dockerimport.Options{Docker: d, FS: e.imp.deps.FS, Inspect: e.imp.deps.Inspect, WSLDistros: e.imp.deps.WSLDistros}
	if db := e.imp.deps.Database; db != nil {
		o.ManagedPostgresMajor, o.ManagedExtensions = db.Managed()
	}
	return dockerimport.New(o)
}

// dockerErr turns a Docker failure into an API error with Docker's plain
// sentence.
func dockerErr(err error) error {
	var ee *Error
	if errors.As(err, &ee) {
		return err
	}
	if errors.Is(err, dockerimport.ErrNoProject) {
		return errf(CodeNotFound, "Docker has no containers of that project (any more).")
	}
	if errors.Is(err, dockerimport.ErrChanged) {
		return &Error{Code: CodeDockerChanged, Message: "The Docker site changed since you reviewed it. Review it again.", Err: err}
	}
	return &Error{Code: CodeDocker, Message: docker.Explain(err), Err: err}
}

// DockerStatus reports whether Docker is reachable and, when it is, every
// compose project on this PC. Docker not running is a normal answer.
func (e *Engine) DockerStatus(ctx context.Context) (DockerStatus, error) {
	if e.imp.deps.Docker == nil {
		m := "Import from Docker isn't available in this NextServer."
		return DockerStatus{State: "unavailable", Message: &m}, nil
	}
	d, err := e.imp.deps.Docker()
	if err != nil {
		m := "NextServer couldn't open Docker's engine."
		return DockerStatus{State: "error", Message: &m}, nil
	}
	fail := func(err error) (DockerStatus, error) {
		st := "error"
		switch docker.KindOf(err) {
		case docker.KindNotRunning:
			st = "not_running"
		case docker.KindNotAnswering:
			st = "not_answering"
		case docker.KindAccessDenied:
			st = "access_denied"
		case docker.KindTooOld:
			st = "too_old"
		case docker.KindCanceled:
			return DockerStatus{}, err
		}
		m := docker.Explain(err)
		if st == "error" {
			e.log.Info("Docker status", "err", err)
		}
		return DockerStatus{State: st, Message: &m}, nil
	}
	v, err := d.Version(ctx)
	if err != nil {
		return fail(err)
	}
	sc, err := e.scanner(d)
	if err != nil {
		return DockerStatus{}, err
	}
	ov, err := sc.Overview(ctx)
	if err != nil {
		return fail(err)
	}
	out := DockerStatus{State: "running", Overview: &ov, Version: nullStr(v.Version), APIVersion: nullStr(v.APIVersion)}
	return out, nil
}

// PlanImport scans one compose project and returns its plan, with
// whether its name is taken and this project's import, if any.
func (e *Engine) PlanImport(ctx context.Context, project string) (DockerPlan, error) {
	if strings.TrimSpace(project) == "" {
		return DockerPlan{}, fieldErr(CodeInvalidInput, "project", "Choose a Docker project.")
	}
	d, err := e.importDocker()
	if err != nil {
		return DockerPlan{}, err
	}
	sc, err := e.scanner(d)
	if err != nil {
		return DockerPlan{}, err
	}
	p, err := sc.Plan(ctx, project)
	if err != nil {
		return DockerPlan{}, dockerErr(err)
	}
	e.checkDockerPlan(ctx, &p)
	out := DockerPlan{Plan: p}
	if p.Name != "" {
		if _, err := e.st.GetSiteByName(ctx, p.Name); err == nil {
			out.NameTaken = true
		}
	}
	if x, err := e.importOfProject(ctx, project); err != nil {
		return DockerPlan{}, err
	} else if x != nil {
		out.Import = x.summary()
	}
	if p.Source.Kind == "github" && p.Source.Repo != "" {
		out.GitHub = e.githubAccess(ctx, p.Source.Repo, p.Source.Branch, p.Source.Commit)
	}
	return out, nil
}

// githubAccess checks repo's access (nil when GitHub can't be checked).
func (e *Engine) githubAccess(ctx context.Context, repo, branch, commit string) *GitHubAccess {
	g := e.imp.deps.GitHub
	if g == nil {
		return nil
	}
	a := g.RepoAccess(ctx, repo, branch, commit)
	a.Repo, a.Branch, a.LocalCommit = repo, branch, commit
	if a.Relation == "" {
		a.Relation = RelationUnknown
	}
	a.RepoSize = e.repoSize(ctx, repo, a)
	return &a
}

// repoSize lists the branch head's files (one trees request, no download)
// for the plan's size warning; nil when that can't be done.
func (e *Engine) repoSize(ctx context.Context, repo string, a GitHubAccess) *RepoSize {
	gh := e.sources.GitHub
	if gh == nil || !a.CanDeploy || len(a.BranchHead) != 40 {
		return nil
	}
	owner, name, _ := strings.Cut(repo, "/")
	rev := source.Revision{Spec: source.Spec{Kind: source.KindGitHub, Owner: owner, Repo: name, Branch: a.Branch},
		Branch: a.Branch, Commit: &source.Commit{SHA: a.BranchHead}}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rs, err := gh.Size(ctx, rev)
	if err != nil {
		e.log.Info("import plan: the repo's size could not be read", "repo", repo, "err", err)
		return nil
	}
	return repoSizeView(&rs)
}

// CheckImportGitHub checks a GitHub repo for the review screen again (after
// connecting GitHub or choosing repos): POST /api/docker/github.
func (e *Engine) CheckImportGitHub(ctx context.Context, repo, branch, commit string) (GitHubAccess, error) {
	repo = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(repo), "https://github.com/"), ".git")
	fields := map[string]string{}
	if !repoRE.MatchString(repo) {
		fields["repo"] = "Enter the repo as owner/name, like acme/shop."
	}
	branch = strings.TrimSpace(branch)
	if branch != "" && !validBranchName(branch) {
		fields["branch"] = "That isn't a valid branch name."
	}
	commit = strings.ToLower(strings.TrimSpace(commit))
	if commit != "" && (len(commit) != 40 || strings.Trim(commit, "0123456789abcdef") != "") {
		fields["commit"] = "That isn't a commit."
	}
	if len(fields) > 0 {
		return GitHubAccess{}, fieldsErr(fields)
	}
	a := e.githubAccess(ctx, repo, branch, commit)
	if a == nil {
		return GitHubAccess{}, errf(CodeInvalidState, "GitHub isn't available in this NextServer.")
	}
	return *a, nil
}

func validBranchName(b string) bool {
	return !strings.ContainsAny(b, " \t\r\n~^:?*[\\") && !strings.HasPrefix(b, "-") && len(b) <= 255
}

// fieldsErr is an invalid_input error for several fields; its message is
// the first field's (by name).
func fieldsErr(fields map[string]string) error {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return &Error{Code: CodeInvalidInput, Message: fields[keys[0]], Fields: fields}
}

var repoRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)

// StartImport checks the user's choices against a fresh scan of the
// project, records the import and starts the job (docs/api.md 15). The
// fingerprint must be the reviewed plan's.
func (e *Engine) StartImport(ctx context.Context, req StartImportRequest) (Import, error) {
	ch := req.Choices
	if err := validateName(ch.Name); err != nil {
		return Import{}, err
	}
	if _, err := e.st.GetSiteByName(ctx, ch.Name); err == nil {
		return Import{}, fieldErr(CodeNameTaken, "name", "A site with this name already exists.")
	}
	if strings.TrimSpace(req.Project) == "" {
		return Import{}, fieldErr(CodeInvalidInput, "project", "Choose a Docker project.")
	}
	if x, err := e.importOfProject(ctx, req.Project); err != nil {
		return Import{}, err
	} else if x != nil {
		return Import{}, errf(CodeInvalidState, "This Docker project is already being imported as the site "+x.row.Site+".")
	}
	if x, err := e.importOfSite(ctx, ch.Name); err != nil {
		return Import{}, err
	} else if x != nil {
		return Import{}, fieldErr(CodeNameTaken, "name", "Another import uses this site name.")
	}
	d, err := e.importDocker()
	if err != nil {
		return Import{}, err
	}
	sc, err := e.scanner(d)
	if err != nil {
		return Import{}, err
	}
	p, err := sc.Plan(ctx, req.Project)
	if err != nil {
		return Import{}, dockerErr(err)
	}
	if req.Fingerprint == "" || p.Fingerprint != req.Fingerprint {
		return Import{}, errf(CodeDockerChanged, "The Docker site changed since you reviewed it. Review it again.")
	}
	if p.Verdict == dockerimport.VerdictCannotImport {
		return Import{}, errf(CodeInvalidState, sentence(p.Reason, "This Docker project can't be imported."))
	}
	if msg := planBlocked(p.Requirements, ch.NotNeeded); msg != "" {
		return Import{}, errf(CodeInvalidState, msg)
	}
	if p.Web == nil {
		return Import{}, errf(CodeInvalidState, "This Docker project has no website to import.")
	}
	fields := map[string]string{}
	missing := func(m string) bool {
		for _, x := range p.Missing {
			if x == m {
				return true
			}
		}
		return false
	}
	ch.Repo, ch.Branch = strings.TrimSpace(ch.Repo), strings.TrimSpace(ch.Branch)
	// The branch chosen on the review wins over the plan's (the clone's
	// branch may no longer exist on GitHub).
	planBranch := p.Source.Branch
	if p.Source.Kind == "github" && ch.Branch != "" {
		planBranch = ch.Branch
	}
	// The source: GitHub or the build folder (docs/api.md 15.2).
	src := strings.TrimSpace(ch.Source)
	hasFolder := p.Source.Path != "" && (p.Source.Kind == "folder" || p.Source.From == "git_clone")
	switch {
	case src != "" && src != ImportFromGitHub && src != ImportFromFolder:
		fields["source"] = "Choose GitHub or the folder as the source."
	case p.Source.Kind == "folder":
		if src == ImportFromGitHub {
			fields["source"] = "The build folder isn't a clone of a GitHub repo, so the site is imported from the folder."
		}
		src = ImportFromFolder
	case p.Source.Kind == "":
		if src == ImportFromFolder {
			fields["source"] = "NextServer can't read this site's build folder. Choose its GitHub repo."
		}
		src = ImportFromGitHub
	case src == ImportFromFolder && !hasFolder:
		fields["source"] = "The site is built from a GitHub link, so there's no folder on this PC to import from."
	case src == "" && !hasFolder:
		src = ImportFromGitHub
	case src == "":
		// No choice made: GitHub when NextServer can deploy from it now.
		if a := e.githubAccess(ctx, p.Source.Repo, planBranch, ""); a == nil || a.CanDeploy {
			src = ImportFromGitHub
		} else if a.State == AccessBranchMissing {
			fields["branch"] = sentence(a.Message, "The branch "+planBranch+" no longer exists on GitHub.") + " Choose another branch, or import from the folder."
		} else {
			fields["source"] = sentence(a.Message, "NextServer can't read the GitHub repo.") + " Choose to import from GitHub or from the folder."
		}
	}
	ch.Source = src
	if p.Source.Kind == "" || missing(dockerimport.MissingRepo) {
		if !repoRE.MatchString(ch.Repo) {
			fields["repo"] = "Choose the GitHub repo this site's code comes from."
		}
	} else {
		ch.Repo = ""
	}
	switch {
	case missing(dockerimport.MissingBranch) || (p.Source.Kind == "" && ch.Repo != ""):
		// From the folder the branch is optional: it only goes with the
		// suggested link.
		if ch.Branch == "" && missing(dockerimport.MissingBranch) && src == ImportFromGitHub {
			fields["branch"] = "Choose the branch to deploy."
		}
	case p.Source.Kind == "github" && ch.Branch != "":
		// Another branch than the clone's, chosen on the review.
	case p.Source.Kind == "github" && p.Source.Branch != "" && fields["source"] == "" && fields["branch"] == "":
		ch.Branch = ""
		// The clone's branch may be gone from GitHub: then GitHub needs
		// another branch, and the folder's suggested link takes the
		// repo's default branch rather than one known to be missing.
		if src == ImportFromGitHub || src == ImportFromFolder && hasFolder {
			if a := e.githubAccess(ctx, p.Source.Repo, p.Source.Branch, ""); a != nil && a.State == AccessBranchMissing {
				if src == ImportFromGitHub {
					fields["branch"] = sentence(a.Message, "The branch "+p.Source.Branch+" no longer exists on GitHub.") + " Choose another branch."
				} else {
					ch.Branch = a.DefaultBranch
					ch.SuggestBranchMissing = a.DefaultBranch == ""
				}
			}
		}
	default:
		ch.Branch = ""
	}
	if ch.Branch != "" && !validBranchName(ch.Branch) {
		fields["branch"] = "That isn't a valid branch name."
	}
	if db := p.Database; db != nil && !ch.WithoutDatabase {
		switch db.Verdict {
		case dockerimport.DBCheckFailed, dockerimport.DBNotChecked:
			fields["withoutDatabase"] = sentence(db.Reason, "The database couldn't be checked.") + " Import without the database to go on."
		case dockerimport.DBOK:
			if dbs := e.imp.deps.Database; dbs == nil || !dbs.Running() {
				return Import{}, errf(CodeInvalidState, "Turn on the built-in database server (Settings, Database) first, or import without the database.")
			}
		}
	}
	if p.Database == nil {
		ch.WithoutDatabase = false
	}
	if ch.EmptyDatabase {
		switch {
		case p.Database != nil || p.DatabaseAddress == nil:
			fields["emptyDatabase"] = "This Docker site's database is copied; there's no address to replace."
		case e.imp.deps.Database == nil || !e.imp.deps.Database.Running():
			return Import{}, errf(CodeInvalidState, "Turn on the built-in database server (Settings, Database) first, or keep the address.")
		}
	}
	if ch.Volumes != nil {
		known := map[string]bool{}
		for _, v := range p.Volumes {
			known[v.Name] = true
		}
		for name := range ch.Volumes {
			if !known[name] {
				fields["volumes."+name] = "The plan has no volume of that name."
			}
		}
	}
	if len(fields) > 0 {
		return Import{}, fieldsErr(fields)
	}
	if ch.Domains == nil {
		ch.Domains = []string{}
		for _, dm := range p.Domains {
			ch.Domains = append(ch.Domains, dm.Host)
		}
	}
	doms, err := e.validateDomains(ctx, 0, ch.Domains)
	if err != nil {
		return Import{}, err
	}
	ch.Domains = doms
	planJSON, err := json.Marshal(p)
	if err != nil {
		return Import{}, err
	}
	x := &importRec{plan: p, choices: ch}
	x.row = store.Import{Project: req.Project, Site: ch.Name, Plan: string(planJSON)}
	x.startJob("import", ImportImporting, importSteps, false)
	row, err := e.st.AddImport(ctx, x.encode())
	if err != nil {
		return Import{}, err
	}
	x.row = row
	e.log.Info("import from Docker started", "project", req.Project, "site", ch.Name, "import", row.ID)
	if !e.imp.claim(row.ID) {
		return Import{}, errf(CodeInvalidState, "NextServer is stopping.")
	}
	e.publishImport(x)
	e.imp.run(row.ID, func(ctx context.Context) { e.runImport(ctx, row.ID) })
	return x.view(), nil
}

// sentence returns s, or def when s is empty.
func sentence(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// ListImports returns every import NextServer keeps, oldest first.
func (e *Engine) ListImports(ctx context.Context) ([]Import, error) {
	rows, err := e.st.ListImports(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Import, 0, len(rows))
	for _, r := range rows {
		x, err := decodeImport(r)
		if err != nil {
			return nil, err
		}
		out = append(out, x.view())
	}
	return out, nil
}

func (e *Engine) loadImport(ctx context.Context, id string) (*importRec, error) {
	n, ok := parseID(id)
	if !ok {
		return nil, errf(CodeNotFound, "There is no such import.")
	}
	r, err := e.st.GetImport(ctx, n)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errf(CodeNotFound, "There is no such import.")
	}
	if err != nil {
		return nil, err
	}
	return decodeImport(r)
}

// GetImport returns one import.
func (e *Engine) GetImport(ctx context.Context, id string) (Import, error) {
	x, err := e.loadImport(ctx, id)
	if err != nil {
		return Import{}, err
	}
	return x.view(), nil
}

func (e *Engine) importOfProject(ctx context.Context, project string) (*importRec, error) {
	rows, err := e.st.ListImports(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.Project == project && r.Kind != ImportKindIIS {
			return decodeImport(r)
		}
	}
	return nil, nil
}

func (e *Engine) importOfSite(ctx context.Context, site string) (*importRec, error) {
	rows, err := e.st.ListImports(ctx)
	if err != nil {
		return nil, err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Site == site {
			return decodeImport(rows[i])
		}
	}
	return nil, nil
}

// siteImport is the site object's "import".
func (e *Engine) siteImport(ctx context.Context, site string) *ImportSummary {
	x, err := e.importOfSite(ctx, site)
	if err != nil || x == nil {
		return nil
	}
	return x.summary()
}

// saveImport stores x and sends its events.
func (e *Engine) saveImport(ctx context.Context, x *importRec) error {
	row, err := e.st.UpdateImport(context.WithoutCancel(ctx), x.encode())
	if err != nil {
		return err
	}
	x.row = row
	e.publishImport(x)
	return nil
}

func (e *Engine) publishImport(x *importRec) {
	v := x.view()
	e.bus.publish(Event{Kind: EventImport, Import: &v})
	if x.row.Site != "" {
		e.notify.siteChanged(x.row.Site, e.publishSite)
	}
}

// beginAction checks that action is offered in x's state and claims the
// import for a job.
func (e *Engine) beginAction(x *importRec, action string) error {
	ok := false
	for _, a := range importActions(x.row.State, x.row.ErrorCode) {
		if a == action {
			ok = true
		}
	}
	if !ok || e.imp.busy(x.row.ID) {
		return errf(CodeInvalidState, importStateRefusal(x.row.State))
	}
	if !e.imp.claim(x.row.ID) {
		return errf(CodeInvalidState, "NextServer is stopping, or this import is busy.")
	}
	return nil
}

func importStateRefusal(state string) string {
	switch state {
	case ImportImporting:
		return "The import is still running."
	case ImportSwitching:
		return "Switch over is still running."
	case ImportSwitchingBack:
		return "Switch back is still running."
	case ImportSwitched:
		return "The site has already switched over."
	case ImportImported:
		return "The site hasn't switched over."
	}
	return "That isn't possible in the import's current state."
}

// RetryImport resumes the job that stopped (Try again): the import, Switch
// over or Switch back, at the step it stopped on.
func (e *Engine) RetryImport(ctx context.Context, id string) (Import, error) {
	x, err := e.loadImport(ctx, id)
	if err != nil {
		return Import{}, err
	}
	if err := e.beginAction(x, ActionRetry); err != nil {
		return Import{}, err
	}
	var job func(context.Context)
	if x.iis != nil {
		return e.launch(ctx, x, e.iisRetry(x))
	}
	switch x.row.State {
	case ImportFailed:
		x.startJob("import", ImportImporting, importSteps, true)
		job = func(ctx context.Context) { e.runImport(ctx, x.row.ID) }
	case ImportSwitchFailed, ImportPortBusy:
		x.startJob("switch_over", ImportSwitching, switchOverSteps, true)
		job = func(ctx context.Context) { e.runSwitchOver(ctx, x.row.ID) }
	case ImportSwitchBackFailed:
		x.startJob("switch_back", ImportSwitchingBack, switchBackSteps, true)
		job = func(ctx context.Context) { e.runSwitchBack(ctx, x.row.ID) }
	}
	return e.launch(ctx, x, job)
}

// launch saves x and starts job; the import must be claimed.
func (e *Engine) launch(ctx context.Context, x *importRec, job func(context.Context)) (Import, error) {
	if err := e.saveImport(ctx, x); err != nil {
		e.imp.mu.Lock()
		delete(e.imp.running, x.row.ID)
		e.imp.mu.Unlock()
		return Import{}, err
	}
	e.imp.run(x.row.ID, job)
	return x.view(), nil
}

// SwitchOver starts Switch over (SPEC section 14); confirm must be the
// site's name.
func (e *Engine) SwitchOver(ctx context.Context, id, confirm string) (Import, error) {
	x, err := e.loadImport(ctx, id)
	if err != nil {
		return Import{}, err
	}
	if confirm != x.row.Site {
		return Import{}, fieldErr(CodeInvalidInput, "confirm", "Type the site's name to confirm.")
	}
	if _, err := e.getSite(ctx, x.row.Site); err != nil {
		return Import{}, err
	}
	if err := e.beginAction(x, ActionSwitchOver); err != nil {
		return Import{}, err
	}
	e.log.Info("switch over started", "site", x.row.Site, "import", x.row.ID, "kind", x.kind())
	if x.iis != nil {
		x.startJob("switch_over", ImportSwitching, iisSwitchOverSteps, false)
		return e.launch(ctx, x, func(ctx context.Context) { e.runIISSwitchOver(ctx, x.row.ID) })
	}
	x.startJob("switch_over", ImportSwitching, switchOverSteps, false)
	return e.launch(ctx, x, func(ctx context.Context) { e.runSwitchOver(ctx, x.row.ID) })
}

// SwitchBack starts Switch back: the domains are detached (and DNS records
// restored), the containers' restart policies restored and the containers
// started. The site and its data stay.
func (e *Engine) SwitchBack(ctx context.Context, id string) (Import, error) {
	x, err := e.loadImport(ctx, id)
	if err != nil {
		return Import{}, err
	}
	if err := e.beginAction(x, ActionSwitchBack); err != nil {
		return Import{}, err
	}
	e.log.Info("switch back started", "site", x.row.Site, "import", x.row.ID, "kind", x.kind())
	if x.iis != nil {
		x.startJob("switch_back", ImportSwitchingBack, iisSwitchBackSteps, false)
		return e.launch(ctx, x, func(ctx context.Context) { e.runIISSwitchBack(ctx, x.row.ID) })
	}
	x.startJob("switch_back", ImportSwitchingBack, switchBackSteps, false)
	return e.launch(ctx, x, func(ctx context.Context) { e.runSwitchBack(ctx, x.row.ID) })
}

// DoneWithDocker forgets a switched import's record (DoneWithImport).
func (e *Engine) DoneWithDocker(ctx context.Context, id string) error {
	return e.DoneWithImport(ctx, id)
}

// DoneWithImport ("Done with Docker", "Done with IIS") forgets a switched
// import's record. Nothing in Docker, IIS, PM2 or NextServer changes.
func (e *Engine) DoneWithImport(ctx context.Context, id string) error {
	x, err := e.loadImport(ctx, id)
	if err != nil {
		return err
	}
	if err := e.beginAction(x, ActionDone); err != nil {
		return err
	}
	defer e.release(x.row.ID)
	if err := e.st.DeleteImport(ctx, x.row.ID); err != nil {
		return err
	}
	e.log.Info("done with the import: record forgotten", "site", x.row.Site, "import", x.row.ID, "kind", x.kind())
	e.publishImportDeleted(x)
	return nil
}

func (e *Engine) release(id int64) {
	e.imp.mu.Lock()
	delete(e.imp.running, id)
	e.imp.mu.Unlock()
}

func (e *Engine) publishImportDeleted(x *importRec) {
	e.bus.publish(Event{Kind: EventImportDeleted, Import: &Import{ID: idStr(x.row.ID)}})
	if x.row.Site != "" {
		e.notify.siteChanged(x.row.Site, e.publishSite)
	}
}

// RemoveImport deletes a failed (or not yet switched) import: the site it
// made and that site's database, then the record. Docker is not touched.
// confirm must be the site's name.
func (e *Engine) RemoveImport(ctx context.Context, id, confirm string) error {
	x, err := e.loadImport(ctx, id)
	if err != nil {
		return err
	}
	if confirm != x.row.Site {
		return fieldErr(CodeInvalidInput, "confirm", "Type the site's name to confirm.")
	}
	if err := e.beginAction(x, ActionRemove); err != nil {
		return err
	}
	defer e.release(x.row.ID)
	if x.progress.SiteCreated {
		if _, err := e.getSite(ctx, x.row.Site); err == nil {
			if db := e.imp.deps.Database; db != nil && x.iis == nil {
				if err := db.Drop(ctx, x.row.Site); err != nil {
					return err
				}
			}
			if err := e.DeleteSite(ctx, x.row.Site, x.row.Site); err != nil {
				return err
			}
		}
	}
	if err := e.st.DeleteImport(ctx, x.row.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	e.log.Info("import removed", "site", x.row.Site, "import", x.row.ID, "siteRemoved", x.progress.SiteCreated)
	e.publishImportDeleted(x)
	return nil
}

// siteDeletedImports forgets the imports of a deleted site unless Switch
// over changed something in Docker (those keep what Switch back needs).
func (e *Engine) siteDeletedImports(site string) {
	ctx := context.Background()
	rows, err := e.st.ListImports(ctx)
	if err != nil {
		return
	}
	for _, r := range rows {
		if r.Site != site || e.imp.busy(r.ID) {
			continue
		}
		if r.State == ImportFailed || r.State == ImportImported {
			if e.st.DeleteImport(ctx, r.ID) == nil {
				x, err := decodeImport(r)
				if err == nil {
					e.bus.publish(Event{Kind: EventImportDeleted, Import: &Import{ID: idStr(x.row.ID)}})
				}
			}
		}
	}
}

// recoverImports marks jobs a previous run left unfinished as interrupted
// at the step they were on. Nothing is retried.
func (e *Engine) recoverImports(ctx context.Context) error {
	rows, err := e.st.ListImports(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		var failed string
		switch r.State {
		case ImportImporting:
			failed = ImportFailed
		case ImportSwitching:
			failed = ImportSwitchFailed
		case ImportSwitchingBack:
			failed = ImportSwitchBackFailed
		default:
			continue
		}
		x, err := decodeImport(r)
		if err != nil {
			e.log.Warn("unreadable import record", "import", r.ID, "err", err)
			continue
		}
		for i := range x.progress.Steps {
			if s := &x.progress.Steps[i]; s.Status == "running" {
				s.Status = "failed"
				if x.row.Step == "" {
					x.row.Step = s.Name
				}
			}
		}
		x.row.State, x.row.ErrorCode = failed, ImportErrInterrupted
		what := "the import"
		switch failed {
		case ImportSwitchFailed:
			what = "Switch over"
		case ImportSwitchBackFailed:
			what = "Switch back"
		}
		x.row.Error = "NextServer stopped during " + what
		if x.row.Step != "" {
			x.row.Error += ", at the step \"" + stepLabel(x.row.Step) + "\""
		}
		x.row.Error += ". Nothing was retried on its own: choose Try again to go on."
		if _, err := e.st.UpdateImport(ctx, x.encode()); err != nil {
			return err
		}
		e.log.Warn("marked an interrupted import job", "import", r.ID, "site", r.Site, "step", x.row.Step)
	}
	return nil
}

// ---- job helpers ----

// jobRun is one job's view of its record.
type jobRun struct {
	e     *Engine
	x     *importRec
	ctx   context.Context
	noted time.Time // last note saved
}

// begin marks step running (and saves).
func (j *jobRun) begin(step string) {
	if s := j.x.step(step); s != nil {
		s.Status, s.Message, s.DeployID = "running", "", ""
	}
	j.x.row.Step = step
	j.save()
}

// done marks step done with an optional message.
func (j *jobRun) done(step, msg string) {
	if s := j.x.step(step); s != nil {
		s.Status, s.Message = "done", msg
	}
	j.save()
}

// note shows msg on a running step (what it is doing now); saved at most
// about once a second, except when the message's kind changes.
func (j *jobRun) note(step, msg string) {
	s := j.x.step(step)
	if s == nil || s.Status != "running" || s.Message == msg {
		return
	}
	kind := func(m string) string { k, _, _ := strings.Cut(m, "("); return k }
	if kind(s.Message) == kind(msg) && time.Since(j.noted) < time.Second {
		return
	}
	s.Message, j.noted = msg, time.Now()
	j.save()
}

func (j *jobRun) skip(step, msg string) {
	if s := j.x.step(step); s != nil {
		s.Status, s.Message = "skipped", msg
	}
	j.save()
}

func (j *jobRun) save() {
	if err := j.e.saveImport(j.ctx, j.x); err != nil {
		j.e.log.Warn("save import", "import", j.x.row.ID, "err", err)
	}
}

// fail stops the job at step in state. During a shutdown nothing is
// recorded: the next start marks the job interrupted.
func (j *jobRun) fail(state, code, msg string, cause error) {
	if j.e.imp.stopping() {
		return
	}
	step := j.x.row.Step
	if s := j.x.step(step); s != nil {
		s.Status = "failed"
	}
	j.x.row.State, j.x.row.ErrorCode, j.x.row.Error = state, code, msg
	j.e.log.Warn("import job stopped", "import", j.x.row.ID, "site", j.x.row.Site, "step", step, "code", code, "err", cause)
	j.save()
}

// finish ends the job in state.
func (j *jobRun) finish(state string) {
	j.x.row.State, j.x.row.Step, j.x.row.ErrorCode, j.x.row.Error = state, "", "", ""
	j.save()
}

func (e *Engine) loadJob(ctx context.Context, id int64) (*jobRun, bool) {
	r, err := e.st.GetImport(ctx, id)
	if err != nil {
		e.log.Warn("load import", "import", id, "err", err)
		return nil, false
	}
	x, err := decodeImport(r)
	if err != nil {
		e.log.Warn("load import", "import", id, "err", err)
		return nil, false
	}
	return &jobRun{e: e, x: x, ctx: ctx}, true
}

// stepErr is a failure's message for the user: an engine refusal's
// sentence, Docker's sentence, or the error text.
func stepErr(err error) string {
	var ee *Error
	if errors.As(err, &ee) && ee.Code != CodeInternal {
		return ee.Message
	}
	var de *docker.Error
	if errors.As(err, &de) {
		return docker.Explain(err)
	}
	var df *deployFailed
	if errors.As(err, &df) {
		return df.msg
	}
	var ce *dockerimport.ChangedError
	if errors.As(err, &ce) {
		return "The Docker site changed since you reviewed it. Remove this import and import it again."
	}
	var ie *iisimport.ChangedError
	if errors.As(err, &ie) {
		return "The IIS site or its PM2 app changed since you reviewed it. Remove this import and import it again."
	}
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "Something went wrong. Details are in the service log."
	}
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return "Something went wrong: " + s
}

// dockerBuildCommand is the build command the site's Docker import took
// from its Dockerfile's RUN steps, or "" when the site has no Docker import
// record or its command was not read from a Dockerfile (SPEC section 21,
// "Use Docker's command").
func (e *Engine) dockerBuildCommand(ctx context.Context, site store.Site) string {
	recs, err := e.st.ListImports(ctx)
	if err != nil {
		return ""
	}
	for _, r := range recs {
		if r.Site != site.Name || (r.Kind != "" && r.Kind != "docker") {
			continue
		}
		var p dockerimport.Plan
		if json.Unmarshal([]byte(r.Plan), &p) != nil || p.Detect == nil {
			return ""
		}
		if p.Detect.BuildCommandFrom == "dockerfile" {
			return strings.TrimSpace(p.Detect.BuildCommand)
		}
		return ""
	}
	return ""
}
