// Package fakerunner is an in-process proc.Runner for tests of the
// supervisor, deployer and engine. No real process is started: a "process"
// is a goroutine that either runs a Go function to completion (installs and
// builds) or serves HTTP on the PORT from its environment (site processes)
// until it is terminated or killed.
//
// Exported surface: [Runner] (Start, Specs, Kill, Running), [Behavior],
// [Process], [Env].
package fakerunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nextserver/internal/proc"
)

// Behavior is what a fake process does.
type Behavior struct {
	// Run, if set, is the whole process: it runs in a goroutine and its
	// return value is the exit code. ctx ends on Terminate.
	Run func(ctx context.Context, spec proc.Spec, stdout, stderr io.Writer) int
	// Serve, if set, is served on 127.0.0.1:<PORT or -p> after StartDelay
	// until Terminate (exit code 1, Terminated) or Kill.
	Serve      http.Handler
	StartDelay time.Duration
	// StartErr makes Start itself fail.
	StartErr error
}

// Runner is a fake proc.Runner. Decide picks the behavior for each spec.
type Runner struct {
	Decide func(spec proc.Spec) Behavior

	mu      sync.Mutex
	specs   []proc.Spec
	procs   map[int]*Process
	nextPID int
}

// New returns a Runner using decide.
func New(decide func(spec proc.Spec) Behavior) *Runner {
	return &Runner{Decide: decide, procs: map[int]*Process{}, nextPID: 50000}
}

// Specs returns every spec started so far.
func (r *Runner) Specs() []proc.Spec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]proc.Spec(nil), r.specs...)
}

// Running returns the live fake processes.
func (r *Runner) Running() []*Process {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*Process
	for _, p := range r.procs {
		select {
		case <-p.done:
		default:
			out = append(out, p)
		}
	}
	return out
}

// Kill makes process pid exit with code as if it crashed.
func (r *Runner) Kill(pid, code int) bool {
	r.mu.Lock()
	p := r.procs[pid]
	r.mu.Unlock()
	if p == nil {
		return false
	}
	p.exit(code, false)
	return true
}

// Env returns the value of key in a spec's environment.
func Env(spec proc.Spec, key string) string {
	for _, kv := range spec.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

// Start implements proc.Runner.
func (r *Runner) Start(ctx context.Context, spec proc.Spec) (proc.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := r.Decide(spec)
	if b.StartErr != nil {
		return nil, b.StartErr
	}
	r.mu.Lock()
	r.nextPID++
	pid := r.nextPID
	r.specs = append(r.specs, spec)
	p := &Process{pid: pid, spec: spec, done: make(chan struct{}), started: time.Now()}
	r.procs[pid] = p
	r.mu.Unlock()
	stdout, stderr := spec.Stdout, spec.Stderr
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	pctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	switch {
	case b.Run != nil:
		go func() {
			code := b.Run(pctx, spec, stdout, stderr)
			p.exit(code, false)
		}()
	case b.Serve != nil:
		port := Env(spec, "PORT")
		for i, a := range spec.Args {
			if a == "-p" && i+1 < len(spec.Args) {
				port = spec.Args[i+1]
			}
		}
		go func() {
			if b.StartDelay > 0 {
				select {
				case <-time.After(b.StartDelay):
				case <-pctx.Done():
					return
				}
			}
			ln, err := net.Listen("tcp", "127.0.0.1:"+port)
			if err != nil {
				fmt.Fprintf(stderr, "listen: %v\n", err)
				p.exit(1, false)
				return
			}
			fmt.Fprintf(stdout, "listening on %s\n", port)
			srv := &http.Server{Handler: b.Serve}
			p.mu.Lock()
			p.srv = srv
			p.mu.Unlock()
			srv.Serve(ln)
		}()
	default:
		go p.exit(0, false)
	}
	return p, nil
}

// Process is a fake process.
type Process struct {
	pid     int
	spec    proc.Spec
	started time.Time
	done    chan struct{}
	cancel  context.CancelFunc
	once    sync.Once
	cpu     atomic.Int64

	mu     sync.Mutex
	srv    *http.Server
	status proc.ExitStatus
}

// Spec returns the spec the process was started with.
func (p *Process) Spec() proc.Spec { return p.spec }

func (p *Process) exit(code int, terminated bool) {
	p.once.Do(func() {
		p.cancel()
		p.mu.Lock()
		srv := p.srv
		p.status = proc.ExitStatus{Code: code, Terminated: terminated, StartedAt: p.started, ExitedAt: time.Now()}
		p.mu.Unlock()
		if srv != nil {
			srv.Close()
		}
		close(p.done)
	})
}

// PID implements proc.Process.
func (p *Process) PID() int { return p.pid }

// Done implements proc.Process.
func (p *Process) Done() <-chan struct{} { return p.done }

// Wait implements proc.Process.
func (p *Process) Wait(ctx context.Context) (proc.ExitStatus, error) {
	select {
	case <-p.done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.status, nil
	case <-ctx.Done():
		return proc.ExitStatus{}, ctx.Err()
	}
}

// Terminate implements proc.Process.
func (p *Process) Terminate() error {
	p.exit(1, true)
	return nil
}

// Stats implements proc.Process with made-up numbers.
func (p *Process) Stats() (proc.Stats, error) {
	select {
	case <-p.done:
		return proc.Stats{}, nil
	default:
	}
	c := p.cpu.Add(int64(10 * time.Millisecond))
	return proc.Stats{CPU: time.Duration(c), Processes: 1, CommitBytes: 50 << 20, WorkingSetBytes: 40 << 20}, nil
}

// ErrStart is a convenience error for Behavior.StartErr.
var ErrStart = errors.New("fakerunner: start failed")
