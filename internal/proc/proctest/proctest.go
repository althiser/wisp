// Package proctest is a fake proc.Runner for tests of code that runs
// external commands (netsh, appcmd, pm2): each Start is answered by a
// function instead of a process.
package proctest

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"nextserver/internal/proc"
)

// Result is what a fake command prints and returns.
type Result struct {
	Stdout string
	Code   int
}

// Runner answers each Start with Handle. Calls records every command line.
type Runner struct {
	Handle func(spec proc.Spec) Result

	mu    sync.Mutex
	calls []string
}

// Start implements proc.Runner.
func (r *Runner) Start(_ context.Context, spec proc.Spec) (proc.Process, error) {
	line := strings.TrimSuffix(strings.ToLower(filepath.Base(spec.Path)), ".exe")
	if len(spec.Args) > 0 {
		line += " " + strings.Join(spec.Args, " ")
	}
	r.mu.Lock()
	r.calls = append(r.calls, line)
	r.mu.Unlock()
	var res Result
	if r.Handle != nil {
		res = r.Handle(spec)
	}
	if spec.Stdout != nil && res.Stdout != "" {
		io.WriteString(spec.Stdout, res.Stdout)
	}
	done := make(chan struct{})
	close(done)
	now := time.Now()
	return &process{done: done, st: proc.ExitStatus{Code: res.Code, StartedAt: now, ExitedAt: now}}, nil
}

// Calls returns the command lines run so far ("netsh advfirewall ...").
func (r *Runner) Calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// Reset forgets the recorded calls.
func (r *Runner) Reset() {
	r.mu.Lock()
	r.calls = nil
	r.mu.Unlock()
}

type process struct {
	done chan struct{}
	st   proc.ExitStatus
}

func (p *process) PID() int                                      { return 1 }
func (p *process) Done() <-chan struct{}                         { return p.done }
func (p *process) Wait(context.Context) (proc.ExitStatus, error) { return p.st, nil }
func (p *process) Terminate() error                              { return nil }
func (p *process) Stats() (proc.Stats, error)                    { return proc.Stats{}, nil }
