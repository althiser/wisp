package https

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nextserver/internal/certstore"
	"nextserver/internal/firewall"
	"nextserver/internal/iis"
	"nextserver/internal/proc"
	"nextserver/internal/proxy"
	"nextserver/internal/secrets"
	"nextserver/internal/store"
)

// CertStore is the Windows certificate store the store source reads
// (LocalMachine\My in production).
type CertStore interface {
	List() ([]certstore.Cert, error)
	Load(thumbprint string) (*tls.Certificate, error)
}

// WindowsStore is a CertStore over one system store.
type WindowsStore struct{ Store certstore.Store }

// List implements CertStore.
func (w WindowsStore) List() ([]certstore.Cert, error) { return certstore.List(w.Store) }

// Load implements CertStore.
func (w WindowsStore) Load(t string) (*tls.Certificate, error) { return certstore.Load(w.Store, t) }

// Options configure a Manager. Store, Secrets and Proxy are required.
type Options struct {
	Store   *store.Store
	Secrets *secrets.Box
	Proxy   *proxy.Proxy
	// CertsDir keeps automatic certificates (data\certs).
	CertsDir string
	// Commands runs netsh (firewall rules, "netsh http show sslcert"); nil
	// means proc.NewDirect.
	Commands proc.Runner
	// Program is nextserver.exe for the firewall rules; "" means this
	// executable.
	Program string
	// SitesPort returns the plain HTTP sites port (firewall rule, ACME
	// HTTP-01); nil means 80.
	SitesPort func() int
	// CertStore defaults to LocalMachine\My.
	CertStore CertStore
	// ReadIIS reads applicationHost.config; nil reads the default path.
	ReadIIS func() (*iis.Config, error)
	// Netsh is netsh.exe's path (tests); default under %SystemRoot%.
	Netsh string
	// PortHolder names the program listening on a TCP port; nil uses
	// proxy.PortHolder.
	PortHolder func(port int) string
	// Addresses lists this server's IP addresses; nil reads the network
	// interfaces.
	Addresses func() []string
	// NoFirewall leaves Windows Firewall alone (tests).
	NoFirewall bool
	// RescanEvery is how often the certificate store is read again for
	// renewals (default 1 hour).
	RescanEvery time.Duration
	// Listen overrides how the HTTPS port is bound (tests); nil uses the
	// proxy's TLS listener.
	Listen func(addr string, cfg *tls.Config) error
	Logger *slog.Logger
	Now    func() time.Time
}

// Event is a status change.
type Event struct{ Status Status }

// Manager runs HTTPS on this server. Create it with New, then Start;
// Close at shutdown.
type Manager struct {
	o   Options
	log *slog.Logger
	fw  *firewall.Firewall
	tls *proxy.TLSServer

	mu        sync.Mutex // serialises changes
	enabled   bool
	port      int
	address   string
	listening bool
	problem   *Problem
	fwState   FirewallState
	fwPorts   [2]int // HTTPS and HTTP ports the rules were added for
	fwAddress string

	entries     atomic.Pointer[map[string]*entry]
	serverCerts atomic.Pointer[[]*serverCertEntry]
	acme        atomic.Pointer[acmeRunner] // nil until a name is automatic; replaced under mu
	acmeMu   sync.Mutex                 // guards acmeErr (certmagic calls in)
	acmeErr  map[string]string
	live     atomic.Bool // listening, for the pre-handler
	livePort atomic.Int64

	smu  sync.Mutex
	subs map[*sub]struct{}
	last *Status

	kick    chan struct{}
	stop    chan struct{}
	done    chan struct{}
	closed  bool
	started atomic.Bool
}

type sub struct {
	ch      chan Event
	dropped bool
}

// New checks o.
func New(o Options) (*Manager, error) {
	if o.Store == nil || o.Secrets == nil || o.Proxy == nil {
		return nil, errors.New("https: Store, Secrets and Proxy are required")
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Commands == nil {
		o.Commands = proc.NewDirect(o.Logger)
	}
	if o.SitesPort == nil {
		o.SitesPort = func() int { return 80 }
	}
	if o.CertStore == nil {
		o.CertStore = WindowsStore{Store: certstore.Personal}
	}
	if o.ReadIIS == nil {
		o.ReadIIS = func() (*iis.Config, error) { return iis.Load(iis.DefaultPath()) }
	}
	if o.PortHolder == nil {
		o.PortHolder = proxy.PortHolder
	}
	if o.Addresses == nil {
		o.Addresses = LocalAddresses
	}
	if o.RescanEvery <= 0 {
		o.RescanEvery = time.Hour
	}
	if o.Program == "" {
		if exe, err := os.Executable(); err == nil {
			o.Program = exe
		}
	}
	m := &Manager{o: o, log: o.Logger, subs: map[*sub]struct{}{}, acmeErr: map[string]string{},
		kick: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
		fwState: FirewallState{State: FirewallOff}}
	m.fw = &firewall.Firewall{Runner: o.Commands, Program: o.Program, Netsh: o.Netsh}
	m.tls = o.Proxy.NewTLSServer()
	empty := map[string]*entry{}
	m.entries.Store(&empty)
	var emptyCerts []*serverCertEntry
	m.serverCerts.Store(&emptyCerts)
	return m, nil
}

// Start loads the settings and certificates, binds the HTTPS port when
// HTTPS is on (a taken port is reported in Status, not returned), installs
// the proxy's pre-handler and starts the hourly rescan.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.enabled = m.getBool(ctx, SettingEnabled)
	m.port = m.getInt(ctx, SettingPort, DefaultPort)
	m.address, _ = m.o.Store.GetSetting(ctx, SettingAddress)
	m.mu.Unlock()
	m.o.Proxy.SetPreHandler(m.preHandle)
	if err := m.Reconcile(ctx); err != nil {
		m.log.Warn("HTTPS certificates", "err", err)
	}
	m.mu.Lock()
	if m.enabled {
		if err := m.bindLocked(ctx, m.address, m.port); err != nil {
			m.log.Warn("HTTPS port can't be used", "port", m.port, "address", m.address, "problem", m.problem.Message)
		}
		m.ensureFirewallLocked(ctx)
	}
	m.mu.Unlock()
	m.started.Store(true)
	go m.loop()
	m.changed()
	return nil
}

// Close stops the listener, automatic renewals and the rescan.
func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	close(m.stop)
	a := m.acme.Swap(nil)
	m.mu.Unlock()
	if m.started.Load() {
		<-m.done
	}
	m.o.Proxy.SetPreHandler(nil)
	if a != nil {
		a.close()
	}
	m.live.Store(false)
	err := m.tls.Close(ctx)
	m.smu.Lock()
	for s := range m.subs {
		close(s.ch)
		delete(m.subs, s)
	}
	m.smu.Unlock()
	return err
}

// loop rescans every RescanEvery (renewals), retries a taken port every
// minute, and publishes status after changes.
func (m *Manager) loop() {
	defer close(m.done)
	rescan := time.NewTicker(m.o.RescanEvery)
	defer rescan.Stop()
	retry := time.NewTicker(time.Minute)
	defer retry.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-m.kick:
			m.publish()
		case <-rescan.C:
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			if err := m.Reconcile(ctx); err != nil {
				m.log.Warn("HTTPS rescan", "err", err)
			}
			cancel()
		case <-retry.C:
			m.mu.Lock()
			if m.enabled && !m.listening && !m.closed {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				if m.bindLocked(ctx, m.address, m.port) == nil {
					m.log.Info("HTTPS port is free again; listening", "port", m.port)
					m.changed()
				}
				cancel()
			}
			m.mu.Unlock()
		}
	}
}

// changed schedules a status event.
func (m *Manager) changed() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Subscribe returns status events until cancel; a subscriber that falls
// behind is dropped (its channel closes).
func (m *Manager) Subscribe(buffer int) (<-chan Event, func() (dropped bool)) {
	s := &sub{ch: make(chan Event, max(buffer, 16))}
	m.smu.Lock()
	m.subs[s] = struct{}{}
	m.smu.Unlock()
	return s.ch, func() bool {
		m.smu.Lock()
		defer m.smu.Unlock()
		if _, ok := m.subs[s]; ok {
			delete(m.subs, s)
			close(s.ch)
		}
		return s.dropped
	}
}

func (m *Manager) publish() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := m.Status(ctx)
	if err != nil {
		m.log.Warn("HTTPS status", "err", err)
		return
	}
	m.smu.Lock()
	defer m.smu.Unlock()
	m.last = &st
	for s := range m.subs {
		select {
		case s.ch <- Event{Status: st}:
		default:
			s.dropped = true
			delete(m.subs, s)
			close(s.ch)
		}
	}
}

func (m *Manager) getBool(ctx context.Context, key string) bool {
	v, _ := m.o.Store.GetSetting(ctx, key)
	return v == "true" || v == "1"
}

func (m *Manager) getInt(ctx context.Context, key string, def int) int {
	if v, err := m.o.Store.GetSetting(ctx, key); err == nil {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n < 65536 {
			return n
		}
	}
	return def
}

// ---- the listener ----------------------------------------------------------

// Listening reports whether HTTPS is on and its port is bound.
func (m *Manager) Listening() bool { return m.live.Load() }

// Port is the configured HTTPS port.
func (m *Manager) Port() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.port
}

func (m *Manager) tlsConfig() *tls.Config { return proxy.TLSConfig(m.GetCertificate) }

// bindLocked binds address:port, replacing the current listener once the
// new one is bound. On failure the current listener is kept, the error
// names the holder, and while HTTPS is on with nothing listening the
// problem is kept for Status.
func (m *Manager) bindLocked(ctx context.Context, address string, port int) error {
	addr := proxy.ListenAddr(address, port)
	listen := m.o.Listen
	if listen == nil {
		listen = m.tls.Listen
	}
	if err := listen(addr, m.tlsConfig()); err != nil {
		p := m.describe(ctx, address, port, err)
		if m.enabled && !m.listening {
			m.problem = p
		}
		return &Error{Kind: KindPortInUse, Field: "port", Message: p.Message, Problem: p}
	}
	m.listening, m.problem = true, nil
	m.live.Store(true)
	m.livePort.Store(int64(port))
	return nil
}

func (m *Manager) unbindLocked(ctx context.Context) {
	m.live.Store(false)
	if m.listening {
		if err := m.tls.Close(ctx); err != nil {
			m.log.Warn("HTTPS listener did not close cleanly", "err", err)
		}
	}
	m.listening, m.problem = false, nil
}

// ensureFirewallLocked adds or refreshes the rules for the current ports.
func (m *Manager) ensureFirewallLocked(ctx context.Context) {
	if m.o.NoFirewall {
		return
	}
	httpPort := m.o.SitesPort()
	// Added, or tried and refused, for these ports already: a refusal
	// (console mode without administrator rights) is not retried until a
	// port, the address or the on/off switch changes.
	if m.fwState.State != FirewallOff && m.fwPorts == [2]int{m.port, httpPort} && m.fwAddress == m.address {
		return
	}
	m.fwPorts, m.fwAddress = [2]int{m.port, httpPort}, m.address
	err := m.fw.Ensure(ctx, firewall.Rule{Name: firewall.RuleHTTPS, Port: m.port, LocalIP: m.address})
	if err == nil {
		err = m.fw.Ensure(ctx, firewall.Rule{Name: firewall.RuleHTTP, Port: httpPort})
	}
	if err != nil {
		msg := "NextServer couldn't add its Windows Firewall rules. Allow ports " + strconv.Itoa(m.port) + " and " + strconv.Itoa(httpPort) + " in Windows Firewall."
		if firewall.NeedsAdmin(err) {
			msg = "Windows Firewall rules need administrator rights. Run NextServer as the service, or allow ports " + strconv.Itoa(m.port) + " and " + strconv.Itoa(httpPort) + " in Windows Firewall."
		}
		m.log.Warn("Windows Firewall rules", "err", err)
		m.fwState = FirewallState{State: FirewallFailed, Message: msg}
		return
	}
	m.fwState = FirewallState{State: FirewallAdded}
}

func (m *Manager) removeFirewallLocked(ctx context.Context) {
	m.fwState, m.fwPorts, m.fwAddress = FirewallState{State: FirewallOff}, [2]int{}, ""
	if m.o.NoFirewall {
		return
	}
	if err := m.fw.RemoveAll(ctx); err != nil {
		m.log.Warn("remove Windows Firewall rules", "err", err)
	}
}

// Update applies a settings change. Turning HTTPS on, or changing the port
// or address while on, binds the new port first: when it is taken nothing
// changes and the error names the holder (KindPortInUse).
func (m *Manager) Update(ctx context.Context, p Patch) (Status, error) {
	if p.Port != nil && (*p.Port < 1 || *p.Port > 65535) {
		return Status{}, invalid("port", "Use a port from 1 to 65535.")
	}
	if p.Address != nil && *p.Address != "" {
		ip := net.ParseIP(strings.TrimSpace(*p.Address))
		if ip == nil {
			return Status{}, invalid("address", "Enter an IP address of this server, or choose all addresses.")
		}
		a := ip.String()
		if !slices.Contains(m.o.Addresses(), a) {
			return Status{}, invalid("address", a+" isn't an address of this server.")
		}
		*p.Address = a
	}
	if p.Port != nil && *p.Port == m.o.SitesPort() {
		return Status{}, invalid("port", "The HTTPS port must differ from the sites port.")
	}
	if p.ACME != nil {
		if err := m.updateACME(ctx, *p.ACME); err != nil {
			return Status{}, err
		}
	}
	m.mu.Lock()
	enabled, port, address := m.enabled, m.port, m.address
	if p.Enabled != nil {
		enabled = *p.Enabled
	}
	if p.Port != nil {
		port = *p.Port
	}
	if p.Address != nil {
		address = *p.Address
	}
	var err error
	switch {
	case enabled && (!m.enabled || !m.listening || port != m.port || address != m.address):
		if err = m.bindLocked(ctx, address, port); err == nil {
			m.enabled, m.port, m.address = true, port, address
			m.saveLocked(ctx)
			m.ensureFirewallLocked(ctx)
		}
	case !enabled && m.enabled:
		m.unbindLocked(ctx)
		m.enabled, m.port, m.address = false, port, address
		m.saveLocked(ctx)
		m.removeFirewallLocked(ctx)
	default:
		m.port, m.address = port, address
		m.saveLocked(ctx)
	}
	m.mu.Unlock()
	if err != nil {
		return Status{}, err
	}
	// Automatic certificates follow the ports, the address and their own
	// settings.
	if rerr := m.Reconcile(ctx); rerr != nil {
		m.log.Warn("HTTPS certificates", "err", rerr)
	}
	m.changed()
	return m.Status(ctx)
}

func (m *Manager) saveLocked(ctx context.Context) {
	for k, v := range map[string]string{SettingEnabled: strconv.FormatBool(m.enabled), SettingPort: strconv.Itoa(m.port), SettingAddress: m.address} {
		if err := m.o.Store.SetSetting(ctx, k, v); err != nil {
			m.log.Warn("save HTTPS setting", "key", k, "err", err)
		}
	}
}

// LocalAddresses lists this server's unicast IP addresses (not loopback or
// link-local), IPv4 first.
func LocalAddresses() []string {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var v4, v6 []string
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() || ipn.IP.IsMulticast() {
				continue
			}
			if ipn.IP.To4() != nil {
				v4 = append(v4, ipn.IP.String())
			} else {
				v6 = append(v6, ipn.IP.String())
			}
		}
	}
	slices.Sort(v4)
	slices.Sort(v6)
	return slices.Compact(append(v4, v6...))
}

// certsDir is where automatic certificates are kept.
func (m *Manager) certsDir() string {
	if m.o.CertsDir != "" {
		return m.o.CertsDir
	}
	return filepath.Join(os.TempDir(), "nextserver-certs")
}
