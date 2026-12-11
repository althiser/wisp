package api_test

import (
	"strings"
	"testing"

	"nextserver/internal/api"
)

func TestCloudflareRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var cf api.Cloudflare
	c.decode(c.do("GET", "/api/cloudflare", nil), 200, &cf)
	if cf.State != "off" || cf.Method != nil || cf.Domains == nil || cf.Records == nil || cf.Leftovers == nil || cf.Target != "http://127.0.0.1:80" {
		t.Fatalf("initial %+v", cf)
	}
	s := c.stream("/api/events")
	s.next("hello", false)

	// Token: refusals carry the field; the token is never echoed.
	const secret = "tok-bad-0123456789abcdef"
	r := c.do("POST", "/api/cloudflare/token", map[string]string{"token": secret})
	c.expectErr(r, 400, "invalid_input", "token")
	if strings.Contains(string(r.body), secret) {
		t.Fatal("the token was echoed")
	}
	c.expectErr(c.do("POST", "/api/cloudflare/token", map[string]string{"token": "  "}), 400, "invalid_input", "token")
	c.expectErr(c.do("POST", "/api/cloudflare/token", map[string]string{"token": "tok-down"}), 502, "cloudflare_error")
	c.expectErr(c.do("POST", "/api/cloudflare/disconnect", nil), 409, "invalid_state")

	// Browser sign-in: the link, then connected.
	c.decode(c.do("POST", "/api/cloudflare/connect", nil), 202, &cf)
	if cf.State != "signing_in" || cf.SignIn == nil || cf.SignIn.URL == nil || !strings.HasPrefix(*cf.SignIn.URL, "https://dash.cloudflare.com/") {
		t.Fatalf("signing in %+v", cf)
	}
	if ev := s.next("cloudflare", true); !strings.Contains(ev.data, `"state":"signing_in"`) {
		t.Fatalf("event %s", ev.data)
	}
	c.decode(c.do("POST", "/api/cloudflare/connect", nil), 202, &cf)
	if cf.State != "connected" || *cf.Method != "signin" || len(cf.Domains) != 1 {
		t.Fatalf("connected %+v", cf)
	}
	// Connect's optional body: site and hostname go together.
	c.expectErr(c.do("POST", "/api/cloudflare/connect", map[string]string{"site": "shop"}), 400, "invalid_input", "hostname")
	c.expectErr(c.do("POST", "/api/cloudflare/connect", map[string]any{"domain": 1}), 400, "bad_request")
	// Check connection: text to copy, no secret.
	var d api.CloudflareDiagnostics
	c.decode(c.do("GET", "/api/cloudflare/diagnostics", nil), 200, &d)
	if d.Text == "" || d.Domains == nil || len(d.Domains) != 1 || d.Domains[0].SeesTunnel.Result != "yes" || d.TunnelID == nil {
		t.Fatalf("diagnostics %+v", d)
	}

	// Public hostnames of a site.
	var hs struct {
		Hostnames []api.PublicHost `json:"hostnames"`
	}
	c.decode(c.do("GET", "/api/sites/shop/public", nil), 200, &hs)
	if len(hs.Hostnames) != 1 || hs.Hostnames[0].Hostname != "shop.example.com" || hs.Hostnames[0].State != "available" {
		t.Fatalf("hostnames %+v", hs)
	}
	var h api.PublicHost
	c.decode(c.do("POST", "/api/sites/shop/public/shop.example.com", nil), 202, &h)
	if h.State != "public" {
		t.Fatalf("made public %+v", h)
	}
	c.expectErr(c.do("POST", "/api/sites/shop/public/shop.example.com", nil), 409, "invalid_state")
	c.expectErr(c.do("POST", "/api/sites/shop/public/other.example.com", nil), 404, "not_found")
	c.expectErr(c.do("GET", "/api/sites/ghost/public", nil), 404, "not_found")
	s.nextFor("public", "site", "shop")

	// A conflict is a 200 answer with the records and a key.
	c.do("PATCH", "/api/sites/shop", map[string]any{"domains": []string{"shop.example.com", "taken.example.com"}})
	c.decode(c.do("POST", "/api/sites/shop/public/taken.example.com", map[string]any{}), 200, &h)
	if h.State != "conflict" || len(h.Existing) != 1 || h.Confirm == nil || *h.Existing[0].Type != "A" {
		t.Fatalf("conflict %+v", h)
	}
	c.decode(c.do("POST", "/api/sites/shop/public/taken.example.com", map[string]any{"confirm": *h.Confirm}), 202, &h)
	if h.State != "public" || h.Existing != nil {
		t.Fatalf("confirmed %+v", h)
	}
	c.decode(c.do("POST", "/api/sites/shop/public/taken.example.com/check", nil), 202, &h)
	c.decode(c.do("DELETE", "/api/sites/shop/public/taken.example.com", nil), 200, &h)
	if h.State != "available" {
		t.Fatalf("removed %+v", h)
	}

	var res api.DisconnectResult
	c.decode(c.do("POST", "/api/cloudflare/disconnect", nil), 200, &res)
	if res.Cloudflare.State != "off" || len(res.Removed) != 1 || res.Left == nil || !res.TunnelDeleted {
		t.Fatalf("disconnect %+v", res)
	}
	c.expectErr(c.do("DELETE", "/api/cloudflare/leftovers/nothing.example.com", nil), 404, "not_found")
}

func TestCloudflareRoutesList(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	c.expectErr(c.do("GET", "/api/cloudflare/routes", nil), 409, "invalid_state")
	var cf api.Cloudflare
	c.decode(c.do("POST", "/api/cloudflare/connect", nil), 202, &cf)
	c.decode(c.do("POST", "/api/cloudflare/connect", nil), 202, &cf)
	var h api.PublicHost
	c.decode(c.do("POST", "/api/sites/shop/public/shop.example.com", nil), 202, &h)
	r := c.do("GET", "/api/cloudflare/routes", nil)
	var rt api.CloudflareRoutes
	c.decode(r, 200, &rt)
	if rt.Tunnel.ID == "" || len(rt.Names) != 1 || rt.Names[0].Hostname != "shop.example.com" || rt.Names[0].Site == nil ||
		!rt.Names[0].CreatedByNextServer || rt.Unreadable == nil || len(rt.Elsewhere) != 1 || rt.Elsewhere[0].Tunnel == nil {
		t.Fatalf("routes %s", r.body)
	}
	for _, k := range []string{`"createdByNextServer":true`, `"missing":false`, `"wildcard":true`, `"service":null`, `"unreadable":[]`} {
		if !strings.Contains(string(r.body), k) {
			t.Fatalf("no %s in %s", k, r.body)
		}
	}
}
