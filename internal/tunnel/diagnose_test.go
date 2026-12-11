package tunnel

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// certPEM is a sign-in certificate as cloudflared writes it.
func certPEM(zone, account, token string) []byte {
	body, _ := json.Marshal(map[string]string{"zoneID": zone, "accountID": account, "apiToken": token})
	return pem.EncodeToMemory(&pem.Block{Type: "ARGO TUNNEL TOKEN", Bytes: body})
}

// signInAgain runs a browser sign-in for req and waits until it ended.
func (w *world) signInAgain(req ConnectRequest) {
	w.t.Helper()
	if _, err := w.m.Connect(context.Background(), req); err != nil {
		w.t.Fatal(err)
	}
	w.waitFor("sign-in link", 10*time.Second, func() bool { s := w.m.Status(); return s.SignIn != nil && s.SignIn.URL != "" })
	w.approve()
	w.waitFor("sign-in end", 15*time.Second, func() bool { s := w.m.Status(); return s.SignIn == nil && s.State != StateCreating })
	w.unapprove()
}

func TestConnectChecksTheCertificate(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()

	// The certificate names an account the zone is not in: refused before
	// a tunnel is made in the wrong account.
	w.control(control{CertToken: certTok2, ZoneID: zone2ID, AccountID: "acct0009"})
	w.signInAgain(ConnectRequest{})
	s := w.m.Status()
	if s.Error == nil || s.Error.Code != ProblemOtherAccount || s.TunnelID != "" || len(w.cf.liveTunnels()) != 0 ||
		!strings.Contains(s.Error.Message, "different account than the one example.org is in") {
		t.Fatalf("account mismatch: %+v", s.Error)
	}

	w.control(control{CertToken: certTok1, ZoneID: zoneID, AccountID: accountID})
	w.signIn()
	cfg, _ := w.st.GetSetting(ctx, "cloudflare")
	if !strings.Contains(cfg, `"accountId":"`+accountID+`"`) || !strings.Contains(cfg, `"tunnelZoneId":"`+zoneID+`"`) {
		t.Fatalf("zone account or tunnel zone not recorded: %s", cfg)
	}

	// Connecting example.com again, but example.org was picked.
	w.control(control{CertToken: certTok2, ZoneID: zone2ID, AccountID: accountID})
	w.signInAgain(ConnectRequest{Domain: "Example.com"})
	s = w.m.Status()
	if s.Error == nil || s.Error.Code != ProblemWrongZone || s.Error.Message != "You picked example.org in Cloudflare, not example.com. Start again and pick example.com." || len(s.Domains) != 1 {
		t.Fatalf("wrong zone: %+v %+v", s.Error, s.Domains)
	}
	if _, err := w.st.GetSetting(ctx, "cloudflare.cert."+zone2ID); err == nil {
		t.Fatal("the wrong zone's certificate was kept")
	}
	var e *Error
	if _, err := w.m.Connect(ctx, ConnectRequest{Domain: "not a domain"}); !errors.As(err, &e) || e.Field != "domain" {
		t.Fatalf("bad domain: %v", err)
	}
}

func TestMakePublicSignInRefused(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "www.example.com")
	w.signIn()

	// The sign-in's token was revoked in Cloudflare.
	w.cf.mu.Lock()
	delete(w.cf.tokens, certTok1)
	w.cf.mu.Unlock()
	h, err := w.m.MakePublic(ctx, "shop", "www.example.com", "")
	if err != nil || h.State != HostFailed || h.Error == nil {
		t.Fatalf("revoked: %+v %v", h, err)
	}
	if h.Error.Code != ProblemSignInRefused || h.Error.Action != ActionReconnect || h.Error.Domain != "example.com" ||
		h.Error.Message != "Cloudflare refused NextServer's sign-in for example.com. Connect example.com again in Settings, Internet." ||
		!strings.Contains(h.Error.Details, "Invalid API Token") {
		t.Fatalf("refused problem %+v", h.Error)
	}
	if len(w.callsWith("route")) != 0 {
		t.Fatal("route dns ran although the pre-check failed")
	}

	// Connect example.com again: the failure is cleared, Make public works.
	const fresh = "certtok-FRESHFRESHFRESHFRESHFRESHFRESHFRESH"
	w.cf.mu.Lock()
	w.cf.tokens[fresh] = ftoken{cert: true, zoneRead: true, tunnelEdit: true, certZone: zoneID, account: accountID}
	w.cf.mu.Unlock()
	w.control(control{CertToken: fresh, ZoneID: zoneID, AccountID: accountID})
	w.signInAgain(ConnectRequest{Domain: "example.com"})
	if s := w.m.Status(); s.Error != nil || len(s.Domains) != 1 {
		t.Fatalf("reconnect: %+v", s)
	}
	if h := w.host("shop", "www.example.com"); h.State != HostAvailable {
		t.Fatalf("not cleared %+v", h)
	}
	w.m.MakePublic(ctx, "shop", "www.example.com", "")
	w.waitHost("shop", "www.example.com", HostPublic)
	for _, tok := range []string{certTok1, fresh} {
		if strings.Contains(w.allText(), tok) {
			t.Fatal("a token leaked")
		}
	}
}

func TestRouteDNSFailuresExplained(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "a.example.com", "b.example.com", "c.example.com")
	w.signIn()
	w.cf.mu.Lock()
	w.cf.certCanDNS = false // records only through cloudflared
	w.cf.routeDeny = true
	w.cf.mu.Unlock()

	// Authentication error, but the certificate still sees the tunnel.
	h, _ := w.m.MakePublic(ctx, "shop", "a.example.com", "")
	if h.State != HostFailed || h.Error.Code != ProblemSignInRefused || h.Error.Action != ActionReconnect ||
		!strings.Contains(h.Error.Details, "code: 10000, reason: Authentication error") || !strings.Contains(h.Error.Details, "sees the tunnel") {
		t.Fatalf("auth %+v", h.Error)
	}
	if !strings.Contains(w.logBuf.String(), "problem=signin_refused") {
		t.Fatal("not logged")
	}
	tl, _ := readFile(w.layout.TunnelLog())
	if !strings.Contains(tl, "NextServer: cloudflared tunnel route dns") || !strings.Contains(tl, "with the sign-in certificate of example.com") {
		t.Fatalf("the command is not in the tunnel log:\n%s", tl)
	}

	// The zone is not active.
	w.cf.mu.Lock()
	z := w.cf.zones[zoneID]
	z.status = "pending"
	w.cf.zones[zoneID] = z
	w.cf.mu.Unlock()
	h, _ = w.m.MakePublic(ctx, "shop", "b.example.com", "")
	if h.State != HostFailed || h.Error.Code != ProblemZoneInactive ||
		h.Error.Message != "example.com isn't active in Cloudflare yet. Finish adding it in Cloudflare (its nameservers must point to Cloudflare), then try again." {
		t.Fatalf("inactive %+v", h.Error)
	}
	w.cf.mu.Lock()
	z.status = "active"
	w.cf.zones[zoneID] = z
	// The tunnel was deleted in Cloudflare's dashboard.
	for _, tun := range w.cf.tunnels {
		tun.deleted = true
	}
	w.cf.mu.Unlock()
	h, _ = w.m.MakePublic(ctx, "shop", "c.example.com", "")
	if h.State != HostFailed || h.Error.Code != ProblemTunnelGone || !strings.Contains(h.Error.Details, "does not see the tunnel") {
		t.Fatalf("gone %+v", h.Error)
	}
	// "Remove" dismisses a failure.
	if h, err := w.m.RemovePublic(ctx, "shop", "c.example.com"); err != nil || h.State != HostAvailable {
		t.Fatalf("dismiss %+v %v", h, err)
	}
}

func readFile(p string) (string, error) {
	b, err := os.ReadFile(p)
	return string(b), err
}

// injectZone adds a connected domain the way older settings (or a bug)
// could hold it: its certificate stored, its account not recorded.
func (w *world) injectZone(id, name, account, token, recordedAccount string) {
	w.t.Helper()
	ctx := context.Background()
	if err := w.m.saveSecret(ctx, certKey(id), certPEM(id, account, token)); err != nil {
		w.t.Fatal(err)
	}
	if err := w.m.editConfig(ctx, func(c *config) {
		c.Zones = append(c.Zones, zoneConf{ID: id, Name: name, AccountID: recordedAccount, AddedAt: time.Now()})
	}); err != nil {
		w.t.Fatal(err)
	}
}

func TestMakePublicOtherAccount(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "x.elsewhere.net", "y.elsewhere.net")
	w.signIn()

	// The certificate says another account: refused before anything runs.
	w.injectZone(zone3ID, "elsewhere.net", "acct0002", certTok3, "")
	h, _ := w.m.MakePublic(ctx, "shop", "x.elsewhere.net", "")
	if h.State != HostFailed || h.Error.Code != ProblemOtherAccount ||
		!strings.HasPrefix(h.Error.Message, "This domain is in a different Cloudflare account than NextServer's tunnel.") || h.Error.Action != ActionSettings {
		t.Fatalf("pre-check %+v", h.Error)
	}
	if len(w.callsWith("route")) != 0 {
		t.Fatal("route dns ran")
	}

	// Nothing on record gives it away (a certificate claiming the tunnel's
	// account, the zone unreadable): route dns fails, and cloudflared's
	// listing tells why.
	w.m.editConfig(ctx, func(c *config) {
		for i := range c.Zones {
			if c.Zones[i].ID == zone3ID {
				c.Zones[i].AccountID = accountID
			}
		}
	})
	w.cf.mu.Lock()
	w.cf.zoneFail = true
	w.cf.certCanCreate = false
	w.cf.mu.Unlock()
	h, _ = w.m.MakePublic(ctx, "shop", "y.elsewhere.net", "")
	if h.State != HostFailed || h.Error.Code != ProblemOtherAccount || !strings.Contains(h.Error.Details, "the sign-in of example.com sees the tunnel") {
		t.Fatalf("after route dns %+v", h.Error)
	}
}

func TestSignInFromHostname(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "www.example.com", "shop.example.net")
	var e *Error
	if _, err := w.m.Connect(ctx, ConnectRequest{Site: "shop", Hostname: "other.example.com"}); !errors.As(err, &e) || e.Kind != KindNotFound {
		t.Fatalf("not the site's: %v", err)
	}
	if _, err := w.m.MakePublic(ctx, "shop", "www.example.com", ""); !errors.As(err, &e) || e.Message != "www.example.com isn't under a domain connected to Cloudflare yet." {
		t.Fatalf("make public while off: %v", err)
	}

	// Nothing connected: the sign-in connects example.com and makes the
	// hostname public without another click.
	s, err := w.m.Connect(ctx, ConnectRequest{Site: "shop", Hostname: "WWW.example.com"})
	if err != nil || s.SignIn == nil || s.SignIn.Hostname != "www.example.com" || s.SignIn.Site != "shop" {
		t.Fatalf("connect for a hostname %+v %v", s.SignIn, err)
	}
	w.waitFor("link", 10*time.Second, func() bool { s := w.m.Status(); return s.SignIn != nil && s.SignIn.URL != "" })
	w.approve()
	w.waitHost("shop", "www.example.com", HostPublic)
	w.unapprove()
	if h := w.host("shop", "www.example.com"); !h.HTTPSTip || h.HTTPSSettingsURL != "https://dash.cloudflare.com/"+accountID+"/example.com/ssl-tls/edge-certificates" {
		t.Fatalf("https tip %+v", h)
	}
	if h := w.host("shop", "shop.example.net"); h.HTTPSTip || h.HTTPSSettingsURL != "" {
		t.Fatalf("tip on a name that isn't public %+v", h)
	}

	// Already under a connected domain: nothing to sign in for.
	if _, err := w.m.Connect(ctx, ConnectRequest{Site: "shop", Hostname: "www.example.com"}); !errors.As(err, &e) || e.Kind != KindInvalidState {
		t.Fatalf("covered: %v", err)
	}
	// The domain picked does not cover the hostname: it is connected, the
	// hostname says so and stays as it was.
	w.control(control{CertToken: certTok2, ZoneID: zone2ID, AccountID: accountID})
	w.signInAgain(ConnectRequest{Site: "shop", Hostname: "shop.example.net"})
	w.waitFor("message", 5*time.Second, func() bool { return w.host("shop", "shop.example.net").Error != nil })
	h := w.host("shop", "shop.example.net")
	if h.State != HostNone || h.Error.Message != "You connected example.org, but shop.example.net is under a different domain." {
		t.Fatalf("different domain %+v %+v", h, h.Error)
	}
	if n := len(w.m.Status().Domains); n != 2 {
		t.Fatalf("domains %d", n)
	}
}

func TestSignInFromHostnameWithToken(t *testing.T) {
	w := newWorld(t)
	w.sites.set("shop", "shop.example.net")
	w.connectToken()
	var e *Error
	if _, err := w.m.Connect(context.Background(), ConnectRequest{Site: "shop", Hostname: "shop.example.net"}); !errors.As(err, &e) ||
		!strings.HasPrefix(e.Message, "shop.example.net isn't under a domain your Cloudflare API token can use.") {
		t.Fatalf("token: %v", err)
	}
}

func TestDiagnose(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	d := w.m.Diagnose(ctx)
	if !strings.Contains(d.Text, "Tunnel: none") || len(d.Domains) != 0 {
		t.Fatalf("off:\n%s", d.Text)
	}
	w.sites.set("shop", "www.example.com")
	w.signIn()
	tunnelID := w.m.Status().TunnelID
	d = w.m.Diagnose(ctx)
	for _, want := range []string{"Connected with: browser sign-in", "Tunnel: " + tunnelID, "Tunnel's account: acct00…",
		"Tunnel created with the sign-in of: example.com", "Connector: connected", "Domain example.com", "Zone ID: zone0e…",
		"Certificate's account: acct00…", "Certificate dates: not in the certificate", "Zone status: active",
		"Same account as the tunnel: yes", "Can read the zone: yes", "Can list DNS records: yes", "Can create DNS records: yes",
		"Can see the tunnel: yes", "--origincert", w.layout.TunnelLog()} {
		if !strings.Contains(d.Text, want) {
			t.Fatalf("missing %q in:\n%s", want, d.Text)
		}
	}
	if strings.Contains(d.Text, accountID) || strings.Contains(d.Text, zoneID) || strings.Contains(d.Text, certTok1) {
		t.Fatalf("unmasked or secret:\n%s", d.Text)
	}

	// The token was revoked: the report says so, and lists the failure.
	w.cf.mu.Lock()
	delete(w.cf.tokens, certTok1)
	w.cf.mu.Unlock()
	w.m.MakePublic(ctx, "shop", "www.example.com", "")
	d = w.m.Diagnose(ctx)
	for _, want := range []string{"Can read the zone: no (cloudflare API: HTTP 401, code 1000: Invalid API Token)",
		"Can see the tunnel: unknown", "Recent failures:", "www.example.com: Cloudflare refused NextServer's sign-in for example.com."} {
		if !strings.Contains(d.Text, want) {
			t.Fatalf("missing %q in:\n%s", want, d.Text)
		}
	}
}

func TestDiagnoseToken(t *testing.T) {
	w := newWorld(t)
	w.connectToken()
	d := w.m.Diagnose(context.Background())
	for _, want := range []string{"Connected with: API token", "API token active: yes", "Domain example.com", "Can see the tunnel: yes", "Same account as the tunnel: yes"} {
		if !strings.Contains(d.Text, want) {
			t.Fatalf("missing %q in:\n%s", want, d.Text)
		}
	}
	if strings.Contains(d.Text, goodToken) {
		t.Fatal("token in the report")
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		err  error
		kind string
		code int
	}{
		{&cliError{Cmd: "route dns", Code: 1, Stderr: "2026-11-15T10:00:00Z ERR Failed to add route: code: 10000, reason: Authentication error\n"}, failAuth, 10000},
		{&cliError{Stderr: "Failed to add route: code: 971, reason: Please wait and consider throttling your request speed"}, failRate, 971},
		{&cliError{Stderr: "Failed to add route: code: 1003, reason: Failed to create record x with err An A, AAAA, or CNAME record with that host already exists."}, failExists, 1003},
		{&cliError{Stderr: `REST request failed: Put "https://api.cloudflare.com/client/v4/zones/z/tunnels/t/routes": dial tcp: lookup api.cloudflare.com: no such host`}, failNetwork, 0},
		{&cliError{Stderr: "API call to add route failed with status 403: Forbidden"}, failAuth, 0},
		{&cliError{Stderr: "Failed to add route: code: 1049, reason: zone is not active"}, failInactive, 1049},
		{&cliError{Stderr: "Failed to add route: code: 1234, reason: Something else."}, failOther, 1234},
		{&APIError{Status: http.StatusTooManyRequests, Code: 10429}, failRate, 10429},
		{&APIError{Status: http.StatusUnauthorized, Code: 1000, Message: "Invalid API Token"}, failAuth, 1000},
		{&APIError{Status: http.StatusBadRequest, Code: 81053, Message: "exists"}, failExists, 81053},
		{&NetError{Err: errors.New("timeout")}, failNetwork, 0},
		{errRecordExists, failExists, 0},
	}
	for _, c := range cases {
		f := classify(c.err)
		if f.Kind != c.kind || f.Code != c.code {
			t.Errorf("%v: got %s %d, want %s %d", c.err, f.Kind, f.Code, c.kind, c.code)
		}
	}
	if p := recordProblem(MethodSignIn, "example.com", classify(cases[6].err)); p.Message != "Cloudflare didn't create the record: Something else." {
		t.Errorf("other: %q", p.Message)
	}
	if p := recordProblem(MethodSignIn, "example.com", classify(cases[1].err)); p.Code != ProblemRateLimited || p.Message != "Cloudflare is limiting requests right now. Wait a few minutes, then try again." {
		t.Errorf("rate: %+v", p)
	}
	if p := recordProblem(MethodSignIn, "example.com", classify(cases[3].err)); p.Code != ProblemNetwork || p.Message != "NextServer can't reach Cloudflare. Check this PC's internet connection, then try again." {
		t.Errorf("network: %+v", p)
	}
	if p := recordProblem(MethodToken, "example.com", classify(cases[8].err)); p.Code != ProblemSignInRefused || p.Action != ActionSettings {
		t.Errorf("token refused: %+v", p)
	}
	if mask("3b8f1d0c9a7e") != "3b8f1d…" || mask("abc") != "abc" {
		t.Error("mask")
	}
}
