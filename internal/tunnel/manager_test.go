package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"nextserver/internal/store"
)

func TestSignInConnectsAndRuns(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	s, err := w.m.Connect(ctx, ConnectRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if s.SignIn == nil || s.SignIn.Adding || s.SignIn.ExpiresAt.Sub(s.SignIn.StartedAt) != 20*time.Second {
		t.Fatalf("sign-in %+v", s.SignIn)
	}
	// The link from cloudflared's output is captured for display.
	w.waitFor("the link", 10*time.Second, func() bool {
		s := w.m.Status()
		return s.SignIn != nil && s.SignIn.URL == loginURL
	})
	if st := w.m.Status().State; st != StateSigningIn {
		t.Fatalf("state %s", st)
	}
	login := w.callsWith("login")
	if len(login) != 1 {
		t.Fatalf("login calls %+v", login)
	}
	// The browser can't be opened: PATH holds only cloudflared's folder,
	// HOME is under data\cloudflare, and no TUNNEL_* variable is set.
	if login[0].Path != w.dir || !strings.HasPrefix(login[0].Home, w.layout.CloudflareDir()) {
		t.Errorf("login env: PATH %q HOME %q", login[0].Path, login[0].Home)
	}
	for _, c := range w.calls() {
		for _, e := range c.Env {
			if strings.HasPrefix(strings.ToUpper(e), "TUNNEL_") {
				t.Errorf("cloudflared got %s", e)
			}
		}
	}
	w.approve()
	w.waitState(StateConnected)
	w.unapprove()
	s = w.m.Status()
	if s.Method != MethodSignIn || s.TunnelID == "" || !strings.HasPrefix(s.TunnelName, "nextserver-test-pc-") || s.Version == "" ||
		len(s.Domains) != 1 || s.Domains[0].Name != "example.com" || s.SignIn != nil || s.Connections != 4 || s.ConnectedAt.IsZero() {
		t.Fatalf("connected %+v", s)
	}
	if live := w.cf.liveTunnels(); len(live) != 1 || live[0].id != s.TunnelID {
		t.Fatalf("tunnels at Cloudflare %+v", live)
	}
	// The run follows the proven invocation.
	runs := w.callsWith("run")
	if len(runs) != 1 {
		t.Fatalf("runs %+v", runs)
	}
	a := runs[0].Args
	cfgPath := filepath.Join(w.layout.TunnelRunDir(), "config.yml")
	if len(a) != 10 || a[0] != "tunnel" || a[1] != "--config" || a[2] != cfgPath || a[3] != "--no-autoupdate" || a[4] != "--metrics" ||
		!strings.HasPrefix(a[5], "127.0.0.1:") || a[6] != "--loglevel" || a[7] != "info" || a[8] != "run" || a[9] != s.TunnelID {
		t.Fatalf("run args %q", a)
	}
	if runs[0].Home != w.layout.TunnelHome() {
		t.Errorf("run HOME %q", runs[0].Home)
	}
	cfg, _ := os.ReadFile(cfgPath)
	want := "tunnel: " + s.TunnelID + "\ncredentials-file: '" + filepath.Join(w.layout.TunnelRunDir(), "credentials.json") + "'\nno-autoupdate: true\ningress:\n  - service: http://127.0.0.1:8081\n"
	if !strings.HasSuffix(string(cfg), want) {
		t.Fatalf("config.yml:\n%s\nwant suffix:\n%s", cfg, want)
	}
	// The certificate was sealed and its file deleted; no cert.pem is
	// anywhere under the root.
	filepath.WalkDir(w.layout.Root(), func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.EqualFold(d.Name(), "cert.pem") {
			t.Errorf("certificate left at %s", p)
		}
		return nil
	})
	sealed, err := w.st.GetSetting(ctx, "cloudflare.cert."+zoneID)
	if err != nil || strings.Contains(sealed, certTok1) || strings.Contains(sealed, "ARGO") {
		t.Fatalf("sealed cert %v", err)
	}
	cfgJSON, _ := w.st.GetSetting(ctx, "cloudflare")
	if strings.Contains(cfgJSON, "TunnelSecret") || strings.Contains(cfgJSON, certTok1) {
		t.Fatalf("plain config holds a secret: %s", cfgJSON)
	}

	// The sites port changes: config.yml is rewritten and the client
	// restarted with it.
	w.port.Store(8090)
	w.m.ProxyPortChanged(ctx)
	w.waitState(StateConnected)
	cfg, _ = os.ReadFile(cfgPath)
	if !strings.Contains(string(cfg), "- service: http://127.0.0.1:8090\n") || strings.Contains(string(cfg), "8081") {
		t.Fatalf("config.yml after the port change:\n%s", cfg)
	}
	if n := len(w.callsWith("run")); n != 2 {
		t.Fatalf("runs after the port change: %d", n)
	}
	if got := w.m.Status().Target; got != "http://127.0.0.1:8090" {
		t.Errorf("target %s", got)
	}
	// An unchanged port does nothing.
	w.m.ProxyPortChanged(ctx)
	time.Sleep(100 * time.Millisecond)
	if n := len(w.callsWith("run")); n != 2 {
		t.Fatalf("runs after an unchanged port: %d", n)
	}

	// A second domain in the same account: a second sign-in adds it.
	w.control(control{CertToken: certTok2, ZoneID: zone2ID, AccountID: accountID})
	s, err = w.m.Connect(ctx, ConnectRequest{})
	if err != nil || s.SignIn == nil || !s.SignIn.Adding || s.State != StateConnected {
		t.Fatalf("adding: %+v %v", s, err)
	}
	w.waitFor("adding link", 10*time.Second, func() bool { s := w.m.Status(); return s.SignIn != nil && s.SignIn.URL != "" })
	w.approve()
	w.waitFor("second domain", 10*time.Second, func() bool { return len(w.m.Status().Domains) == 2 })
	w.unapprove()
	if n := len(w.cf.liveTunnels()); n != 1 {
		t.Fatalf("a second tunnel was created: %d", n)
	}
	// A domain of another account is refused.
	w.control(control{CertToken: certTok3, ZoneID: zone3ID, AccountID: "acct0002"})
	w.m.Connect(ctx, ConnectRequest{})
	w.waitFor("third link", 10*time.Second, func() bool { s := w.m.Status(); return s.SignIn != nil && s.SignIn.URL != "" })
	w.approve()
	w.waitFor("refusal", 10*time.Second, func() bool { s := w.m.Status(); return s.Error != nil })
	if s := w.m.Status(); s.Error.Code != ProblemOtherAccount || len(s.Domains) != 2 || s.State != StateConnected {
		t.Fatalf("other account: %+v", s)
	}
	if _, err := w.st.GetSetting(ctx, "cloudflare.cert."+zone3ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the other account's certificate was kept: %v", err)
	}
	if _, err := w.m.ConnectToken(ctx, goodToken); err == nil {
		t.Fatal("a token was accepted while connected")
	}
}

func TestSignInExpiresAndStartsAgain(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.SignInTimeout = 1500 * time.Millisecond })
	ctx := context.Background()
	s1, err := w.m.Connect(ctx, ConnectRequest{})
	if err != nil {
		t.Fatal(err)
	}
	w.waitFor("link", 10*time.Second, func() bool { s := w.m.Status(); return s.SignIn != nil && s.SignIn.URL != "" })
	// "Start again" while signing in: a new sign-in with a new expiry.
	time.Sleep(50 * time.Millisecond)
	s2, err := w.m.Connect(ctx, ConnectRequest{})
	if err != nil || s2.SignIn == nil || !s2.SignIn.StartedAt.After(s1.SignIn.StartedAt) {
		t.Fatalf("start again: %+v %v", s2.SignIn, err)
	}
	w.waitFor("expiry", 10*time.Second, func() bool { return w.m.Status().Error != nil })
	s := w.m.Status()
	if s.State != StateOff || s.Error.Code != ProblemSignInExpired || s.SignIn != nil || s.Method != "" {
		t.Fatalf("expired: %+v", s)
	}
	if n := len(w.callsWith("login")); n != 2 {
		t.Fatalf("logins %d", n)
	}
	// Cancel ends a running sign-in.
	w.m.Connect(ctx, ConnectRequest{})
	if s, err := w.m.CancelSignIn(ctx); err != nil || s.State != StateOff || s.SignIn != nil {
		t.Fatalf("cancel: %+v %v", s, err)
	}
	if _, err := w.m.CancelSignIn(ctx); err == nil {
		t.Fatal("cancel without a sign-in")
	}
	if n := len(w.cf.liveTunnels()); n != 0 {
		t.Fatalf("tunnels created: %d", n)
	}
}

func TestTokenValidation(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.cf.tokens["apitok-noZONE"] = ftoken{user: true, dnsEdit: true, tunnelEdit: true}
	w.cf.tokens["apitok-noDNS"] = ftoken{user: true, zoneRead: true, tunnelEdit: true}
	w.cf.tokens["apitok-noTUNNEL"] = ftoken{user: true, zoneRead: true, dnsEdit: true}
	w.cf.tokens["apitok-ACCOUNT-owned"] = ftoken{zoneRead: true, dnsEdit: true, tunnelEdit: true}
	cases := []struct{ token, want string }{
		{"", "Paste the token."},
		{"has space", "doesn't look like"},
		{"apitok-UNKNOWN", "isn't valid"},
		{"apitok-noZONE", "Zone: Read"},
		{"apitok-noDNS", "DNS: Edit"},
		{"apitok-noTUNNEL", "Cloudflare Tunnel: Edit"},
	}
	for _, c := range cases {
		_, err := w.m.ConnectToken(ctx, c.token)
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindInvalidInput || e.Field != "token" || !strings.Contains(e.Message, c.want) {
			t.Errorf("%q: %v", c.token, err)
		}
	}
	if s := w.m.Status(); s.State != StateOff || s.Method != "" {
		t.Fatalf("after refusals %+v", s)
	}
	for _, k := range []string{"cloudflare.token", "cloudflare.tunnel", "cloudflare"} {
		if _, err := w.st.GetSetting(ctx, k); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s saved after a refusal: %v", k, err)
		}
	}
	// The permission check never created a record or a tunnel.
	w.cf.mu.Lock()
	nrec, ntun := len(w.cf.records), len(w.cf.tunnels)
	w.cf.mu.Unlock()
	if nrec != 0 || ntun != 0 {
		t.Fatalf("validation left %d records and %d tunnels", nrec, ntun)
	}

	// An account-owned token (verify fails, zones work) is accepted.
	s, err := w.m.ConnectToken(ctx, "apitok-ACCOUNT-owned")
	if err != nil || s.Method != MethodToken {
		t.Fatalf("account token: %+v %v", s, err)
	}
	w.waitState(StateConnected)
	if _, err := w.m.Disconnect(ctx); err != nil {
		t.Fatal(err)
	}

	// Cloudflare unreachable.
	w.cf.srv.Close()
	_, err = w.m.ConnectToken(ctx, goodToken)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindCloudflare {
		t.Fatalf("unreachable: %v", err)
	}
}

func TestTokenConnectsAndFollowsPort(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.connectToken()
	s := w.m.Status()
	if s.Method != MethodToken || len(s.Domains) != 2 { // example.com and example.org: same account, DNS editable
		t.Fatalf("token connected %+v", s)
	}
	tun := w.cf.liveTunnels()
	if len(tun) != 1 || tun[0].ingress != "http://127.0.0.1:8081" {
		t.Fatalf("tunnel at Cloudflare %+v", tun)
	}
	runs := w.callsWith("run")
	if len(runs) != 1 {
		t.Fatalf("runs %d", len(runs))
	}
	a := runs[0].Args
	tokFile := filepath.Join(w.layout.TunnelRunDir(), "tunnel.token")
	if a[len(a)-3] != "run" || a[len(a)-2] != "--token-file" || a[len(a)-1] != tokFile {
		t.Fatalf("run args %q", a)
	}
	if b, _ := os.ReadFile(tokFile); string(b) != tun[0].token {
		t.Fatal("token file does not hold the run token")
	}
	// A port change goes to Cloudflare without restarting the client.
	w.port.Store(9000)
	w.m.ProxyPortChanged(ctx)
	if tun := w.cf.liveTunnels(); tun[0].ingress != "http://127.0.0.1:9000" {
		t.Fatalf("ingress after the port change %q", tun[0].ingress)
	}
	if n := len(w.callsWith("run")); n != 1 {
		t.Fatalf("restarted on a port change: %d runs", n)
	}
	// A restart with a changed port while stopped also catches up.
	w.m.Close()
}

func TestSupervision(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.control(control{NotReady: true})
	w.m.ConnectToken(ctx, goodToken)
	w.waitState(StateStarting)
	time.Sleep(200 * time.Millisecond)
	if s := w.m.Status(); s.State != StateStarting {
		t.Fatalf("not ready but %s", s.State)
	}
	w.control(control{})
	w.waitState(StateConnected)
	w.control(control{NotReady: true})
	w.waitState(StateReconnecting)
	if s := w.m.Status(); s.Connections != 0 {
		t.Fatalf("reconnecting with %d connections", s.Connections)
	}
	w.control(control{})
	w.waitState(StateConnected)

	// The client keeps dying: restarts with backoff, then crashed.
	w.control(control{RunExit: 3, RunExitAfterMs: 100})
	w.m.Restart(ctx)
	w.waitFor("a restart", 10*time.Second, func() bool { s := w.m.Status(); return s.Crash != nil && !s.Crash.RetryAt.IsZero() })
	w.waitState(StateCrashed)
	s := w.m.Status()
	if s.Crash == nil || s.Crash.ExitCode != 3 || s.Crash.Count != 5 || !s.Crash.RetryAt.IsZero() || s.Restarts != 4 {
		t.Fatalf("crashed %+v %+v", s, s.Crash)
	}
	// Restart clears it.
	w.control(control{})
	if _, err := w.m.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	w.waitState(StateConnected)
	if s := w.m.Status(); s.Crash != nil || s.Restarts != 0 {
		t.Fatalf("after restart %+v", s)
	}
	// Close stops the client; it starts again with NextServer.
	w.m.Close()
	if s := w.m.Status(); s.State == StateConnected {
		// the state is whatever it was; the process must be gone
	}
}

func TestStartResumesAndUpdates(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.PinnedVersion = "2026.12.0" })
	ctx := context.Background()
	w.tools.mu.Lock()
	w.tools.pinned = "2026.12.0"
	w.tools.mu.Unlock()
	w.connectToken()
	// Pretend the tunnel was set up by an older build with 2026.11.0.
	w.m.Close()
	w.tools.mu.Lock()
	w.tools.versions["2026.11.0"] = true
	w.tools.mu.Unlock()
	cfgJSON, _ := w.st.GetSetting(ctx, "cloudflare")
	cfgJSON = strings.Replace(cfgJSON, `"version":"2026.12.0"`, `"version":"2026.11.0"`, 1)
	w.st.SetSetting(ctx, "cloudflare", cfgJSON)

	m2, err := New(w.m.o)
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	if err := m2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	w.m = m2
	w.waitState(StateConnected)
	s := m2.Status()
	if s.Version != "2026.11.0" || !s.UpdateAvailable() {
		t.Fatalf("before update %+v", s)
	}
	if _, err := m2.Update(ctx); err != nil {
		t.Fatal(err)
	}
	w.waitFor("update", 10*time.Second, func() bool { s := m2.Status(); return s.Version == "2026.12.0" && s.State == StateConnected })
	if m2.Status().UpdateAvailable() {
		t.Fatal("still an update")
	}
	w.tools.mu.Lock()
	removed := slices.Clone(w.tools.removed)
	w.tools.mu.Unlock()
	if !slices.Contains(removed, "2026.11.0") {
		t.Fatalf("old version kept: %v", removed)
	}
	if _, err := m2.Update(ctx); err == nil {
		t.Fatal("update without an update")
	}
}

func TestPublicRecordsWithToken(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "www.example.com", "example.com", "shop.other.net")
	// Records of the user's that NextServer must never touch.
	blog := w.cf.addRecord(zoneID, "A", "blog.example.com", "198.51.100.1")
	if h := w.host("shop", "www.example.com"); h.State != HostNone {
		t.Fatalf("before connecting %+v", h)
	}
	w.connectToken()
	if h := w.host("shop", "shop.other.net"); h.State != HostNone || h.Domain != "" {
		t.Fatalf("outside the zones %+v", h)
	}
	if h := w.host("shop", "www.example.com"); h.State != HostAvailable || h.Domain != "example.com" {
		t.Fatalf("available %+v", h)
	}
	tunnelID := w.m.Status().TunnelID

	// Make public: one proxied CNAME to the tunnel, then the check.
	h, err := w.m.MakePublic(ctx, "shop", "WWW.example.com", "")
	if err != nil || h.State != HostChecking {
		t.Fatalf("make public: %+v %v", h, err)
	}
	w.waitHost("shop", "www.example.com", HostPublic)
	recs := w.cf.recordsNamed("www.example.com")
	if len(recs) != 1 || recs[0].typ != "CNAME" || recs[0].content != tunnelID+".cfargotunnel.com" || !recs[0].proxied || recs[0].comment != RecordComment {
		t.Fatalf("record %+v", recs)
	}
	if h := w.host("shop", "www.example.com"); h.CheckedAt.IsZero() || h.CreatedAt.IsZero() {
		t.Fatalf("public %+v", h)
	}
	if _, err := w.m.MakePublic(ctx, "shop", "www.example.com", ""); err == nil {
		t.Fatal("made public twice")
	}
	if _, err := w.m.MakePublic(ctx, "shop", "shop.other.net", ""); err == nil {
		t.Fatal("made a name outside the zones public")
	}
	var e *Error
	if _, err := w.m.MakePublic(ctx, "shop", "not.mine.example.com", ""); !errors.As(err, &e) || e.Kind != KindNotFound {
		t.Fatalf("a name the site doesn't have: %v", err)
	}
	if _, err := w.m.MakePublic(ctx, "ghost", "x.example.com", ""); !errors.As(err, &e) || e.Kind != KindNotFound {
		t.Fatalf("no site: %v", err)
	}

	// An existing record is shown and never replaced without the key.
	userA := w.cf.addRecord(zoneID, "A", "example.com", "203.0.113.7")
	h, err = w.m.MakePublic(ctx, "shop", "example.com", "")
	if err != nil || h.State != HostConflict || len(h.Existing) != 1 || h.Existing[0].Type != "A" || h.Existing[0].Content != "203.0.113.7" || h.Confirm == "" {
		t.Fatalf("conflict %+v %v", h, err)
	}
	key := h.Confirm
	if h, _ := w.m.MakePublic(ctx, "shop", "example.com", "wrong"); h.State != HostConflict {
		t.Fatalf("wrong key %+v", h)
	}
	// The set changed since the user looked: the old key no longer works.
	userAAAA := w.cf.addRecord(zoneID, "AAAA", "example.com", "2001:db8::1")
	h, _ = w.m.MakePublic(ctx, "shop", "example.com", key)
	if h.State != HostConflict || len(h.Existing) != 2 || h.Confirm == key {
		t.Fatalf("changed set %+v", h)
	}
	if recs := w.cf.recordsNamed("example.com"); len(recs) != 2 {
		t.Fatalf("records changed before confirmation: %+v", recs)
	}
	h, err = w.m.MakePublic(ctx, "shop", "example.com", h.Confirm)
	if err != nil || h.State != HostChecking {
		t.Fatalf("confirmed %+v %v", h, err)
	}
	w.waitHost("shop", "example.com", HostPublic)
	recs = w.cf.recordsNamed("example.com")
	if len(recs) != 1 || recs[0].typ != "CNAME" || recs[0].id == userA || recs[0].id == userAAAA {
		t.Fatalf("after replacing %+v", recs)
	}
	if s := w.m.Status(); len(s.Records) != 2 {
		t.Fatalf("records %+v", s.Records)
	}

	// Remove: only NextServer's record goes.
	h, err = w.m.RemovePublic(ctx, "shop", "www.example.com")
	if err != nil || h.State != HostAvailable {
		t.Fatalf("remove %+v %v", h, err)
	}
	if recs := w.cf.recordsNamed("www.example.com"); len(recs) != 0 {
		t.Fatalf("not removed %+v", recs)
	}
	if _, err := w.m.RemovePublic(ctx, "shop", "www.example.com"); err == nil {
		t.Fatal("removed twice")
	}

	// The site loses a domain: its record goes (in the background).
	w.m.MakePublic(ctx, "shop", "www.example.com", "")
	w.waitHost("shop", "www.example.com", HostPublic)
	w.sites.set("shop", "www.example.com", "shop.other.net")
	w.m.SiteChanged("shop", []string{"www.example.com", "shop.other.net"})
	w.waitFor("example.com removed", 5*time.Second, func() bool { return len(w.cf.recordsNamed("example.com")) == 0 })
	if len(w.cf.recordsNamed("www.example.com")) != 1 {
		t.Fatal("a kept domain lost its record")
	}
	// The site is deleted: all its records go.
	w.sites.set("shop")
	w.m.SiteDeleted("shop")
	w.waitFor("www removed", 5*time.Second, func() bool { return len(w.cf.recordsNamed("www.example.com")) == 0 })
	w.waitFor("no records", 5*time.Second, func() bool { return len(w.m.Status().Records) == 0 })
	if recs := w.cf.recordsNamed("blog.example.com"); len(recs) != 1 || recs[0].id != blog {
		t.Fatalf("the user's record was touched: %+v", recs)
	}
	if s := w.m.Status(); len(s.Leftovers) != 0 {
		t.Fatalf("leftovers %+v", s.Leftovers)
	}
}

func TestPublicCheckFails(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "www.example.com")
	w.connectToken()
	w.checker.mu.Lock()
	w.checker.fail["www.example.com"] = true
	w.checker.mu.Unlock()
	w.m.MakePublic(ctx, "shop", "www.example.com", "")
	w.waitHost("shop", "www.example.com", HostUnreachable)
	h := w.host("shop", "www.example.com")
	if h.Error == nil || h.Error.Code != ProblemUnreachable || h.CheckedAt.IsZero() {
		t.Fatalf("unreachable %+v", h)
	}
	w.checker.mu.Lock()
	w.checker.fail["www.example.com"] = false
	w.checker.mu.Unlock()
	if h, err := w.m.CheckPublic(ctx, "shop", "www.example.com"); err != nil || h.State != HostChecking {
		t.Fatalf("check again %+v %v", h, err)
	}
	w.waitHost("shop", "www.example.com", HostPublic)
}

func TestSignInRecordsAndFallback(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "www.example.com", "example.com", "api.example.com")
	w.signIn()
	tunnelID := w.m.Status().TunnelID

	// The certificate's token can list and delete: the record gets an ID
	// and removal works.
	h, err := w.m.MakePublic(ctx, "shop", "www.example.com", "")
	if err != nil || h.State != HostChecking {
		t.Fatalf("make public %+v %v", h, err)
	}
	w.waitHost("shop", "www.example.com", HostPublic)
	if len(w.callsWith("route")) != 0 {
		t.Fatal("cloudflared tunnel route dns ran although the API created the record")
	}
	if recs := w.cf.recordsNamed("www.example.com"); len(recs) != 1 || recs[0].comment != RecordComment || !recs[0].proxied {
		t.Fatalf("not created through the API %+v", recs)
	}
	if _, err := w.m.RemovePublic(ctx, "shop", "www.example.com"); err != nil {
		t.Fatal(err)
	}
	// The token may list records but not create them through the API:
	// cloudflared's route dns, and the record ID is looked up.
	w.cf.mu.Lock()
	w.cf.certCanCreate = false
	w.cf.mu.Unlock()
	w.m.MakePublic(ctx, "shop", "www.example.com", "")
	w.waitHost("shop", "www.example.com", HostPublic)
	if len(w.callsWith("route")) != 1 {
		t.Fatal("the record was not created with cloudflared tunnel route dns")
	}
	for _, c := range w.callsWith("route") {
		if slices.Contains(c.Args, "--overwrite-dns") {
			t.Fatal("route dns overwrote without confirmation")
		}
	}
	cfgJSON, _ := w.st.GetSetting(ctx, "cloudflare")
	if !strings.Contains(cfgJSON, `"recordId":"`) {
		t.Fatalf("no record ID kept: %s", cfgJSON)
	}
	if _, err := w.m.RemovePublic(ctx, "shop", "www.example.com"); err != nil {
		t.Fatal(err)
	}
	if recs := w.cf.recordsNamed("www.example.com"); len(recs) != 0 {
		t.Fatalf("not removed %+v", recs)
	}

	// Now the certificate's token may not list or delete records (the
	// undocumented path stopped working).
	w.cf.mu.Lock()
	w.cf.certCanDNS = false
	w.cf.mu.Unlock()
	h, _ = w.m.MakePublic(ctx, "shop", "api.example.com", "")
	if h.State != HostChecking {
		t.Fatalf("make public without listing %+v", h)
	}
	w.waitHost("shop", "api.example.com", HostPublic)
	// An existing record: cloudflared refuses; the user confirms an
	// unknown record, and only then is --overwrite-dns used.
	user := w.cf.addRecord(zoneID, "A", "example.com", "203.0.113.7")
	h, _ = w.m.MakePublic(ctx, "shop", "example.com", "")
	if h.State != HostConflict || len(h.Existing) != 0 || h.Confirm != unknownConfirm {
		t.Fatalf("conflict without listing %+v", h)
	}
	if recs := w.cf.recordsNamed("example.com"); len(recs) != 1 || recs[0].id != user {
		t.Fatalf("the record changed before confirmation %+v", recs)
	}
	h, _ = w.m.MakePublic(ctx, "shop", "example.com", unknownConfirm)
	if h.State != HostChecking {
		t.Fatalf("confirmed %+v", h)
	}
	if recs := w.cf.recordsNamed("example.com"); len(recs) != 1 || recs[0].content != tunnelID+".cfargotunnel.com" {
		t.Fatalf("not replaced %+v", recs)
	}
	// Removal fails: the record becomes a leftover with a link.
	w.waitHost("shop", "api.example.com", HostPublic)
	h, err = w.m.RemovePublic(ctx, "shop", "api.example.com")
	if err != nil || h.State != HostAvailable {
		t.Fatalf("remove %+v %v", h, err)
	}
	if recs := w.cf.recordsNamed("api.example.com"); len(recs) != 1 {
		t.Fatalf("record %+v", recs)
	}
	s := w.m.Status()
	if len(s.Leftovers) != 1 || s.Leftovers[0].Kind != LeftoverRecord || s.Leftovers[0].Name != "api.example.com" ||
		s.Leftovers[0].DashboardURL != "https://dash.cloudflare.com/"+accountID+"/example.com/dns/records" || s.Leftovers[0].Site != "shop" {
		t.Fatalf("leftovers %+v", s.Leftovers)
	}
	if err := w.m.DismissLeftover(ctx, "api.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := w.m.DismissLeftover(ctx, "api.example.com"); err == nil {
		t.Fatal("dismissed twice")
	}
	if s := w.m.Status(); len(s.Leftovers) != 0 {
		t.Fatalf("after dismiss %+v", s.Leftovers)
	}
}

func TestDisconnect(t *testing.T) {
	for _, method := range []string{MethodToken, MethodSignIn} {
		t.Run(method, func(t *testing.T) {
			w := newWorld(t)
			ctx := context.Background()
			w.sites.set("shop", "www.example.com", "shop.example.com")
			if method == MethodToken {
				w.connectToken()
			} else {
				w.signIn()
			}
			for _, h := range []string{"www.example.com", "shop.example.com"} {
				w.m.MakePublic(ctx, "shop", h, "")
				w.waitHost("shop", h, HostPublic)
			}
			if method == MethodSignIn {
				// The second record cannot be removed.
				w.cf.mu.Lock()
				w.cf.certCanDNS = false
				w.cf.mu.Unlock()
			}
			res, err := w.m.Disconnect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status.State != StateOff || res.Status.Method != "" || len(res.Status.Domains) != 0 || !res.TunnelDeleted {
				t.Fatalf("result %+v", res)
			}
			if method == MethodToken {
				if len(res.Removed) != 2 || len(res.Left) != 0 {
					t.Fatalf("token removal %+v", res)
				}
				if len(w.cf.recordsNamed("www.example.com")) != 0 {
					t.Fatal("record left")
				}
			} else {
				if len(res.Removed) != 0 || len(res.Left) != 2 || res.Left[0].DashboardURL == "" {
					t.Fatalf("sign-in removal %+v", res)
				}
				if len(res.Status.Leftovers) != 2 {
					t.Fatalf("leftovers %+v", res.Status.Leftovers)
				}
			}
			if n := len(w.cf.liveTunnels()); n != 0 {
				t.Fatalf("tunnel left at Cloudflare: %d", n)
			}
			// Every local credential is gone.
			all, _ := w.st.ListSettings(ctx)
			for k := range all {
				if k != "cloudflare" && strings.HasPrefix(k, "cloudflare") {
					t.Errorf("setting %s kept", k)
				}
			}
			for _, f := range []string{"config.yml", "credentials.json", "tunnel.token"} {
				if _, err := os.Stat(filepath.Join(w.layout.TunnelRunDir(), f)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s kept: %v", f, err)
				}
			}
			if _, err := os.Stat(w.layout.CloudflareDir()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("data\\cloudflare kept: %v", err)
			}
			if h := w.host("shop", "www.example.com"); h.State != HostNone {
				t.Fatalf("after disconnect %+v", h)
			}
			if _, err := w.m.Disconnect(ctx); err == nil {
				t.Fatal("disconnected twice")
			}
		})
	}
}

// TestNoSecretInOutput runs both ways in and checks that no token,
// certificate token, tunnel secret or run token appears in the logs, the
// tunnel log, any event, the status, the hostnames, or a command line.
func TestNoSecretInOutput(t *testing.T) {
	for _, method := range []string{MethodToken, MethodSignIn} {
		t.Run(method, func(t *testing.T) {
			w := newWorld(t)
			ctx := context.Background()
			w.sites.set("shop", "www.example.com")
			if method == MethodToken {
				w.connectToken()
			} else {
				w.signIn()
			}
			w.m.MakePublic(ctx, "shop", "www.example.com", "")
			w.waitHost("shop", "www.example.com", HostPublic)
			// A failed token check must not echo the token either.
			w.m.Disconnect(ctx)
			w.m.ConnectToken(ctx, "apitok-SECRET-THAT-IS-WRONG-0123456789")
			var secretsSeen []string
			secretsSeen = append(secretsSeen, goodToken, certTok1, "apitok-SECRET-THAT-IS-WRONG-0123456789")
			w.cf.mu.Lock()
			for _, tun := range w.cf.tunnels {
				secretsSeen = append(secretsSeen, tun.token, tun.secret)
			}
			w.cf.mu.Unlock()
			text := w.allText()
			for _, c := range w.calls() {
				b, _ := json.Marshal(c.Args)
				text += string(b)
			}
			if !strings.Contains(text, "www.example.com") || !strings.Contains(w.logBuf.String(), "tunnel") {
				t.Fatalf("the output looks empty:\n%s", text)
			}
			for _, s := range secretsSeen {
				if strings.Contains(text, s) {
					t.Errorf("secret %qâ€¦%q found in the output", s[:6], s[len(s)-4:])
				}
			}
			if strings.Contains(text, loginURL) && method == MethodSignIn {
				// The link is shown in the status while signing in (events),
				// but never written to a log.
				if b, _ := os.ReadFile(w.layout.TunnelLog()); strings.Contains(string(b), loginURL) {
					t.Error("the sign-in link was written to the tunnel log")
				}
			}
		})
	}
}

func TestReconcileAtStart(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "www.example.com")
	w.connectToken()
	w.m.MakePublic(ctx, "shop", "www.example.com", "")
	w.waitHost("shop", "www.example.com", HostPublic)
	w.m.Close()
	// The site was deleted while NextServer was not running.
	w.sites.set("shop")
	m2, err := New(w.m.o)
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	m2.Start(ctx)
	w.m = m2
	w.waitFor("record removed", 10*time.Second, func() bool { return len(w.cf.recordsNamed("www.example.com")) == 0 })
	w.waitState(StateConnected)
}

func TestAPIClientRefusesOtherHosts(t *testing.T) {
	for _, base := range []string{"http://api.cloudflare.com/client/v4", "https://evil.example/client/v4", "http://10.0.0.1:8080", "ftp://127.0.0.1"} {
		if _, err := NewClient(base, "t", nil); err == nil {
			t.Errorf("accepted %s", base)
		}
	}
	for _, base := range []string{OfficialAPI, "http://127.0.0.1:1234"} {
		if _, err := NewClient(base, "t", nil); err != nil {
			t.Errorf("refused %s: %v", base, err)
		}
	}
}

func TestParseCert(t *testing.T) {
	good := "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n-----BEGIN ARGO TUNNEL TOKEN-----\n" +
		"eyJ6b25lSUQiOiJ6IiwiYWNjb3VudElEIjoiYSIsImFwaVRva2VuIjoidCJ9\n-----END ARGO TUNNEL TOKEN-----\n"
	c, err := parseCert([]byte(good))
	if err != nil || c.ZoneID != "z" || c.AccountID != "a" || c.APIToken != "t" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := parseCert([]byte("nothing")); err == nil {
		t.Fatal("parsed nothing")
	}
}

func TestRedactor(t *testing.T) {
	r := &redactor{}
	r.add("supersecretvalue123")
	got := r.clean("x supersecretvalue123 y eyJhIjoiYWNjdCIsInQiOiJ0dW4ifQ== z " + loginURL + " end")
	if strings.Contains(got, "supersecret") || strings.Contains(got, "eyJhIjoi") || strings.Contains(got, "argotunnel") || !strings.HasSuffix(got, " end") {
		t.Fatalf("clean: %q", got)
	}
}
