package tunnel

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/secrets"
	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// Environment of the opt-in live test against the real Cloudflare.
const (
	EnvLiveToken    = "NEXTSERVER_TEST_CF_API_TOKEN" // Tunnel: Edit, DNS: Edit, Zone: Read
	EnvLiveZone     = "NEXTSERVER_TEST_CF_ZONE"      // example.com
	EnvLiveHostname = "NEXTSERVER_TEST_CF_HOSTNAME"  // a name in the zone with no DNS record
)

func projectRoot(t *testing.T) string {
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

// TestLiveTokenTunnel runs the API-token path against the real Cloudflare:
// connect with the token (a new tunnel), run the real cloudflared against
// a local test server, make the hostname public, fetch it over HTTPS and
// check the original Host reached the server, then remove the record and
// disconnect (the tunnel is deleted). The token is never logged.
func TestLiveTokenTunnel(t *testing.T) {
	token, zone, hostname := os.Getenv(EnvLiveToken), strings.ToLower(os.Getenv(EnvLiveZone)), strings.ToLower(os.Getenv(EnvLiveHostname))
	if token == "" || zone == "" || hostname == "" {
		t.Skip("set " + EnvLiveToken + ", " + EnvLiveZone + " and " + EnvLiveHostname + " to run against the real Cloudflare (API-token path)")
	}
	if hostname != zone && !strings.HasSuffix(hostname, "."+zone) {
		t.Fatalf("%s must be in %s", EnvLiveHostname, EnvLiveZone)
	}
	ctx := context.Background()

	// The local site: records the Host header of each request by path.
	marker := "/nextserver-live-" + randHex(6)
	var mu sync.Mutex
	seen := map[string]string{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	origin := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = r.Host
		mu.Unlock()
		io.WriteString(w, "NextServer live tunnel test\n")
	})}
	go origin.Serve(ln)
	defer origin.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	cache := filepath.Join(projectRoot(t), ".cache", "live-tools")
	cl, _ := paths.New(cache)
	if err := cl.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	tm := tools.New(tools.Options{Layout: cl})
	l, _ := paths.New(t.TempDir())
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := make([]byte, 32)
	rand.Read(key)
	box, _ := secrets.NewBox(key)
	sites := &fakeSites{sites: map[string][]string{"live": {hostname}}}
	m, err := New(Options{Layout: l, Store: st, Secrets: box, Tools: tm, Host: Host{Runner: proc.NewDirect(nil)},
		Sites: sites, ProxyPort: func() int { return port }, MachineName: "live-test", CheckFor: 3 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	disconnected := false
	defer func() {
		if !disconnected {
			if res, err := m.Disconnect(context.Background()); err != nil || len(res.Left) > 0 {
				t.Errorf("cleanup: %v; left at Cloudflare: %+v", err, res.Left)
			}
		}
	}()

	t0 := time.Now()
	if _, err := m.ConnectToken(ctx, token); err != nil {
		t.Fatalf("connect with the token: %v", err)
	}
	waitLive(t, "connected", 3*time.Minute, func() bool { return m.Status().State == StateConnected })
	s := m.Status()
	t.Logf("tunnel %s connected after %s with %d connection(s), cloudflared %s", s.TunnelName, time.Since(t0).Round(100*time.Millisecond), s.Connections, s.Version)
	found := false
	for _, d := range s.Domains {
		found = found || d.Name == zone
	}
	if !found {
		t.Fatalf("the token does not connect %s: %+v", zone, s.Domains)
	}

	t1 := time.Now()
	h, err := m.MakePublic(ctx, "live", hostname, "")
	if err != nil {
		t.Fatal(err)
	}
	if h.State == HostConflict {
		t.Fatalf("%s already has a DNS record (%+v); choose a hostname without one (this test never replaces records)", hostname, h.Existing)
	}
	if h.State == HostFailed {
		t.Fatalf("make public: %+v", h.Error)
	}
	waitLive(t, "public", 4*time.Minute, func() bool {
		hs, _ := m.PublicHosts(ctx, "live")
		return len(hs) == 1 && (hs[0].State == HostPublic || hs[0].State == HostUnreachable)
	})
	hs, _ := m.PublicHosts(ctx, "live")
	t.Logf("%s is %s %s after its record was created", hostname, hs[0].State, time.Since(t1).Round(100*time.Millisecond))
	if hs[0].State != HostPublic {
		t.Fatalf("not reachable: %+v", hs[0].Error)
	}

	// Fetch it over HTTPS through the public resolver (never the PC's).
	c := NewChecker()
	ip, err := c.resolve(ctx, hostname)
	if err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip, "443"))
		},
		TLSClientConfig: &tls.Config{ServerName: hostname},
	}}
	resp, err := hc.Get("https://" + hostname + marker)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	mu.Lock()
	gotHost := seen[marker]
	mu.Unlock()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "live tunnel test") || gotHost != hostname {
		t.Fatalf("https://%s%s: %d %q; the local server saw Host %q", hostname, marker, resp.StatusCode, body, gotHost)
	}
	t.Logf("https://%s/ reached the local server with Host %s (cf-ray %s)", hostname, gotHost, resp.Header.Get("Cf-Ray"))

	if h, err := m.RemovePublic(ctx, "live", hostname); err != nil || h.State != HostAvailable {
		t.Fatalf("remove: %+v %v", h, err)
	}
	if s := m.Status(); len(s.Leftovers) != 0 {
		t.Fatalf("the record could not be removed: %+v", s.Leftovers)
	}
	res, err := m.Disconnect(ctx)
	disconnected = true
	if err != nil || !res.TunnelDeleted || len(res.Left) != 0 {
		t.Fatalf("disconnect: %+v %v", res, err)
	}
	t.Logf("record removed, tunnel deleted, local credentials removed")
}

func waitLive(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// TestLiveSignInLink starts the real cloudflared's browser sign-in the way
// NextServer does (HOME in its own folder, no cmd.exe on PATH) and checks
// that the link is captured and no browser was opened, then cancels it.
// Nothing is authorised and no account is needed; the link expires unused.
func TestLiveSignInLink(t *testing.T) {
	if os.Getenv("NEXTSERVER_LIVE_TESTS") != "1" {
		t.Skip("set NEXTSERVER_LIVE_TESTS=1 to start (and cancel) a real cloudflared sign-in; no account needed")
	}
	ctx := context.Background()
	cache := filepath.Join(projectRoot(t), ".cache", "live-tools")
	cl, _ := paths.New(cache)
	if err := cl.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	tm := tools.New(tools.Options{Layout: cl})
	if _, err := tm.EnsureCloudflared(ctx, nil); err != nil {
		t.Fatal(err)
	}
	l, _ := paths.New(t.TempDir())
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := make([]byte, 32)
	rand.Read(key)
	box, _ := secrets.NewBox(key)
	m, err := New(Options{Layout: l, Store: st, Secrets: box, Tools: tm, Host: Host{Runner: proc.NewDirect(nil)},
		Sites: &fakeSites{sites: map[string][]string{}}, ProxyPort: func() int { return 80 }})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	t0 := time.Now()
	if _, err := m.Connect(ctx, ConnectRequest{}); err != nil {
		t.Fatal(err)
	}
	waitLive(t, "the sign-in link", 60*time.Second, func() bool { s := m.Status(); return s.SignIn != nil && s.SignIn.URL != "" })
	s := m.Status()
	t.Logf("link captured after %s: %sâ€¦", time.Since(t0).Round(100*time.Millisecond), s.SignIn.URL[:min(len(s.SignIn.URL), 60)])
	if !strings.HasPrefix(s.SignIn.URL, "https://dash.cloudflare.com/argotunnel?") {
		t.Fatalf("link %q", s.SignIn.URL)
	}
	if _, err := m.CancelSignIn(ctx); err != nil {
		t.Fatal(err)
	}
	if s := m.Status(); s.State != StateOff || s.SignIn != nil {
		t.Fatalf("after cancel %+v", s)
	}
	m.Close()
	b, _ := os.ReadFile(l.TunnelLog())
	log := string(b)
	t.Logf("cloudflared said:\n%s", log)
	if strings.Contains(log, s.SignIn.URL) {
		t.Error("the link was written to the log")
	}
	if strings.Contains(strings.ToLower(log), "browser window should have opened") {
		t.Error("cloudflared says it opened a browser")
	}
	if _, err := os.Stat(l.CloudflareDir()); err == nil {
		entries, _ := os.ReadDir(l.CloudflareDir())
		if len(entries) > 0 {
			t.Errorf("sign-in folders left: %v", entries)
		}
	}
}
