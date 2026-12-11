package tunnel

import "time"

// Connection states (docs/api.md section 11.1).
const (
	StateOff          = "off"
	StateInstalling   = "installing"
	StateSigningIn    = "signing_in"
	StateCreating     = "creating"
	StateStarting     = "starting"
	StateConnected    = "connected"
	StateReconnecting = "reconnecting"
	StateCrashed      = "crashed"
	StateFailed       = "failed"
)

// How NextServer is connected to Cloudflare.
const (
	MethodSignIn = "signin" // browser sign-in (cloudflared tunnel login)
	MethodToken  = "token"  // a pasted API token
)

// Progress steps while installing.
const (
	StepDownload = "download"
	StepVerify   = "verify"
	StepExtract  = "extract"
)

// Problem codes in Status.Error and PublicHost.Error.
const (
	ProblemDownload      = "download_failed"
	ProblemSignInExpired = "signin_expired"
	ProblemSignIn        = "signin_failed"
	ProblemOtherAccount  = "other_account"
	ProblemCreate        = "create_failed"
	ProblemStart         = "start_failed"
	ProblemUpdate        = "update_failed"
	ProblemRecord        = "record_failed"
	ProblemUnreachable   = "unreachable"
	// ProblemWrongZone: the sign-in picked another domain than the one asked
	// for.
	ProblemWrongZone = "wrong_zone"
	// ProblemSignInRefused: Cloudflare refused the domain's sign-in
	// certificate (or the API token): authentication error.
	ProblemSignInRefused = "signin_refused"
	ProblemZoneInactive  = "zone_inactive"
	ProblemRateLimited   = "rate_limited"
	ProblemNetwork       = "network"
	// ProblemTunnelGone: Cloudflare no longer has NextServer's tunnel.
	ProblemTunnelGone = "tunnel_gone"
	// The check's reasons (state unreachable): Cloudflare answered 530
	// (the tunnel isn't connected); a Cloudflare error page such as 502 or
	// 1033 (the name reaches another server); an answer that isn't
	// NextServer's identity reply; a TLS handshake or certificate failure
	// (deep_subdomain when the name is two or more levels under the zone,
	// outside Cloudflare's free Universal SSL; tls_error otherwise).
	ProblemTunnelDown    = "tunnel_down"
	ProblemOtherServer   = "other_server"
	ProblemNotNextServer = "not_nextserver"
	ProblemDeepSubdomain = "deep_subdomain"
	ProblemTLS           = "tls_error"
)

// Problem actions: what the UI offers next to a problem.
const (
	// ActionReconnect: a browser sign-in for Problem.Domain again.
	ActionReconnect = "reconnect"
	// ActionSettings: open Settings, Internet.
	ActionSettings = "settings"
)

// Public hostname states (docs/api.md section 11.2).
const (
	HostNone        = "none"
	HostAvailable   = "available"
	HostConflict    = "conflict"
	HostCreating    = "creating"
	HostChecking    = "checking"
	HostPublic      = "public"
	HostUnreachable = "unreachable"
	HostRemoving    = "removing"
	HostFailed      = "failed"
)

// Leftover kinds.
const (
	LeftoverRecord = "record"
	LeftoverTunnel = "tunnel"
)

// Status is the connection as the API shows it. It never holds a token,
// certificate or tunnel credential.
type Status struct {
	State         string
	Method        string // "" when not connected
	Version       string // cloudflared version in use, "" if none
	PinnedVersion string
	TunnelID      string
	TunnelName    string
	Domains       []Domain
	Target        string // http://127.0.0.1:<sites port>
	Progress      *Progress
	SignIn        *SignIn
	Connections   int // -1 when unknown
	ConnectedAt   time.Time
	Restarts      int
	Crash         *Crash
	Error         *Problem
	Records       []RecordInfo
	Leftovers     []Leftover
}

// UpdateAvailable reports whether a tunnel is set up and runs another
// cloudflared version than the pinned one.
func (s Status) UpdateAvailable() bool {
	return s.Method != "" && s.Version != "" && s.Version != s.PinnedVersion
}

// Domain is a connected domain (a Cloudflare zone).
type Domain struct {
	Name    string
	ZoneID  string
	AddedAt time.Time
}

// Progress is what a download has done so far; Received and Total are -1
// when not applicable or unknown.
type Progress struct {
	Step     string
	Received int64
	Total    int64
}

// SignIn is a browser sign-in in progress. URL is "" until cloudflared
// printed it.
type SignIn struct {
	URL       string
	StartedAt time.Time
	ExpiresAt time.Time
	Adding    bool // adding a domain to a working tunnel
	// Domain is the domain the user is asked to pick, "" for any.
	Domain string
	// Site and Hostname: the sign-in was started to make this hostname
	// public ("" otherwise).
	Site     string
	Hostname string
}

// Crash describes repeated client failures.
type Crash struct {
	ExitCode int
	At       time.Time
	Count    int
	RetryAt  time.Time // zero once crashed
}

// Problem is a failure shown to the user: a code and one plain sentence.
// Details is Cloudflare's own text (for a "details" disclosure; never a
// token or certificate), Action what the UI offers (Action* or ""), Domain
// the connected domain the action is for.
type Problem struct {
	Code    string
	Message string
	Details string
	Action  string
	Domain  string
}

func (p *Problem) Error() string { return p.Code + ": " + p.Message }

// RecordInfo is a DNS record NextServer created.
type RecordInfo struct {
	Hostname string
	Site     string
	Domain   string
}

// Leftover is something NextServer could not remove at Cloudflare.
type Leftover struct {
	Kind         string // LeftoverRecord or LeftoverTunnel
	Name         string // hostname or tunnel name
	Site         string // "" for a tunnel
	DashboardURL string
}

// PublicHost is one of a site's domains as the API shows it.
type PublicHost struct {
	Hostname  string
	Domain    string // connected domain it falls under, "" if none
	State     string
	Existing  []ExistingRecord // set in HostConflict
	Confirm   string           // set in HostConflict
	CreatedAt time.Time
	CheckedAt time.Time
	Error     *Problem
	// HTTPSSettingsURL is the zone's SSL/TLS page in Cloudflare's dashboard
	// (where "Always Use HTTPS" is), set while NextServer has a record for
	// the hostname. HTTPSTip marks the zone's first such hostname: the UI
	// shows the tip about that setting there once. Neither credential
	// NextServer holds is documented to change zone settings, so it never
	// changes it itself.
	HTTPSSettingsURL string
	HTTPSTip         bool
	// CoveredBy is what answers for the name at Cloudflare right now when
	// NextServer has no record for it (state available), nil when nothing
	// does or it could not be read. Read-only, cached for a minute.
	CoveredBy *CoveredBy
	// LiveTip marks a name that just passed the check for the first time:
	// the UI shows the "other devices can take a minute" line once.
	LiveTip bool
}

// ExistingRecord is a DNS record that is in the way of a new one. Type
// and Content are "" when Cloudflare did not say.
type ExistingRecord struct {
	Type    string
	Content string
	Proxied bool
}

// DisconnectResult is what Disconnect did.
type DisconnectResult struct {
	Status        Status
	Removed       []string
	Left          []Leftover
	TunnelDeleted bool
}

// Error is a refusal the API reports. Kind is one of the Kind* constants;
// Field names the request field for KindInvalidInput.
type Error struct {
	Kind    string
	Field   string
	Message string
}

func (e *Error) Error() string { return e.Kind + ": " + e.Message }

// Error kinds.
const (
	KindInvalidInput = "invalid_input"
	KindInvalidState = "invalid_state"
	KindNotFound     = "not_found"
	// KindCloudflare: Cloudflare could not be reached or refused.
	KindCloudflare = "cloudflare"
)

func invalidState(msg string) *Error { return &Error{Kind: KindInvalidState, Message: msg} }

func fieldError(field, msg string) *Error {
	return &Error{Kind: KindInvalidInput, Field: field, Message: msg}
}

// Event is published on every change: Kind EventCloudflare carries Status,
// Kind EventPublic carries Site and Hosts.
type Event struct {
	Kind   string
	Status *Status
	Site   string
	Hosts  []PublicHost
}

// Event kinds (the SSE event names).
const (
	EventCloudflare = "cloudflare"
	EventPublic     = "public"
)
