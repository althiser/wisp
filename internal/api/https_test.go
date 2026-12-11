package api_test

import (
	"encoding/base64"
	"strings"
	"testing"

	"nextserver/internal/api"
)

func TestHTTPSRoutes(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	var h api.HTTPS
	c.decode(c.do("GET", "/api/https", nil), 200, &h)
	if h.Enabled || h.Port != 443 || h.Address != nil || len(h.Domains) == 0 {
		t.Fatalf("initial %+v", h)
	}
	s := c.stream("/api/events")
	s.next("hello", false)

	c.expectErr(c.do("PATCH", "/api/https", map[string]any{"port": 70000}), 400, "invalid_input", "port")
	c.expectErr(c.do("PATCH", "/api/https", map[string]any{"address": 5}), 400, "invalid_input", "address")
	r := c.expectErr(c.do("PATCH", "/api/https", map[string]any{"enabled": true, "port": 8443}), 409, "port_in_use", "port")
	if !strings.Contains(r.Error.Message, "IIS site Default Web Site") {
		t.Fatalf("holder message %q", r.Error.Message)
	}
	c.decode(c.do("PATCH", "/api/https", map[string]any{"enabled": true, "port": 443, "address": "10.0.0.5"}), 200, &h)
	if !h.Enabled || h.Address == nil || *h.Address != "10.0.0.5" {
		t.Fatalf("on %+v", h)
	}
	s.next("https", true)
	// null means all addresses; absent leaves it.
	c.decode(c.do("PATCH", "/api/https", map[string]any{"enabled": true}), 200, &h)
	if h.Address == nil {
		t.Fatal("absent address should be kept")
	}
	c.decode(c.do("PATCH", "/api/https", map[string]any{"address": nil}), 200, &h)
	if h.Address != nil {
		t.Fatalf("null address should mean all addresses: %v", *h.Address)
	}

	var list struct {
		Hostname     string                 `json:"hostname"`
		Certificates []api.HTTPSCertificate `json:"certificates"`
	}
	c.decode(c.do("GET", "/api/https/store-certificates?hostname=Shop.Example.com", nil), 200, &list)
	if list.Hostname != "shop.example.com" || len(list.Certificates) == 0 {
		t.Fatalf("store list %+v", list)
	}
	var allList struct {
		Hostname     string                 `json:"hostname"`
		Certificates []api.HTTPSCertificate `json:"certificates"`
	}
	c.decode(c.do("GET", "/api/https/store-certificates", nil), 200, &allList)
	if len(allList.Certificates) == 0 {
		t.Fatalf("expected all store certificates when hostname omitted: %+v", allList)
	}

	var added api.HTTPS
	c.decode(c.do("POST", "/api/https/certificates", map[string]any{"source": "store", "thumbprint": allList.Certificates[0].Thumbprint}), 200, &added)
	if len(added.Certificates) != 1 {
		t.Fatalf("expected 1 server cert, got %+v", added.Certificates)
	}
	c.decode(c.do("DELETE", "/api/https/certificates/"+added.Certificates[0].ID, nil), 200, &added)
	if len(added.Certificates) != 0 {
		t.Fatalf("expected 0 server certs after delete, got %+v", added.Certificates)
	}

	var d api.DomainHTTPS
	c.decode(c.do("PUT", "/api/sites/shop/https/shop.example.com", map[string]any{"source": "store", "thumbprint": list.Certificates[0].Thumbprint}), 200, &d)
	if d.Source != "store" || !d.FollowRenewals || d.Certificate == nil {
		t.Fatalf("store domain %+v", d)
	}
	c.expectErr(c.do("PUT", "/api/sites/shop/https/shop.example.com", map[string]any{"source": "store"}), 400, "invalid_input", "thumbprint")
	c.expectErr(c.do("PUT", "/api/sites/shop/https/shop.example.com", map[string]any{"source": "file", "pfx": "%%%"}), 400, "invalid_input", "pfx")
	c.expectErr(c.do("PUT", "/api/sites/shop/https/shop.example.com", map[string]any{"source": "file",
		"pfx": base64.StdEncoding.EncodeToString([]byte("x")), "password": "wrong"}), 400, "invalid_input", "password")
	c.expectErr(c.do("PUT", "/api/sites/shop/https/shop.example.com", map[string]any{"source": "magic"}), 400, "invalid_input", "source")
	c.expectErr(c.do("PUT", "/api/sites/shop/https/other.example.com", map[string]any{"source": "acme"}), 404, "not_found")
	c.expectErr(c.do("PUT", "/api/sites/ghost/https/shop.example.com", map[string]any{"source": "acme"}), 404, "not_found")

	var sh api.SiteHTTPS
	c.decode(c.do("PATCH", "/api/sites/shop/https", map[string]any{"redirect": false}), 200, &sh)
	if sh.Redirect || len(sh.Domains) != 1 || sh.Domains[0].Source != "store" {
		t.Fatalf("site https %+v", sh)
	}
	c.expectErr(c.do("PATCH", "/api/sites/shop/https", map[string]any{}), 400, "invalid_input", "redirect")
	c.decode(c.do("GET", "/api/sites/shop/https", nil), 200, &sh)
	if sh.Redirect {
		t.Fatal("redirect should stay off")
	}
}
