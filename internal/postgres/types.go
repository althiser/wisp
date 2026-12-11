package postgres

import "time"

// Server states (docs/api.md section 10.1).
const (
	StateOff            = "off"
	StateInstalling     = "installing"
	StateRuntimeMissing = "runtime_missing"
	StateInitializing   = "initializing"
	StateStarting       = "starting"
	StateRunning        = "running"
	StateStopping       = "stopping"
	StateCrashed        = "crashed"
	StateFailed         = "failed"
	StateMoving         = "moving"
)

// Progress steps.
const (
	StepDownload = "download"
	StepVerify   = "verify"
	StepExtract  = "extract"
	StepInit     = "init"
	StepStart    = "start"
	StepMove     = "move"
)

// Problem codes in Status.Error.
const (
	ProblemDownload  = "download_failed"
	ProblemRuntime   = "runtime_missing"
	ProblemFolder    = "folder_not_usable"
	ProblemPortInUse = "port_in_use"
	ProblemInit      = "init_failed"
	ProblemStart     = "start_failed"
	ProblemSignIn    = "sign_in_failed"
	ProblemMove      = "move_failed"
)

// DefaultPort avoids a PostgreSQL the user may already run on 5432.
const DefaultPort = 5433

// Status is the server's state (the API's Postgres object).
type Status struct {
	State          string
	Version        string // "" until downloaded
	Port           int    // 0 if never configured
	DataDir        string // "" if never configured
	DefaultDataDir string
	DefaultPort    int
	Progress       *Progress
	Runtime        *Runtime
	Error          *Problem
	StartedAt      time.Time
	Restarts       int
	Crash          *Crash
	// Major is the server's major version; Default marks the default
	// server (the one /api/postgres shows).
	Major   int
	Default bool
}

// Progress is what a long step has done so far. Received and Total are -1
// when not applicable or unknown.
type Progress struct {
	Step     string
	Received int64
	Total    int64
}

// Runtime describes a missing Visual C++ runtime.
type Runtime struct {
	DownloadURL string
	Missing     []string
}

// Problem is a failure shown to the user: a code and one plain sentence.
type Problem struct {
	Code    string
	Message string
}

// Crash describes repeated server failures.
type Crash struct {
	ExitCode int
	At       time.Time
	Count    int
	RetryAt  time.Time // zero once crashed (no more retries)
}

// Database is a site's database as the API shows it. SizeBytes and
// Connections are -1 until measured or while the server is not running.
type Database struct {
	Name        string
	Role        string
	EnvKey      string
	SizeBytes   int64
	Connections int
	MeasuredAt  time.Time
	CreatedAt   time.Time
	// Server is the major version of the server it lives on; Packs the
	// extension packs installed in it (pack IDs).
	Server  int
	Packs   []string
	Offline bool
}

// Error is a refusal the API reports: Kind is "invalid_input",
// "invalid_state", "port_in_use", "not_found" or "variable_exists"; Field
// names the request field for invalid_input, port_in_use and
// variable_exists.
type Error struct {
	Kind    string
	Field   string
	Message string
	// Fields holds every field message when more than one field is wrong.
	Fields map[string]string
	// Sites are the sites a restart affects (KindRestartRequired).
	Sites []string
}

func (e *Error) Error() string { return e.Kind + ": " + e.Message }

// UserMessage is the plain sentence (other packages read it through an
// interface).
func (e *Error) UserMessage() string { return e.Message }

// Error kinds.
const (
	KindInvalidInput = "invalid_input"
	KindInvalidState = "invalid_state"
	KindPortInUse    = "port_in_use"
	KindNotFound     = "not_found"
	// KindVariableExists: the site already has its own value for the
	// variable a new database would set; creating it again with replace
	// overwrites that value.
	KindVariableExists = "variable_exists"
	// KindRestartRequired: a pack must load at server start; the request
	// is repeated with confirmRestart once the user agreed.
	KindRestartRequired = "restart_required"
	// KindPackMissing: an extension pack is not available for the
	// server's version (nothing was changed).
	KindPackMissing = "pack_missing"
	// KindMoveFailed: the target version could not take the database;
	// nothing was changed.
	KindMoveFailed = "move_failed"
)

func invalidState(msg string) *Error { return &Error{Kind: KindInvalidState, Message: msg} }

func fieldError(field, msg string) *Error {
	return &Error{Kind: KindInvalidInput, Field: field, Message: msg, Fields: map[string]string{field: msg}}
}

// Event is published on every change: Kind "postgres" carries Status,
// Kind "database" carries Site and Database (nil after a drop or detach).
type Event struct {
	Kind     string
	Status   *Status
	Site     string
	Database *Database
}

// Event kinds (the SSE event names).
const (
	EventPostgres = "postgres"
	EventDatabase = "database"
	// EventServer carries Status for any server (every version).
	EventServer = "postgres_server"
)
