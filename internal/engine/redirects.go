//go:build windows

package engine

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"nextserver/internal/proxy"
	"nextserver/internal/store"
)

func toProxyRedirects(rs []store.SiteRedirect) []proxy.Redirect {
	out := make([]proxy.Redirect, 0, len(rs))
	for _, r := range rs {
		out = append(out, proxy.Redirect{
			Host:   r.Host,
			From:   r.From,
			To:     r.To,
			Status: r.Status,
		})
	}
	return out
}

// SetSiteRedirects replaces a site's redirect and reverse-proxy rules and
// applies them to the running proxy immediately without a redeploy.
func (e *Engine) SetSiteRedirects(ctx context.Context, name string, rules []SiteRedirect) (Site, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, err
	}
	if len(rules) > 100 {
		return Site{}, fieldErr(CodeInvalidInput, "redirects", "A site can have at most 100 redirect rules.")
	}
	in := make([]store.SiteRedirect, 0, len(rules))
	for _, r := range rules {
		nr, err := store.NormaliseRedirect(store.SiteRedirect{
			Host:   r.Host,
			From:   r.From,
			To:     r.To,
			Status: r.Status,
		})
		if err != nil {
			return Site{}, fieldErr(CodeInvalidInput, "redirects", err.Error())
		}
		in = append(in, nr)
	}
	saved, err := e.st.ReplaceSiteRedirects(ctx, s.ID, in)
	if err != nil {
		return Site{}, err
	}
	e.proxy.SetRedirects(s.Name, toProxyRedirects(saved))
	e.notify.siteChanged(s.Name, e.publishSite)
	return e.siteView(ctx, s)
}

var (
	proxyPortOnlyRE  = regexp.MustCompile(`^:?(\d{2,5})(/.*)?$`)
	proxyLocalAddrRE = regexp.MustCompile(`^(?:https?://)?(?:localhost|127\.0\.0\.1|\[::1\]):(\d{2,5})(/.*)?$`)
)

// parseLocalProxySource checks whether path is a local port or localhost
// URL (such as "5173", ":5173", "127.0.0.1:5173", "localhost:5173", or
// "http://127.0.0.1:5173"). If so, it returns the normalised upstream URL.
func parseLocalProxySource(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "proxy:")
	s = strings.TrimSpace(s)
	if m := proxyPortOnlyRE.FindStringSubmatch(s); m != nil {
		return "http://127.0.0.1:" + m[1] + m[2]
	}
	if m := proxyLocalAddrRE.FindStringSubmatch(strings.ToLower(s)); m != nil {
		return "http://127.0.0.1:" + m[1] + m[2]
	}
	return ""
}

// ensureManagedProxyDir prepares a tiny internal static directory so a pure
// proxy/redirect site requires no user folder on disk.
func (e *Engine) ensureManagedProxyDir() (string, error) {
	dir := filepath.Join(e.layout.SitesDir(), ".managed-proxy")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	idx := filepath.Join(dir, "index.html")
	if _, err := os.Stat(idx); err != nil {
		_ = os.WriteFile(idx, []byte("<!doctype html><title>NextServer Proxy</title>\n"), 0o644)
	}
	return dir, nil
}
