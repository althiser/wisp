package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Upstream is one release process the proxy can send requests to.
type Upstream struct {
	addr     string
	url      *url.URL
	inflight atomic.Int64
	retired  atomic.Bool
	mu       sync.Mutex
	idle     chan struct{} // closed and replaced when inflight drops to 0 while retired
}

// NewUpstream returns an upstream for hostport (for example
// "127.0.0.1:4012").
func NewUpstream(hostport string) *Upstream {
	return &Upstream{addr: hostport, url: &url.URL{Scheme: "http", Host: hostport}, idle: make(chan struct{})}
}

// Addr is the upstream's host:port.
func (u *Upstream) Addr() string { return u.addr }

// InFlight is the number of requests (including open websockets) being
// proxied to u right now.
func (u *Upstream) InFlight() int64 { return u.inflight.Load() }

// Retired reports whether Drain has been called.
func (u *Upstream) Retired() bool { return u.retired.Load() }

// acquire counts a request; false means u was retired in the meantime and
// the caller must look up the target again. The increment happens before
// the retired check and Drain sets retired before reading the count, so a
// request is either counted by Drain or turned away.
func (u *Upstream) acquire() bool {
	u.inflight.Add(1)
	if u.retired.Load() {
		u.release()
		return false
	}
	return true
}

func (u *Upstream) release() {
	if u.inflight.Add(-1) == 0 && u.retired.Load() {
		u.mu.Lock()
		select {
		case <-u.idle:
		default:
			close(u.idle)
		}
		u.mu.Unlock()
	}
}

// Drain retires u (no request starts on it any more) and waits until it has
// no requests in flight or ctx ends. It returns the number still in flight
// (0 on a clean drain). Call it after the site's target no longer points at
// u. Safe to call more than once.
func (u *Upstream) Drain(ctx context.Context) int64 {
	u.retired.Store(true)
	for {
		if n := u.inflight.Load(); n <= 0 {
			return 0
		}
		u.mu.Lock()
		ch := u.idle
		u.mu.Unlock()
		select {
		case <-ch:
			// Re-check: a racing acquire may have bumped and dropped the count.
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return u.inflight.Load()
		}
	}
}

// Target is where a site's requests go: exactly one of Upstream and
// StaticDir is set.
type Target struct {
	Upstream  *Upstream
	StaticDir string
}

// NewUpstreamTarget returns a target for an upstream.
func NewUpstreamTarget(u *Upstream) *Target { return &Target{Upstream: u} }

// NewStaticTarget returns a target that serves dir.
func NewStaticTarget(dir string) *Target { return &Target{StaticDir: dir} }

// Redirect is a per-site redirect or reverse-proxy rule configured in the UI.
type Redirect struct {
	Host   string // optional normalized hostname ("" = any host of the site)
	From   string // path pattern ("/discord", "/*", etc.)
	To     string // target URL or path
	Status int    // 301, 302, 307, 308, or 200 (proxy/rewrite)
}

type siteEntry struct {
	name      string
	domains   []string
	redirects []redirectRule
	target    *Target
}

type table struct {
	sites map[string]*siteEntry
	hosts map[string]string // custom domain -> site
}

// Options configure a Proxy.
type Options struct {
	Logger *slog.Logger
	// ReadHeaderTimeout defaults to 10 s; IdleTimeout to 2 min.
	ReadHeaderTimeout time.Duration
	IdleTimeout       time.Duration
	// Transport overrides the upstream transport (tests).
	Transport http.RoundTripper
}

// Proxy routes requests by host. It is an http.Handler and can also run its
// own listener ([Proxy.Listen]).
type Proxy struct {
	log    *slog.Logger
	opts   Options
	tr     http.RoundTripper
	rp     *httputil.ReverseProxy
	routes atomic.Pointer[table]
	mu     sync.Mutex // serialises route writers
	ident  identity   // the identity check (identity.go)

	pre atomic.Pointer[PreHandler] // HTTPS on this server (tls.go)

	lmu  sync.Mutex
	srv  *http.Server
	ln   net.Listener
	done chan struct{}
}

type ctxKey struct{}

// New returns a Proxy with no sites.
func New(opts Options) *Proxy {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.ReadHeaderTimeout <= 0 {
		opts.ReadHeaderTimeout = 10 * time.Second
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = 2 * time.Minute
	}
	tr := opts.Transport
	if tr == nil {
		tr = &http.Transport{
			Proxy:                 nil, // upstreams are local: never use HTTP_PROXY
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns:          1024,
			MaxIdleConnsPerHost:   256,
			IdleConnTimeout:       90 * time.Second,
			ExpectContinueTimeout: time.Second,
			DisableCompression:    true,
		}
	}
	p := &Proxy{log: opts.Logger, opts: opts, tr: tr}
	p.routes.Store(&table{sites: map[string]*siteEntry{}, hosts: map[string]string{}})
	p.rp = &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			u := pr.In.Context().Value(ctxKey{}).(*Upstream)
			pr.SetURL(u.url)
			pr.Out.Host = pr.In.Host
			setForwardedHeaders(pr)
		},
		ErrorLog: slog.NewLogLogger(opts.Logger.Handler(), slog.LevelDebug),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return // the client went away
			}
			p.log.Warn("upstream request failed", "host", r.Host, "path", r.URL.Path, "err", err)
			plain(w, http.StatusBadGateway, "The site did not answer. Try again in a moment.")
		},
	}
	return p
}

// update applies fn to a copy of the routing table and publishes it.
func (p *Proxy) update(fn func(t *table)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	old := p.routes.Load()
	nt := &table{sites: make(map[string]*siteEntry, len(old.sites)), hosts: make(map[string]string, len(old.hosts))}
	for k, v := range old.sites {
		c := *v
		nt.sites[k] = &c
	}
	for k, v := range old.hosts {
		nt.hosts[k] = v
	}
	fn(nt)
	p.routes.Store(nt)
}

// SetSite registers site name (so <name>.localhost routes to it) with its
// custom domains, replacing previous domains. The target is kept.
func (p *Proxy) SetSite(name string, domains []string) {
	p.update(func(t *table) {
		e := t.sites[name]
		if e == nil {
			e = &siteEntry{name: name}
			t.sites[name] = e
		}
		for _, d := range e.domains {
			if t.hosts[d] == name {
				delete(t.hosts, d)
			}
		}
		e.domains = nil
		for _, d := range domains {
			d = normaliseHost(d)
			if d == "" || strings.HasSuffix(d, ".localhost") || d == "localhost" {
				continue
			}
			t.hosts[d] = name
			e.domains = append(e.domains, d)
		}
	})
}

// RemoveSite unregisters a site and its domains and returns its last
// target (nil if none).
func (p *Proxy) RemoveSite(name string) (prev *Target) {
	p.update(func(t *table) {
		e := t.sites[name]
		if e == nil {
			return
		}
		prev = e.target
		for _, d := range e.domains {
			if t.hosts[d] == name {
				delete(t.hosts, d)
			}
		}
		delete(t.sites, name)
	})
	return prev
}

// SetTarget atomically points site name at target (nil: not serving) and
// returns the previous target. The site is registered if it was not.
func (p *Proxy) SetTarget(name string, target *Target) (prev *Target) {
	p.update(func(t *table) {
		e := t.sites[name]
		if e == nil {
			e = &siteEntry{name: name}
			t.sites[name] = e
		}
		prev, e.target = e.target, target
	})
	return prev
}

// SetRedirects atomically replaces a site's redirect and proxy rules.
func (p *Proxy) SetRedirects(name string, rules []Redirect) {
	parsed := make([]redirectRule, 0, len(rules))
	for _, r := range rules {
		from := strings.TrimSpace(r.From)
		if from == "" {
			from = "/*"
		}
		if !strings.HasPrefix(from, "/") {
			from = "/" + from
		}
		status := r.Status
		if status == 0 {
			status = 302
		}
		parsed = append(parsed, redirectRule{
			host:   normaliseHost(r.Host),
			from:   from,
			to:     strings.TrimSpace(r.To),
			status: status,
		})
	}
	p.update(func(t *table) {
		e := t.sites[name]
		if e == nil {
			e = &siteEntry{name: name}
			t.sites[name] = e
		}
		e.redirects = parsed
	})
}

// Target returns a site's current target (nil if none or unknown).
func (p *Proxy) Target(name string) *Target {
	if e := p.routes.Load().sites[name]; e != nil {
		return e.target
	}
	return nil
}

// CloseIdleUpstreamConnections drops idle keep-alive connections (after a
// release is stopped).
func (p *Proxy) CloseIdleUpstreamConnections() {
	if c, ok := p.tr.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

func normaliseHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else if strings.HasPrefix(h, "[") {
		h = strings.Trim(h, "[]")
	}
	return strings.TrimSuffix(h, ".")
}

// Lookup returns the site a Host header routes to ("" if none).
func (p *Proxy) Lookup(host string) string {
	t := p.routes.Load()
	h := normaliseHost(host)
	if name, ok := strings.CutSuffix(h, ".localhost"); ok {
		if _, known := t.sites[name]; known {
			return name
		}
		return ""
	}
	return t.hosts[h]
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.ident.serve(w, r) {
		return
	}
	if p.preHandle(w, r) {
		return
	}
	name := p.Lookup(r.Host)
	if name == "" {
		plain(w, http.StatusNotFound, "No site is set up for this address.")
		return
	}
	for attempt := 0; attempt < 5; attempt++ {
		e := p.routes.Load().sites[name]
		if e == nil {
			plain(w, http.StatusNotFound, "No site is set up for this address.")
			return
		}
		if len(e.redirects) > 0 && p.applyRedirects(w, r, e.redirects) {
			return
		}
		t := e.target
		switch {
		case t == nil:
			w.Header().Set("Retry-After", "5")
			plain(w, http.StatusServiceUnavailable, "This site is not running right now.")
			return
		case t.StaticDir != "":
			p.serveStatic(w, r, t.StaticDir)
			return
		case t.Upstream != nil:
			u := t.Upstream
			if !u.acquire() {
				continue // swapped under us: look again
			}
			func() {
				defer u.release()
				p.rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
			}()
			return
		}
	}
	w.Header().Set("Retry-After", "1")
	plain(w, http.StatusServiceUnavailable, "This site is switching versions. Try again in a moment.")
}

func plain(w http.ResponseWriter, code int, msg string) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	io.WriteString(w, msg+"\n")
}

// ---- listener ----

// setForwardedHeaders sets X-Forwarded-For, X-Forwarded-Host, X-Forwarded-Proto,
// and X-Forwarded-Port on the outbound proxy request.
func setForwardedHeaders(pr *httputil.ProxyRequest) {
	pr.SetXForwarded()
	loopback := isLoopbackRemote(pr.In.RemoteAddr)
	// Traffic from a local tunnel (cloudflared on loopback) arrives over
	// plain HTTP carrying X-Forwarded-Proto: https from Cloudflare's edge.
	// Preserve it so upstream apps (OAuth callbacks, secure cookies) know
	// the visitor used HTTPS.
	if pr.In.TLS == nil && loopback &&
		strings.EqualFold(pr.In.Header.Get("X-Forwarded-Proto"), "https") {
		pr.Out.Header.Set("X-Forwarded-Proto", "https")
	}
	// Always set X-Forwarded-Port so upstreams (such as Next.js) don't fall
	// back to their own internal listening port when X-Forwarded-Proto is https.
	port := ""
	if loopback {
		port = strings.TrimSpace(pr.In.Header.Get("X-Forwarded-Port"))
	}
	if port == "" {
		if _, p, err := net.SplitHostPort(pr.In.Host); err == nil && p != "" {
			port = p
		} else if strings.EqualFold(pr.Out.Header.Get("X-Forwarded-Proto"), "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	pr.Out.Header.Set("X-Forwarded-Port", port)
}

// isLoopbackRemote reports whether remoteAddr (host:port) is a loopback IP.
func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Listen binds addr (for example ":80" or "127.0.0.1:0") and serves on it
// in the background. If the proxy already listens, the new listener is
// bound first and the old one is then shut down gracefully, so a port
// change never leaves a gap.
func (p *Proxy) Listen(addr string) error {
	ln, err := listen(addr)
	if err != nil {
		return fmt.Errorf("proxy: listen on %s: %w", addr, err)
	}
	p.Serve(ln)
	return nil
}

// Serve serves on ln in the background (replacing any current listener).
func (p *Proxy) Serve(ln net.Listener) {
	srv := &http.Server{
		Handler:           p,
		ReadHeaderTimeout: p.opts.ReadHeaderTimeout,
		IdleTimeout:       p.opts.IdleTimeout,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          slog.NewLogLogger(p.log.Handler(), slog.LevelDebug),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.log.Error("proxy listener stopped", "addr", ln.Addr().String(), "err", err)
		}
	}()
	p.lmu.Lock()
	oldSrv, oldDone := p.srv, p.done
	p.srv, p.ln, p.done = srv, ln, done
	p.lmu.Unlock()
	if oldSrv != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			oldSrv.Shutdown(ctx)
			<-oldDone
		}()
	}
	p.log.Info("proxy listening", "addr", ln.Addr().String())
}

// Addr returns the listening address, or nil.
func (p *Proxy) Addr() net.Addr {
	p.lmu.Lock()
	defer p.lmu.Unlock()
	if p.ln == nil {
		return nil
	}
	return p.ln.Addr()
}

// Close stops the listener, waiting for in-flight requests until ctx ends,
// then closes what is left.
func (p *Proxy) Close(ctx context.Context) error {
	p.lmu.Lock()
	srv, done := p.srv, p.done
	p.srv, p.ln, p.done = nil, nil, nil
	p.lmu.Unlock()
	if srv == nil {
		return nil
	}
	err := srv.Shutdown(ctx)
	if err != nil {
		srv.Close()
	}
	<-done
	p.CloseIdleUpstreamConnections()
	return err
}
