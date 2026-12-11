package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"nextserver/internal/auth"
	"nextserver/internal/webui"
)

// Cookie and header names (docs/api.md 1, "Session and CSRF").
const (
	SessionCookie = "ns_session"
	CSRFCookie    = "ns_csrf"
	CSRFHeader    = "X-CSRF-Token"
)

// Content-Security-Policy values. The UI policy is the contract's, plus
// object-src, base-uri and form-action lock-downs the bundle does not need.
const (
	uiCSP  = "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"
	apiCSP = "default-src 'none'; frame-ancestors 'none'"
)

// Options configure the admin handler.
type Options struct {
	// Version is sent in the "hello" event.
	Version string
	// AllowLAN accepts any Host header (the admin listener is exposed on
	// the network). Without it only loopback hosts and AdminHosts pass.
	AllowLAN bool
	// AdminHosts are extra host names (without port) accepted in the Host
	// header, for example the configured admin host name.
	AdminHosts []string
	// UI serves everything outside /api. Nil means the embedded UI
	// (webui.Handler()).
	UI http.Handler
	// Health, if set, serves GET /api/health without a session.
	Health http.Handler
	// MaxBodyBytes limits request bodies. Default 1 MiB.
	MaxBodyBytes int64
	// Heartbeat is the SSE ping interval. Default 15 s.
	Heartbeat time.Duration
	// SessionCheck is how often open streams re-check their session.
	// Default 5 s.
	SessionCheck time.Duration
	// WriteTimeout bounds each SSE write, so a client that stops reading
	// is disconnected. Default 10 s.
	WriteTimeout time.Duration
	// Now is the clock (tests). Default time.Now.
	Now func() time.Time
}

// Server is the admin listener's handler: the JSON API under /api, server-
// sent event streams, and the UI everywhere else. Create it with [New]
// and call [Server.Close] when the listener shuts down.
type Server struct {
	backend Backend
	auth    *auth.Service
	log     *slog.Logger
	opts    Options
	mux     *http.ServeMux
	hosts   map[string]bool

	done          chan struct{}
	streamMu      sync.Mutex
	streamsClosed bool
	streams       sync.WaitGroup
}

// New returns the admin handler. It never starts goroutines of its own;
// streams run on request goroutines.
func New(b Backend, a *auth.Service, log *slog.Logger, opts Options) *Server {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if opts.UI == nil {
		opts.UI = webui.Handler()
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 1 << 20
	}
	if opts.Heartbeat <= 0 {
		opts.Heartbeat = 15 * time.Second
	}
	if opts.SessionCheck <= 0 {
		opts.SessionCheck = 5 * time.Second
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = 10 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{
		backend: b,
		auth:    a,
		log:     log,
		opts:    opts,
		mux:     http.NewServeMux(),
		hosts:   map[string]bool{"localhost": true},
		done:    make(chan struct{}),
	}
	for _, h := range opts.AdminHosts {
		if h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), ".")); h != "" {
			s.hosts[h] = true
		}
	}
	s.routes()
	return s
}

// Close ends every open event stream and makes new ones fail with 503. It
// returns once all streams have finished. Register it with
// http.Server.RegisterOnShutdown, or call it before Shutdown: Shutdown
// alone would wait for streams that never go idle.
func (s *Server) Close() {
	s.streamMu.Lock()
	if !s.streamsClosed {
		s.streamsClosed = true
		close(s.done)
	}
	s.streamMu.Unlock()
	s.streams.Wait()
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")

	isAPI := r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/")
	if isAPI {
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", apiCSP)
	} else {
		h.Set("Content-Security-Policy", uiCSP)
	}

	if !s.hostAllowed(r.Host) {
		s.log.Warn("rejected request with foreign Host header", "host", truncate(r.Host, 100), "remote", r.RemoteAddr)
		if isAPI {
			writeError(w, errBadHost)
		} else {
			http.Error(w, "This address can't be used to reach NextServer.", http.StatusMisdirectedRequest)
		}
		return
	}
	if !isAPI {
		s.opts.UI.ServeHTTP(w, r)
		return
	}

	if _, pattern := s.mux.Handler(r); pattern == "" {
		// Unknown route or wrong method: find out which, answer in the
		// error envelope.
		probe := &probeWriter{header: http.Header{}}
		s.mux.ServeHTTP(probe, r)
		if probe.status == http.StatusMethodNotAllowed {
			if allow := probe.header.Get("Allow"); allow != "" {
				h.Set("Allow", allow)
			}
			writeError(w, errMethod)
			return
		}
		writeError(w, errRouteNotFound)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// hostAllowed is the DNS-rebinding defence: a browser tricked into sending
// requests for attacker.example to 127.0.0.1 still sends Host:
// attacker.example, which fails here.
func (s *Server) hostAllowed(hostport string) bool {
	if s.opts.AllowLAN {
		return hostport != ""
	}
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "" {
		return false
	}
	if s.hosts[host] {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// probeWriter captures what ServeMux's built-in 404/405 handlers write.
type probeWriter struct {
	header http.Header
	status int
}

func (p *probeWriter) Header() http.Header { return p.header }
func (p *probeWriter) WriteHeader(code int) {
	if p.status == 0 {
		p.status = code
	}
}
func (p *probeWriter) Write(b []byte) (int, error) { p.WriteHeader(http.StatusOK); return len(b), nil }

// ---- routing helpers -------------------------------------------------------

type access int

const (
	requireSession access = iota
	public
)

type handlerFunc func(w http.ResponseWriter, r *http.Request) error

// handle registers pattern. Unsafe methods always need a CSRF token;
// everything but public routes needs a session.
func (s *Server) handle(pattern string, acc access, fn handlerFunc) {
	method, _, _ := strings.Cut(pattern, " ")
	unsafe := method != http.MethodGet && method != http.MethodHead
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		start := s.opts.Now()
		sw := &statusWriter{ResponseWriter: w}
		var err error
		switch {
		case unsafe && !s.csrfOK(r):
			err = errCSRF
		case acc == requireSession && !s.authenticated(r):
			err = errUnauthenticated
		default:
			err = fn(sw, r)
		}
		if err != nil {
			s.writeErr(sw, r, err)
		}
		s.log.Debug("api request", "method", r.Method, "path", r.URL.Path, "status", sw.code(), "ms", s.opts.Now().Sub(start).Milliseconds())
	})
}

// statusWriter records the status for the request log. It passes Flush and
// Unwrap through so http.ResponseController still reaches the connection.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) code() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *statusWriter) wroteHeader() bool { return w.status != 0 }

// writeErr writes err as the error envelope; non-API errors are logged and
// replaced by a generic 500.
func (s *Server) writeErr(w *statusWriter, r *http.Request, err error) {
	if w.wroteHeader() {
		// Mid-stream failure (downloads): nothing more can be said.
		s.log.Warn("api response failed after it started", "method", r.Method, "path", r.URL.Path, "err", err)
		return
	}
	e, ok := asError(err)
	if !ok {
		if r.Context().Err() != nil {
			// Client went away; nobody reads the answer.
			return
		}
		s.log.Error("api request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		e = errInternal
	}
	writeError(w, e)
}

type errorBody struct {
	Error errorPayload `json:"error"`
}

type errorPayload struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Fields  map[string]string `json:"fields"`
}

func writeError(w http.ResponseWriter, e *Error) {
	writeJSON(w, e.Status, errorBody{errorPayload{Code: e.Code, Message: e.Message, Fields: e.Fields}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		b, _ = json.Marshal(errorBody{errorPayload{Code: CodeInternal, Message: errInternal.Message}})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	w.Write(b)
	w.Write([]byte("\n"))
}

// ---- session and CSRF ------------------------------------------------------

func cookieValue(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

func (s *Server) authenticated(r *http.Request) bool {
	tok := cookieValue(r, SessionCookie)
	return tok != "" && s.auth.Authenticate(r.Context(), tok)
}

// csrfOK implements the double-submit check, plus Origin and Fetch
// Metadata checks.
func (s *Server) csrfOK(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "cross-site", "same-site":
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if !strings.EqualFold(origin, scheme+"://"+r.Host) {
			return false
		}
	}
	cookie := cookieValue(r, CSRFCookie)
	header := r.Header.Get(CSRFHeader)
	if len(cookie) < 32 || header == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cookie), []byte(header)) == 1
}

func newToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func validCSRFToken(v string) bool {
	if len(v) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(v)
	return err == nil
}

func setCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
}

// clientKey identifies a client for login throttling: the remote IP.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return "loopback"
	}
	return host
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
