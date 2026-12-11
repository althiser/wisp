package proc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// Spec describes one process to start.
type Spec struct {
	// Site is the owning site's name ("" for NextServer's own helpers). A
	// worker-backed Runner uses it to pick the site's worker and identity.
	Site string
	// Path is the absolute path of the executable. There is no PATH lookup
	// and no shell: run node.exe or pnpm.exe directly (SPEC section 5).
	Path string
	// Args are the arguments after the program name.
	Args []string
	// Dir is the working directory.
	Dir string
	// Env is the complete environment as "KEY=value" entries; nothing is
	// inherited from NextServer. Must include SystemRoot. Use Env.Slice.
	Env []string
	// Stdout and Stderr receive the output of the whole process tree (every
	// descendant that inherits the handles). nil discards. Each Write may
	// hold any fragment of output (not whole lines). They are written from
	// separate goroutines, so a writer shared by both must be safe for
	// concurrent use.
	Stdout io.Writer
	Stderr io.Writer
}

func (s Spec) validate() error {
	if s.Path == "" {
		return errors.New("spec has no executable path")
	}
	if !isAbs(s.Path) {
		return fmt.Errorf("executable path %q is not absolute", s.Path)
	}
	if len(s.Env) == 0 {
		return errors.New("spec has no environment; build one with BuildEnv")
	}
	if !hasKey(s.Env, "SystemRoot") {
		return errors.New("spec environment lacks SystemRoot")
	}
	return nil
}

// ExitStatus describes how a process tree ended.
type ExitStatus struct {
	// Code is the root process's exit code.
	Code int
	// Terminated is true when Terminate was called before the root process
	// exited by itself (a kill, not an application exit).
	Terminated bool
	StartedAt  time.Time
	ExitedAt   time.Time
}

// CleanStopExitCode reports whether code counts as a clean exit after
// NextServer asked the process to stop: 0, 130 (SIGINT) or 143 (SIGTERM).
func CleanStopExitCode(code int) bool { return code == 0 || code == 130 || code == 143 }

// Stats is a snapshot of a process tree's resource use.
type Stats struct {
	CPU             time.Duration // cumulative user+kernel time of the whole tree
	Processes       uint32        // live processes in the tree
	CommitBytes     uint64        // committed private memory of the tree
	PeakCommitBytes uint64
	WorkingSetBytes uint64 // resident memory of the tree
}

// Process is a started process tree.
type Process interface {
	// PID is the root process ID.
	PID() int
	// Done is closed once the root has exited, the rest of the tree has been
	// terminated and all output has been delivered.
	Done() <-chan struct{}
	// Wait blocks until Done or until ctx ends. A ctx error leaves the
	// process running.
	Wait(ctx context.Context) (ExitStatus, error)
	// Terminate kills the whole tree immediately. Graceful stop is the
	// caller's job (package shim) before calling this. Safe to call more
	// than once and after exit.
	Terminate() error
	// Stats returns resource use; after Done it returns the final CPU total.
	Stats() (Stats, error)
}

// Runner starts processes. Implementations must run every process in its
// own kill-on-close job and must not let the child inherit the caller's
// environment.
type Runner interface {
	Start(ctx context.Context, spec Spec) (Process, error)
}

// Run starts spec with r and waits for it. If ctx ends first the tree is
// terminated and the context error is returned along with the final status.
func Run(ctx context.Context, r Runner, spec Spec) (ExitStatus, error) {
	p, err := r.Start(ctx, spec)
	if err != nil {
		return ExitStatus{}, err
	}
	st, err := p.Wait(ctx)
	if err == nil {
		return st, nil
	}
	p.Terminate()
	st, _ = p.Wait(context.Background())
	return st, fmt.Errorf("run %s: %w", spec.Path, err)
}
