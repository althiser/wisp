package api

import (
	"context"
	"net/http"
	"strings"
)

// CloudflareBackend is the Cloudflare Tunnel part of [Backend]
// (docs/api.md section 11). No method ever returns a token, certificate or
// tunnel credential.
type CloudflareBackend interface {
	Cloudflare(ctx context.Context) (Cloudflare, error)
	// ConnectCloudflare starts a browser sign-in; req says what for (all
	// optional).
	ConnectCloudflare(ctx context.Context, req ConnectRequest) (Cloudflare, error)
	// CloudflareDiagnostics answers "Check connection". Read-only; never a
	// secret.
	CloudflareDiagnostics(ctx context.Context) (CloudflareDiagnostics, error)
	CancelCloudflareSignIn(ctx context.Context) (Cloudflare, error)
	// CloudflareToken checks and saves an API token. Never log it.
	CloudflareToken(ctx context.Context, token string) (Cloudflare, error)
	RestartCloudflare(ctx context.Context) (Cloudflare, error)
	UpdateCloudflare(ctx context.Context) (Cloudflare, error)
	DisconnectCloudflare(ctx context.Context) (DisconnectResult, error)
	DismissCloudflareLeftover(ctx context.Context, name string) error

	PublicHosts(ctx context.Context, site string) ([]PublicHost, error)
	// MakePublic creates the hostname's record, or answers the state
	// "conflict" when a record is in the way and confirm does not match.
	MakePublic(ctx context.Context, site, hostname, confirm string) (PublicHost, error)
	RemovePublic(ctx context.Context, site, hostname string) (PublicHost, error)
	CheckPublic(ctx context.Context, site, hostname string) (PublicHost, error)
	// PurgePublicCache purges Cloudflare's edge cache for one hostname of the site.
	PurgePublicCache(ctx context.Context, site, hostname string) error
	// CloudflareRoutes lists the names on the tunnel and the names that go
	// elsewhere in the connected domains. Read-only.
	CloudflareRoutes(ctx context.Context) (CloudflareRoutes, error)
}

// Event names added by section 11.
const (
	EventCloudflare = "cloudflare" // Cloudflare
	EventPublic     = "public"     // PublicEvent
)

// CodeCloudflare: Cloudflare could not be reached or refused (502).
const CodeCloudflare = "cloudflare_error"

// ErrCloudflare is the cloudflare_error error.
func ErrCloudflare(message string) *Error {
	return NewError(http.StatusBadGateway, CodeCloudflare, message)
}

// Cloudflare is the connection object (section 11.1).
type Cloudflare struct {
	State           string               `json:"state"`
	Method          *string              `json:"method"`
	Version         *string              `json:"version"`
	PinnedVersion   string               `json:"pinnedVersion"`
	UpdateAvailable bool                 `json:"updateAvailable"`
	Tunnel          *CloudflareTunnel    `json:"tunnel"`
	Domains         []CloudflareDomain   `json:"domains"`
	Target          string               `json:"target"`
	Progress        *PostgresProgress    `json:"progress"`
	SignIn          *CloudflareSignIn    `json:"signIn"`
	Connections     *int                 `json:"connections"`
	ConnectedAt     Time                 `json:"connectedAt"`
	Restarts        int                  `json:"restarts"`
	Crash           *Crash               `json:"crash"`
	Error           *CloudflareProblem   `json:"error"`
	Records         []CloudflareRecord   `json:"records"`
	Leftovers       []CloudflareLeftover `json:"leftovers"`
}

// CloudflareTunnel names the tunnel.
type CloudflareTunnel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// CloudflareDomain is a connected domain.
type CloudflareDomain struct {
	Name    string `json:"name"`
	AddedAt Time   `json:"addedAt"`
}

// CloudflareSignIn is a browser sign-in in progress.
type CloudflareSignIn struct {
	URL       *string `json:"url"`
	StartedAt Time    `json:"startedAt"`
	ExpiresAt Time    `json:"expiresAt"`
	Adding    bool    `json:"adding"`
	// Domain: the domain the user must pick (connecting it again).
	Domain *string `json:"domain"`
	// Site and Hostname: the sign-in was started to make this hostname
	// public; it is made public when the connected domain covers it.
	Site     *string `json:"site"`
	Hostname *string `json:"hostname"`
}

// ConnectRequest is the optional body of POST /api/cloudflare/connect.
type ConnectRequest struct {
	Domain   string
	Site     string
	Hostname string
}

// CloudflareProblem is a Cloudflare failure shown to the user: one plain
// sentence, Cloudflare's own text in details (for a disclosure), and the
// action the UI offers: "reconnect" (a sign-in again for domain) or
// "settings" (open Settings, Internet).
type CloudflareProblem struct {
	Code    string  `json:"code"`
	Message string  `json:"message"`
	Details *string `json:"details"`
	Action  *string `json:"action"`
	Domain  *string `json:"domain"`
}

// CloudflareCheck is one question asked of Cloudflare: result "yes", "no",
// "unknown" (could not be asked) or "skipped".
type CloudflareCheck struct {
	Result string  `json:"result"`
	Detail *string `json:"detail"`
}

// CloudflareDomainCheck is one connected domain in the diagnostics.
type CloudflareDomainCheck struct {
	Name          string          `json:"name"`
	ZoneID        string          `json:"zoneId"`
	CertZoneID    *string         `json:"certZoneId"`
	CertAccountID *string         `json:"certAccountId"`
	ZoneAccountID *string         `json:"zoneAccountId"`
	ZoneStatus    *string         `json:"zoneStatus"`
	SignedInAt    Time            `json:"signedInAt"`
	CertIssuedAt  Time            `json:"certIssuedAt"`
	CertExpiresAt Time            `json:"certExpiresAt"`
	SameAccount   CloudflareCheck `json:"sameAccount"`
	ReadZone      CloudflareCheck `json:"readZone"`
	ListRecords   CloudflareCheck `json:"listRecords"`
	EditRecords   CloudflareCheck `json:"editRecords"`
	SeesTunnel    CloudflareCheck `json:"seesTunnel"`
}

// CloudflareDiagnostics is the answer of GET /api/cloudflare/diagnostics.
// Account and zone IDs show their first 6 characters only. Text is the
// same as plain text, to copy.
type CloudflareDiagnostics struct {
	CheckedAt       Time                    `json:"checkedAt"`
	Method          *string                 `json:"method"`
	State           string                  `json:"state"`
	Version         *string                 `json:"version"`
	TunnelID        *string                 `json:"tunnelId"`
	TunnelAccountID *string                 `json:"tunnelAccountId"`
	Connections     *int                    `json:"connections"`
	Token           *CloudflareCheck        `json:"token"`
	Domains         []CloudflareDomainCheck `json:"domains"`
	LogFile         string                  `json:"logFile"`
	Text            string                  `json:"text"`
}

// CloudflareRecord is a DNS record NextServer created.
type CloudflareRecord struct {
	Hostname string `json:"hostname"`
	Site     string `json:"site"`
	Domain   string `json:"domain"`
}

// CloudflareLeftover is something to remove in Cloudflare by hand.
type CloudflareLeftover struct {
	Kind         string  `json:"kind"`
	Name         string  `json:"name"`
	Site         *string `json:"site"`
	DashboardURL string  `json:"dashboardUrl"`
}

// DisconnectResult is the answer to a disconnect.
type DisconnectResult struct {
	Cloudflare    Cloudflare           `json:"cloudflare"`
	Removed       []string             `json:"removed"`
	Left          []CloudflareLeftover `json:"left"`
	TunnelDeleted bool                 `json:"tunnelDeleted"`
}

// PublicHost is one of a site's domains (section 11.2).
type PublicHost struct {
	Hostname  string             `json:"hostname"`
	Domain    *string            `json:"domain"`
	State     string             `json:"state"`
	Existing  []ExistingRecord   `json:"existing"`
	Confirm   *string            `json:"confirm"`
	CreatedAt Time               `json:"createdAt"`
	CheckedAt Time               `json:"checkedAt"`
	Error     *CloudflareProblem `json:"error"`
	// HTTPSSettingsURL: the zone's SSL/TLS page in Cloudflare's dashboard
	// while NextServer has a record for the name; HTTPSTip marks the
	// zone's first public hostname (show the "Always Use HTTPS" tip there).
	HTTPSSettingsURL *string `json:"httpsSettingsUrl"`
	HTTPSTip         bool    `json:"httpsTip"`
	// CoveredBy: what answers for the name at Cloudflare right now, when
	// NextServer has no record for it (state "available"); null when
	// nothing does or it could not be read.
	CoveredBy *CoveredBy `json:"coveredBy"`
	// LiveTip: the name just passed its first check (show the "can take a
	// minute" line once).
	LiveTip bool `json:"liveTip"`
}

// CoveredBy is the record that answers for a name: the exact record or
// the closest wildcard (section 11.2).
type CoveredBy struct {
	Name       string       `json:"name"`
	Wildcard   bool         `json:"wildcard"`
	Type       string       `json:"type"`
	Content    string       `json:"content"`
	Proxied    bool         `json:"proxied"`
	ThisTunnel bool         `json:"thisTunnel"`
	Tunnel     *OtherTunnel `json:"tunnel"`
}

// OtherTunnel is a Cloudflare tunnel that is not NextServer's; name and
// service are null when they could not be read.
type OtherTunnel struct {
	ID      string  `json:"id"`
	Name    *string `json:"name"`
	Service *string `json:"service"`
}

// CloudflareRoutes is the answer of GET /api/cloudflare/routes.
type CloudflareRoutes struct {
	CheckedAt  Time               `json:"checkedAt"`
	Tunnel     CloudflareTunnel   `json:"tunnel"`
	Names      []CloudflareRoute  `json:"names"`
	Elsewhere  []CloudflareOther  `json:"elsewhere"`
	Unreadable []UnreadableDomain `json:"unreadable"`
}

// CloudflareRoute is a name whose record points at this tunnel.
type CloudflareRoute struct {
	Hostname string  `json:"hostname"`
	Domain   string  `json:"domain"`
	Site     *string `json:"site"`
	// CreatedByNextServer: NextServer made the record; Missing: it made
	// one, but Cloudflare no longer has it.
	CreatedByNextServer bool `json:"createdByNextServer"`
	Missing             bool `json:"missing"`
}

// CloudflareOther is a wildcard record or a record pointing at another
// tunnel.
type CloudflareOther struct {
	Hostname string       `json:"hostname"`
	Domain   string       `json:"domain"`
	Type     string       `json:"type"`
	Content  string       `json:"content"`
	Wildcard bool         `json:"wildcard"`
	Tunnel   *OtherTunnel `json:"tunnel"`
}

// UnreadableDomain is a connected domain whose records could not be read.
type UnreadableDomain struct {
	Domain  string `json:"domain"`
	Message string `json:"message"`
}

// ExistingRecord is a record in the way of a new one.
type ExistingRecord struct {
	Type    *string `json:"type"`
	Content *string `json:"content"`
	Proxied *bool   `json:"proxied"`
}

// PublicEvent is the data of a "public" event.
type PublicEvent struct {
	Site      string       `json:"site"`
	Hostnames []PublicHost `json:"hostnames"`
}

func (c Cloudflare) normalized() Cloudflare {
	c.Domains = nz(c.Domains)
	c.Records = nz(c.Records)
	c.Leftovers = nz(c.Leftovers)
	return c
}

func (s *Server) cloudflareRoutes() {
	s.handle("GET /api/cloudflare", requireSession, s.getCloudflare)
	s.handle("POST /api/cloudflare/connect", requireSession, s.connectCloudflare)
	s.handle("GET /api/cloudflare/diagnostics", requireSession, s.cloudflareDiagnostics)
	s.handle("POST /api/cloudflare/connect/cancel", requireSession, s.cloudflareAction(CloudflareBackend.CancelCloudflareSignIn, http.StatusOK))
	s.handle("POST /api/cloudflare/token", requireSession, s.cloudflareToken)
	s.handle("POST /api/cloudflare/restart", requireSession, s.cloudflareAction(CloudflareBackend.RestartCloudflare, http.StatusOK))
	s.handle("POST /api/cloudflare/update", requireSession, s.cloudflareAction(CloudflareBackend.UpdateCloudflare, http.StatusAccepted))
	s.handle("POST /api/cloudflare/disconnect", requireSession, s.disconnectCloudflare)
	s.handle("DELETE /api/cloudflare/leftovers/{leftover}", requireSession, s.dismissLeftover)
	s.handle("GET /api/cloudflare/routes", requireSession, s.cloudflareRoutesList)

	s.handle("GET /api/sites/{name}/public", requireSession, s.site(s.getPublicHosts))
	s.handle("POST /api/sites/{name}/public/{hostname}", requireSession, s.site(s.makePublic))
	s.handle("DELETE /api/sites/{name}/public/{hostname}", requireSession, s.site(s.removePublic))
	s.handle("POST /api/sites/{name}/public/{hostname}/check", requireSession, s.site(s.checkPublic))
	s.handle("POST /api/sites/{name}/public/{hostname}/purge-cache", requireSession, s.site(s.purgePublicCache))
}

func (s *Server) getCloudflare(w http.ResponseWriter, r *http.Request) error {
	c, err := s.backend.Cloudflare(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, c.normalized())
	return nil
}

func (s *Server) cloudflareAction(fn func(CloudflareBackend, context.Context) (Cloudflare, error), status int) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		var b struct{}
		if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
			return e
		}
		c, err := fn(s.backend, r.Context())
		if err != nil {
			return err
		}
		writeJSON(w, status, c.normalized())
		return nil
	}
}

type connectBody struct {
	Domain   *string `json:"domain"`
	Site     *string `json:"site"`
	Hostname *string `json:"hostname"`
}

func (s *Server) connectCloudflare(w http.ResponseWriter, r *http.Request) error {
	var b connectBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return strings.TrimSpace(*p)
	}
	req := ConnectRequest{Domain: str(b.Domain), Site: str(b.Site), Hostname: str(b.Hostname)}
	if (req.Site == "") != (req.Hostname == "") {
		return ErrInvalidInput("hostname", "Send both site and hostname, or neither.")
	}
	c, err := s.backend.ConnectCloudflare(r.Context(), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, c.normalized())
	return nil
}

func (s *Server) cloudflareDiagnostics(w http.ResponseWriter, r *http.Request) error {
	d, err := s.backend.CloudflareDiagnostics(r.Context())
	if err != nil {
		return err
	}
	d.Domains = nz(d.Domains)
	writeJSON(w, http.StatusOK, d)
	return nil
}

type tokenBody struct {
	Token *string `json:"token"`
}

func (s *Server) cloudflareToken(w http.ResponseWriter, r *http.Request) error {
	var b tokenBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Token == nil || strings.TrimSpace(*b.Token) == "" {
		return ErrInvalidInput("token", "Paste the token.")
	}
	c, err := s.backend.CloudflareToken(r.Context(), *b.Token)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, c.normalized())
	return nil
}

func (s *Server) disconnectCloudflare(w http.ResponseWriter, r *http.Request) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	res, err := s.backend.DisconnectCloudflare(r.Context())
	if err != nil {
		return err
	}
	res.Cloudflare = res.Cloudflare.normalized()
	res.Removed, res.Left = nz(res.Removed), nz(res.Left)
	writeJSON(w, http.StatusOK, res)
	return nil
}

func (s *Server) dismissLeftover(w http.ResponseWriter, r *http.Request) error {
	if err := s.backend.DismissCloudflareLeftover(r.Context(), r.PathValue("leftover")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) cloudflareRoutesList(w http.ResponseWriter, r *http.Request) error {
	rt, err := s.backend.CloudflareRoutes(r.Context())
	if err != nil {
		return err
	}
	rt.Names, rt.Elsewhere, rt.Unreadable = nz(rt.Names), nz(rt.Elsewhere), nz(rt.Unreadable)
	writeJSON(w, http.StatusOK, rt)
	return nil
}

type publicHostsResponse struct {
	Hostnames []PublicHost `json:"hostnames"`
}

func (s *Server) getPublicHosts(w http.ResponseWriter, r *http.Request, name string) error {
	hs, err := s.backend.PublicHosts(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, publicHostsResponse{nz(hs)})
	return nil
}

type makePublicBody struct {
	Confirm *string `json:"confirm"`
}

func (s *Server) makePublic(w http.ResponseWriter, r *http.Request, name string) error {
	var b makePublicBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	confirm := ""
	if b.Confirm != nil {
		confirm = *b.Confirm
	}
	h, err := s.backend.MakePublic(r.Context(), name, r.PathValue("hostname"), confirm)
	if err != nil {
		return err
	}
	status := http.StatusAccepted
	if h.State == "conflict" || h.State == "failed" {
		status = http.StatusOK
	}
	writeJSON(w, status, h)
	return nil
}

func (s *Server) removePublic(w http.ResponseWriter, r *http.Request, name string) error {
	h, err := s.backend.RemovePublic(r.Context(), name, r.PathValue("hostname"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, h)
	return nil
}

func (s *Server) checkPublic(w http.ResponseWriter, r *http.Request, name string) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	h, err := s.backend.CheckPublic(r.Context(), name, r.PathValue("hostname"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, h)
	return nil
}

type purgeCacheResponse struct {
	Purged   bool   `json:"purged"`
	Hostname string `json:"hostname"`
}

func (s *Server) purgePublicCache(w http.ResponseWriter, r *http.Request, name string) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	host := r.PathValue("hostname")
	if err := s.backend.PurgePublicCache(r.Context(), name, host); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, purgeCacheResponse{Purged: true, Hostname: host})
	return nil
}
