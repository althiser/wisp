//go:build windows

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/auth"
	"nextserver/internal/backup"
	"nextserver/internal/docker"
	"nextserver/internal/engine"
	"nextserver/internal/github"
	"nextserver/internal/https"
	"nextserver/internal/logs"
	"nextserver/internal/paths"
	"nextserver/internal/pgbrowser"
	"nextserver/internal/postgres"
	"nextserver/internal/proc"
	"nextserver/internal/secrets"
	"nextserver/internal/shim"
	"nextserver/internal/store"
	"nextserver/internal/tools"
	"nextserver/internal/tunnel"
	"nextserver/internal/updater"
)

// Defaults.
const (
	DefaultAdminHost = "127.0.0.1"
	DefaultAdminPort = 7080
	// SettingAdminPort is the saved admin port (PATCH /api/settings).
	SettingAdminPort = "admin.port"
	// EngineCloseTimeout bounds the graceful stop of every site at shutdown.
	EngineCloseTimeout = 60 * time.Second
	// PostgresStartWait bounds how long sites wait at start for the database
	// server to be ready.
	PostgresStartWait = 60 * time.Second
)

// Config configures the application. Only Root is required.
type Config struct {
	// Root is the NextServer folder (absolute; see paths.ResolveRoot).
	Root string
	// AdminAddr is the admin listener "host:port". Empty means 127.0.0.1
	// on the saved admin port (default 7080). A non-loopback host needs
	// AllowLAN.
	AdminAddr string
	// AllowLAN allows a non-loopback admin address and accepts any Host
	// header on the admin listener.
	AllowLAN bool
	// ProxyPort, when not 0, is the proxy port for this run, overriding the
	// saved setting (which is not changed). 0 means the saved setting, else
	// 80.
	ProxyPort int
	// ProxyHost is the proxy's bind host; empty means all interfaces.
	ProxyHost string
	// Runner runs site code; nil means proc.NewDirect (console mode).
	Runner proc.Runner
	// NewRuntime, if set, builds how site code runs once the service log
	// is open (it is given the application's logger) and wins over Runner:
	// helper processes (HelperRuntime) or, in service mode, one service per
	// site. Its Close runs after the engine has stopped every site.
	NewRuntime func(log *slog.Logger, layout paths.Layout) (Runtime, error)
	// LogTo, if set, receives a copy of the service log (console mode:
	// os.Stderr). The service log file is always written.
	LogTo io.Writer
	// LogLevel is the minimum level logged (default info).
	LogLevel slog.Level
	// Version is reported by the API and the health endpoint.
	Version string
	// ReleaseRepo is the GitHub "owner/repo" used to check for updates.
	ReleaseRepo string
	// Mode is "console" or "service" (health endpoint and log); default
	// "console".
	Mode string
	// Ready, if set, is called once both listeners serve.
	Ready func(Info)
	// AdminMoved, if set, is called after the admin listener moved to
	// another port (a settings change), with the new address.
	AdminMoved func(Info)
}

// Runtime is how site code runs (Config.NewRuntime).
type Runtime struct {
	// Runner runs every site process. Required.
	Runner proc.Runner
	// Isolation is the runner's per-site side; nil when sites run as this
	// process's own account with nothing to clean up per site.
	Isolation engine.SiteIsolation
	// Close, if set, runs once after the engine has stopped (or failed to
	// start).
	Close func() error
	// Background, if set, runs in its own goroutine once the sites have
	// started, with the open store. Its context ends at shutdown, and the
	// store is closed only after it returned.
	Background func(ctx context.Context, st *store.Store)
	// Postgres, if set, is how the managed PostgreSQL server runs (service
	// mode: its own worker service and account). nil: as this process's own
	// account, through proc.Direct.
	Postgres *postgres.Host
	// PostgresFor, if set, returns how the server of another PostgreSQL
	// major version runs (service mode: NextServer-postgres-<major>). nil:
	// like Postgres.
	PostgresFor func(major int) (postgres.Host, error)
	// Tunnel, if set, is how the Cloudflare Tunnel client runs (service
	// mode: its own worker service and account). nil: as this process's own
	// account, through proc.Direct.
	Tunnel *tunnel.Host
}

// Info describes a running application.
type Info struct {
	AdminAddr string // admin listener address, e.g. 127.0.0.1:7080
	ProxyPort int    // the configured sites port
	// Proxy is the sites listener's state; a taken port is not fatal.
	Proxy engine.ProxyState
}

// PortError is a listener that could not bind its port at startup. Only
// the admin listener fails startup; a taken sites port is reported in
// Info.Proxy and the API instead.
type PortError struct {
	Listener string // "admin"
	Port     int
	Err      error
}

func (e *PortError) Error() string {
	return fmt.Sprintf("the %s port %d is already in use by another program", e.Listener, e.Port)
}

func (e *PortError) Unwrap() error { return e.Err }

// App is one NextServer application instance. Create it with New and call
// Run once.
type App struct {
	cfg Config

	started time.Time
	log     *slog.Logger
	st      *store.Store
	eng     *engine.Engine
	pg      *postgres.Manager
	pgb     *pgbrowser.Manager
	tun     *tunnel.Manager
	bk      *backup.Manager
	gh      *github.Manager
	hm      *https.Manager
	upd     *updater.Manager
	box     *secrets.Box
	layout  paths.Layout

	// The Docker engine client, made on first use (imports.go).
	dockerOnce sync.Once
	docker     *docker.Client
	dockerErr  error

	mu        sync.Mutex
	ran       bool
	srv       *http.Server
	adminHost string
	adminLn   net.Listener
	serveErr  chan error
}

// New checks cfg. It opens nothing; Run does.
func New(cfg Config) (*App, error) {
	if cfg.Root == "" || !filepath.IsAbs(cfg.Root) {
		return nil, errors.New("app: Root must be an absolute path")
	}
	if cfg.AdminAddr != "" {
		if err := CheckAdminAddr(cfg.AdminAddr, cfg.AllowLAN); err != nil {
			return nil, err
		}
	}
	if cfg.ProxyPort < 0 || cfg.ProxyPort > 65535 {
		return nil, fmt.Errorf("app: proxy port %d is out of range", cfg.ProxyPort)
	}
	if cfg.Mode == "" {
		cfg.Mode = "console"
	}
	if cfg.Version == "" {
		cfg.Version = "0.0.0-dev"
	}
	return &App{cfg: cfg}, nil
}

// Run starts everything, serves until ctx ends, then shuts down in order.
// It returns nil after a clean shutdown. It may be called once.
func (a *App) Run(ctx context.Context) (err error) {
	a.mu.Lock()
	if a.ran {
		a.mu.Unlock()
		return errors.New("app: Run called twice")
	}
	a.ran = true
	a.mu.Unlock()
	a.started = time.Now()

	layout, err := paths.New(a.cfg.Root)
	if err != nil {
		return err
	}
	if err := layout.EnsureBase(); err != nil {
		return err
	}
	svcLog, err := logs.Open(layout.ServiceLog(), logs.DefaultOptions())
	if err != nil {
		return err
	}
	defer svcLog.Close()
	stream := svcLog.Stream("svc")
	defer stream.Close()
	var out io.Writer = stream
	if a.cfg.LogTo != nil {
		out = io.MultiWriter(a.cfg.LogTo, stream)
	}
	log := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: a.cfg.LogLevel}))
	a.log = log
	a.layout = layout
	log.Info("starting", "version", a.cfg.Version, "mode", a.cfg.Mode, "root", layout.Root(), "pid", os.Getpid())
	if underUserProfile(layout.Root()) {
		log.Warn("the root folder is under a user profile; site accounts will not be able to reach it in service mode", "root", layout.Root())
	}

	st, err := store.Open(ctx, layout.StateDB())
	if err != nil {
		return err
	}
	defer st.Close()
	a.st = st

	box, err := secrets.LoadOrCreate(layout.SecretsKey())
	if err != nil {
		return err
	}
	a.box = box
	shimPath, err := shim.Install(layout.ShimDir())
	if err != nil {
		return err
	}
	runner := a.cfg.Runner
	var isolation engine.SiteIsolation
	var background func(context.Context, *store.Store)
	var pgHost *postgres.Host
	var pgHostFor func(int) (postgres.Host, error)
	var tunHost *tunnel.Host
	if a.cfg.NewRuntime != nil {
		rt, err := a.cfg.NewRuntime(log, layout)
		if err != nil {
			return err
		}
		if rt.Runner == nil {
			return errors.New("app: NewRuntime returned no runner")
		}
		runner, isolation, background, pgHost, tunHost = rt.Runner, rt.Isolation, rt.Background, rt.Postgres, rt.Tunnel
		pgHostFor = rt.PostgresFor
		if rt.Close != nil {
			// Registered before the engine's deferred close, so it runs after.
			defer func() {
				if err := rt.Close(); err != nil {
					log.Warn("site runtime did not close cleanly", "err", err)
				}
			}()
		}
	}
	if runner == nil {
		runner = proc.NewDirect(log.With("component", "proc"))
	}

	// Bind the admin listener before starting any site, so a taken admin
	// port fails fast.
	adminAddr, err := a.adminAddr(ctx)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", adminAddr)
	if err != nil {
		_, p, _ := net.SplitHostPort(adminAddr)
		port, _ := strconv.Atoi(p)
		return &PortError{Listener: "admin", Port: port, Err: err}
	}
	adminOpen := true
	defer func() {
		if adminOpen {
			ln.Close()
		}
	}()
	a.adminHost, _, _ = net.SplitHostPort(adminAddr)

	toolMgr := tools.New(tools.Options{Layout: layout, Logger: log.With("component", "tools")})
	// The GitHub connection comes first: the engine fetches and polls
	// through it. It closes after the engine (defers run last first).
	ghm, err := github.New(github.Options{Store: st, Secrets: box, Logger: log.With("component", "github")})
	if err != nil {
		return err
	}
	a.gh = ghm
	defer ghm.Close()
	if err := ghm.Start(ctx); err != nil {
		log.Warn("GitHub settings", "err", err)
	}
	eng, err := engine.New(engine.Options{
		Layout: layout, Store: st, Secrets: box, Runner: runner, Isolation: isolation, ShimPath: shimPath,
		Tools:     toolMgr,
		Sources:   githubSources(ghm),
		GitHub:    ghWatcher{ghm},
		Logger:    log,
		ProxyHost: a.cfg.ProxyHost, ProxyPort: a.cfg.ProxyPort, ForceProxyPort: a.cfg.ProxyPort != 0,
		AdminPort: a.AdminPort,
		// A site's Redis never takes the admin or the database port.
		ReservedPorts: func() []int {
			ports := []int{a.AdminPort(), postgres.DefaultPort}
			if a.pg != nil {
				ports = append(ports, a.pg.Ports()...)
			}
			return ports
		},
		Imports:      a.importDeps(),
		Requirements: a.requirementsDeps(),
	})
	if err != nil {
		return err
	}
	a.eng = eng
	defer a.closeDocker()
	if pgHost == nil {
		pgHost = &postgres.Host{Runner: proc.NewDirect(log.With("component", "postgres")), RefuseAdmin: true}
	}
	pgm, err := postgres.New(postgres.Options{Layout: layout, Store: st, Secrets: box, Tools: toolMgr, Host: *pgHost, HostFor: pgHostFor,
		Env: siteEnv{eng}, Logger: log.With("component", "postgres"),
		ReservedPorts: func() []int { return []int{eng.ProxyPort(), a.AdminPort()} }})
	if err != nil {
		return err
	}
	a.pg = pgm
	a.pgb = pgbrowser.New(pgBrowserConnProvider{pg: pgm}, pgbrowser.DefaultIdleTimeout)
	defer a.pgb.Close()
	// Closed after the sites have stopped (defers run last first), so no
	// site loses its database while it shuts down.
	defer func() {
		if err := pgm.Close(); err != nil {
			log.Warn("database server did not stop cleanly", "err", err)
		}
	}()
	// Before the sites, so they can connect at boot.
	if err := pgm.Start(ctx, PostgresStartWait); err != nil {
		log.Warn("database server settings", "err", err)
	}
	if err := eng.Start(ctx); err != nil {
		a.closeEngine()
		return err
	}
	defer a.closeEngine()
	go followGitHub(ghm, eng)
	// HTTPS on this server serves the engine's routing; it stops before
	// the sites (its deferred Close runs before the engine's).
	hm, err := a.startHTTPS(ctx, eng)
	if err != nil {
		return err
	}
	a.hm = hm
	defer a.closeHTTPS()
	// The tunnel starts once the sites run and stops before them (its
	// deferred Close runs before the engine's).
	if tunHost == nil {
		tunHost = &tunnel.Host{Runner: proc.NewDirect(log.With("component", "tunnel"))}
	}
	tun, err := tunnel.New(tunnel.Options{Layout: layout, Store: st, Secrets: box, Tools: toolMgr, Host: *tunHost,
		Sites: tunnelSites{a}, ProxyPort: eng.ProxyPort, Commands: proc.NewDirect(log.With("component", "tunnel")),
		Checker: tunnel.NewIdentityChecker(eng), Logger: log.With("component", "tunnel")})
	if err != nil {
		return err
	}
	a.tun = tun
	defer func() {
		if err := tun.Close(); err != nil {
			log.Warn("Cloudflare tunnel did not stop cleanly", "err", err)
		}
	}()
	if err := tun.Start(ctx); err != nil {
		log.Warn("Cloudflare settings", "err", err)
	}
	// Backups run inside this service; they stop before the sites and the
	// database server (a running one is cancelled and recorded as failed).
	bk, err := backup.New(backup.Options{Store: st, Secrets: box, Layout: layout, Postgres: pgm,
		Sites: siteControl{a: a}, Version: a.cfg.Version, PostgresVersion: tools.PostgresVersion, RedisVersion: tools.RedisVersion,
		Logger: log.With("component", "backup")})
	if err != nil {
		return err
	}
	a.bk = bk
	if err := bk.Start(ctx); err != nil {
		return err
	}
	defer bk.Close()
	a.upd = updater.New(updater.Options{
		Root:           layout.Root(),
		CurrentVersion: a.cfg.Version,
		Repo:           a.cfg.ReleaseRepo,
		Mode:           a.cfg.Mode,
		Log:            log.With("component", "updater"),
	})
	defer a.upd.Close()
	if background != nil {
		bctx, stopBackground := context.WithCancel(context.Background())
		bdone := make(chan struct{})
		go func() {
			defer close(bdone)
			background(bctx, st)
		}()
		defer func() { stopBackground(); <-bdone }()
	}

	authSvc, err := auth.New(ctx, st, auth.Options{Logger: log.With("component", "auth")})
	if err != nil {
		return err
	}
	h := api.New(&backend{a: a, e: eng}, authSvc, log.With("component", "api"), api.Options{
		Version:  a.cfg.Version,
		AllowLAN: a.cfg.AllowLAN,
		Health:   a.healthHandler(),
	})
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: event streams are long-lived; the API sets a
		// deadline per stream write.
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	srv.RegisterOnShutdown(h.Close)
	a.mu.Lock()
	a.srv, a.adminLn, a.serveErr = srv, ln, make(chan error, 2)
	a.mu.Unlock()
	adminOpen = false
	a.serve(ln)

	if _, err := st.AddEvent(ctx, store.Event{Level: "info", Kind: "service.started", Message: "NextServer started (" + a.cfg.Mode + " mode)"}); err != nil {
		log.Warn("record start event", "err", err)
	}
	info := Info{AdminAddr: ln.Addr().String(), ProxyPort: eng.ProxyPort(), Proxy: eng.Proxy()}
	log.Info("admin listener ready", "addr", info.AdminAddr, "url", "http://"+urlHost(info.AdminAddr))
	if info.Proxy.Listening {
		log.Info("proxy ready", "port", info.ProxyPort)
	} else {
		log.Warn("proxy not listening; choose another sites port on the admin page", "port", info.ProxyPort,
			"reason", info.Proxy.Reason, "heldBy", info.Proxy.HeldBy, "suggestedPort", info.Proxy.SuggestedPort)
	}
	if a.cfg.Ready != nil {
		a.cfg.Ready(info)
	}

	var runErr error
	select {
	case <-ctx.Done():
		log.Info("stopping", "reason", context.Cause(ctx))
	case err := <-a.serveErr:
		runErr = fmt.Errorf("admin listener failed: %w", err)
		log.Error("stopping", "err", runErr)
	}

	// 1. Admin listener: no new requests; open event streams end.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("admin listener did not close cleanly", "err", err)
		srv.Close()
	}
	// 2. Backups and the tunnel, then the engine: cancel deploys, stop
	// sites gracefully, close the proxy.
	bk.Close()
	if err := tun.Close(); err != nil {
		log.Warn("Cloudflare tunnel did not stop cleanly", "err", err)
	}
	a.closeHTTPS()
	a.closeEngine()
	// 3. Store (deferred), after recording the stop.
	if _, err := st.AddEvent(context.Background(), store.Event{Level: "info", Kind: "service.stopped", Message: "NextServer stopped"}); err != nil {
		log.Warn("record stop event", "err", err)
	}
	log.Info("stopped", "uptime", time.Since(a.started).Round(time.Millisecond).String())
	return runErr
}

// engine returns the engine, or nil once it has been closed.
func (a *App) engine() *engine.Engine {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.eng
}

// closeEngine stops the engine once, bounded by EngineCloseTimeout.
func (a *App) closeEngine() {
	a.mu.Lock()
	eng := a.eng
	a.eng = nil
	a.mu.Unlock()
	if eng == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), EngineCloseTimeout)
	defer cancel()
	t0 := time.Now()
	if err := eng.Close(ctx); err != nil {
		a.log.Warn("engine did not stop cleanly", "err", err)
	}
	a.log.Info("sites stopped", "ms", time.Since(t0).Milliseconds())
}

// closeHTTPS stops HTTPS on this server (safe to call more than once).
func (a *App) closeHTTPS() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := a.hm.Close(ctx); err != nil {
		a.log.Warn("HTTPS listener did not stop cleanly", "err", err)
	}
}

// serve runs the admin server on ln. A listener closed on purpose (after
// an admin port change) does not count as a failure.
func (a *App) serve(ln net.Listener) {
	go func() {
		err := a.srv.Serve(ln)
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return
		}
		a.mu.Lock()
		current := a.adminLn == ln
		a.mu.Unlock()
		if current {
			a.serveErr <- err
		}
	}()
}

// adminAddr resolves the admin listener address.
func (a *App) adminAddr(ctx context.Context) (string, error) {
	if a.cfg.AdminAddr != "" {
		return a.cfg.AdminAddr, nil
	}
	port := DefaultAdminPort
	if v, err := a.st.GetSetting(ctx, SettingAdminPort); err == nil {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p < 65536 {
			port = p
		}
	}
	return net.JoinHostPort(DefaultAdminHost, strconv.Itoa(port)), nil
}

// AdminPort is the port the admin listener is bound to (0 before Run).
func (a *App) AdminPort() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.adminLn == nil {
		return 0
	}
	return a.adminLn.Addr().(*net.TCPAddr).Port
}

// changeAdminPort binds port, saves it and moves the admin listener to it
// about a second later, so the response that asked for it still goes out
// on the old one. Existing connections are not cut.
func (a *App) changeAdminPort(ctx context.Context, port int) error {
	if port == a.AdminPort() {
		return nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(a.adminHost, strconv.Itoa(port)))
	if err != nil {
		return api.ErrPortInUse("adminPort")
	}
	if err := a.st.SetSetting(ctx, SettingAdminPort, strconv.Itoa(port)); err != nil {
		ln.Close()
		return err
	}
	a.mu.Lock()
	old := a.adminLn
	a.adminLn = ln
	a.mu.Unlock()
	a.serve(ln)
	a.log.Info("admin listener moved", "addr", ln.Addr().String())
	time.AfterFunc(time.Second, func() { old.Close() })
	if a.cfg.AdminMoved != nil {
		info := Info{AdminAddr: ln.Addr().String()}
		a.mu.Lock()
		eng := a.eng
		a.mu.Unlock()
		if eng != nil {
			info.ProxyPort, info.Proxy = eng.ProxyPort(), eng.Proxy()
		}
		a.cfg.AdminMoved(info)
	}
	return nil
}

func (a *App) healthHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, code := "ok", http.StatusOK
		if _, err := a.st.SchemaVersion(r.Context()); err != nil {
			status, code = "degraded", http.StatusServiceUnavailable
			a.log.Warn("health check: state database unavailable", "err", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{
			"status":        status,
			"version":       a.cfg.Version,
			"mode":          a.cfg.Mode,
			"uptimeSeconds": int64(time.Since(a.started).Seconds()),
		})
	})
}

// CheckAdminAddr refuses a non-loopback admin address unless LAN access is
// allowed (SPEC section 6).
func CheckAdminAddr(addr string, allowLAN bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("admin address %q: %w", addr, err)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 0 || p > 65535 {
		return fmt.Errorf("admin address %q: bad port", addr)
	}
	if allowLAN || host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("admin address " + addr + " is not a loopback address; pass --allow-lan to expose the admin UI on the network")
	}
	return nil
}

func urlHost(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func underUserProfile(root string) bool {
	profile := os.Getenv("USERPROFILE")
	if profile == "" {
		return false
	}
	rel, err := filepath.Rel(profile, root)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
