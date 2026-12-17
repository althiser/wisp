package backup

import "time"

// Run kinds.
const (
	KindScheduled = "scheduled"
	KindManual    = "manual"
	KindSafety    = "safety" // taken just before a restore
	KindRestore   = "restore"
)

// Run statuses (store.BackupRunning ...) plus "queued" for a job not yet
// started (only ever in Active).
const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
)

// Steps of a running job.
const (
	StepRedis     = "redis"
	StepDump      = "dump"
	StepSettings  = "settings"
	StepStorage   = "storage"
	StepPack      = "pack"
	StepCheck     = "check"
	StepConnect   = "connect"
	StepCopy      = "copy"
	StepRetention = "retention"
	StepFetch     = "fetch"
	StepStop      = "stop"
	StepSafety    = "safety"
	StepStart     = "start"
	// A restore's part steps are the part names (PartDatabase ...).
)

// Database states after a failed restore (Run.DatabaseState).
const (
	DatabaseUnchanged = "unchanged"
	DatabaseMissing   = "missing"
)

// Part result statuses (PartResult.Status).
const (
	PartRestored = "restored"
	PartFailed   = "failed"
	PartSkipped  = "skipped"
)

// PartResult is what a restore did with one part.
type PartResult struct {
	Part    string `json:"part"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// Run is one recorded backup or restore.
type Run struct {
	ID          int64
	Kind        string
	Status      string
	File        string // backup file name ("" before it was named)
	Destination string
	SizeBytes   int64 // 0 until known
	StartedAt   time.Time
	FinishedAt  time.Time
	Error       *Problem
	Parts       []string // a backup's parts
	Warnings    []string
	// Restore only.
	PartResults   []PartResult
	DatabaseState string // after a failed database part: DatabaseUnchanged or DatabaseMissing
	SafetyFile    string // the safety backup taken first
}

// Active is a job waiting or running for a site.
type Active struct {
	Kind      string
	Status    string // StatusQueued or StatusRunning
	Step      string // "" while queued
	File      string // restore: the backup being restored
	Parts     []string
	StartedAt time.Time
}

// StorageSize is the size of a site's storage folder.
type StorageSize struct {
	Bytes, Files int64
	Complete     bool
}

// Contents is what a site has that a backup holds.
type Contents struct {
	Database string // "" for none
	Redis    bool
	Settings int
	Storage  StorageSize
}

// State is everything about one site's backups (the API's SiteBackups).
type State struct {
	Site           string
	Settings       Settings // in force
	Override       Override
	IncludeStorage bool
	Contents       Contents
	Empty          bool
	PasswordSet    bool
	NextAt         time.Time // zero when the schedule is off
	Active         *Active
	LastOK         *Run // newest successful backup
	Failing        *Run // the newest backup, when it failed
	Runs           []Run
	Network        *NetworkState // when the destination is a network folder
	DestError      string        // the destination in force is not usable (one sentence)
}

// NetworkState says whether a network destination can be signed in to.
type NetworkState struct {
	Server   string
	SignedIn bool
	Username string
}

// TestResult is the outcome of Test destination.
type TestResult struct {
	OK      bool
	Problem *Problem
}

// Event is published whenever a site's backup state changes.
type Event struct {
	State State
}

// Error is a refusal the API reports: Kind is "invalid_input",
// "invalid_state", "not_found" or "name_taken".
type Error struct {
	Kind    string
	Message string
	Fields  map[string]string
}

func (e *Error) Error() string { return e.Kind + ": " + e.Message }

// Error kinds.
const (
	KindInvalidInput = "invalid_input"
	KindInvalidState = "invalid_state"
	KindNotFound     = "not_found"
	KindNameTaken    = "name_taken"
)

func invalidInput(fields map[string]string) *Error {
	msg := "Check the highlighted fields."
	if len(fields) == 1 {
		for _, v := range fields {
			msg = v
		}
	}
	return &Error{Kind: KindInvalidInput, Message: msg, Fields: fields}
}

func invalidState(msg string) *Error { return &Error{Kind: KindInvalidState, Message: msg} }

// Plan is what restoring a file would do (the API's RestorePlan).
type Plan struct {
	File, Path  string
	CreatedAt   time.Time
	Site        string
	WISP        string
	SizeBytes   int64
	Format      string
	Parts       []PlanPart
	Settings    *SettingsPlan
	SiteChanges []Change
	Warnings    []string
	Source      *SourceInfo
	NameTaken   *bool
}

// PlanPart is one part in a file.
type PlanPart struct {
	Part      string
	SizeBytes int64
	Files     *int
}

// SettingsPlan says whether the settings can be opened and what they
// change (names only).
type SettingsPlan struct {
	State           string // SettingsReady, SettingsPasswordNeeded, SettingsWrongPassword
	EarlierPassword bool
	Add, Replace    []string
	Unchanged       int
}

// Settings plan states.
const (
	SettingsReady          = "ready"
	SettingsPasswordNeeded = "password_needed"
	SettingsWrongPassword  = "wrong_password"
)

// SourceInfo is the site's source in a file.
type SourceInfo struct {
	Kind      string // "folder" or "github"
	Location  string
	Available *bool
}
