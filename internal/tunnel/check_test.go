package tunnel

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/proxy"
)

// checkWorld is a fake resolver and a TLS server standing in for
// Cloudflare's edge; edge decides what "Cloudflare" answers.
type checkWorld struct {
	c    *HTTPSChecker
	mu   sync.Mutex
	edge http.Handler
}

func newCheckWorld(t *testing.T, id Identity) *checkWorld {
	t.Helper()
	cw := &checkWorld{}
	doh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-json")
		if r.URL.Query().Get("type") != "A" {
			io.WriteString(w, `{"Status":0,"Answer":[]}`)
			return
		}
		io.WriteString(w, `{"Status":0,"Answer":[{"type":5,"data":"x.cdn.cloudflare.net."},{"type":1,"data":"127.0.0.1"}]}`)
	}))
	t.Cleanup(doh.Close)
	edge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw.mu.Lock()
		h := cw.edge
		cw.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(edge.Close)
	pool := x509.NewCertPool()
	pool.AddCert(edge.Certificate())
	addr := edge.Listener.Addr().String()
	cw.c = &HTTPSChecker{DoH: doh.URL, Timeout: 5 * time.Second, Identity: id, TLS: &tls.Config{RootCAs: pool},
		Dial: func(ctx context.Context, network, ip string) (net.Conn, error) {
			if ip != "127.0.0.1" {
				return nil, errors.New("dialled " + ip)
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}}
	return cw
}

func (cw *checkWorld) serve(h http.Handler) {
	cw.mu.Lock()
	cw.edge = h
	cw.mu.Unlock()
}

func cfPage(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "cloudflare")
		w.Header().Set("Cf-Ray", "8a1b2c3d4e5f6789-AMS")
		w.WriteHeader(status)
		io.WriteString(w, "<html><title>Cloudflare</title>error code: "+code+"</html>")
	}
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var ce *CheckError
	if !errors.As(err, &ce) || ce.Code != code {
		t.Fatalf("got %v, want %s", err, code)
	}
	if p := checkProblem(err); p.Code != code || p.Message == "" {
		t.Fatalf("problem %+v", p)
	}
}

func TestCheckerIdentity(t *testing.T) {
	p := proxy.New(proxy.Options{})
	cw := newCheckWorld(t, p)
	ctx := context.Background()
	// httptest's certificate is for example.com.
	const host = "example.com"

	// NextServer's proxy answers: passes.
	cw.serve(p)
	if err := cw.c.Check(ctx, host); err != nil {
		t.Fatalf("NextServer answered: %v", err)
	}
	// A site that answers 200 to everything: not NextServer.
	cw.serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello from another app") }))
	wantCode(t, cw.c.Check(ctx, host), ProblemNotNextServer)
	// Another NextServer (its own key): not this one.
	cw.serve(proxy.New(proxy.Options{}))
	wantCode(t, cw.c.Check(ctx, host), ProblemNotNextServer)
	// An answer that echoes the token is not the HMAC.
	cw.serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, strings.TrimPrefix(r.URL.Path, CheckPath))
	}))
	wantCode(t, cw.c.Check(ctx, host), ProblemNotNextServer)
	// Cloudflare: tunnel not connected.
	cw.serve(cfPage(530, "1033"))
	wantCode(t, cw.c.Check(ctx, host), ProblemTunnelDown)
	// Cloudflare: the origin behind another tunnel is down.
	cw.serve(cfPage(502, "502"))
	err := cw.c.Check(ctx, host)
	wantCode(t, err, ProblemOtherServer)
	var ce *CheckError
	errors.As(err, &ce)
	if !strings.Contains(ce.Details, "HTTP 502") || !strings.Contains(ce.Details, "8a1b2c3d4e5f6789-AMS") {
		t.Fatalf("details %q", ce.Details)
	}
	// Cloudflare error 1033 on another status, and a Cloudflare 1xxx page.
	cw.serve(cfPage(404, "1033"))
	wantCode(t, cw.c.Check(ctx, host), ProblemOtherServer)
	cw.serve(cfPage(403, "1016"))
	wantCode(t, cw.c.Check(ctx, host), ProblemOtherServer)

	// No answer at all: a plain error (not a CheckError).
	cw.c.Dial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("refused") }
	err = cw.c.Check(ctx, host)
	var ce2 *CheckError
	if err == nil || errors.As(err, &ce2) {
		t.Fatalf("no answer: %v", err)
	}
	if p := checkProblem(err); p.Code != ProblemUnreachable {
		t.Fatalf("problem %+v", p)
	}
}

func TestCheckerWithoutIdentity(t *testing.T) {
	cw := newCheckWorld(t, nil)
	ctx := context.Background()
	cw.serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.WriteHeader(404)
	}))
	if err := cw.c.Check(ctx, "example.com"); err != nil {
		t.Fatal(err)
	}
	cw.serve(cfPage(530, "1033"))
	wantCode(t, cw.c.Check(ctx, "example.com"), ProblemTunnelDown)
	cw.serve(cfPage(502, "502"))
	wantCode(t, cw.c.Check(ctx, "example.com"), ProblemOtherServer)
}

func TestDeepSubdomainAndTLSErrors(t *testing.T) {
	cases := []struct {
		host, zone string
		want       bool
	}{
		{"logician.dev", "logician.dev", false},
		{"dax.logician.dev", "logician.dev", false},
		{"western.dax.logician.dev", "logician.dev", true},
		{"a.b.c.logician.dev", "logician.dev", true},
		{"western.dax.logician.dev", "dax.logician.dev", false},
		{"western.dax.logician.dev", "", false},
	}
	for _, tc := range cases {
		if got := isDeepSubdomain(tc.host, tc.zone); got != tc.want {
			t.Errorf("isDeepSubdomain(%q, %q) = %v, want %v", tc.host, tc.zone, got, tc.want)
		}
	}

	// Real TLS mismatch through HTTPSChecker (httptest cert is for example.com,
	// not western.dax.logician.dev).
	cw := newCheckWorld(t, nil)
	cw.serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	err := cw.c.Check(context.Background(), "western.dax.logician.dev")
	if !isTLSError(err) {
		t.Fatalf("expected TLS error for mismatched cert, got: %v", err)
	}
	p := checkProblemFor(err, "western.dax.logician.dev", "logician.dev")
	if p.Code != ProblemDeepSubdomain {
		t.Fatalf("deep subdomain problem = %+v, want %s", p, ProblemDeepSubdomain)
	}
	if !strings.Contains(p.Message, "western-dax.logician.dev") || !strings.Contains(p.Message, "Advanced Certificate Manager") {
		t.Fatalf("unexpected deep subdomain message: %q", p.Message)
	}

	// TLS alert (e.g. Cloudflare handshake_failure when no Universal SSL cert
	// covers a multi-level subdomain).
	alertErr := &net.OpError{Op: "remote error", Err: tls.AlertError(40)}
	if !isTLSError(alertErr) {
		t.Fatalf("expected tls.AlertError to be recognized as TLS error")
	}
	p = checkProblemFor(alertErr, "western.dax.logician.dev", "logician.dev")
	if p.Code != ProblemDeepSubdomain {
		t.Fatalf("alert on deep subdomain = %+v, want %s", p, ProblemDeepSubdomain)
	}
	// Same TLS alert on a single-level subdomain -> ProblemTLS, not deep_subdomain.
	p = checkProblemFor(alertErr, "dax.logician.dev", "logician.dev")
	if p.Code != ProblemTLS {
		t.Fatalf("alert on single-level subdomain = %+v, want %s", p, ProblemTLS)
	}
}
