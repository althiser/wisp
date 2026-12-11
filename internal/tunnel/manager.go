package tunnel

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"nextserver/internal/logs"
	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/secrets"
	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// Settings keys. The configuration is plain JSON; every secret is sealed
// with package secrets under its own key and additional data.
const (
	settingConfig = "cloudflare"
	settingToken  = "cloudflare.token"  // a pasted API token
	settingTunnel = "cloudflare.tunnel" // the tunnel's run credentials
	settingCert   = "cloudflare.cert."  // + zone ID: a sign-in certificate
)

func certKey(zoneID string) string { return settingCert + zoneID }

// Installer provides cloudflared (normally *tools.Manager).
type Installer interface {
	InstalledCloudflared(version string) (tools.Cloudflared, bool)
	EnsureCloudflared(ctx context.Context, progress tools.ProgressFunc) (tools.Cloudflared, error)
	RemoveCloudflared(version string) error
}

// Host is the account the tunnel client runs as. Console mode: this
// process's own (Runner proc.Direct). Service mode: the worker service
// NextServer-tunnel on its own virtual account (Runner a worker.Runner
// whose launcher starts that service; Prepare grants the account its
// folder; Release stops the worker).
type Host struct {
	Runner proc.Runner
	// Site is proc.Spec.Site for the client's process.
	Site string
	// Prepare, if set, gives the client's account what it needs. It runs
	// before every start.
	Prepare func() error
	// Release, if set, runs after the client stopped for good.
	Release func() error
}

// ErrNoSite is returned by Sites for an unknown site.
var ErrNoSite = errors.New("no such site")

// Sites tells the manager each site's domains.
type Sites interface {
	// SiteDomains returns a site's domains in its order (ErrNoSite if the
	// site does not exist).
	SiteDomains(ctx context.Context, site string) ([]string, error)
	// AllDomains returns every site's domains.
	AllDomains(ctx context.Context) (map[string][]string, error)
}

// Checker checks that a public hostname answers through the tunnel.
type Checker interface {
	Check(ctx context.Context, hostname string) error
}

// Options configure a Manager.
type Options struct {
	Layout  paths.Layout
	Store   *store.Store
	Secrets *secrets.Box
	Tools   Installer
	Host    Host
	Sites   Sites
	// ProxyPort returns the sites port, the tunnel's one target.
	ProxyPort func() int
	// Commands runs cloudflared's sign-in and management commands; nil
	// means proc.Direct (this process's account: the control service).
	Commands proc.Runner
	Logger   *slog.Logger
	// Checker checks public hostnames; nil means the real check through
	// Cloudflare's public resolver over HTTPS.
	Checker Checker

	// APIBase and HTTPClient are for tests: a local fake of Cloudflare's
	// API. NewClient refuses any other address than OfficialAPI.
	APIBase    string
	HTTPClient *http.Client
	// PinnedVersion is the cloudflared version this build ships with;
	// default tools.CloudflaredVersion.
	PinnedVersion string
	// MachineName is part of the tunnel's name; default this PC's name.
	MachineName string

	// Timings (tests shorten them).
	SignInTimeout time.Duration // the sign-in link's life; default 10 min
	ReadyEvery    time.Duration // readiness poll; default 2 s
	CheckDelay    time.Duration // record created -> first check; default 3 s
	CheckEvery    time.Duration // between checks; default 5 s
	CheckFor      time.Duration // give up after; default 90 s
	Backoff       func(failure int) time.Duration
}

// config is what is saved under the "cloudflare" setting. It holds no
// secret.
type config struct {
	Method     string `json:"method,omitempty"`
	Version    string `json:"version,omitempty"` // cloudflared in use
	AccountID  string `json:"accountId,omitempty"`
	TunnelID   string `json:"tunnelId,omitempty"`
	TunnelName string `json:"tunnelName,omitempty"`
	// TunnelZoneID is the domain whose sign-in certificate created the
	// tunnel ("" in settings saved before it was recorded: the first zone).
	TunnelZoneID string     `json:"tunnelZoneId,omitempty"`
	Zones        []zoneConf `json:"zones,omitempty"`
	Records      []record   `json:"records,omitempty"`
	Leftovers    []leftover `json:"leftovers,omitempty"`
	ProxyPort    int        `json:"proxyPort,omitempty"` // the target last written
}

// tunnelZone is the connected domain whose certificate created the tunnel
// (browser sign-in), the zero zoneConf if none.
func (c config) tunnelZone() zoneConf {
	for _, z := range c.Zones {
		if z.ID == c.TunnelZoneID {
			return z
		}
	}
	if len(c.Zones) > 0 {
		return c.Zones[0]
	}
	return zoneConf{}
}

type zoneConf struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// AccountID is the zone's Cloudflare account, read from its sign-in
	// certificate and checked against what Cloudflare says about the zone
	// ("" in settings saved before it was recorded: read the certificate).
	AccountID string    `json:"accountId,omitempty"`
	AddedAt   time.Time `json:"addedAt"`
}

// record is a DNS record NextServer created: removal only ever touches
// these, by RecordID (or, when Cloudflare gave no ID, the CNAME of that
// name pointing at this tunnel).
type record struct {
	Hostname  string    `json:"hostname"`
	Site      string    `json:"site"`
	ZoneID    string    `json:"zoneId"`
	Zone      string    `json:"zone"`
	RecordID  string    `json:"recordId,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type leftover struct {
	Kind         string    `json:"kind"`
	Name         string    `json:"name"`
	Site         string    `json:"site,omitempty"`
	DashboardURL string    `json:"dashboardUrl"`
	At           time.Time `json:"at"`
}

// Manager connects NextServer to Cloudflare, runs the tunnel client and
// makes sites' hostnames public. It is safe for concurrent use.
type Manager struct {
	o   Options
	log *slog.Logger
	red *redactor

	tlog              *logs.Log
	outS, errS, toolS *logs.StreamWriter
	outW, errW, toolW io.Writer
	bgCtx             context.Context
	bgCancel          context.CancelFunc
	bg                sync.WaitGroup
	opMu              sync.Mutex // connect, token, disconnect, restart, update, port, close
	pubMu             sync.Mutex // record changes
	mu                sync.Mutex
	cfg               config
	st                Status
	sess              *session
	signin            *signInRun
	hosts             map[string]*hostRun
	updateRequested   bool
	closed            bool
	lastPub           time.Time
	subs              map[*sub]struct{}
	certTokens        map[string]string // zone ID -> the certificate's token (cached)
	cover             coverCache        // what answers for names at Cloudflare (covered.go)
}

type session struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// hostRun is a hostname's transient state (lost at restart).
type hostRun struct {
	state     string
	existing  []ExistingRecord
	confirm   string
	err       *Problem
	checkedAt time.Time
	cancel    context.CancelFunc
	// first: this check is the name's first since its record was made
	// (or since it last failed); liveTip: it passed, show the tip once.
	first   bool
	liveTip bool
}

// New returns a Manager. Call Start and Close.
func New(o Options) (*Manager, error) {
	if o.Store == nil || o.Secrets == nil || o.Tools == nil || o.Host.Runner == nil || o.Sites == nil || o.ProxyPort == nil {
		return nil, errors.New("tunnel: Store, Secrets, Tools, Host.Runner, Sites and ProxyPort are required")
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Commands == nil {
		o.Commands = proc.NewDirect(o.Logger)
	}
	if o.Checker == nil {
		o.Checker = NewChecker()
	}
	if o.APIBase == "" {
		o.APIBase = OfficialAPI
	}
	if o.PinnedVersion == "" {
		o.PinnedVersion = tools.CloudflaredVersion
	}
	if o.SignInTimeout <= 0 {
		o.SignInTimeout = 10 * time.Minute
	}
	if o.ReadyEvery <= 0 {
		o.ReadyEvery = 2 * time.Second
	}
	if o.CheckDelay <= 0 {
		o.CheckDelay = 3 * time.Second
	}
	if o.CheckEvery <= 0 {
		o.CheckEvery = 5 * time.Second
	}
	if o.CheckFor <= 0 {
		o.CheckFor = 90 * time.Second
	}
	if o.Backoff == nil {
		o.Backoff = func(n int) time.Duration {
			d := time.Second << min(n-1, 5)
			return min(d, 30*time.Second)
		}
	}
	if err := os.MkdirAll(filepath.Dir(o.Layout.TunnelLog()), 0o755); err != nil {
		return nil, err
	}
	l, err := logs.Open(o.Layout.TunnelLog(), logs.DefaultOptions())
	if err != nil {
		return nil, err
	}
	m := &Manager{o: o, log: o.Logger, red: &redactor{}, tlog: l, hosts: map[string]*hostRun{}, subs: map[*sub]struct{}{}, certTokens: map[string]string{}}
	m.outS, m.errS, m.toolS = l.Stream("out"), l.Stream("err"), l.Stream("tool")
	m.outW, m.errW, m.toolW = m.red.writer(m.outS), m.red.writer(m.errS), m.red.writer(m.toolS)
	m.bgCtx, m.bgCancel = context.WithCancel(context.Background())
	m.st = Status{State: StateOff, Connections: -1}
	return m, nil
}

// ---- status and events ------------------------------------------------------

// Status returns the connection's current state.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *Manager) target() string { return fmt.Sprintf("http://127.0.0.1:%d", m.o.ProxyPort()) }

func (m *Manager) statusLocked() Status {
	s := m.st
	c := m.cfg
	s.Method, s.Version, s.PinnedVersion = c.Method, c.Version, m.o.PinnedVersion
	s.TunnelID, s.TunnelName = c.TunnelID, c.TunnelName
	s.Target = m.target()
	s.Domains = make([]Domain, 0, len(c.Zones))
	for _, z := range c.Zones {
		s.Domains = append(s.Domains, Domain{Name: z.Name, ZoneID: z.ID, AddedAt: z.AddedAt})
	}
	s.Records = make([]RecordInfo, 0, len(c.Records))
	for _, r := range c.Records {
		s.Records = append(s.Records, RecordInfo{Hostname: r.Hostname, Site: r.Site, Domain: r.Zone})
	}
	s.Leftovers = make([]Leftover, 0, len(c.Leftovers))
	for _, l := range c.Leftovers {
		s.Leftovers = append(s.Leftovers, Leftover{Kind: l.Kind, Name: l.Name, Site: l.Site, DashboardURL: l.DashboardURL})
	}
	if s.Progress != nil {
		p := *s.Progress
		s.Progress = &p
	}
	if s.SignIn != nil {
		si := *s.SignIn
		s.SignIn = &si
	}
	if s.Crash != nil {
		cr := *s.Crash
		s.Crash = &cr
	}
	if s.Error != nil {
		e := *s.Error
		s.Error = &e
	}
	return s
}

// update changes the state under the lock and publishes it. Progress
// updates within one step are published at most every 500 ms.
func (m *Manager) update(fn func(s *Status)) {
	m.mu.Lock()
	before := m.st.State
	var step string
	if m.st.Progress != nil {
		step = m.st.Progress.Step
	}
	fn(&m.st)
	throttled := m.st.State == before && m.st.Progress != nil && m.st.Progress.Step == step && time.Since(m.lastPub) < 500*time.Millisecond
	if !throttled {
		m.lastPub = time.Now()
		s := m.statusLocked()
		m.publishLocked(Event{Kind: EventCloudflare, Status: &s})
	}
	after := m.st.State
	m.mu.Unlock()
	if after != before {
		m.log.Info("cloudflare tunnel", "state", after)
		m.tlog.WriteLine("system", "NextServer: tunnel "+strings.ReplaceAll(after, "_", " "))
	}
}

func (m *Manager) setState(state string, prog *Progress) {
	m.update(func(s *Status) {
		s.State, s.Progress = state, prog
		if state != StateConnected && state != StateReconnecting {
			s.Connections = -1
		}
	})
}

func (m *Manager) fail(code, msg string) {
	m.update(func(s *Status) {
		s.State, s.Progress, s.Connections, s.Error = StateFailed, nil, -1, &Problem{Code: code, Message: msg}
	})
}

// publishStatus sends the current status (after a configuration change).
func (m *Manager) publishStatus() { m.update(func(*Status) {}) }

type sub struct {
	ch      chan Event
	dropped bool
}

// Subscribe returns a channel of events and a cancel function. A
// subscriber that falls behind is dropped: its channel closes and dropped()
// reports true.
func (m *Manager) Subscribe(buffer int) (<-chan Event, func() (dropped bool)) {
	s := &sub{ch: make(chan Event, max(buffer, 16))}
	m.mu.Lock()
	m.subs[s] = struct{}{}
	m.mu.Unlock()
	return s.ch, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, ok := m.subs[s]; ok {
			delete(m.subs, s)
			close(s.ch)
		}
		return s.dropped
	}
}

func (m *Manager) publishLocked(e Event) {
	for s := range m.subs {
		select {
		case s.ch <- e:
		default:
			s.dropped = true
			delete(m.subs, s)
			close(s.ch)
		}
	}
}

// ---- configuration and secrets ----------------------------------------------

func (m *Manager) loadConfig(ctx context.Context) error {
	v, err := m.o.Store.GetSetting(ctx, settingConfig)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var c config
	if err := json.Unmarshal([]byte(v), &c); err != nil {
		return fmt.Errorf("read the Cloudflare settings: %w", err)
	}
	m.mu.Lock()
	m.cfg = c
	m.mu.Unlock()
	return nil
}

// saveConfig stores c and makes it current.
func (m *Manager) saveConfig(ctx context.Context, c config) error {
	b, _ := json.Marshal(c)
	if err := m.o.Store.SetSetting(ctx, settingConfig, string(b)); err != nil {
		return err
	}
	m.mu.Lock()
	m.cfg = c
	m.mu.Unlock()
	return nil
}

func (m *Manager) config() config {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.cfg
	c.Zones = append([]zoneConf(nil), c.Zones...)
	c.Records = append([]record(nil), c.Records...)
	c.Leftovers = append([]leftover(nil), c.Leftovers...)
	return c
}

// editConfig applies fn to a copy of the configuration and saves it.
func (m *Manager) editConfig(ctx context.Context, fn func(c *config)) error {
	c := m.config()
	fn(&c)
	return m.saveConfig(ctx, c)
}

func secretAAD(key string) []byte { return []byte("nextserver/" + key) }

func (m *Manager) saveSecret(ctx context.Context, key string, plain []byte) error {
	ct, err := m.o.Secrets.Seal(plain, secretAAD(key))
	if err != nil {
		return err
	}
	return m.o.Store.SetSetting(ctx, key, base64.StdEncoding.EncodeToString(ct))
}

func (m *Manager) loadSecret(ctx context.Context, key string) ([]byte, error) {
	v, err := m.o.Store.GetSetting(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("read a saved Cloudflare credential: %w", err)
	}
	ct, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, errors.New("read a saved Cloudflare credential: not base64")
	}
	pt, err := m.o.Secrets.Open(ct, secretAAD(key))
	if err != nil {
		return nil, fmt.Errorf("read a saved Cloudflare credential: %w", err)
	}
	return pt, nil
}

func (m *Manager) deleteSecret(ctx context.Context, key string) {
	if err := m.o.Store.DeleteSetting(ctx, key); err != nil && !errors.Is(err, store.ErrNotFound) {
		m.log.Warn("delete a Cloudflare credential", "key", key, "err", err)
	}
}

// newAPI returns an API client for token; the token is registered with
// the log redactor.
func (m *Manager) newAPI(token string) (API, error) {
	m.red.add(token)
	return NewClient(m.o.APIBase, token, m.o.HTTPClient)
}

// apiFor returns the client that manages zoneID's records: the API token,
// or the token inside that zone's sign-in certificate.
func (m *Manager) apiFor(ctx context.Context, zoneID string) (API, error) {
	switch m.config().Method {
	case MethodToken:
		tok, err := m.loadSecret(ctx, settingToken)
		if err != nil {
			return nil, err
		}
		return m.newAPI(string(tok))
	case MethodSignIn:
		m.mu.Lock()
		tok := m.certTokens[zoneID]
		m.mu.Unlock()
		if tok == "" {
			b, err := m.loadSecret(ctx, certKey(zoneID))
			if err != nil {
				return nil, err
			}
			c, err := parseCert(b)
			if err != nil {
				return nil, err
			}
			tok = c.APIToken
			m.mu.Lock()
			m.certTokens[zoneID] = tok
			m.mu.Unlock()
		}
		return m.newAPI(tok)
	}
	return nil, invalidState("Cloudflare isn't connected.")
}

// ---- lifecycle --------------------------------------------------------------

// Start loads the saved settings and, when a tunnel is set up, starts the
// client in the background. It also removes records of hostnames that no
// site has any more (a change while NextServer was not running).
func (m *Manager) Start(ctx context.Context) error {
	if err := m.loadConfig(ctx); err != nil {
		return err
	}
	c := m.config()
	if c.Method == "" || c.TunnelID == "" {
		return nil
	}
	m.opMu.Lock()
	m.startSession()
	m.opMu.Unlock()
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		m.reconcile(m.bgCtx)
	}()
	return nil
}

// Close stops the client and every background task (the connection stays
// set up and starts again with NextServer).
func (m *Manager) Close() error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.mu.Unlock()
	m.bgCancel()
	m.cancelSignIn()
	m.stopSession()
	m.bg.Wait()
	var err error
	if m.o.Host.Release != nil {
		err = m.o.Host.Release()
	}
	for _, w := range []*logs.StreamWriter{m.outS, m.errS, m.toolS} {
		w.Flush()
	}
	m.tlog.Close()
	return err
}

// startSession runs the client in the background until stopSession. The
// caller holds opMu.
func (m *Manager) startSession() {
	m.mu.Lock()
	if m.closed || m.sess != nil {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{cancel: cancel, done: make(chan struct{})}
	m.sess = s
	m.mu.Unlock()
	m.setState(StateStarting, nil)
	go func() {
		defer close(s.done)
		m.run(ctx)
		m.mu.Lock()
		if m.sess == s {
			m.sess = nil
		}
		m.mu.Unlock()
	}()
}

// stopSession stops the client and waits for it. The caller holds opMu.
func (m *Manager) stopSession() {
	m.mu.Lock()
	s := m.sess
	m.mu.Unlock()
	if s == nil {
		return
	}
	s.cancel()
	<-s.done
}

// lockOp takes opMu unless ctx ends first (for background tasks that
// opMu's holder may be waiting for).
func (m *Manager) lockOp(ctx context.Context) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		if m.opMu.TryLock() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// ---- operations -------------------------------------------------------------

// Restart stops and starts the client and clears the crash count.
func (m *Manager) Restart(ctx context.Context) (Status, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	c := m.config()
	cur := m.Status()
	if c.TunnelID == "" {
		return cur, invalidState("There's no tunnel to restart.")
	}
	switch cur.State {
	case StateConnected, StateReconnecting, StateStarting, StateCrashed, StateFailed:
	default:
		return cur, invalidState("The tunnel can't be restarted right now.")
	}
	m.stopSession()
	m.update(func(s *Status) { s.Crash, s.Restarts, s.Error = nil, 0, nil })
	m.startSession()
	return m.Status(), nil
}

// Update installs the pinned cloudflared version in place of the one in
// use: the client stops, the new version is downloaded and checked, and
// the client starts again with it (with the old one if that failed).
func (m *Manager) Update(ctx context.Context) (Status, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	cur := m.Status()
	if !cur.UpdateAvailable() {
		return cur, invalidState("The Cloudflare client is up to date.")
	}
	switch cur.State {
	case StateInstalling, StateCreating, StateSigningIn:
		return cur, invalidState("Wait until the tunnel has started.")
	}
	m.stopSession()
	m.mu.Lock()
	m.updateRequested = true
	m.mu.Unlock()
	m.update(func(s *Status) { s.Error = nil })
	m.startSession()
	return m.Status(), nil
}

// ProxyPortChanged rewrites the tunnel's target after the sites port
// changed: with a token through the API (the client picks it up without a
// restart), with browser sign-in by rewriting config.yml and restarting
// the client.
func (m *Manager) ProxyPortChanged(ctx context.Context) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	c := m.config()
	port := m.o.ProxyPort()
	if c.TunnelID == "" || c.ProxyPort == port {
		m.publishStatus()
		return
	}
	m.log.Info("the sites port changed; updating the tunnel", "port", port)
	if c.Method == MethodToken {
		if err := m.putIngress(ctx, c); err != nil {
			m.log.Warn("update the tunnel's target", "err", err)
		}
		m.publishStatus()
		return
	}
	m.mu.Lock()
	running := m.sess != nil
	m.mu.Unlock()
	if running {
		m.stopSession()
		m.startSession()
	}
	m.publishStatus()
}

// putIngress points a token tunnel's one rule at the sites port.
func (m *Manager) putIngress(ctx context.Context, c config) error {
	port := m.o.ProxyPort()
	api, err := m.apiFor(ctx, "")
	if err != nil {
		return err
	}
	if err := api.PutIngress(ctx, c.AccountID, c.TunnelID, fmt.Sprintf("http://127.0.0.1:%d", port)); err != nil {
		return err
	}
	return m.editConfig(ctx, func(c *config) { c.ProxyPort = port })
}

// DismissLeftover forgets a leftover the user removed at Cloudflare.
func (m *Manager) DismissLeftover(ctx context.Context, name string) error {
	m.pubMu.Lock()
	defer m.pubMu.Unlock()
	c := m.config()
	kept := c.Leftovers[:0]
	found := false
	for _, l := range c.Leftovers {
		if strings.EqualFold(l.Name, name) {
			found = true
			continue
		}
		kept = append(kept, l)
	}
	if !found {
		return &Error{Kind: KindNotFound, Message: "There's nothing by that name to remove."}
	}
	c.Leftovers = kept
	if err := m.saveConfig(ctx, c); err != nil {
		return err
	}
	m.publishStatus()
	return nil
}

// dnsDashboard is the zone's DNS page in Cloudflare's dashboard.
func dnsDashboard(accountID, zone string) string {
	return "https://dash.cloudflare.com/" + accountID + "/" + zone + "/dns/records"
}

// sslDashboard is the zone's SSL/TLS edge certificates page (Always Use
// HTTPS).
func sslDashboard(accountID, zone string) string {
	return "https://dash.cloudflare.com/" + accountID + "/" + zone + "/ssl-tls/edge-certificates"
}

// tunnelsDashboard is the account's tunnel list.
func tunnelsDashboard(accountID string) string {
	return "https://one.dash.cloudflare.com/" + accountID + "/networks/tunnels"
}

var nonName = regexp.MustCompile(`[^a-z0-9]+`)

// tunnelName is "nextserver-<pc>-<4 hex>": recognisable in Cloudflare's
// list, and never the name of a tunnel left by an earlier install.
func (m *Manager) tunnelName() string {
	n := m.o.MachineName
	if n == "" {
		n, _ = os.Hostname()
	}
	n = strings.Trim(nonName.ReplaceAllString(strings.ToLower(n), "-"), "-")
	if len(n) > 30 {
		n = n[:30]
	}
	if n == "" {
		n = "pc"
	}
	return "nextserver-" + n + "-" + randHex(2)
}

// ExportToken returns the pasted API token when the tunnel was set up with
// one (secrets export); ok is false otherwise. Never log it.
func (m *Manager) ExportToken(ctx context.Context) (token string, ok bool, err error) {
	if m.config().Method != MethodToken {
		return "", false, nil
	}
	b, err := m.loadSecret(ctx, settingToken)
	if err != nil {
		return "", false, err
	}
	return string(b), true, nil
}
