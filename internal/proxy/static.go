package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// contentTypes avoids mime.TypeByExtension, which reads the Windows
// registry and can be wrong (.js as text/plain) on some machines.
var contentTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".htm": "text/html; charset=utf-8",
	".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8",
	".css": "text/css; charset=utf-8", ".json": "application/json", ".map": "application/json",
	".txt": "text/plain; charset=utf-8", ".xml": "application/xml", ".webmanifest": "application/manifest+json",
	".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif", ".ico": "image/x-icon",
	".woff": "font/woff", ".woff2": "font/woff2", ".ttf": "font/ttf", ".otf": "font/otf",
	".wasm": "application/wasm", ".pdf": "application/pdf", ".mp4": "video/mp4", ".webm": "video/webm",
	".mp3": "audio/mpeg", ".wav": "audio/wav",
}

var hashedRE = regexp.MustCompile(`[.\-_]([A-Za-z0-9_-]{8,})\.[A-Za-z0-9]+$`)

// immutable reports whether p looks like a content-hashed build asset.
func immutable(p string) bool {
	if strings.HasPrefix(p, "assets/") || strings.HasPrefix(p, "_next/static/") || strings.HasPrefix(p, "static/") {
		return !strings.HasSuffix(p, ".html")
	}
	m := hashedRE.FindStringSubmatch(path.Base(p))
	return m != nil && strings.ContainsAny(m[1], "0123456789") && !strings.HasSuffix(p, ".html")
}

var devices = map[string]bool{"con": true, "prn": true, "aux": true, "nul": true, "conin$": true, "conout$": true}

// cleanStaticPath turns a URL path into a slash path relative to the
// folder, or ok=false if it must not be served.
func cleanStaticPath(urlPath string) (rel string, ok bool) {
	if !strings.HasPrefix(urlPath, "/") || strings.ContainsAny(urlPath, "\\:\x00") {
		return "", false
	}
	rel = strings.TrimPrefix(path.Clean(urlPath), "/")
	if rel == "" {
		return "", true
	}
	if rel == "_redirects" || rel == "_headers" || strings.HasSuffix(rel, "/_redirects") || strings.HasSuffix(rel, "/_headers") {
		return "", false
	}
	for _, seg := range strings.Split(rel, "/") {
		low := strings.ToLower(seg)
		if seg == ".." || (strings.HasPrefix(seg, ".") && low != ".well-known") ||
			strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") || strings.ContainsAny(seg, "<>\"|?*") {
			return "", false
		}
		base, _, _ := strings.Cut(low, ".")
		if devices[base] || (len(base) == 4 && (strings.HasPrefix(base, "com") || strings.HasPrefix(base, "lpt")) && base[3] >= '0' && base[3] <= '9') {
			return "", false
		}
	}
	return rel, true
}

// redirectRule represents a redirect or rewrite parsed from a _redirects file.
type redirectRule struct {
	host   string // optional host constraint (e.g. "www.example.com")
	from   string // path pattern (e.g. "/discord", "/*")
	to     string // target URL or path
	status int    // HTTP status code (301, 302, 200, etc.)
	force  bool   // "200!" or "301!"
}

func parseRedirects(text string) []redirectRule {
	var rules []redirectRule
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		from := fields[0]
		to := fields[1]
		status := 301
		force := false
		if len(fields) >= 3 {
			s := fields[2]
			if strings.HasSuffix(s, "!") {
				force = true
				s = strings.TrimSuffix(s, "!")
			}
			if code, err := strconv.Atoi(s); err == nil {
				status = code
			}
		}

		host := ""
		if strings.HasPrefix(from, "http://") || strings.HasPrefix(from, "https://") {
			if u, err := url.Parse(from); err == nil {
				host = normaliseHost(u.Host)
				from = u.Path
			}
		} else if idx := strings.Index(from, "/"); idx > 0 && strings.Contains(from[:idx], ".") {
			host = normaliseHost(from[:idx])
			from = from[idx:]
		}
		if !strings.HasPrefix(from, "/") {
			from = "/" + from
		}

		rules = append(rules, redirectRule{
			host:   host,
			from:   from,
			to:     to,
			status: status,
			force:  force,
		})
	}
	return rules
}

func (r *redirectRule) match(reqHost, reqPath string) (dest string, matched bool) {
	if r.host != "" && r.host != reqHost {
		return "", false
	}

	cleanReq := path.Clean(reqPath)
	cleanFrom := path.Clean(r.from)

	// Exact match or trailing slash equivalent
	if cleanReq == cleanFrom || r.from == reqPath ||
		(strings.HasSuffix(r.from, "/") && cleanReq+"/" == r.from) ||
		(strings.HasSuffix(reqPath, "/") && cleanFrom+"/" == reqPath) {
		return r.to, true
	}

	// Splat wildcard match: e.g. "/*" or "/news/*"
	if strings.HasSuffix(r.from, "/*") {
		prefix := strings.TrimSuffix(r.from, "/*")
		if prefix == "" {
			// Matches everything
			splat := strings.TrimPrefix(reqPath, "/")
			dest := r.to
			if strings.Contains(dest, ":splat") {
				dest = strings.ReplaceAll(dest, ":splat", splat)
			} else if strings.HasSuffix(dest, "/") {
				dest = dest + splat
			} else if splat != "" {
				dest = dest + "/" + splat
			}
			return dest, true
		}
		if reqPath == prefix || strings.HasPrefix(reqPath, prefix+"/") {
			splat := strings.TrimPrefix(reqPath, prefix)
			splat = strings.TrimPrefix(splat, "/")
			dest := r.to
			if strings.Contains(dest, ":splat") {
				dest = strings.ReplaceAll(dest, ":splat", splat)
			} else if strings.HasSuffix(dest, "/") {
				dest = dest + splat
			} else if splat != "" {
				dest = dest + "/" + splat
			}
			return dest, true
		}
	}

	return "", false
}

// headerRule represents custom headers from a _headers file.
type headerRule struct {
	path    string
	headers http.Header
}

func parseHeaders(text string) []headerRule {
	var rules []headerRule
	lines := strings.Split(text, "\n")
	var current *headerRule

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			p := trimmed
			if !strings.HasPrefix(p, "/") {
				p = "/" + p
			}
			rules = append(rules, headerRule{
				path:    p,
				headers: make(http.Header),
			})
			current = &rules[len(rules)-1]
		} else if current != nil {
			k, v, ok := strings.Cut(trimmed, ":")
			if ok {
				current.headers.Add(strings.TrimSpace(k), strings.TrimSpace(v))
			}
		}
	}
	return rules
}

func matchHeaders(rules []headerRule, reqPath string) http.Header {
	out := make(http.Header)
	clean := path.Clean(reqPath)
	for _, r := range rules {
		matched := false
		if strings.HasSuffix(r.path, "/*") {
			prefix := strings.TrimSuffix(r.path, "/*")
			if prefix == "" || clean == prefix || strings.HasPrefix(clean, prefix+"/") {
				matched = true
			}
		} else if path.Clean(r.path) == clean {
			matched = true
		}
		if matched {
			for k, vs := range r.headers {
				for _, v := range vs {
					out.Set(k, v)
				}
			}
		}
	}
	return out
}

type staticCacheEntry struct {
	modTime   time.Time
	redirects []redirectRule
	headers   []headerRule
}

var (
	staticCacheMu sync.RWMutex
	staticCache   = map[string]*staticCacheEntry{}
)

func loadStaticRules(dir string) ([]redirectRule, []headerRule) {
	redirPath := filepath.Join(dir, "_redirects")
	hdrPath := filepath.Join(dir, "_headers")

	var mtime time.Time
	if fi, err := os.Stat(redirPath); err == nil {
		mtime = fi.ModTime()
	}
	if fi, err := os.Stat(hdrPath); err == nil && fi.ModTime().After(mtime) {
		mtime = fi.ModTime()
	}

	staticCacheMu.RLock()
	ent, ok := staticCache[dir]
	staticCacheMu.RUnlock()

	if ok && ent.modTime.Equal(mtime) {
		return ent.redirects, ent.headers
	}

	var redirs []redirectRule
	if b, err := os.ReadFile(redirPath); err == nil {
		redirs = parseRedirects(string(b))
	}
	var hdrs []headerRule
	if b, err := os.ReadFile(hdrPath); err == nil {
		hdrs = parseHeaders(string(b))
	}

	staticCacheMu.Lock()
	staticCache[dir] = &staticCacheEntry{
		modTime:   mtime,
		redirects: redirs,
		headers:   hdrs,
	}
	staticCacheMu.Unlock()

	return redirs, hdrs
}

func (p *Proxy) proxyTo(w http.ResponseWriter, r *http.Request, targetURL *url.URL) {
	rp := &httputil.ReverseProxy{
		Transport: p.tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.URL.Path = targetURL.Path
			pr.Out.URL.RawPath = targetURL.RawPath
			pr.Out.URL.RawQuery = targetURL.RawQuery
			pr.Out.Host = pr.In.Host
			setForwardedHeaders(pr)
		},
		ErrorLog: slog.NewLogLogger(p.log.Handler(), slog.LevelDebug),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			p.log.Warn("upstream request failed", "host", r.Host, "path", r.URL.Path, "err", err)
			plain(w, http.StatusBadGateway, "The upstream did not answer. Try again in a moment.")
		},
	}
	rp.ServeHTTP(w, r)
}

func (p *Proxy) applyRedirects(w http.ResponseWriter, r *http.Request, redirs []redirectRule) bool {
	rHost := normaliseHost(r.Host)
	for _, rule := range redirs {
		if dest, ok := rule.match(rHost, r.URL.Path); ok {
			if r.URL.RawQuery != "" {
				if strings.Contains(dest, "?") {
					dest += "&" + r.URL.RawQuery
				} else {
					dest += "?" + r.URL.RawQuery
				}
			}

			if rule.status == 200 {
				if strings.HasPrefix(dest, "http://") || strings.HasPrefix(dest, "https://") {
					targetURL, err := url.Parse(dest)
					if err != nil {
						plain(w, http.StatusBadGateway, "Invalid upstream address.")
						return true
					}
					p.proxyTo(w, r, targetURL)
					return true
				}
				// Internal path rewrite
				r.URL.Path = dest
				return false
			} else if rule.status >= 300 && rule.status < 400 {
				http.Redirect(w, r, dest, rule.status)
				return true
			}
		}
	}
	return false
}

func (p *Proxy) serveStatic(w http.ResponseWriter, r *http.Request, dir string) {
	redirs, hdrs := loadStaticRules(dir)
	if len(redirs) > 0 && p.applyRedirects(w, r, redirs) {
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		plain(w, http.StatusMethodNotAllowed, "Only GET and HEAD are allowed here.")
		return
	}
	rel, ok := cleanStaticPath(r.URL.Path)
	if !ok {
		plain(w, http.StatusNotFound, "Not found.")
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		plain(w, http.StatusServiceUnavailable, "This site's files are not available right now.")
		return
	}
	defer root.Close()

	customHeaders := matchHeaders(hdrs, r.URL.Path)

	name := rel
	if name == "" {
		name = "index.html"
	}
	if p.serveFile(w, r, root, name, customHeaders) {
		return
	}
	if rel == "" && p.serveFile(w, r, root, "index.htm", customHeaders) {
		return
	}
	// Directory? Serve its index.html (or index.htm).
	if fi, err := root.Stat(filepath.FromSlash(name)); err == nil && fi.IsDir() {
		if p.serveFile(w, r, root, path.Join(name, "index.html"), customHeaders) {
			return
		}
		if p.serveFile(w, r, root, path.Join(name, "index.htm"), customHeaders) {
			return
		}
	}
	// Clean URLs: if the path has no extension, try name + ".html" (or ".htm").
	if ext := path.Ext(rel); ext == "" {
		if p.serveFile(w, r, root, name+".html", customHeaders) {
			return
		}
		if p.serveFile(w, r, root, name+".htm", customHeaders) {
			return
		}
	}
	// SPA fallback: paths without a file extension (or .html) get the app.
	if ext := path.Ext(rel); ext == "" || ext == ".html" || ext == ".htm" {
		if p.serveFile(w, r, root, "index.html", customHeaders) {
			return
		}
		if p.serveFile(w, r, root, "index.htm", customHeaders) {
			return
		}
	}
	plain(w, http.StatusNotFound, "Not found.")
}

// serveFile serves name (slash path) if it is a regular file in root.
func (p *Proxy) serveFile(w http.ResponseWriter, r *http.Request, root *os.Root, name string, customHeaders http.Header) bool {
	f, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return false // missing, denied, or escaping the root: all "not here"
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	h := w.Header()
	for k, vs := range customHeaders {
		for _, v := range vs {
			h.Set(k, v)
		}
	}
	if ct, ok := contentTypes[strings.ToLower(path.Ext(name))]; ok {
		h.Set("Content-Type", ct)
	} else {
		h.Set("Content-Type", "application/octet-stream")
	}
	h.Set("X-Content-Type-Options", "nosniff")
	if h.Get("Cache-Control") == "" {
		if immutable(name) {
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			h.Set("Cache-Control", "no-cache")
		}
	}
	http.ServeContent(w, r, "", fi.ModTime(), f)
	return true
}
