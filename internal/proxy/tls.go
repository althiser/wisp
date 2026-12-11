package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"
)

// HTTPS on this server (SPEC section 17): a second listener serving the
// same routing handler over TLS, with certificates chosen per name by the
// caller's GetCertificate.

// PreHandler runs before routing on every request (HTTP and HTTPS). It
// returns true when it has answered the request (an ACME HTTP-01 challenge,
// a redirect to HTTPS); the proxy then does nothing more.
type PreHandler func(w http.ResponseWriter, r *http.Request) bool

// SetPreHandler installs h (nil removes it).
func (p *Proxy) SetPreHandler(h PreHandler) {
	if h == nil {
		p.pre.Store(nil)
		return
	}
	p.pre.Store(&h)
}

func (p *Proxy) preHandle(w http.ResponseWriter, r *http.Request) bool {
	h := p.pre.Load()
	return h != nil && (*h)(w, r)
}

// ALPNACME is the TLS-ALPN-01 challenge protocol (RFC 8737).
const ALPNACME = "acme-tls/1"

// TLSConfig is the HTTPS listener's configuration: TLS 1.2 minimum, Go's
// default cipher suites, HTTP/2 and HTTP/1.1, and the ACME TLS-ALPN-01
// protocol so a CA's challenge reaches get. get chooses the certificate per
// name; returning an error fails the handshake (there is no default
// certificate).
func TLSConfig(get func(*tls.ClientHelloInfo) (*tls.Certificate, error)) *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		NextProtos:     []string{"h2", "http/1.1", ALPNACME},
		GetCertificate: get,
	}
}

// TLSServer is the HTTPS listener. Create it with [Proxy.NewTLSServer].
type TLSServer struct {
	p *Proxy

	mu   sync.Mutex
	srv  *http.Server
	ln   net.Listener
	done chan struct{}
}

// NewTLSServer returns an HTTPS listener for p's routing (not listening).
func (p *Proxy) NewTLSServer() *TLSServer { return &TLSServer{p: p} }

// Listen binds addr with the same checks as the sites port ([CheckPort]: a
// port another program shares at an overlapping address counts as taken)
// and serves HTTPS on it with cfg. A listener already running is replaced
// once the new one is bound (its requests finish in the background).
func (s *TLSServer) Listen(addr string, cfg *tls.Config) error {
	if cfg == nil || cfg.GetCertificate == nil {
		return errors.New("proxy: TLS listener needs GetCertificate")
	}
	ln, err := listen(addr)
	if err != nil {
		return fmt.Errorf("proxy: listen on %s: %w", addr, err)
	}
	s.serve(ln, cfg)
	return nil
}

// Serve serves HTTPS on ln with cfg (tests), replacing any listener.
func (s *TLSServer) Serve(ln net.Listener, cfg *tls.Config) { s.serve(ln, cfg) }

func (s *TLSServer) serve(ln net.Listener, cfg *tls.Config) {
	p := s.p
	srv := &http.Server{
		Handler:           p,
		TLSConfig:         cfg,
		ReadHeaderTimeout: p.opts.ReadHeaderTimeout,
		IdleTimeout:       p.opts.IdleTimeout,
		MaxHeaderBytes:    1 << 20,
		// Handshake failures (a name with no certificate, scanners) are
		// common and not worth more than debug.
		ErrorLog: slog.NewLogLogger(p.log.Handler(), slog.LevelDebug),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.log.Error("HTTPS listener stopped", "addr", ln.Addr().String(), "err", err)
		}
	}()
	s.mu.Lock()
	oldSrv, oldDone := s.srv, s.done
	s.srv, s.ln, s.done = srv, ln, done
	s.mu.Unlock()
	if oldSrv != nil {
		go shutdown(oldSrv, oldDone, 30*time.Second)
	}
	p.log.Info("HTTPS listening", "addr", ln.Addr().String())
}

func shutdown(srv *http.Server, done chan struct{}, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	err := srv.Shutdown(ctx)
	if err != nil {
		srv.Close()
	}
	<-done
	return err
}

// Addr is the listening address, or nil.
func (s *TLSServer) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return nil
	}
	return s.ln.Addr()
}

// Close stops listening, letting requests in flight finish until ctx ends.
func (s *TLSServer) Close(ctx context.Context) error {
	s.mu.Lock()
	srv, done := s.srv, s.done
	s.srv, s.ln, s.done = nil, nil, nil
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	err := srv.Shutdown(ctx)
	if err != nil {
		srv.Close()
	}
	<-done
	return err
}
