package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/api/apitest"
)

func TestFirstRunFlow(t *testing.T) {
	e := newEnv(t)
	c := e.client()

	r := c.do("GET", "/api/session", nil)
	var s sessionResp
	c.decode(r, 200, &s)
	if !s.SetupRequired || s.Authenticated || len(s.CSRFToken) != 43 {
		t.Fatalf("first session: %+v", s)
	}
	c.csrf = s.CSRFToken
	var csrfCookie *http.Cookie
	for _, ck := range r.Cookies() {
		if ck.Name == api.CSRFCookie {
			csrfCookie = ck
		}
	}
	if csrfCookie == nil || !csrfCookie.HttpOnly || csrfCookie.SameSite != http.SameSiteStrictMode || csrfCookie.Secure || csrfCookie.Path != "/" {
		t.Fatalf("csrf cookie: %+v", csrfCookie)
	}
	// The token is stable across calls.
	if again := c.session(); again.CSRFToken != s.CSRFToken {
		t.Fatal("csrf token changed between session calls")
	}

	c.expectErr(c.do("GET", "/api/sites", nil), 401, "unauthenticated")
	c.expectErr(c.do("POST", "/api/login", map[string]string{"password": "whatever123"}), 401, "unauthenticated")
	c.expectErr(c.do("POST", "/api/setup", map[string]string{"password": "short"}), 400, "invalid_input", "password")
	c.expectErr(c.do("POST", "/api/setup", map[string]any{"password": 5}), 400, "bad_request")

	r = c.do("POST", "/api/setup", map[string]string{"password": testPassword})
	c.decode(r, 200, &s)
	if s.SetupRequired || !s.Authenticated || s.CSRFToken != c.csrf {
		t.Fatalf("after setup: %+v", s)
	}
	var sess *http.Cookie
	for _, ck := range r.Cookies() {
		if ck.Name == api.SessionCookie {
			sess = ck
		}
	}
	if sess == nil || !sess.HttpOnly || sess.SameSite != http.SameSiteStrictMode || sess.Secure || len(sess.Value) != 43 {
		t.Fatalf("session cookie: %+v", sess)
	}
	c.mustStatus(c.do("GET", "/api/sites", nil), 200)

	// Setup only works once, even for a signed-in user or a new client.
	c.expectErr(c.do("POST", "/api/setup", map[string]string{"password": "another password"}), 409, "setup_done")
	c2 := e.client()
	c2.session()
	c2.expectErr(c2.do("POST", "/api/setup", map[string]string{"password": "another password"}), 409, "setup_done")
	if s := c2.session(); s.SetupRequired || s.Authenticated {
		t.Fatalf("second client session: %+v", s)
	}
}

func TestLoginLogout(t *testing.T) {
	e := newEnv(t)
	e.signedIn()
	c := e.client()
	c.session()
	c.expectErr(c.do("POST", "/api/login", map[string]string{"password": "wrong password"}), 401, "wrong_password")
	c.expectErr(c.do("POST", "/api/login", map[string]string{}), 400, "invalid_input", "password")
	c.mustStatus(c.do("POST", "/api/login", map[string]string{"password": testPassword}), 200)
	if s := c.session(); !s.Authenticated {
		t.Fatal("not authenticated after login")
	}
	r := c.mustStatus(c.do("POST", "/api/logout", nil), 204)
	if len(r.body) != 0 {
		t.Fatalf("204 with body %q", r.body)
	}
	c.expectErr(c.do("GET", "/api/sites", nil), 401, "unauthenticated")
	if s := c.session(); s.Authenticated {
		t.Fatal("still authenticated after logout")
	}
	c.expectErr(c.do("POST", "/api/logout", nil), 401, "unauthenticated")
}

func TestSessionExpiry(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	e.clock.Add(6 * 24 * time.Hour)
	c.mustStatus(c.do("GET", "/api/sites", nil), 200) // slides the idle window
	e.clock.Add(6 * 24 * time.Hour)
	c.mustStatus(c.do("GET", "/api/sites", nil), 200)
	e.clock.Add(7*24*time.Hour + time.Minute)
	c.expectErr(c.do("GET", "/api/sites", nil), 401, "unauthenticated")
	if s := c.session(); s.Authenticated || s.SetupRequired {
		t.Fatalf("expired session: %+v", s)
	}
}

func TestLoginRateLimit(t *testing.T) {
	e := newEnv(t)
	e.signedIn()
	c := e.client()
	c.session()
	for i := 0; i < 5; i++ {
		c.expectErr(c.do("POST", "/api/login", map[string]string{"password": "nope nope"}), 401, "wrong_password")
	}
	r := c.do("POST", "/api/login", map[string]string{"password": testPassword})
	c.expectErr(r, 429, "too_many_attempts")
	if ra := r.Header.Get("Retry-After"); ra == "" || ra == "0" {
		t.Fatalf("Retry-After = %q", ra)
	}
	e.clock.Add(5*time.Minute + time.Second)
	c.mustStatus(c.do("POST", "/api/login", map[string]string{"password": testPassword}), 200)
}

func TestChangePassword(t *testing.T) {
	e := newEnv(t)
	a := e.signedIn()
	b := e.signedIn()
	a.expectErr(a.do("POST", "/api/password", map[string]string{"current": "wrong one", "new": "brand new pass"}), 401, "wrong_password")
	a.expectErr(a.do("POST", "/api/password", map[string]string{"current": testPassword, "new": "tiny"}), 400, "invalid_input", "new")
	a.mustStatus(a.do("POST", "/api/password", map[string]string{"current": testPassword, "new": "brand new pass"}), 204)
	a.mustStatus(a.do("GET", "/api/sites", nil), 200)
	b.expectErr(b.do("GET", "/api/sites", nil), 401, "unauthenticated")
	c := e.client()
	c.session()
	c.expectErr(c.do("POST", "/api/login", map[string]string{"password": testPassword}), 401, "wrong_password")
	c.mustStatus(c.do("POST", "/api/login", map[string]string{"password": "brand new pass"}), 200)
}

func TestCSRF(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	body := map[string]any{}
	cases := map[string]func(*http.Request){
		"no header":         func(r *http.Request) { r.Header.Del("X-CSRF-Token") },
		"wrong header":      func(r *http.Request) { r.Header.Set("X-CSRF-Token", strings.Repeat("a", 43)) },
		"foreign origin":    func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") },
		"other port origin": func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:1") },
		"null origin":       func(r *http.Request) { r.Header.Set("Origin", "null") },
		"cross-site fetch":  func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"same-site fetch":   func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") },
	}
	for name, mod := range cases {
		t.Run(name, func(t *testing.T) {
			c.expectErr(c.req("POST", "/api/sites/shop/restart", body, mod), 403, "csrf_failed")
		})
	}
	// Setup and login need it too.
	n := e.client()
	n.session()
	n.expectErr(n.req("POST", "/api/login", map[string]string{"password": testPassword}, cases["no header"]), 403, "csrf_failed")
	// Same-origin fetch metadata and no Origin header are fine.
	c.mustStatus(c.req("POST", "/api/sites/shop/restart", body, func(r *http.Request) {
		r.Header.Del("Origin")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	}), 200)
	// GET needs no token.
	c.mustStatus(c.req("GET", "/api/sites", nil, cases["no header"]), 200)
}

func TestHostCheck(t *testing.T) {
	e := newEnv(t, func(o *api.Options, _ *apitest.Options) { o.AdminHosts = []string{"admin.home.arpa"} })
	c := e.signedIn()
	for _, host := range []string{"evil.example", "evil.example:7080", "shop.localhost", "127.0.0.1.nip.io", "10.0.0.5:7080"} {
		r := c.req("GET", "/api/sites", nil, func(r *http.Request) { c.withHost(r, host) })
		c.expectErr(r, http.StatusMisdirectedRequest, "bad_host")
		r = c.req("GET", "/", nil, func(r *http.Request) { c.withHost(r, host) })
		if r.StatusCode != http.StatusMisdirectedRequest {
			t.Fatalf("UI with host %q: %d", host, r.StatusCode)
		}
	}
	for _, host := range []string{"localhost:7080", "LOCALHOST", "127.0.0.1:7080", "127.0.0.2", "[::1]:7080", "admin.home.arpa:7080"} {
		r := c.req("GET", "/api/sites", nil, func(r *http.Request) { c.withHost(r, host) })
		c.mustStatus(r, 200)
	}

	lan := newEnv(t, func(o *api.Options, _ *apitest.Options) { o.AllowLAN = true })
	lc := lan.signedIn()
	lc.mustStatus(lc.req("GET", "/api/sites", nil, func(r *http.Request) { lc.withHost(r, "192.168.1.20:7080") }), 200)
	// Origin must still match Host on unsafe requests.
	lc.expectErr(lc.req("POST", "/api/sites/shop/restart", map[string]any{}, func(r *http.Request) {
		lc.withHost(r, "192.168.1.20:7080")
		r.Header.Set("Origin", "http://evil.example")
	}), 403, "csrf_failed")
	lc.mustStatus(lc.req("POST", "/api/sites/shop/restart", map[string]any{}, func(r *http.Request) {
		lc.withHost(r, "192.168.1.20:7080")
		r.Header.Set("Origin", "http://192.168.1.20:7080")
	}), 200)
}

// withHost overrides the Host header. The client's cookie jar follows the
// Host header, so the test server's cookies are attached by hand.
func (c *client) withHost(r *http.Request, host string) {
	r.Host = host
	for _, ck := range c.hc.Jar.Cookies(r.URL) {
		r.AddCookie(ck)
	}
}

func TestSecurityHeaders(t *testing.T) {
	e := newEnv(t)
	c := e.signedIn()
	for _, path := range []string{"/api/sites", "/api/nope", "/", "/sites/shop"} {
		r := c.do("GET", path, nil)
		h := r.Header
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "DENY" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("%s: missing hardening headers: %v", path, h)
		}
		csp := h.Get("Content-Security-Policy")
		if !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "unsafe-eval") {
			t.Fatalf("%s: CSP %q", path, csp)
		}
		if strings.HasPrefix(path, "/api") {
			if h.Get("Cache-Control") != "no-store" || !strings.HasPrefix(csp, "default-src 'none'") {
				t.Fatalf("%s: cache %q csp %q", path, h.Get("Cache-Control"), csp)
			}
		} else if !strings.HasPrefix(csp, "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:") {
			t.Fatalf("%s: UI CSP %q", path, csp)
		}
		if h.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%s: CORS header sent", path)
		}
	}
}
