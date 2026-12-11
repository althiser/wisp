package tunnel

import (
	"context"
	"strings"
	"testing"
)

const (
	aroID     = "0b5e7c1a-9d3f-4e2a-8b6c-1f2e3d4c5b6a"
	aroTarget = aroID + ".cfargotunnel.com"
)

// addOtherTunnel adds a remotely-managed tunnel that is not NextServer's.
func (f *fakeCF) addOtherTunnel(id, name string, remote bool, rules ...IngressRule) *ftun {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := &ftun{id: id, name: name, account: accountID, remote: remote, rules: rules}
	f.tunnels[id] = t
	return t
}

func (f *fakeCF) callCount(sub string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func (f *fakeCF) deleteNamed(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, r := range f.records {
		if r.name == name {
			delete(f.records, id)
		}
	}
}

func (w *world) readHosts(site string) map[string]PublicHost {
	w.t.Helper()
	hs, err := w.m.ReadPublicHosts(context.Background(), site)
	if err != nil {
		w.t.Fatal(err)
	}
	out := map[string]PublicHost{}
	for _, h := range hs {
		out[h.Hostname] = h
	}
	return out
}

func (w *world) forgetCover() {
	w.m.cover.mu.Lock()
	w.m.cover.hosts, w.m.cover.tunnels = nil, nil
	w.m.cover.mu.Unlock()
}

func TestCoveredByWildcardAndOtherTunnel(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "dev.example.com", "a.b.example.com", "exact.example.com", "mine.example.com", "www.example.org", "shop.other.net")
	w.cf.addOtherTunnel(aroID, "ARO-01 Server", true,
		IngressRule{Hostname: "api.example.com", Service: "http://localhost:4000"},
		IngressRule{Hostname: "dev.example.com", Path: "/admin", Service: "http://localhost:9999"},
		IngressRule{Hostname: "*.example.com", Service: "http://localhost:3000"},
		IngressRule{Service: "http_status:404"})
	w.cf.addRecord(zoneID, "CNAME", "*.example.com", aroTarget)
	w.cf.addRecord(zoneID, "A", "*.b.example.com", "203.0.113.5")
	w.cf.addRecord(zoneID, "A", "exact.example.com", "198.51.100.1")

	// Not connected: nothing is read.
	if h := w.readHosts("shop")["dev.example.com"]; h.State != HostNone || h.CoveredBy != nil {
		t.Fatalf("before connecting %+v", h)
	}
	w.connectToken()
	ours := w.m.Status().TunnelID + ".cfargotunnel.com"
	w.cf.addRecord(zoneID, "CNAME", "mine.example.com", ours)

	hs := w.readHosts("shop")
	dev := hs["dev.example.com"].CoveredBy
	if dev == nil || dev.Name != "*.example.com" || !dev.Wildcard || dev.Type != "CNAME" || dev.Content != aroTarget || dev.ThisTunnel ||
		dev.Tunnel == nil || dev.Tunnel.ID != aroID || dev.Tunnel.Name != "ARO-01 Server" || dev.Tunnel.Service != "http://localhost:3000" {
		t.Fatalf("dev %+v %+v", dev, dev.Tunnel)
	}
	if ab := hs["a.b.example.com"].CoveredBy; ab == nil || ab.Name != "*.b.example.com" || ab.Type != "A" || ab.Content != "203.0.113.5" || ab.Tunnel != nil {
		t.Fatalf("closest wildcard %+v", ab)
	}
	if ex := hs["exact.example.com"].CoveredBy; ex == nil || ex.Name != "exact.example.com" || ex.Wildcard || ex.Content != "198.51.100.1" {
		t.Fatalf("exact %+v", ex)
	}
	if mine := hs["mine.example.com"].CoveredBy; mine == nil || !mine.ThisTunnel || mine.Tunnel != nil {
		t.Fatalf("this tunnel %+v", mine)
	}
	if org := hs["www.example.org"]; org.State != HostAvailable || org.CoveredBy != nil {
		t.Fatalf("nothing covers www.example.org: %+v", org)
	}
	if other := hs["shop.other.net"]; other.State != HostNone || other.CoveredBy != nil {
		t.Fatalf("outside the domains %+v", other)
	}
	// PublicHosts (events) carries the same, without reading again.
	if h := w.host("shop", "dev.example.com"); h.CoveredBy == nil || h.CoveredBy.Tunnel.Name != "ARO-01 Server" {
		t.Fatalf("view %+v", h)
	}

	// Cached for a minute: a second read asks Cloudflare nothing.
	before := w.cf.callCount("dns_records")
	tunBefore := w.cf.callCount("/cfd_tunnel/" + aroID)
	w.readHosts("shop")
	if n := w.cf.callCount("dns_records"); n != before {
		t.Fatalf("read again within a minute: %d -> %d", before, n)
	}
	if n := w.cf.callCount("/cfd_tunnel/" + aroID); n != tunBefore {
		t.Fatalf("tunnel read again: %d -> %d", tunBefore, n)
	}

	// Routing the name replaces what was remembered; removing it reads
	// again.
	if _, err := w.m.MakePublic(ctx, "shop", "dev.example.com", ""); err != nil {
		t.Fatal(err)
	}
	w.waitHost("shop", "dev.example.com", HostPublic)
	if h := w.host("shop", "dev.example.com"); h.CoveredBy != nil {
		t.Fatalf("a routed name says what covers it: %+v", h.CoveredBy)
	}
	if h := w.readHosts("shop")["dev.example.com"]; h.CoveredBy != nil {
		t.Fatalf("a routed name was looked up: %+v", h.CoveredBy)
	}
	if _, err := w.m.RemovePublic(ctx, "shop", "dev.example.com"); err != nil {
		t.Fatal(err)
	}
	if h := w.readHosts("shop")["dev.example.com"]; h.CoveredBy == nil || h.CoveredBy.Name != "*.example.com" {
		t.Fatalf("after removing %+v", h.CoveredBy)
	}
	// Cloudflare's records were never changed by reading.
	if recs := w.cf.recordsNamed("*.example.com"); len(recs) != 1 || recs[0].content != aroTarget {
		t.Fatalf("wildcard changed %+v", recs)
	}
}

func TestCoveredByFailuresDegradeQuietly(t *testing.T) {
	w := newWorld(t)
	w.sites.set("shop", "dev.example.com")
	w.cf.addRecord(zoneID, "CNAME", "*.example.com", aroTarget)
	tun := w.cf.addOtherTunnel(aroID, "ARO-01 Server", true, IngressRule{Hostname: "*.example.com", Service: "http://localhost:3000"})
	w.connectToken()

	// The tunnel can't be read: only its ID.
	w.cf.mu.Lock()
	w.cf.tunnelReadFail = true
	w.cf.mu.Unlock()
	c := w.readHosts("shop")["dev.example.com"].CoveredBy
	if c == nil || c.Tunnel == nil || c.Tunnel.ID != aroID || c.Tunnel.Name != "" || c.Tunnel.Service != "" {
		t.Fatalf("tunnel unreadable %+v %+v", c, c.Tunnel)
	}
	// Its configuration can't be read: the name, no service.
	w.forgetCover()
	w.cf.mu.Lock()
	w.cf.tunnelReadFail = false
	tun.configFail = true
	w.cf.mu.Unlock()
	c = w.readHosts("shop")["dev.example.com"].CoveredBy
	if c == nil || c.Tunnel.Name != "ARO-01 Server" || c.Tunnel.Service != "" {
		t.Fatalf("configuration unreadable %+v", c.Tunnel)
	}
	// A locally-managed tunnel: its rules are not asked for.
	w.forgetCover()
	w.cf.mu.Lock()
	tun.configFail, tun.remote = false, false
	w.cf.mu.Unlock()
	before := w.cf.callCount("/configurations")
	c = w.readHosts("shop")["dev.example.com"].CoveredBy
	if c == nil || c.Tunnel.Name != "ARO-01 Server" || c.Tunnel.Service != "" || w.cf.callCount("/configurations") != before {
		t.Fatalf("locally-managed %+v", c.Tunnel)
	}
	// Another account's tunnel (the API refuses): only the ID.
	w.forgetCover()
	w.cf.mu.Lock()
	tun.account = "acct0002"
	w.cf.mu.Unlock()
	c = w.readHosts("shop")["dev.example.com"].CoveredBy
	if c == nil || c.Tunnel.ID != aroID || c.Tunnel.Name != "" {
		t.Fatalf("other account %+v", c.Tunnel)
	}
}

func TestCoveredByRecordsUnreadable(t *testing.T) {
	w := newWorld(t)
	w.sites.set("shop", "dev.example.com")
	w.cf.addRecord(zoneID, "CNAME", "*.example.com", aroTarget)
	w.cf.certCanDNS = false // the sign-in token can't list records
	w.signIn()
	hs, err := w.m.ReadPublicHosts(context.Background(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	if hs[0].State != HostAvailable || hs[0].CoveredBy != nil || hs[0].Error != nil {
		t.Fatalf("unreadable records %+v", hs[0])
	}
	// With the certificate's token able to list, it is read.
	w.cf.mu.Lock()
	w.cf.certCanDNS = true
	w.cf.mu.Unlock()
	w.forgetCover()
	if c := w.readHosts("shop")["dev.example.com"].CoveredBy; c == nil || c.Name != "*.example.com" {
		t.Fatalf("sign-in %+v", c)
	}
}

func TestIngressMatching(t *testing.T) {
	rules := []IngressRule{
		{Hostname: "app.example.com", Service: "http://localhost:1"},
		{Hostname: "app.example.com", Path: "/api", Service: "http://localhost:2"},
		{Hostname: "*.example.com", Service: "http://localhost:3"},
		{Service: "http_status:404"},
	}
	for name, want := range map[string]string{
		"app.example.com":   "http://localhost:1",
		"APP.example.com.":  "http://localhost:1",
		"x.example.com":     "http://localhost:3",
		"a.b.example.com":   "http://localhost:3",
		"example.com":       "http_status:404",
		"other.net":         "http_status:404",
		"*.example.com":     "http://localhost:3",
		"*.sub.example.com": "http_status:404",
	} {
		if got := ingressService(rules, name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if got := ingressService(nil, "x.example.com"); got != "" {
		t.Errorf("no rules: %q", got)
	}
}

func TestRoutes(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	if _, err := w.m.Routes(ctx); err == nil {
		t.Fatal("routes without a connection")
	}
	w.sites.set("shop", "www.example.com", "gone.example.com", "manual.example.com")
	w.sites.set("blog", "blog.example.org")
	w.cf.addOtherTunnel(aroID, "ARO-01 Server", true, IngressRule{Hostname: "*.example.com", Service: "http://localhost:3000"})
	w.connectToken()
	ours := w.m.Status().TunnelID + ".cfargotunnel.com"
	for _, h := range []string{"www.example.com", "gone.example.com"} {
		if _, err := w.m.MakePublic(ctx, "shop", h, ""); err != nil {
			t.Fatal(err)
		}
		w.waitHost("shop", h, HostPublic)
	}
	w.cf.deleteNamed("gone.example.com")
	w.cf.addRecord(zoneID, "CNAME", "manual.example.com", ours)
	w.cf.addRecord(zoneID, "CNAME", "orphan.example.com", ours)
	w.cf.addRecord(zoneID, "CNAME", "*.example.com", aroTarget)
	w.cf.addRecord(zoneID, "A", "plain.example.com", "203.0.113.9")
	w.cf.addRecord(zone2ID, "CNAME", "legacy.example.org", "1111aaaa-0000-4000-8000-000000000000.cfargotunnel.com")
	w.cf.addRecord(zone2ID, "A", "*.example.org", "198.51.100.7")

	r, err := w.m.Routes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.TunnelID != w.m.Status().TunnelID || len(r.Unreadable) != 0 {
		t.Fatalf("routes %+v", r)
	}
	names := map[string]Route{}
	for _, n := range r.Names {
		names[n.Hostname] = n
	}
	if len(names) != 4 {
		t.Fatalf("names %+v", r.Names)
	}
	if n := names["www.example.com"]; n.Site != "shop" || !n.Ours || n.Missing || n.Domain != "example.com" {
		t.Fatalf("www %+v", n)
	}
	if n := names["gone.example.com"]; n.Site != "shop" || !n.Ours || !n.Missing {
		t.Fatalf("gone %+v", n)
	}
	if n := names["manual.example.com"]; n.Site != "shop" || n.Ours || n.Missing {
		t.Fatalf("manual %+v", n)
	}
	if n := names["orphan.example.com"]; n.Site != "" || n.Ours {
		t.Fatalf("orphan %+v", n)
	}
	other := map[string]OtherRoute{}
	for _, o := range r.Elsewhere {
		other[o.Hostname] = o
	}
	if len(other) != 3 {
		t.Fatalf("elsewhere %+v", r.Elsewhere)
	}
	if o := other["*.example.com"]; !o.Wildcard || o.Tunnel == nil || o.Tunnel.Name != "ARO-01 Server" || o.Tunnel.Service != "http://localhost:3000" {
		t.Fatalf("wildcard %+v %+v", o, o.Tunnel)
	}
	if o := other["legacy.example.org"]; o.Wildcard || o.Tunnel == nil || o.Tunnel.ID != "1111aaaa-0000-4000-8000-000000000000" || o.Tunnel.Name != "" {
		t.Fatalf("unknown tunnel %+v", o)
	}
	if o := other["*.example.org"]; o.Type != "A" || o.Tunnel != nil || o.Content != "198.51.100.7" {
		t.Fatalf("wildcard A %+v", o)
	}

	// Route again: the missing record is created again.
	h, err := w.m.MakePublic(ctx, "shop", "gone.example.com", "")
	if err != nil || h.State != HostChecking {
		t.Fatalf("route again %+v %v", h, err)
	}
	if recs := w.cf.recordsNamed("gone.example.com"); len(recs) != 1 || recs[0].content != ours {
		t.Fatalf("recreated %+v", recs)
	}
	// A record that is there is not made again.
	if _, err := w.m.MakePublic(ctx, "shop", "www.example.com", ""); err == nil {
		t.Fatal("made a public name public again")
	}
	r, _ = w.m.Routes(ctx)
	for _, n := range r.Names {
		if n.Missing {
			t.Fatalf("still missing %+v", n)
		}
	}
}

func TestRoutesUnreadableDomain(t *testing.T) {
	w := newWorld(t)
	w.sites.set("shop", "www.example.com")
	w.cf.certCanDNS = false
	w.signIn()
	r, err := w.m.Routes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Unreadable) != 1 || r.Unreadable[0].Domain != "example.com" || len(r.Names) != 0 || len(r.Elsewhere) != 0 {
		t.Fatalf("unreadable %+v", r)
	}
}

func TestLiveTipAfterFirstCheck(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "www.example.com")
	w.connectToken()
	w.checker.mu.Lock()
	w.checker.fail["www.example.com"] = true
	w.checker.mu.Unlock()
	w.m.MakePublic(ctx, "shop", "www.example.com", "")
	w.waitHost("shop", "www.example.com", HostUnreachable)
	if h := w.host("shop", "www.example.com"); h.LiveTip {
		t.Fatal("tip while unreachable")
	}
	w.checker.mu.Lock()
	w.checker.fail["www.example.com"] = false
	w.checker.mu.Unlock()
	if _, err := w.m.CheckPublic(ctx, "shop", "www.example.com"); err != nil {
		t.Fatal(err)
	}
	w.waitHost("shop", "www.example.com", HostPublic)
	if h := w.host("shop", "www.example.com"); !h.LiveTip {
		t.Fatalf("no tip after the first pass %+v", h)
	}
	// A later check of a name that already passed: no tip.
	if _, err := w.m.CheckPublic(ctx, "shop", "www.example.com"); err != nil {
		t.Fatal(err)
	}
	w.waitHost("shop", "www.example.com", HostPublic)
	if h := w.host("shop", "www.example.com"); h.LiveTip {
		t.Fatal("tip after a second pass")
	}
}

func TestCheckProblemFromChecker(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sites.set("shop", "www.example.com")
	w.connectToken()
	w.m.o.Checker = checkerFunc(func(context.Context, string) error {
		return &CheckError{Code: ProblemOtherServer, Message: msgOtherServer, Details: "HTTP 502"}
	})
	w.m.MakePublic(ctx, "shop", "www.example.com", "")
	w.waitHost("shop", "www.example.com", HostUnreachable)
	h := w.host("shop", "www.example.com")
	if h.Error == nil || h.Error.Code != ProblemOtherServer || h.Error.Message != msgOtherServer || h.Error.Details != "HTTP 502" {
		t.Fatalf("problem %+v", h.Error)
	}
}

type checkerFunc func(ctx context.Context, host string) error

func (f checkerFunc) Check(ctx context.Context, host string) error { return f(ctx, host) }
