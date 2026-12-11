package deploy

// Suggestion is one high-confidence reading of a failed deploy's log or a
// crashed process's last output (SPEC section 21, "Suggestions from the
// log"): the line that matched, one sentence on what it means and one
// action the user takes. Nothing is applied automatically. It carries a
// setting's name, never its value.
type Suggestion struct {
	// Code is the rule that matched (Suggest* constants).
	Code string `json:"code"`
	// Line is the log line that matched, as printed (colours removed).
	Line string `json:"line"`
	// Message is the plain sentence(s) shown with Line.
	Message string `json:"message"`
	// Action is what the UI offers (Action* constants).
	Action string `json:"action"`
	// Setting is the site setting the address came from (unreachable).
	Setting string `json:"setting,omitempty"`
	// Address is the host:port the app could not reach (unreachable).
	Address string `json:"address,omitempty"`
	// Database: the setting is a database connection (unreachable).
	Database bool `json:"database,omitempty"`
	// Extension is the Postgres extension that is missing (extension).
	Extension string `json:"extension,omitempty"`
	// Program is the program Windows could not find (program).
	Program string `json:"program,omitempty"`
	// Path is the file the app expected, relative to the release folder
	// with forward slashes (not_built).
	Path string `json:"path,omitempty"`
	// Command is the build command Docker used, for "Use Docker's
	// command" (not_built with a Dockerfile); BuiltWith is NextServer's.
	Command   string `json:"command,omitempty"`
	BuiltWith string `json:"builtWith,omitempty"`
	// Node is the Node version to try (native_build), else "".
	Node string `json:"node,omitempty"`
}

// Suggestion codes.
const (
	SuggestUnreachable = "unreachable"
	SuggestExtension   = "extension"
	SuggestProgram     = "program"
	SuggestNotBuilt    = "not_built"
	SuggestNativeBuild = "native_build"
)

// Suggestion actions.
const (
	// ActionOpenSetting opens the Environment tab at Setting.
	ActionOpenSetting = "open_setting"
	// ActionRequirements opens the site's Requirements panel.
	ActionRequirements = "requirements"
	// ActionUseDockerCommand sets the build command to Command.
	ActionUseDockerCommand = "use_docker_command"
	// ActionBuildSettings opens the site's commands in Settings.
	ActionBuildSettings = "build_settings"
	// ActionNodeVersion opens the Node version in Settings.
	ActionNodeVersion = "node_version"
)
