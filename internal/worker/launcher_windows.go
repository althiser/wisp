//go:build windows

package worker

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/winjob"
)

// Launcher starts and stops site workers for a [Runner]. The production
// implementation (in the service glue) starts each site's worker service;
// [ProcessLauncher] starts plain child processes.
//
// The Runner creates the pipe itself before calling Launch, so the
// implementation never handles pipe handles: it only passes the name on.
type Launcher interface {
	// Account returns the SID the site's worker runs as. The pipe admits
	// SYSTEM, Administrators and this SID only, and the Runner rejects a
	// worker whose token user differs. nil admits no extra account and skips
	// the account check (for a worker that runs as SYSTEM or an
	// administrator).
	Account(site string) (*windows.SID, error)
	// Launch starts the site's worker so that it runs Serve with the given
	// pipe name (for example "nextserver.exe worker --site <site> --pipe
	// <pipe>"; see [WorkerArgs]) and returns the worker's process ID once
	// the process exists. Only a client with exactly this process ID may
	// connect. If a previous worker for the site is still running, Launch
	// must stop it first.
	Launch(ctx context.Context, site, pipe string) (pid uint32, err error)
	// Stop makes sure the site's worker is not running, killing it if it
	// has not exited by itself. The Runner calls it after a shutdown
	// request, after losing a worker and after a failed launch. It must be
	// idempotent and must not fail when no worker is running.
	Stop(site string) error
}

// WorkerArgs returns the command-line arguments that run a site's worker:
// "worker --site <site> --pipe <pipe>".
func WorkerArgs(site, pipe string) []string {
	return []string{"worker", "--site", site, "--pipe", pipe}
}

// ParseWorkerArgs parses the arguments after "worker" (as built by
// [WorkerArgs], without the leading "worker").
func ParseWorkerArgs(args []string) (site, pipe string, err error) {
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&site, "site", "", "site name")
	fs.StringVar(&pipe, "pipe", "", "pipe name")
	if err := fs.Parse(args); err != nil {
		return "", "", fmt.Errorf("worker arguments: %w", err)
	}
	if site == "" || pipe == "" || fs.NArg() != 0 {
		return "", "", errors.New("worker arguments: want --site <name> --pipe <name>")
	}
	if !strings.HasPrefix(pipe, `\\.\pipe\`) {
		return "", "", fmt.Errorf("worker arguments: %q is not a local pipe name", pipe)
	}
	return site, pipe, nil
}

// ProcessLauncher starts each worker as an ordinary child process of the
// current user ("<exe> worker --site ... --pipe ..."). Each worker is in its
// own kill-on-close job owned by this process, so the workers (and, nested
// inside, everything they start) die with the main process even if it
// crashes. It is for console mode and tests; it gives no isolation, since
// the worker runs with the caller's rights.
type ProcessLauncher struct {
	exe string
	// Output receives the workers' own stdout and stderr (their log). nil
	// discards. Must be safe for concurrent use.
	Output io.Writer

	mu      sync.Mutex
	workers map[string]*launched
}

type launched struct {
	pid  uint32
	job  *winjob.Job
	done chan struct{}
}

// NewProcessLauncher returns a launcher that runs exe ("" means the current
// executable).
func NewProcessLauncher(exe string) (*ProcessLauncher, error) {
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return nil, fmt.Errorf("find own executable: %w", err)
		}
	}
	if !filepath.IsAbs(exe) {
		return nil, fmt.Errorf("worker executable %q is not absolute", exe)
	}
	return &ProcessLauncher{exe: exe, workers: map[string]*launched{}}, nil
}

// Account returns the current user's SID: the child runs as the caller.
func (l *ProcessLauncher) Account(string) (*windows.SID, error) { return currentUserSID() }

// Launch implements [Launcher].
func (l *ProcessLauncher) Launch(ctx context.Context, site, pipe string) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	l.Stop(site)
	job, err := winjob.New()
	if err != nil {
		return 0, err
	}
	cmd := exec.Command(l.exe, WorkerArgs(site, pipe)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW, HideWindow: true}
	if l.Output != nil {
		cmd.Stdout, cmd.Stderr = l.Output, l.Output
	}
	if err := winjob.StartInJob(cmd, job); err != nil {
		job.Close()
		return 0, fmt.Errorf("launch worker for %s: %w", site, err)
	}
	w := &launched{pid: uint32(cmd.Process.Pid), job: job, done: make(chan struct{})}
	go func() { cmd.Wait(); close(w.done) }()
	l.mu.Lock()
	l.workers[site] = w
	l.mu.Unlock()
	return w.pid, nil
}

// Stop implements [Launcher]. It kills the worker (and anything still in
// its job) and waits for it to exit.
func (l *ProcessLauncher) Stop(site string) error {
	l.mu.Lock()
	w := l.workers[site]
	delete(l.workers, site)
	l.mu.Unlock()
	if w == nil {
		return nil
	}
	w.job.Terminate(0)
	var err error
	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
		err = fmt.Errorf("worker for %s (pid %d) did not exit", site, w.pid)
	}
	w.job.Close()
	return err
}

// Close stops every worker this launcher started.
func (l *ProcessLauncher) Close() error {
	l.mu.Lock()
	sites := make([]string, 0, len(l.workers))
	for s := range l.workers {
		sites = append(sites, s)
	}
	l.mu.Unlock()
	var errs []error
	for _, s := range sites {
		errs = append(errs, l.Stop(s))
	}
	return errors.Join(errs...)
}

// validateStart mirrors proc.Spec's validation; both sides apply it.
func validateStart(path string, env []string) error {
	if path == "" {
		return errors.New("spec has no executable path")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("executable path %q is not absolute", path)
	}
	if len(env) == 0 {
		return errors.New("spec has no environment; build one with proc.BuildEnv")
	}
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "SystemRoot") {
			return nil
		}
	}
	return errors.New("spec environment lacks SystemRoot")
}
