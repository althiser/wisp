package https

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// acmeChallengePath is where HTTP-01 challenges are fetched.
const acmeChallengePath = "/.well-known/acme-challenge/"

// preHandle runs before the proxy routes a request: it answers ACME
// HTTP-01 challenges, and redirects plain HTTP to HTTPS (308) for a site
// domain with a certificate whose site has "Redirect HTTP to HTTPS" on.
// Requests from this PC (the Cloudflare tunnel, a local browser) and
// challenge paths are never redirected.
func (m *Manager) preHandle(w http.ResponseWriter, r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, acmeChallengePath) {
		if a := m.acme.Load(); a != nil && a.issuer.HandleHTTPChallenge(w, r) {
			return true
		}
		return false
	}
	if r.TLS != nil || !m.live.Load() || loopback(r.RemoteAddr) {
		return false
	}
	host := normHost(r.Host)
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = normHost(h)
	}
	e := (*m.entries.Load())[host]
	if e == nil || !e.redirect || !e.serving(m) {
		return false
	}
	target := "https://" + host
	if port := int(m.livePort.Load()); port != 443 && port != 0 {
		target += ":" + strconv.Itoa(port)
	}
	target += r.URL.RequestURI()
	w.Header().Set("Location", target)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusPermanentRedirect)
	return true
}

func loopback(remote string) bool {
	h, _, err := net.SplitHostPort(remote)
	if err != nil {
		h = remote
	}
	ip := net.ParseIP(strings.Trim(h, "[]"))
	return ip != nil && ip.IsLoopback()
}
