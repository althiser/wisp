//go:build windows

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"nextserver/internal/app"
	"nextserver/internal/engine"
	"nextserver/internal/paths"
	"nextserver/internal/proxy"
	"nextserver/internal/winjob"
)

// runConfig is everything "run" needs; flags fill it in.
type runConfig struct {
	Root      string // already resolved, absolute
	AdminAddr string // "" = saved admin port on 127.0.0.1 (default 7080)
	AllowLAN  bool
	ProxyPort int    // 0 = saved setting, else 80
	ProxyHost string // "" = all interfaces
	LogLevel  slog.Level
	// Helpers runs each site's processes through a helper process
	// ("nextserver worker ...") of the current user: service mode's worker
	// path without services or administrator rights.
	Helpers bool
	// HelperExe is the helper program ("" = this executable; tests).
	HelperExe string
	Stderr    io.Writer
	// Ready, if set, is called once the admin listener and proxy serve.
	Ready func(app.Info)
}

func runCommand(ctx context.Context, args []string, _, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rootFlag := fs.String("root", "", "NextServer root folder (default: $"+paths.EnvRoot+", else the executable's folder)")
	admin := fs.String("admin", "", "admin UI address host:port (default 127.0.0.1:7080, or the port saved in Settings)")
	proxyPort := fs.Int("proxy-port", 0, "port the sites are served on (default: the port saved in Settings, else 80)")
	proxyHost := fs.String("proxy-host", "", "address the sites are served on (default: all interfaces)")
	allowLAN := fs.Bool("allow-lan", false, "allow a non-loopback admin address")
	helpers := fs.Bool("helpers", false, "run each site through a helper process (\"nextserver worker\") as the current user, like the service does without separate accounts")
	level := fs.String("log-level", "info", "log level: debug, info, warn, error")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "nextserver run: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(*level)); err != nil {
		fmt.Fprintf(stderr, "nextserver run: bad --log-level %q\n", *level)
		return 2
	}
	if *proxyPort < 0 || *proxyPort > 65535 {
		fmt.Fprintf(stderr, "nextserver run: --proxy-port must be from 1 to 65535\n")
		return 2
	}
	root, err := paths.ResolveRoot(*rootFlag, os.Getenv)
	if err != nil {
		fmt.Fprintf(stderr, "nextserver run: %v\n", err)
		return 1
	}

	// Safety net first: from here on every child dies with this process, even
	// on a crash (SPEC section 5, spike S5). Keep the job open until exit.
	// The handle is never closed: closing the last handle of a kill-on-close
	// job kills this process too (with exit code 0, hiding a failure), so it
	// stays open until Windows closes it at exit.
	selfJob, err := winjob.PlaceSelfInJob()
	if err != nil {
		fmt.Fprintf(stderr, "nextserver run: %v\n", err)
		return 1
	}
	keepJob = selfJob

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg := runConfig{Root: root, AdminAddr: *admin, AllowLAN: *allowLAN, ProxyPort: *proxyPort, ProxyHost: *proxyHost,
		LogLevel: lvl, Helpers: *helpers, Stderr: stderr, Ready: func(i app.Info) {
			fmt.Fprintf(stderr, "\nNextServer is running. Open http://%s in your browser. Press Ctrl+C to stop.\n", browserHost(i.AdminAddr))
			if line := proxyNotice(i.Proxy); line != "" {
				fmt.Fprintln(stderr, line)
			}
			fmt.Fprintln(stderr)
		}}
	if err := serve(ctx, cfg); err != nil {
		fmt.Fprintf(stderr, "nextserver run: %s\n", runErrorMessage(err))
		return 1
	}
	return 0
}

// keepJob holds the process's kill-on-close job for its whole life.
var keepJob *winjob.Job

// serve runs console mode until ctx ends.
func serve(ctx context.Context, cfg runConfig) error {
	ac := app.Config{
		Root: cfg.Root, AdminAddr: cfg.AdminAddr, AllowLAN: cfg.AllowLAN,
		ProxyPort: cfg.ProxyPort, ProxyHost: cfg.ProxyHost,
		LogTo: cfg.Stderr, LogLevel: cfg.LogLevel, Version: version, ReleaseRepo: releaseRepo, Mode: "console", Ready: cfg.Ready,
	}
	if cfg.Helpers {
		ac.NewRuntime = app.HelperRuntime(cfg.HelperExe)
	}
	a, err := app.New(ac)
	if err != nil {
		return err
	}
	return a.Run(ctx)
}

// runErrorMessage turns startup failures a person can fix into one
// sentence that names the flag to change.
func runErrorMessage(err error) string {
	var pe *app.PortError
	if errors.As(err, &pe) {
		if pe.Listener == "admin" {
			return fmt.Sprintf("port %d is already in use by another program, so the admin UI can't start; choose another address with --admin.", pe.Port)
		}
	}
	return err.Error()
}

// proxyNotice is one plain line about a sites port that is not bound, or
// "" when it is.
func proxyNotice(p engine.ProxyState) string {
	if p.Listening {
		return ""
	}
	holder := p.HeldBy
	if holder == "" {
		holder = "another program"
	}
	if p.Reason == proxy.ReasonNotAllowed {
		return fmt.Sprintf("Windows doesn't allow port %d to be used for sites. Choose another port on the admin page.", p.Port)
	}
	return fmt.Sprintf("Port %d is in use by %s. Choose another port on the admin page.", p.Port, holder)
}

func browserHost(addr string) string {
	h := addr
	if len(h) > 8 && h[:8] == "0.0.0.0:" {
		h = "127.0.0.1:" + h[8:]
	}
	return h
}
