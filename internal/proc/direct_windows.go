//go:build windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/winjob"
)

// drainTimeout bounds how long Done waits for output after the tree has been
// terminated. Every holder of the pipe is in the job, so this only matters if
// something goes badly wrong.
const drainTimeout = 5 * time.Second

// WindowsDir returns the real Windows folder (for SystemRoot).
func WindowsDir() (string, error) {
	d, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return "", fmt.Errorf("get Windows folder: %w", err)
	}
	return d, nil
}

// Direct runs processes as the current user. It is the Runner for console
// mode and for tests.
type Direct struct {
	log *slog.Logger
}

// NewDirect returns a Direct runner. log may be nil.
func NewDirect(log *slog.Logger) *Direct {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Direct{log: log}
}

type directProcess struct {
	pid        int
	job        *winjob.Job
	started    time.Time
	terminated atomic.Bool
	done       chan struct{}

	mu     sync.Mutex
	status ExitStatus
	final  Stats // stats captured just before the job is closed
}

// Start implements Runner.
func (d *Direct) Start(ctx context.Context, spec Spec) (Process, error) {
	if err := spec.validate(); err != nil {
		return nil, fmt.Errorf("start process: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Path, err)
	}
	job, err := winjob.New()
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Path, err)
	}

	var closers []io.Closer // our ends, closed on failure
	fail := func(err error) (Process, error) {
		for _, c := range closers {
			c.Close()
		}
		job.Close()
		return nil, err
	}
	type stream struct {
		r  *os.File
		w  *os.File
		to io.Writer
	}
	var streams []stream
	mk := func(to io.Writer) (*os.File, error) {
		if to == nil {
			return nil, nil // os/exec connects the null device
		}
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		closers = append(closers, r, w)
		streams = append(streams, stream{r: r, w: w, to: to})
		return w, nil
	}
	stdout, err := mk(spec.Stdout)
	if err != nil {
		return fail(fmt.Errorf("start %s: create stdout pipe: %w", spec.Path, err))
	}
	stderr, err := mk(spec.Stderr)
	if err != nil {
		return fail(fmt.Errorf("start %s: create stderr pipe: %w", spec.Path, err))
	}

	cmd := &exec.Cmd{
		Path: spec.Path,
		Args: append([]string{spec.Path}, spec.Args...),
		Dir:  spec.Dir,
		Env:  spec.Env,
		SysProcAttr: &syscall.SysProcAttr{
			// No console window. Without a console Ctrl+C in NextServer's own
			// console never reaches the children; stop goes through the shim.
			CreationFlags: windows.CREATE_NO_WINDOW,
			HideWindow:    true,
		},
	}
	cmd.SysProcAttr.CmdLine = CmdLine(spec.Path, spec.Args) // "" = the usual escaping
	// *os.File writers are passed straight to the child: os/exec starts no
	// copy goroutines, so cmd.Wait returns when the root exits even while
	// descendants still hold the pipes (spike S5 hazard 4).
	if stdout != nil {
		cmd.Stdout = stdout
	}
	if stderr != nil {
		cmd.Stderr = stderr
	}
	if err := winjob.StartInJob(cmd, job); err != nil {
		return fail(err)
	}
	// Drop our copies of the write ends: only the tree holds them now.
	for _, s := range streams {
		s.w.Close()
	}

	p := &directProcess{pid: cmd.Process.Pid, job: job, started: time.Now(), done: make(chan struct{})}
	var copiers sync.WaitGroup
	for _, s := range streams {
		copiers.Add(1)
		go func(s stream) {
			defer copiers.Done()
			io.Copy(s.to, s.r) // ends at EOF, when every holder in the tree is gone
		}(s)
	}
	log := d.log.With("site", spec.Site, "pid", p.pid, "exe", spec.Path)
	log.Debug("process started")

	go func() {
		werr := cmd.Wait()
		exited := time.Now()
		code := -1
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		} else if werr != nil {
			log.Warn("wait for process failed", "err", werr)
		}
		// Root is gone: kill the rest of the tree so orphans cannot keep the
		// port or the pipes (SPEC section 5).
		if err := job.Terminate(0); err != nil {
			log.Warn("terminate process tree after exit", "err", err)
		}
		drained := make(chan struct{})
		go func() { copiers.Wait(); close(drained) }()
		select {
		case <-drained:
		case <-time.After(drainTimeout):
			log.Warn("output pipes still open after tree terminated; closing them")
			for _, s := range streams {
				s.r.Close()
			}
			<-drained
		}
		for _, s := range streams {
			s.r.Close()
		}
		final, _ := jobStats(job)
		final.Processes = 0
		final.WorkingSetBytes = 0
		job.Close()
		p.mu.Lock()
		p.status = ExitStatus{Code: code, Terminated: p.terminated.Load(), StartedAt: p.started, ExitedAt: exited}
		p.final = final
		p.mu.Unlock()
		log.Debug("process exited", "code", code, "terminated", p.status.Terminated)
		close(p.done)
	}()
	return p, nil
}

func (p *directProcess) PID() int              { return p.pid }
func (p *directProcess) Done() <-chan struct{} { return p.done }

func (p *directProcess) Wait(ctx context.Context) (ExitStatus, error) {
	select {
	case <-p.done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.status, nil
	case <-ctx.Done():
		return ExitStatus{}, fmt.Errorf("wait for pid %d: %w", p.pid, ctx.Err())
	}
}

func (p *directProcess) Terminate() error {
	select {
	case <-p.done:
		return nil
	default:
	}
	p.terminated.Store(true)
	if err := p.job.Terminate(0); err != nil && !errors.Is(err, winjob.ErrClosed) {
		return fmt.Errorf("terminate pid %d: %w", p.pid, err)
	}
	return nil
}

func (p *directProcess) Stats() (Stats, error) {
	select {
	case <-p.done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.final, nil
	default:
	}
	s, err := jobStats(p.job)
	if errors.Is(err, winjob.ErrClosed) {
		<-p.done
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.final, nil
	}
	if err != nil {
		return Stats{}, fmt.Errorf("stats of pid %d: %w", p.pid, err)
	}
	return s, nil
}

func jobStats(j *winjob.Job) (Stats, error) {
	js, err := j.Stats()
	if err != nil {
		return Stats{}, err
	}
	ws, _ := j.WorkingSet()
	return Stats{CPU: js.CPU, Processes: js.ActiveProcesses, CommitBytes: js.CommitBytes,
		PeakCommitBytes: js.PeakCommitBytes, WorkingSetBytes: ws}, nil
}
