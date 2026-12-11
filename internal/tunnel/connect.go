package tunnel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"nextserver/internal/proc"
	"nextserver/internal/tools"
)

// signInRun is a browser sign-in in progress.
type signInRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	adding bool
	// want is the domain the user must pick ("" any): a sign-in again for
	// a connected domain whose certificate Cloudflare refused.
	want string
	// site and host: a sign-in started from a site's hostname that is not
	// under a connected domain; it is made public when the new domain
	// covers it.
	site, host string
}

// ConnectRequest says what a browser sign-in is for. All fields are
// optional: Domain is the domain the user must pick (connecting a domain
// again); Site and Hostname name one of a site's hostnames to make public
// once the sign-in has connected the domain it is under.
type ConnectRequest struct {
	Domain   string
	Site     string
	Hostname string
}

// Connect starts a browser sign-in (SPEC section 10, steps 1-3): download
// cloudflared if needed, run "cloudflared tunnel login" and show its link;
// when the certificate appears, keep it sealed and create the tunnel (the
// first domain) or add the domain (later sign-ins). Valid when nothing is
// connected, to start a running sign-in again, and with a sign-in tunnel
// to add a domain.
func (m *Manager) Connect(ctx context.Context, req ConnectRequest) (Status, error) {
	want := normHost(req.Domain)
	host := normHost(req.Hostname)
	if want != "" && !validHost(want) {
		return m.Status(), fieldError("domain", "This isn't a domain name.")
	}
	if host != "" {
		domains, err := m.siteDomains(ctx, req.Site)
		if err != nil {
			return m.Status(), err
		}
		if !containsHost(domains, host) {
			return m.Status(), &Error{Kind: KindNotFound, Message: "This site has no domain " + host + "."}
		}
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	c := m.config()
	cur := m.Status()
	adding := false
	switch {
	case c.Method == "":
		switch cur.State {
		case StateOff, StateFailed, StateSigningIn:
		default:
			return cur, invalidState("Wait until NextServer has finished connecting.")
		}
	case c.Method == MethodSignIn && c.TunnelID != "":
		switch cur.State {
		case StateInstalling, StateCreating:
			return cur, invalidState("Wait until the tunnel has started.")
		}
		adding = true
	default:
		if host != "" {
			return cur, invalidState(host + " isn't under a domain your Cloudflare API token can use. Give the token access to its domain, then disconnect and connect again with it.")
		}
		return cur, invalidState("This tunnel uses an API token. Its domains come from the token.")
	}
	if host != "" {
		if _, ok := zoneFor(c, host); ok && c.TunnelID != "" {
			return cur, invalidState(host + " is already under a connected domain. Use Make public.")
		}
	}
	m.cancelSignIn()
	sctx, cancel := context.WithCancel(m.bgCtx)
	s := &signInRun{cancel: cancel, done: make(chan struct{}), adding: adding, want: want}
	if host != "" {
		s.site, s.host = req.Site, host
		m.mu.Lock()
		delete(m.hosts, host) // an earlier sign-in's message
		m.mu.Unlock()
	}
	m.mu.Lock()
	m.signin = s
	m.mu.Unlock()
	m.update(func(st *Status) {
		st.Error = nil
		if !adding {
			st.State, st.Progress = StateSigningIn, nil
		}
		now := time.Now()
		st.SignIn = &SignIn{StartedAt: now, ExpiresAt: now.Add(m.o.SignInTimeout), Adding: adding, Domain: want, Site: s.site, Hostname: s.host}
	})
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		defer close(s.done)
		m.signIn(sctx, s)
	}()
	return m.Status(), nil
}

var hostShape = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

func validHost(h string) bool { return len(h) <= 253 && hostShape.MatchString(h) }

// covers reports whether hostname is zone or under it.
func covers(zone, hostname string) bool {
	return hostname == zone || strings.HasSuffix(hostname, "."+zone)
}

// CancelSignIn ends a sign-in in progress.
func (m *Manager) CancelSignIn(ctx context.Context) (Status, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	running := m.signin != nil
	m.mu.Unlock()
	if !running {
		return m.Status(), invalidState("No sign-in is running.")
	}
	m.cancelSignIn()
	return m.Status(), nil
}

// cancelSignIn stops the sign-in in progress and waits for it. The caller
// holds opMu (the sign-in never waits for opMu without watching its
// context).
func (m *Manager) cancelSignIn() {
	m.mu.Lock()
	s := m.signin
	m.mu.Unlock()
	if s == nil {
		return
	}
	s.cancel()
	<-s.done
	m.mu.Lock()
	if m.signin == s {
		m.signin = nil
	}
	m.mu.Unlock()
	m.update(func(st *Status) {
		st.SignIn = nil
		if !s.adding && (st.State == StateSigningIn || st.State == StateInstalling) {
			st.State, st.Progress = StateOff, nil
		}
	})
}

// endSignIn clears the sign-in s with a result: problem nil is success.
// A sign-in started from a hostname reports its problem on the hostname
// as well (afterHostSignIn).
func (m *Manager) endSignIn(s *signInRun, problem *Problem) {
	m.mu.Lock()
	current := m.signin == s
	if current {
		m.signin = nil
	}
	m.mu.Unlock()
	if !current {
		return
	}
	m.update(func(st *Status) {
		st.SignIn = nil
		st.Error = problem
		if problem != nil && !s.adding {
			st.State, st.Progress = StateOff, nil
			if problem.Code != ProblemSignInExpired {
				st.State = StateFailed
			}
		}
	})
}

// signIn runs one browser sign-in to its end.
func (m *Manager) signIn(ctx context.Context, s *signInRun) {
	cf, ok := m.o.Tools.InstalledCloudflared(m.config().Version)
	if !ok {
		if !s.adding {
			m.setState(StateInstalling, &Progress{Step: StepDownload, Received: 0, Total: -1})
		}
		var err error
		progress := toolProgress(m)
		if s.adding {
			progress = nil
		}
		cf, err = m.o.Tools.EnsureCloudflared(ctx, progress)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			m.log.Warn("install cloudflared", "err", err)
			m.endSignIn(s, &Problem{Code: ProblemDownload, Message: "The download did not finish. Check the internet connection and try again."})
			return
		}
		if !s.adding {
			m.setState(StateSigningIn, nil)
		}
	}
	cert, problem := m.login(ctx, s, cf)
	if ctx.Err() != nil {
		return
	}
	if problem != nil {
		m.endSignIn(s, problem)
		return
	}
	problem, zone := m.finishSignIn(ctx, s, cf, cert)
	m.endSignIn(s, problem)
	if s.host != "" && ctx.Err() == nil {
		m.afterHostSignIn(s, zone, problem)
	}
}

// afterHostSignIn finishes a sign-in started from a site's hostname: make
// it public when the connected domain covers it, else say so on the
// hostname.
func (m *Manager) afterHostSignIn(s *signInRun, zone string, problem *Problem) {
	note := func(p *Problem) {
		m.setHost(s.host, func(h *hostRun) { *h = hostRun{state: HostNone, err: p} })
		m.publishPublic(m.bgCtx, s.site)
	}
	if problem != nil {
		note(problem)
		return
	}
	if _, ok := zoneFor(m.config(), s.host); !ok || zone == "" {
		note(&Problem{Code: ProblemWrongZone, Message: "You connected " + zone + ", but " + s.host + " is under a different domain."})
		return
	}
	if _, err := m.MakePublic(m.bgCtx, s.site, s.host, ""); err != nil {
		m.log.Warn("make the hostname public after the sign-in", "hostname", s.host, "err", err)
		var te *Error
		msg := "NextServer couldn't make it public. Try Make public again."
		if errors.As(err, &te) {
			msg = te.Message
		}
		note(&Problem{Code: ProblemRecord, Message: msg})
	}
}

// login runs "cloudflared tunnel login" in a fresh folder under
// data\cloudflare (its HOME), reads the link from its output and waits
// for the certificate. The folder, and the certificate file in it, is
// deleted on return.
func (m *Manager) login(ctx context.Context, s *signInRun, cf tools.Cloudflared) ([]byte, *Problem) {
	dir, err := m.workDir("login")
	if err != nil {
		m.log.Warn("prepare the sign-in", "err", err)
		return nil, &Problem{Code: ProblemSignIn, Message: "NextServer couldn't start the sign-in. Try again."}
	}
	defer os.RemoveAll(dir)
	m.mu.Lock()
	expires := m.st.SignIn.ExpiresAt
	m.mu.Unlock()
	lctx, cancel := context.WithDeadline(ctx, expires)
	defer cancel()
	out := &lineWriter{fn: func(line string) {
		if u := signInURL.FindString(line); u != "" {
			m.update(func(st *Status) {
				if st.SignIn != nil && st.SignIn.URL == "" {
					st.SignIn.URL = u
				}
			})
		}
		m.toolW.Write([]byte(line + "\n")) // the redactor hides the link
	}}
	p, err := m.o.Commands.Start(lctx, proc.Spec{Path: cf.Exe, Args: []string{"tunnel", "--config", filepath.Join(dir, "config.yml"), "login"},
		Dir: dir, Env: cloudflaredEnv(cf.Exe, dir, dir), Stdout: out, Stderr: out})
	if err != nil {
		m.log.Warn("start the sign-in", "err", err)
		return nil, &Problem{Code: ProblemSignIn, Message: "NextServer couldn't start the sign-in. Try again."}
	}
	defer func() {
		p.Terminate()
		<-p.Done()
	}()
	certPath := filepath.Join(dir, ".cloudflared", "cert.pem")
	readCert := func() []byte {
		b, err := os.ReadFile(certPath)
		if err != nil {
			return nil
		}
		if _, err := parseCert(b); err != nil {
			return nil // still being written
		}
		return b
	}
	for {
		select {
		case <-lctx.Done():
			if ctx.Err() != nil {
				return nil, nil
			}
			if b := readCert(); b != nil {
				return b, nil
			}
			return nil, &Problem{Code: ProblemSignInExpired, Message: "The sign-in link expired. Start again."}
		case <-p.Done():
			if b := readCert(); b != nil {
				return b, nil
			}
			st, _ := p.Wait(context.Background())
			m.log.Warn("the sign-in ended without a certificate", "code", st.Code)
			if time.Now().After(expires.Add(-30 * time.Second)) {
				return nil, &Problem{Code: ProblemSignInExpired, Message: "The sign-in link expired. Start again."}
			}
			return nil, &Problem{Code: ProblemSignIn, Message: "The sign-in didn't finish. Start again."}
		case <-time.After(300 * time.Millisecond):
		}
		if b := readCert(); b != nil {
			// Let cloudflared finish on its own; the deferred Terminate
			// covers one that does not.
			select {
			case <-p.Done():
			case <-time.After(5 * time.Second):
			}
			return b, nil
		}
	}
}

// finishSignIn keeps the certificate (sealed) and creates the tunnel, or
// adds the domain to the existing one. The certificate itself says which
// zone and account it is for; both are checked against what Cloudflare
// says about the zone, the domain asked for and the tunnel's account
// before anything is saved. It returns the connected zone's name.
func (m *Manager) finishSignIn(ctx context.Context, s *signInRun, cf tools.Cloudflared, certPEM []byte) (*Problem, string) {
	cert, err := parseCert(certPEM)
	if err != nil {
		m.log.Warn("read the sign-in certificate", "err", err)
		return &Problem{Code: ProblemSignIn, Message: "Cloudflare's answer was unreadable. Start again."}, ""
	}
	api, err := m.newAPI(cert.APIToken)
	if err != nil {
		return &Problem{Code: ProblemSignIn, Message: "NextServer couldn't read the domain from Cloudflare. Start again."}, ""
	}
	zone, err := api.Zone(ctx, cert.ZoneID)
	if err != nil {
		m.log.Warn("read the signed-in domain", "zoneId", cert.ZoneID, "err", err)
		p := &Problem{Code: ProblemSignIn, Message: "NextServer couldn't read the domain from Cloudflare. Start again.", Details: m.detailsOf(err.Error())}
		if f := classify(err); f.Kind == failNetwork {
			p.Message = "NextServer can't reach Cloudflare. Check this PC's internet connection, then start again."
		}
		return p, ""
	}
	name := strings.ToLower(strings.TrimSuffix(zone.Name, "."))
	m.log.Info("signed in to Cloudflare", "domain", name, "zoneId", cert.ZoneID, "certAccount", mask(cert.AccountID), "zoneAccount", mask(zone.AccountID), "zoneStatus", zone.Status)
	switch {
	case zone.ID != cert.ZoneID:
		return &Problem{Code: ProblemSignIn, Message: "Cloudflare's answer named two different domains. Start again.",
			Details: "certificate zone " + mask(cert.ZoneID) + ", Cloudflare's zone " + mask(zone.ID)}, ""
	case zone.AccountID != "" && zone.AccountID != cert.AccountID:
		// The tunnel would be made in the certificate's account, and the
		// domain's records could never point at it.
		return &Problem{Code: ProblemOtherAccount, Message: "Cloudflare's sign-in for " + name + " is for a different account than the one " + name + " is in. Start again, or use an API token.",
			Details: "certificate account " + mask(cert.AccountID) + ", " + name + " is in account " + mask(zone.AccountID)}, ""
	case s.want != "" && !covers(name, s.want):
		return &Problem{Code: ProblemWrongZone, Message: "You picked " + name + " in Cloudflare, not " + s.want + ". Start again and pick " + s.want + "."}, ""
	}
	if !m.lockOp(ctx) {
		return nil, ""
	}
	defer m.opMu.Unlock()
	m.mu.Lock()
	current := m.signin == s
	m.mu.Unlock()
	if !current {
		return nil, ""
	}
	c := m.config()
	if c.AccountID != "" && cert.AccountID != c.AccountID {
		// One tunnel lives in one account; a domain in another account
		// cannot point at it (SPEC section 10).
		first := "the first domain you connected"
		if tz := c.tunnelZone(); tz.Name != "" {
			first = tz.Name
		}
		return &Problem{Code: ProblemOtherAccount, Message: name + " is in a different Cloudflare account than NextServer's tunnel, which is in the account of " + first +
			". NextServer uses one tunnel in one account, so it can't make names under " + name + " public. Move " + name + " into that account in Cloudflare, or disconnect and connect again with " + name + ".",
			Details: "tunnel account " + mask(c.AccountID) + ", " + name + " is in account " + mask(cert.AccountID)}, ""
	}
	if err := m.saveSecret(ctx, certKey(zone.ID), certPEM); err != nil {
		m.log.Warn("save the sign-in certificate", "err", err)
		return &Problem{Code: ProblemSignIn, Message: "NextServer couldn't save the sign-in. Start again."}, ""
	}
	m.mu.Lock()
	m.certTokens[zone.ID] = cert.APIToken
	m.mu.Unlock()
	addZone := func(c *config) {
		kept := c.Zones[:0]
		for _, z := range c.Zones {
			if z.ID != zone.ID {
				kept = append(kept, z)
			}
		}
		c.Zones = append(kept, zoneConf{ID: zone.ID, Name: name, AccountID: cert.AccountID, AddedAt: time.Now().UTC()})
	}
	if c.TunnelID != "" {
		if err := m.editConfig(ctx, addZone); err != nil {
			return &Problem{Code: ProblemSignIn, Message: "NextServer couldn't save the sign-in. Start again."}, ""
		}
		m.clearRefused(name)
		m.log.Info("added a Cloudflare domain", "domain", name)
		m.publishAllPublic(ctx)
		return nil, name
	}

	m.setState(StateCreating, nil)
	tname := m.tunnelName()
	id, creds, err := m.cliCreateTunnel(ctx, cf.Exe, zone.ID, tname)
	if err != nil {
		m.log.Warn("create the tunnel", "err", err)
		m.deleteSecret(ctx, certKey(zone.ID))
		p := &Problem{Code: ProblemCreate, Message: "Cloudflare didn't create the tunnel. Try again.", Details: m.detailsOf(classify(err).Raw)}
		if f := classify(err); f.Kind == failNetwork || f.Kind == failRate {
			p.Message = recordProblem(MethodSignIn, name, f).Message
		}
		return p, ""
	}
	m.registerCreds(creds)
	if err := m.saveSecret(ctx, settingTunnel, creds); err != nil {
		return &Problem{Code: ProblemCreate, Message: "NextServer couldn't save the tunnel. Try again."}, ""
	}
	c.Method, c.AccountID, c.TunnelID, c.TunnelName, c.TunnelZoneID, c.Version = MethodSignIn, cert.AccountID, id, tname, zone.ID, cf.Version
	addZone(&c)
	if err := m.saveConfig(ctx, c); err != nil {
		return &Problem{Code: ProblemCreate, Message: "NextServer couldn't save the tunnel. Try again."}, ""
	}
	m.log.Info("created the Cloudflare tunnel", "name", tname, "domain", name, "account", mask(cert.AccountID))
	m.mu.Lock()
	if m.signin == s {
		m.signin = nil
	}
	m.mu.Unlock()
	m.update(func(st *Status) { st.SignIn, st.Error = nil, nil })
	m.startSession()
	m.publishAllPublic(ctx)
	return nil, name
}

// clearRefused forgets hostnames' failures that a sign-in again for zone
// may have fixed, so they offer "Make public" again.
func (m *Manager) clearRefused(zone string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, r := range m.hosts {
		if r.state == HostFailed && r.err != nil && r.err.Domain == zone {
			delete(m.hosts, h)
		}
	}
}

// ConnectToken connects with a pasted API token (SPEC section 10,
// advanced): the token is checked before anything is saved (active, sees
// a zone, may edit its DNS records, may create the tunnel), then the
// tunnel is created with its one catch-all rule and the client starts.
func (m *Manager) ConnectToken(ctx context.Context, token string) (Status, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return m.Status(), fieldError("token", "Paste the token.")
	}
	if len(token) > 400 || strings.ContainsAny(token, " \t\r\n") {
		return m.Status(), fieldError("token", "This doesn't look like a Cloudflare API token.")
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	c := m.config()
	cur := m.Status()
	if c.Method != "" || (cur.State != StateOff && cur.State != StateFailed && cur.State != StateSigningIn) {
		return cur, invalidState("Disconnect Cloudflare first.")
	}
	m.cancelSignIn()
	api, err := m.newAPI(token)
	if err != nil {
		return cur, err
	}
	unreachable := &Error{Kind: KindCloudflare, Message: "NextServer can't reach Cloudflare. Check the internet connection and try again."}
	verifyErr := api.VerifyToken(ctx)
	zones, err := api.Zones(ctx)
	var ne *NetError
	switch {
	case errors.As(err, &ne) || errors.As(verifyErr, &ne):
		return cur, unreachable
	case err != nil && verifyErr != nil:
		return cur, fieldError("token", "This token isn't valid. Copy it again, or create a new one.")
	case err != nil:
		return cur, fieldError("token", "This token can't read your domains. Give it Zone: Read.")
	case len(zones) == 0:
		return cur, fieldError("token", "This token can't see any domain. Give it Zone: Read for your domain.")
	}
	account := zones[0].AccountID
	var usable []zoneConf
	for _, z := range zones {
		if z.AccountID != account {
			continue
		}
		err := api.CanEditDNS(ctx, z.ID)
		switch {
		case errors.As(err, &ne):
			return cur, unreachable
		case err == nil:
			usable = append(usable, zoneConf{ID: z.ID, Name: strings.ToLower(z.Name), AddedAt: time.Now().UTC()})
		case errors.Is(err, ErrPermission):
		default:
			m.log.Warn("check the token's DNS permission", "zone", z.Name, "err", err)
		}
	}
	if len(usable) == 0 {
		return cur, fieldError("token", "This token can't change DNS records. Give it DNS: Edit.")
	}
	m.update(func(s *Status) { s.State, s.Error, s.Progress = StateCreating, nil, nil })
	before := cur.State
	if before == StateSigningIn {
		before = StateOff
	}
	restore := func() { m.update(func(s *Status) { s.State = before }) }
	name := m.tunnelName()
	t, err := api.CreateTunnel(ctx, account, name)
	if err != nil {
		restore()
		if errors.Is(err, ErrPermission) {
			return cur, fieldError("token", "This token can't create tunnels. Give it Cloudflare Tunnel: Edit.")
		}
		if errors.As(err, &ne) {
			return cur, unreachable
		}
		m.log.Warn("create the tunnel", "err", err)
		return cur, &Error{Kind: KindCloudflare, Message: "Cloudflare didn't create the tunnel. Try again."}
	}
	m.red.add(t.Token)
	port := m.o.ProxyPort()
	if err := api.PutIngress(ctx, account, t.ID, m.target()); err != nil {
		restore()
		m.log.Warn("set the tunnel's rule", "err", err)
		if derr := api.DeleteTunnel(ctx, account, t.ID); derr != nil {
			m.log.Warn("delete the half-made tunnel", "err", derr)
		}
		if errors.Is(err, ErrPermission) {
			return cur, fieldError("token", "This token can't change tunnels. Give it Cloudflare Tunnel: Edit.")
		}
		return cur, &Error{Kind: KindCloudflare, Message: "Cloudflare didn't accept the tunnel's settings. Try again."}
	}
	c = config{Method: MethodToken, AccountID: account, TunnelID: t.ID, TunnelName: name, Zones: usable,
		ProxyPort: port, Leftovers: c.Leftovers, Version: c.Version}
	err = m.saveSecret(ctx, settingToken, []byte(token))
	if err == nil {
		err = m.saveSecret(ctx, settingTunnel, []byte(t.Token))
	}
	if err == nil {
		err = m.saveConfig(ctx, c)
	}
	if err != nil {
		// Leave nothing half-saved, here or at Cloudflare.
		restore()
		m.deleteSecret(ctx, settingToken)
		m.deleteSecret(ctx, settingTunnel)
		if derr := api.DeleteTunnel(ctx, account, t.ID); derr != nil {
			m.log.Warn("delete the unsaved tunnel", "err", derr)
		}
		return cur, err
	}
	m.log.Info("connected Cloudflare with an API token", "tunnel", name, "domains", len(usable))
	m.startSession()
	m.publishAllPublic(ctx)
	return m.Status(), nil
}

// Disconnect stops the client, removes the records NextServer created,
// deletes the tunnel at Cloudflare and every local credential. What could
// not be removed at Cloudflare is kept as a leftover with a link.
func (m *Manager) Disconnect(ctx context.Context) (DisconnectResult, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	c := m.config()
	m.mu.Lock()
	signingIn := m.signin != nil
	m.mu.Unlock()
	if c.Method == "" && !signingIn && c.TunnelID == "" {
		return DisconnectResult{Status: m.Status()}, invalidState("Cloudflare isn't connected.")
	}
	m.cancelSignIn()
	m.stopSession()
	if m.o.Host.Release != nil {
		if err := m.o.Host.Release(); err != nil {
			m.log.Warn("stop the tunnel's worker", "err", err)
		}
	}
	m.pubMu.Lock()
	defer m.pubMu.Unlock()
	m.mu.Lock()
	for _, h := range m.hosts {
		if h.cancel != nil {
			h.cancel()
		}
	}
	m.hosts = map[string]*hostRun{}
	m.mu.Unlock()

	res := DisconnectResult{Removed: []string{}, Left: []Leftover{}}
	left := c.Leftovers
	for _, r := range c.Records {
		if err := m.removeRecord(ctx, c, r); err != nil {
			m.log.Warn("remove a DNS record", "hostname", r.Hostname, "err", err)
			l := leftover{Kind: LeftoverRecord, Name: r.Hostname, Site: r.Site, DashboardURL: dnsDashboard(c.AccountID, r.Zone), At: time.Now().UTC()}
			left = append(left, l)
			res.Left = append(res.Left, Leftover{Kind: l.Kind, Name: l.Name, Site: l.Site, DashboardURL: l.DashboardURL})
			continue
		}
		res.Removed = append(res.Removed, r.Hostname)
	}
	if c.TunnelID != "" {
		if err := m.deleteTunnel(ctx, c); err != nil {
			m.log.Warn("delete the tunnel", "err", err)
			l := leftover{Kind: LeftoverTunnel, Name: c.TunnelName, DashboardURL: tunnelsDashboard(c.AccountID), At: time.Now().UTC()}
			left = append(left, l)
			res.Left = append(res.Left, Leftover{Kind: l.Kind, Name: l.Name, DashboardURL: l.DashboardURL})
		} else {
			res.TunnelDeleted = true
		}
	}
	// Every local credential goes, whatever happened at Cloudflare.
	m.deleteSecret(ctx, settingToken)
	m.deleteSecret(ctx, settingTunnel)
	for _, z := range c.Zones {
		m.deleteSecret(ctx, certKey(z.ID))
	}
	m.mu.Lock()
	m.certTokens = map[string]string{}
	m.mu.Unlock()
	m.removeRunFiles()
	if c.Version != "" && c.Version != m.o.PinnedVersion {
		m.o.Tools.RemoveCloudflared(c.Version)
	}
	if err := m.saveConfig(ctx, config{Leftovers: left}); err != nil {
		return res, err
	}
	m.update(func(s *Status) {
		*s = Status{State: StateOff, Connections: -1}
	})
	m.log.Info("disconnected Cloudflare", "removed", len(res.Removed), "left", len(res.Left), "tunnelDeleted", res.TunnelDeleted)
	m.publishAllPublic(ctx)
	res.Status = m.Status()
	return res, nil
}

// deleteTunnel deletes the tunnel at Cloudflare: through the API with a
// token; with browser sign-in through "cloudflared tunnel delete -f" with
// a sign-in certificate, then (if that failed) the certificate's token on
// the API.
func (m *Manager) deleteTunnel(ctx context.Context, c config) error {
	if c.Method == MethodToken {
		api, err := m.apiFor(ctx, "")
		if err != nil {
			return err
		}
		return api.DeleteTunnel(ctx, c.AccountID, c.TunnelID)
	}
	if len(c.Zones) == 0 {
		return errors.New("no sign-in certificate is left to delete the tunnel with")
	}
	zone := c.Zones[0].ID
	var cliErr error
	if cf, ok := m.o.Tools.InstalledCloudflared(c.Version); ok {
		if cliErr = m.cliDeleteTunnel(ctx, cf.Exe, zone, c.TunnelID); cliErr == nil {
			return nil
		}
		m.log.Warn("cloudflared tunnel delete", "err", cliErr)
	}
	api, err := m.apiFor(ctx, zone)
	if err != nil {
		return errors.Join(cliErr, err)
	}
	return api.DeleteTunnel(ctx, c.AccountID, c.TunnelID)
}
