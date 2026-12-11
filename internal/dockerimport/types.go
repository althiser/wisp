package dockerimport

import "nextserver/internal/requirements"

// Everything here is JSON-serialisable and safe to return from the API and
// to store with an import: it never holds an environment value, a password,
// a label value other than the hostnames read from routing labels, or a Git
// remote URL. Values are read again from the live containers at import time
// ([Scanner.Values]).

// Verdict is whether a project can be imported.
type Verdict string

// Verdicts.
const (
	// VerdictImportable: the plan is complete, or needs only a choice the
	// review screen asks for (a branch, a name in use).
	VerdictImportable Verdict = "importable"
	// VerdictNeedsRepo: the web service's code was not found (an image-only
	// service, or compose files or build folders NextServer can't read); the
	// review asks for the GitHub repo.
	VerdictNeedsRepo Verdict = "needs_repo"
	// VerdictCannotImport: nothing can be imported (no web service, a
	// database the managed Postgres can't take, a standalone container).
	VerdictCannotImport Verdict = "cannot_import"
)

// Overview is every Docker site on this PC, grouped by compose project.
type Overview struct {
	Projects []ProjectSummary `json:"projects"`
	// Standalone are containers that no compose project started (docker
	// run). They are listed but cannot be imported in v1.
	Standalone []ContainerSummary `json:"standalone"`
}

// ProjectSummary is one compose project in the [Overview].
type ProjectSummary struct {
	Project    string             `json:"project"`
	Containers []ContainerSummary `json:"containers"`
	// Running is how many of Containers are running.
	Running int     `json:"running"`
	Verdict Verdict `json:"verdict"`
	// Reason is one plain sentence explaining the verdict.
	Reason string `json:"reason"`
	// Web is the service that would become the site ("" when none).
	Web string `json:"web,omitempty"`
}

// ContainerSummary is one container in the [Overview].
type ContainerSummary struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Service       string   `json:"service,omitempty"`
	Image         string   `json:"image"`
	State         string   `json:"state"`  // running, exited, ...
	Status        string   `json:"status"` // "Up 3 hours"
	RestartPolicy string   `json:"restartPolicy,omitempty"`
	Ports         []string `json:"ports"` // "0.0.0.0:8080->3000/tcp"
}

// Plan is what importing one compose project would do (SPEC section 14,
// "The plan").
type Plan struct {
	Project string  `json:"project"`
	Verdict Verdict `json:"verdict"`
	Reason  string  `json:"reason"`

	// Name is the suggested site name: the compose project name made valid.
	// Whether it is free is the engine's question.
	Name   string     `json:"name"`
	Source Source     `json:"source"`
	Detect *Detection `json:"detect,omitempty"`

	Web *Service `json:"web,omitempty"`
	// WebAlternatives are other services that could have been the web
	// service (they publish a port or carry routing labels).
	WebAlternatives []string  `json:"webAlternatives"`
	Background      []Service `json:"background"`
	Release         *Service  `json:"release,omitempty"`

	// Settings are the web container's environment, names only, each with
	// what import does with it.
	Settings []Setting `json:"settings"`
	Domains  []Domain  `json:"domains"`
	Database *Database `json:"database,omitempty"`
	// DatabaseAddress is a postgres setting that names a server by address
	// (an IP address or host name) that no Postgres container on this PC
	// publishes, so there is nothing to copy; left out when Database is
	// set or no setting does. The review offers to keep the address (the
	// default) or to set up an empty database.
	DatabaseAddress *DatabaseAddress `json:"databaseAddress,omitempty"`
	Redis           *Redis           `json:"redis,omitempty"`
	Volumes  []Volume  `json:"volumes"`
	// Stop are the containers Switch over will stop, with the restart
	// policies Switch back restores.
	Stop      []StopContainer `json:"stop"`
	Attention []Attention     `json:"attention"`
	// Requirements are what the app needs (SPEC section 21), found in the
	// source, its Dockerfile and compose files and the web container's
	// settings (addresses only, never values). The engine checks them
	// against this server before the review shows them.
	Requirements []requirements.Line `json:"requirements"`
	// Missing are the choices the review must ask for: "repo", "branch".
	Missing []string `json:"missing"`

	// Containers are the containers the plan was made from; with
	// Fingerprint they let [Scanner.Values] check nothing changed since the
	// review.
	Containers  []ContainerRef `json:"containers"`
	Fingerprint string         `json:"fingerprint"`
}

// Missing choices.
const (
	MissingRepo   = "repo"
	MissingBranch = "branch"
)

// Source is where the site's code comes from.
type Source struct {
	// Kind is "github", "folder", or "" when no source was found (Missing
	// then holds "repo").
	Kind string `json:"kind"`
	// Repo is owner/repo for Kind github.
	Repo string `json:"repo,omitempty"`
	// Branch is "" on a detached HEAD (Missing then holds "branch").
	Branch string `json:"branch,omitempty"`
	// Commit is the clone's checked-out commit, if known.
	Commit string `json:"commit,omitempty"`
	// RootDir is the build folder inside the repo (slash form), "" for the
	// top.
	RootDir string `json:"rootDir,omitempty"`
	// Path is the folder for Kind folder; for github it is the local clone
	// the repo was read from, if any.
	Path string `json:"path,omitempty"`
	// From says how it was found: "git_clone" (the build folder is a clone),
	// "git_url" (compose builds from a Git URL), "build_folder".
	From string `json:"from,omitempty"`
	// BuildFolder is the build context as Docker recorded it.
	BuildFolder string `json:"buildFolder,omitempty"`
	// Reason says why no source (or no branch) was found.
	Reason string `json:"reason,omitempty"`
}

// Detection is what inspecting the build folder found (package detect).
type Detection struct {
	Type           string `json:"type"` // nextjs, node, static; "" when nothing can run
	RootDir        string `json:"rootDir"`
	PackageManager string `json:"packageManager"`
	NodeVersion    string `json:"nodeVersion"`
	// NodeVersionFrom says where NodeVersion came from: the project's own
	// files (nvmrc, engines), the web service's Dockerfile (dockerfile:
	// the project pins nothing, so the import pins the major version the
	// image was built on), or default (the newest LTS).
	NodeVersionFrom string `json:"nodeVersionFrom,omitempty"`
	// Dockerfile is the file NodeVersion or the commands were read from.
	Dockerfile     string `json:"dockerfile,omitempty"`
	InstallCommand string `json:"installCommand"`
	BuildCommand   string `json:"buildCommand"`
	StartCommand   string `json:"startCommand"`
	// InstallCommandFrom and BuildCommandFrom say where a command came
	// from (SPEC section 21): "dockerfile" (the Dockerfile's RUN steps),
	// "package.json" (the workspace top's build script), or "" detected.
	// DetectedInstallCommand and DetectedBuildCommand are what detection
	// chose instead, offered under Advanced ("" when the same).
	InstallCommandFrom     string `json:"installCommandFrom,omitempty"`
	BuildCommandFrom       string `json:"buildCommandFrom,omitempty"`
	DetectedInstallCommand string `json:"detectedInstallCommand,omitempty"`
	DetectedBuildCommand   string `json:"detectedBuildCommand,omitempty"`
	// DockerStart is the image's start command (ENTRYPOINT and CMD of the
	// Dockerfile's last stage), for comparison.
	DockerStart string `json:"dockerStart,omitempty"`
	OutputDir      string    `json:"outputDir,omitempty"`
	Redis          string    `json:"redis,omitempty"`
	Problems       []Problem `json:"problems"`
}

// Problem is a detection problem.
type Problem struct {
	Code     string `json:"code"`
	Blocking bool   `json:"blocking"`
	Message  string `json:"message"`
}

// Service is one compose service the plan carries over.
type Service struct {
	Service       string   `json:"service"`
	Container     string   `json:"container"`
	ContainerID   string   `json:"containerId"`
	Image         string   `json:"image"`
	State         string   `json:"state"`
	RestartPolicy string   `json:"restartPolicy"`
	Ports         []string `json:"ports"`
	// Command is the service's command line for background processes and
	// the release command; for the web service it is informational (the
	// site's start command comes from Detect).
	Command string `json:"command"`
	// CommandFrom is "compose" (command:), "image" (the image's Entrypoint
	// and Cmd) or "container" (what the container was created with, when
	// the compose file was unreadable or used ${...}).
	CommandFrom string `json:"commandFrom"`
	// Replicas is how many containers run this service.
	Replicas int `json:"replicas"`
	// Folder is where the command runs (background processes and the
	// release command), relative to the source top in slash form ("" the
	// top); FolderFrom says how it was chosen: working_dir (the container's
	// working folder maps onto it through the Dockerfile), scripts (its
	// package.json defines the scripts the command runs), files (the files
	// it runs with node are there) or app (the app folder). FolderNote is the review's line, such as "Runs in
	// packages/db, where these scripts are defined.", or "". Set by a full
	// scan only.
	Folder     string `json:"folder"`
	FolderFrom string `json:"folderFrom,omitempty"`
	FolderNote string `json:"folderNote,omitempty"`
}

// Decision is what import does with one setting.
type Decision string

// Decisions.
const (
	DecisionKept     Decision = "kept"
	DecisionReplaced Decision = "replaced"
	DecisionDropped  Decision = "dropped"
	// DecisionAttention: not carried over automatically; listed under
	// "needs attention".
	DecisionAttention Decision = "attention"
)

// Replacement kinds for DecisionReplaced.
const (
	ReplaceDatabase    = "database"
	ReplaceRedis       = "redis"
	ReplaceStoragePath = "storage_path"
	// The parts of a database connection given in separate settings
	// (DB_USER, PGPASSWORD, POSTGRES_DB, DB_PORT, ...): the engine writes
	// the managed database's role, password, database name and port.
	ReplaceDatabaseUser     = "database_user"
	ReplaceDatabasePassword = "database_password"
	ReplaceDatabaseName     = "database_name"
	ReplaceDatabasePort     = "database_port"
)

// Replacement value forms: what the setting held, so the engine writes its
// own value in the same shape.
const (
	FormURL      = "url"       // postgres://user:pw@db:5432/app
	FormHostPort = "host_port" // db:5432
	FormHost     = "host"      // db
	FormPath     = "path"      // /app/uploads/images
	FormValue    = "value"     // a whole value: a user, password, database name or port
)

// Setting is one environment variable of the web container. It never
// carries the value.
type Setting struct {
	Name     string   `json:"name"`
	Decision Decision `json:"decision"`
	// Replace is database, redis, storage_path, database_user,
	// database_password, database_name or database_port for
	// DecisionReplaced.
	Replace string `json:"replace,omitempty"`
	// Form is the value's shape for DecisionReplaced: url, host_port, host,
	// path or value (the database_* kinds).
	Form string `json:"form,omitempty"`
	// Volume is the volume a storage_path setting points into, and SubPath
	// the part of the value below the mount point (slash form).
	Volume  string `json:"volume,omitempty"`
	SubPath string `json:"subPath,omitempty"`
	// Reason is a short code: image_default, set_by_nextserver,
	// reserved_name, invalid_name, proxy_setting, database, redis, volume,
	// secret_file, bind_mount, container_host, unknown_host,
	// other_database, second_database, database_part (a user, password,
	// database name or port of the planned database), database_setting
	// (kept: it looks like part of the database's settings but could not
	// be matched), overrides_image (kept, but differs from the image's
	// default), or "" for a plain kept setting.
	Reason string `json:"reason,omitempty"`
	// Message is one plain sentence for dropped and attention settings.
	Message string `json:"message,omitempty"`
}

// DBVerdict is whether the database can be copied.
type DBVerdict string

// Database verdicts.
const (
	DBOK DBVerdict = "ok"
	// DBCannotImport: the managed Postgres can't take it (newer major
	// version, missing extension). The import cannot start.
	DBCannotImport DBVerdict = "cannot_import"
	// DBCheckFailed: the database could not be checked (password file,
	// container stopped, the commands failed). The review offers to import
	// without the database.
	DBCheckFailed DBVerdict = "check_failed"
	// DBNotChecked: the scan was asked not to run commands (the overview).
	DBNotChecked DBVerdict = "not_checked"
)

// Database is the Postgres database the web service uses.
type Database struct {
	Container   string `json:"container"`
	ContainerID string `json:"containerId"`
	Project     string `json:"project,omitempty"`
	Service     string `json:"service,omitempty"`
	Image       string `json:"image"`
	// Setting is the setting it was found from, and Host the host name in
	// it (db, db:5432).
	Setting string `json:"setting"`
	Host    string `json:"host"`
	// PublishedPort is set when the setting names the database by address
	// rather than by container name (SPEC section 20): the host port the
	// container publishes, which the setting's address reaches. Host is
	// then host:port.
	PublishedPort int `json:"publishedPort,omitempty"`
	// Name is the database named in the setting.
	Name string `json:"name"`
	// User is the login the checks and the copy use (the container's
	// POSTGRES_USER, else postgres); SettingUser is the user named in the
	// setting.
	User        string `json:"user"`
	SettingUser string `json:"settingUser,omitempty"`
	// Shared: a container outside this project uses it (or it belongs to
	// another project), so Switch over leaves it running.
	Shared bool `json:"shared"`

	ServerVersion  string    `json:"serverVersion,omitempty"`
	ServerMajor    int       `json:"serverMajor,omitempty"`
	ManagedMajor   int       `json:"managedMajor,omitempty"`
	SizeBytes      int64     `json:"sizeBytes"` // -1 when unknown
	Extensions     []string  `json:"extensions"`
	MissingInBuild []string  `json:"missingExtensions"`
	Verdict        DBVerdict `json:"verdict"`
	Reason         string    `json:"reason,omitempty"`
}

// DatabaseAddress is a postgres setting naming a server by address that
// is not a Postgres container on this PC (SPEC section 20).
type DatabaseAddress struct {
	// Setting is the setting's name; Address its host:port.
	Setting string `json:"setting"`
	Address string `json:"address"`
	// Form is the value's shape: url, host_port or host.
	Form string `json:"form"`
	// Container is a container that publishes that port but is not
	// PostgreSQL ("" when none does).
	Container string `json:"container,omitempty"`
	// Parts are the other settings of a host setting's connection (its
	// user, password, database name and port settings), by name to the
	// database_* kind they get when an empty database is set up instead.
	Parts map[string]string `json:"parts,omitempty"`
	// Message is the review's sentence: "DATABASE_URL points at
	// 100.10.0.248:5432, which isn't a container on this PC. NextServer
	// can't copy that database."
	Message string `json:"message"`
}

// Redis is the Redis container the web service uses. Its data is not
// copied: the site's built-in Redis is turned on empty.
type Redis struct {
	Container   string   `json:"container"`
	ContainerID string   `json:"containerId"`
	Project     string   `json:"project,omitempty"`
	Service     string   `json:"service,omitempty"`
	Settings    []string `json:"settings"`
	Shared      bool     `json:"shared"`
}

// CopyDefaultLimit is the size below which a volume is copied by default.
const CopyDefaultLimit = 1 << 30

// Volume is a named volume mounted into the web or a background service.
type Volume struct {
	Name string `json:"name"`
	// ContainerID is the container to read it from (GET /archive), and
	// Destination the mount point inside it.
	ContainerID string `json:"containerId"`
	Service     string `json:"service"`
	Destination string `json:"destination"`
	SizeBytes   int64  `json:"sizeBytes"` // -1 when Docker does not know
	// Copy is the default choice: on below 1 GB of known size.
	Copy bool `json:"copy"`
	// Settings hold its mount path and are rewritten to the storage folder.
	Settings []string `json:"settings"`
}

// StopContainer is a container Switch over stops.
type StopContainer struct {
	Container     string `json:"container"`
	ContainerID   string `json:"containerId"`
	Service       string `json:"service"`
	Role          string `json:"role"` // web, background, database, redis
	State         string `json:"state"`
	RestartPolicy string `json:"restartPolicy"`
}

// Attention is something import does not carry over.
type Attention struct {
	// Kind: image_only, other_database, not_carried_over, bind_mount,
	// secret_file, container_host, unknown_host, interpolation, extends,
	// include, secrets, compose_unreadable, no_compose_file,
	// build_unreadable, image_unreadable, command_masked, extra_release,
	// worker_settings, unused_database, database_check, volume_sizes,
	// database_setting, command_folder (the release command or a
	// background process runs scripts no single folder defines).
	Kind    string `json:"kind"`
	Service string `json:"service,omitempty"`
	Setting string `json:"setting,omitempty"`
	Message string `json:"message"`
}

// ContainerRef is one container a plan was made from.
type ContainerRef struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Service string `json:"service"`
	Role    string `json:"role"` // web, background, release, database, redis
	ImageID string `json:"imageId"`
}

// Roles.
const (
	RoleWeb        = "web"
	RoleBackground = "background"
	RoleRelease    = "release"
	RoleDatabase   = "database"
	RoleRedis      = "redis"
)
