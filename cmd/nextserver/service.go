//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"nextserver/internal/app"
	"nextserver/internal/paths"
	"nextserver/internal/postgres"
	"nextserver/internal/proc"
	"nextserver/internal/store"
	"nextserver/internal/svc"
	"nextserver/internal/tunnel"
	"nextserver/internal/winjob"
	"nextserver/internal/worker"
)

// serviceCommand is what the service manager starts for the NextServer
// service ("<root>\nextserver.exe service").
func serviceCommand(_ context.Context, args []string, _, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "nextserver service: unexpected argument %q\n", args[0])
		return 2
	}
	if !svc.IsService() {
		fmt.Fprintln(stderr, `nextserver service: this command is run by Windows as the NextServer service; use "nextserver install" to install it, or "nextserver run" to run NextServer in this window.`)
		return 2
	}
	root, err := exeRoot()
	if err != nil {
		return 1 // nowhere to report it; the service manager records the exit
	}
	cfg := serviceConfig{Root: root, LogLevel: slog.LevelInfo, NewLauncher: siteServiceLauncher, SecureTools: true,
		OnAdmin: func(log *slog.Logger, i app.Info) {
			if err := svc.SaveInstallInfo(svc.InstallInfo{Dir: root, AdminURL: "http://" + browserHost(i.AdminAddr),
				Version: version, BuildTime: buildTime, Commit: commit}); err != nil {
				log.Warn("publish the admin address", "err", err)
			}
		}}
	err = svc.Run(svc.ControlServiceName, func(ctx context.Context, _ []string) error {
		// From here on every child dies with this process, even on a crash.
		// Allow explicit breakaway so the self-updater can launch the new
		// binary's installer independently of this service's lifetime.
		job, err := winjob.PlaceSelfInJobAllowBreakaway()
		if err != nil {
			return err
		}
		keepJob = job
		return runService(ctx, cfg)
	}, func(err error) { appendServiceLog(root, err) })
	if err != nil {
		appendServiceLog(root, fmt.Errorf("connect to the service manager: %w", err))
		return 1
	}
	return 0
}

// exeRoot is the folder of the running executable (service mode ignores
// NEXTSERVER_ROOT and --root: the service runs where it is installed).
func exeRoot() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return filepath.Dir(exe), nil
}

// serviceConfig is everything the service body needs; tests replace the
// launcher.
type serviceConfig struct {
	Root     string
	LogLevel slog.Level
	LogTo    io.Writer // tests only; the service log is always written
	// ProxyHost is the proxy's bind host (tests: 127.0.0.1; the service
	// serves on all interfaces).
	ProxyHost string
	// NewLauncher builds the site launcher once the log is open.
	NewLauncher func(l paths.Layout, c *svc.ProfileCleaner, log *slog.Logger) (worker.Launcher, error)
	// Profiles removes site account profiles (nil: the real ones).
	Profiles svc.ProfileRemover
	// SecureTools re-applies the tools\ grant at start (idempotent).
	SecureTools bool
	// OnAdmin is called with the admin address once it serves and after
	// every move.
	OnAdmin func(*slog.Logger, app.Info)
	// Ready, if set, is called once the application serves (tests).
	Ready func(app.Info)
}

// siteServiceLauncher runs each site's worker as the site's own service.
func siteServiceLauncher(l paths.Layout, c *svc.ProfileCleaner, log *slog.Logger) (worker.Launcher, error) {
	return svc.NewSiteLauncher(l, c, log.With("component", "sites"))
}

// runService is the service body: the application in service mode, with
// site processes in per-site workers and the profile-cleanup loop beside
// it; with the real site launcher, a one-time sweep of leftovers from
// earlier runs ([svc.SiteLauncher.Sweep]) runs in the background. When ctx ends it shuts down in order: admin listener, sites (graceful
// stops), workers and their services, the store, then the cleanup loop.
func runService(ctx context.Context, cfg serviceConfig) error {
	cleanCtx, stopCleaner := context.WithCancel(context.Background())
	var cleanerDone chan struct{}
	defer func() {
		stopCleaner()
		if cleanerDone != nil {
			<-cleanerDone
		}
	}()
	var log *slog.Logger
	onAdmin := func(i app.Info) {
		if cfg.OnAdmin != nil && log != nil {
			cfg.OnAdmin(log, i)
		}
	}
	a, err := app.New(app.Config{
		Root: cfg.Root, Version: version, ReleaseRepo: releaseRepo, Mode: "service", LogLevel: cfg.LogLevel, LogTo: cfg.LogTo, ProxyHost: cfg.ProxyHost,
		NewRuntime: func(l *slog.Logger, layout paths.Layout) (app.Runtime, error) {
			log = l
			if cfg.SecureTools {
				if err := svc.ApplyRules(svc.ToolsPlan(layout)); err != nil {
					l.Warn("tools folder permissions", "err", err)
				}
			}
			cleaner := svc.NewProfileCleaner(layout.PendingProfiles(), cfg.Profiles, l.With("component", "profiles"))
			cleanerDone = make(chan struct{})
			go func() {
				defer close(cleanerDone)
				cleaner.Run(cleanCtx)
			}()
			launcher, err := cfg.NewLauncher(layout, cleaner, l)
			if err != nil {
				return app.Runtime{}, err
			}
			r, err := worker.NewRunner(worker.Config{Launcher: launcher, Log: l.With("component", "worker"),
				Unowned: proc.NewDirect(l.With("component", "proc"))})
			if err != nil {
				return app.Runtime{}, err
			}
			rt := app.Runtime{Runner: r, Isolation: r, Close: r.Close}
			if sl, ok := launcher.(*svc.SiteLauncher); ok {
				rt.Background = func(ctx context.Context, st *store.Store) { sl.Sweep(ctx, storedSite(st)) }
				host, closePG, err := postgresHost(layout, l)
				if err != nil {
					return app.Runtime{}, err
				}
				rt.Postgres = host
				thost, closeTunnel, err := tunnelHost(layout, l)
				if err != nil {
					closePG()
					return app.Runtime{}, err
				}
				rt.Tunnel = thost
				versions := &postgresVersionHosts{layout: layout, log: l}
				rt.PostgresFor = versions.host
				rt.Close = func() error { return errors.Join(r.Close(), closePG(), closeTunnel(), versions.close()) }
			}
			return rt, nil
		},
		Ready: func(i app.Info) {
			onAdmin(i)
			if cfg.Ready != nil {
				cfg.Ready(i)
			}
		},
		AdminMoved: onAdmin,
	})
	if err != nil {
		return err
	}
	return a.Run(ctx)
}

// postgresHost runs the managed PostgreSQL server in its own worker
// service, NextServer-postgres, on its own virtual account: postgres.exe
// refuses administrator rights, so it cannot run as this LocalSystem
// service. It is the same worker mechanism as a site's (a worker.Runner
// with one worker, keyed "postgres"); before every start the account is
// granted its run folder and the data folder.
func postgresHost(layout paths.Layout, log *slog.Logger) (*postgres.Host, func() error, error) {
	pl, err := svc.NewPostgresLauncher(layout, log.With("component", "postgres"))
	if err != nil {
		return nil, nil, err
	}
	pr, err := worker.NewRunner(worker.Config{Launcher: pl, Log: log.With("component", "postgres-worker")})
	if err != nil {
		return nil, nil, err
	}
	return &postgres.Host{
		Runner:  pr,
		Site:    "postgres",
		Prepare: func(dataDir string) error { return svc.PreparePostgres(layout, dataDir) },
		Release: func() error { return pr.StopSite("postgres") },
	}, pr.Close, nil
}

// postgresVersionHosts makes the hosts of the other PostgreSQL major
// versions (SPEC section 22): each in its own worker service,
// NextServer-postgres-<major>, on its own virtual account, with its own run
// folder.
type postgresVersionHosts struct {
	layout paths.Layout
	log    *slog.Logger

	mu      sync.Mutex
	closers []func() error
}

func (v *postgresVersionHosts) host(major int) (postgres.Host, error) {
	pl, err := svc.NewPostgresVersionLauncher(v.layout, major, v.log.With("component", "postgres", "major", major))
	if err != nil {
		return postgres.Host{}, err
	}
	pr, err := worker.NewRunner(worker.Config{Launcher: pl, Log: v.log.With("component", "postgres-worker", "major", major)})
	if err != nil {
		return postgres.Host{}, err
	}
	v.mu.Lock()
	v.closers = append(v.closers, pr.Close)
	v.mu.Unlock()
	return postgres.Host{
		Runner:  pr,
		Site:    "postgres",
		Prepare: func(dataDir string) error { return svc.PreparePostgresFor(v.layout, major, dataDir) },
		Release: func() error { return pr.StopSite("postgres") },
	}, nil
}

func (v *postgresVersionHosts) close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	var errs []error
	for _, c := range v.closers {
		errs = append(errs, c())
	}
	return errors.Join(errs...)
}

// tunnelHost runs the Cloudflare Tunnel client in its own worker service,
// NextServer-tunnel, on its own virtual account: it needs only outbound
// network access and its own folder, so it does not run as this
// LocalSystem service. Same worker mechanism as PostgreSQL's (a
// worker.Runner with one worker, keyed "tunnel"); before every start the
// account is granted its folder.
func tunnelHost(layout paths.Layout, log *slog.Logger) (*tunnel.Host, func() error, error) {
	tl, err := svc.NewTunnelLauncher(layout, log.With("component", "tunnel"))
	if err != nil {
		return nil, nil, err
	}
	tr, err := worker.NewRunner(worker.Config{Launcher: tl, Log: log.With("component", "tunnel-worker")})
	if err != nil {
		return nil, nil, err
	}
	return &tunnel.Host{
		Runner:  tr,
		Site:    "tunnel",
		Prepare: func() error { return svc.PrepareTunnel(layout) },
		Release: func() error { return tr.StopSite("tunnel") },
	}, tr.Close, nil
}

// storedSite reports whether a site of that name is in the store.
func storedSite(st *store.Store) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, site string) (bool, error) {
		_, err := st.GetSiteByName(ctx, site)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
}

// appendServiceLog adds a failure the application could not log itself
// (it failed before opening the log, or the service manager reported it)
// to logs\service.log, in the log's own format.
func appendServiceLog(root string, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	l, lerr := paths.New(root)
	if lerr != nil {
		return
	}
	os.MkdirAll(l.LogsDir(), 0o755)
	f, ferr := os.OpenFile(l.ServiceLog(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if ferr != nil {
		return
	}
	defer f.Close()
	slog.New(slog.NewTextHandler(f, nil)).Error("service failed", "err", err)
}
