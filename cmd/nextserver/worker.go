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
	"path/filepath"
	"slices"
	"syscall"

	"nextserver/internal/paths"
	"nextserver/internal/svc"
	"nextserver/internal/worker"
)

// workerLogMax is the size at which a site service's worker.log is rotated
// (one old file kept) when the worker starts.
const workerLogMax = 1 << 20

// workerCommand runs a site's worker: "worker --site <name> --pipe <name>".
// Started by Windows as the site's service, the command line carries only
// --site and the pipe name arrives as a start argument; started directly
// (helper processes), both are on the command line.
func workerCommand(ctx context.Context, args []string, _, stderr io.Writer) int {
	if svc.IsService() {
		return workerService(args)
	}
	site, pipe, err := worker.ParseWorkerArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "nextserver worker: %v\n", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo})).With("site", site)
	if err := worker.Serve(ctx, pipe, log); err != nil {
		fmt.Fprintf(stderr, "nextserver worker: %v\n", err)
		return 1
	}
	return 0
}

// workerService runs the worker under the service manager.
func workerService(args []string) int {
	if slices.Equal(args, []string{"--postgres"}) {
		return componentWorkerService(svc.PostgresServiceName, "postgres", "PostgreSQL", func(l paths.Layout) string { return l.PostgresRunDir() })
	}
	if len(args) == 2 && args[0] == "--postgres" {
		// Another major version's server: "worker --postgres <major>".
		major, ok := svc.PostgresMajorFromServiceName(svc.PostgresVersionPrefix + args[1])
		if !ok {
			return 2
		}
		return componentWorkerService(svc.PostgresServiceNameFor(major), "postgres", "PostgreSQL", func(l paths.Layout) string { return svc.PostgresRunDirFor(l, major) })
	}
	if slices.Equal(args, []string{"--tunnel"}) {
		return componentWorkerService(svc.TunnelServiceName, "tunnel", "Cloudflare Tunnel", func(l paths.Layout) string { return l.TunnelRunDir() })
	}
	site, err := serviceWorkerSite(args)
	if err != nil {
		return 2 // the service manager records the exit code
	}
	name, _ := svc.WorkerServiceName(site)
	root, _ := exeRoot()
	err = svc.Run(name, func(ctx context.Context, startArgs []string) error {
		pipe, err := serviceWorkerPipe(args, startArgs)
		if err != nil {
			return err
		}
		l, _ := paths.New(root)
		log, closeLog := openWorkerLog(filepath.Join(l.SiteDir(site), "worker.log"), site)
		defer closeLog()
		log.Info("worker service started", "pid", os.Getpid(), "pipe", pipe)
		err = worker.Serve(ctx, pipe, log)
		if err != nil {
			log.Error("worker stopped", "err", err)
		} else {
			log.Info("worker stopped")
		}
		return err
	}, nil)
	if err != nil {
		return 1
	}
	return 0
}

// serviceWorkerSite reads --site from the service command line
// ("worker --site <name>", see svc.EnsureWorker).
func serviceWorkerSite(args []string) (string, error) {
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	site := fs.String("site", "", "")
	fs.String("pipe", "", "")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if err := paths.ValidateSiteName(*site); err != nil {
		return "", fmt.Errorf("worker: --site: %w", err)
	}
	return *site, nil
}

// serviceWorkerPipe takes the pipe name from the start arguments
// ("--pipe <name>", svc.StartWorker), else from the command line, and
// validates the whole set like a direct start.
func serviceWorkerPipe(cmdArgs, startArgs []string) (string, error) {
	site, err := serviceWorkerSite(cmdArgs)
	if err != nil {
		return "", err
	}
	pipe := ""
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&pipe, "pipe", "", "")
	if err := fs.Parse(startArgs); err != nil {
		return "", fmt.Errorf("worker start arguments: %w", err)
	}
	if pipe == "" {
		cf := flag.NewFlagSet("worker", flag.ContinueOnError)
		cf.SetOutput(io.Discard)
		cf.String("site", "", "")
		cf.StringVar(&pipe, "pipe", "", "")
		cf.Parse(cmdArgs)
	}
	if pipe == "" {
		return "", errors.New("worker: no --pipe start argument (the site service is started by NextServer, not by hand)")
	}
	if _, _, err := worker.ParseWorkerArgs([]string{"--site", site, "--pipe", pipe}); err != nil {
		return "", err
	}
	return pipe, nil
}

// componentWorkerService runs the worker of the PostgreSQL server
// ("worker --postgres", svc.EnsurePostgresWorker) or of the Cloudflare
// Tunnel client ("worker --tunnel", svc.EnsureTunnelWorker) under the
// service manager: the same worker as a site's, under that component's
// account, keyed key on the pipe. Its log is worker.log in runDir, the one
// folder of the root that account may write.
func componentWorkerService(service, key, title string, runDir func(paths.Layout) string) int {
	root, _ := exeRoot()
	err := svc.Run(service, func(ctx context.Context, startArgs []string) error {
		fs := flag.NewFlagSet("start", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		pipe := fs.String("pipe", "", "")
		if err := fs.Parse(startArgs); err != nil || *pipe == "" {
			return errors.New("worker: no --pipe start argument (the " + title + " service is started by NextServer, not by hand)")
		}
		if _, _, err := worker.ParseWorkerArgs([]string{"--site", key, "--pipe", *pipe}); err != nil {
			return err
		}
		l, _ := paths.New(root)
		log, closeLog := openWorkerLog(filepath.Join(runDir(l), "worker.log"), key)
		defer closeLog()
		log.Info(title+" worker service started", "pid", os.Getpid(), "pipe", *pipe)
		err := worker.Serve(ctx, *pipe, log)
		if err != nil {
			log.Error("worker stopped", "err", err)
		} else {
			log.Info("worker stopped")
		}
		return err
	}, nil)
	if err != nil {
		return 1
	}
	return 0
}

// openWorkerLog opens a worker's log file p (sites\<site>\worker.log, the
// one place the site's account may write besides its own files). If it
// cannot be opened the worker still runs, logging nowhere.
func openWorkerLog(p, site string) (*slog.Logger, func()) {
	discard := slog.New(slog.DiscardHandler)
	if !filepath.IsAbs(p) {
		return discard, func() {}
	}
	if fi, err := os.Stat(p); err == nil && fi.Size() > workerLogMax {
		os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return discard, func() {}
	}
	return slog.New(slog.NewTextHandler(f, nil)).With("site", site), func() { f.Close() }
}
