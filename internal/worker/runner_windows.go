//go:build windows

package worker

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/winjob"
)

// startTimeout bounds each step of a start (worker creates the process,
// worker resumes it).
const startTimeout = 30 * time.Second

var (
	// ErrWorkerLost is wrapped by errors about a worker that disconnected
	// or exited without being asked to. Its process trees are terminated.
	ErrWorkerLost = errors.New("site worker exited unexpectedly")
	// ErrUnexpectedClient is wrapped when something other than the
	// launched worker connects to a site's pipe.
	ErrUnexpectedClient = errors.New("unexpected process connected to the worker pipe")
	// ErrClosed is returned by a closed Runner.
	ErrClosed = errors.New("worker runner is closed")
)

// Config configures a [Runner].
type Config struct {
	// Launcher starts and stops the workers. Required.
	Launcher Launcher
	// Log may be nil.
	Log *slog.Logger
	// Unowned runs specs with an empty Site (NextServer's own helpers). nil
	// rejects them.
	Unowned proc.Runner
	// ConnectTimeout bounds how long a launched worker has to connect and
	// complete the handshake. Default 30 s.
	ConnectTimeout time.Duration
}

// Runner is the main process's [proc.Runner] for site processes. Each start
// goes to the worker of [proc.Spec.Site], launched on first use and again
// after it is lost. It is safe for concurrent use.
type Runner struct {
	cfg Config
	log *slog.Logger

	mu     sync.Mutex
	closed bool
	sites  map[string]*siteSlot
}

type siteSlot struct {
	mu sync.Mutex // serializes launching and stopping the site's worker
	w  *workerConn
}

// NewRunner returns a Runner.
func NewRunner(cfg Config) (*Runner, error) {
	if cfg.Launcher == nil {
		return nil, errors.New("worker runner: no launcher")
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 30 * time.Second
	}
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Runner{cfg: cfg, log: log, sites: map[string]*siteSlot{}}, nil
}

// Start implements [proc.Runner].
func (r *Runner) Start(ctx context.Context, spec proc.Spec) (proc.Process, error) {
	if spec.Site == "" {
		if r.cfg.Unowned != nil {
			return r.cfg.Unowned.Start(ctx, spec)
		}
		return nil, errors.New("start process: spec has no site")
	}
	if err := paths.ValidateSiteName(spec.Site); err != nil {
		return nil, fmt.Errorf("start process: %w", err)
	}
	if err := validateStart(spec.Path, spec.Env); err != nil {
		return nil, fmt.Errorf("start process: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Path, err)
	}
	w, err := r.worker(ctx, spec.Site)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Path, err)
	}
	p, err := w.start(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Path, err)
	}
	return p, nil
}

// Processes asks the site's worker for the process trees it is running
// (from the worker's own jobs). It does not launch a worker.
func (r *Runner) Processes(ctx context.Context, site string) ([]WorkerProcess, error) {
	r.mu.Lock()
	slot := r.sites[site]
	r.mu.Unlock()
	if slot == nil {
		return nil, nil
	}
	slot.mu.Lock()
	w := slot.w
	slot.mu.Unlock()
	if w == nil {
		return nil, nil
	}
	return w.list(ctx)
}

// StopSite terminates every process tree of the site and stops its worker.
// The next Start for the site launches a new worker.
func (r *Runner) StopSite(site string) error {
	r.mu.Lock()
	slot := r.sites[site]
	r.mu.Unlock()
	if slot == nil {
		return nil
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	w := slot.w
	slot.w = nil
	if w == nil {
		return nil
	}
	return w.shutdown()
}

// SiteRemover is implemented by a [Launcher] that sets up something per
// site (the service launcher: a service, folder permissions, a profile).
type SiteRemover interface {
	// RemoveSite removes what the launcher set up for a deleted site. The
	// site's worker is already stopped.
	RemoveSite(ctx context.Context, site string) error
}

// Account returns the account the site's processes run as (the
// launcher's [Launcher.Account]); nil means this process's own account.
func (r *Runner) Account(site string) (*windows.SID, error) { return r.cfg.Launcher.Account(site) }

// RemoveSite is for a deleted site: it stops the site's worker
// ([Runner.StopSite]) and, when the launcher is a [SiteRemover], has it
// remove what it set up for the site. Call it once the site's processes
// have stopped and before its folders are deleted.
func (r *Runner) RemoveSite(ctx context.Context, site string) error {
	var errs []error
	if err := r.StopSite(site); err != nil {
		errs = append(errs, err)
	}
	r.mu.Lock()
	delete(r.sites, site)
	r.mu.Unlock()
	if rm, ok := r.cfg.Launcher.(SiteRemover); ok {
		if err := rm.RemoveSite(ctx, site); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close stops every site's processes and workers. Later Starts fail with
// [ErrClosed].
func (r *Runner) Close() error {
	r.mu.Lock()
	r.closed = true
	slots := make([]*siteSlot, 0, len(r.sites))
	for _, s := range r.sites {
		slots = append(slots, s)
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	errs := make([]error, len(slots))
	for i, s := range slots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.w != nil {
				errs[i] = s.w.shutdown()
				s.w = nil
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// worker returns the site's connected worker, launching one if needed.
func (r *Runner) worker(ctx context.Context, site string) (*workerConn, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrClosed
	}
	slot := r.sites[site]
	if slot == nil {
		slot = &siteSlot{}
		r.sites[site] = slot
	}
	r.mu.Unlock()

	slot.mu.Lock()
	defer slot.mu.Unlock()
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	if slot.w != nil {
		select {
		case <-slot.w.dead:
			slot.w = nil // lost; launch a new one
		default:
			return slot.w, nil
		}
	}
	w, err := r.launch(ctx, site)
	if err != nil {
		return nil, err
	}
	slot.w = w
	return w, nil
}

func (r *Runner) launch(ctx context.Context, site string) (*workerConn, error) {
	var rnd [8]byte
	rand.Read(rnd[:])
	name := `\\.\pipe\nextserver-worker-` + site + "-" + hex.EncodeToString(rnd[:])
	log := r.log.With("site", site)
	l := r.cfg.Launcher

	sid, err := l.Account(site)
	if err != nil {
		return nil, fmt.Errorf("worker account for %s: %w", site, err)
	}
	srv, err := listenPipe(name, sid)
	if err != nil {
		return nil, err
	}
	ok := false
	var wh windows.Handle
	defer func() {
		if !ok {
			srv.Close()
			if wh != 0 {
				windows.CloseHandle(wh)
			}
			l.Stop(site)
		}
	}()
	pid, err := l.Launch(ctx, site, name)
	if err != nil {
		return nil, fmt.Errorf("launch worker for %s: %w", site, err)
	}
	wh, err = windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, fmt.Errorf("open worker process %d for %s: %w", pid, site, err)
	}
	wid, err := identityOf(wh)
	if err != nil {
		return nil, fmt.Errorf("identify worker process %d for %s: %w", pid, site, err)
	}
	if sid != nil && wid.user != sid.String() {
		return nil, fmt.Errorf("worker process %d for %s runs as %s, want %s", pid, site, wid.user, sid)
	}

	cctx, cancel := context.WithTimeout(ctx, r.cfg.ConnectTimeout)
	defer cancel()
	client, err := srv.accept(cctx, wh)
	switch {
	case errors.Is(err, errAcceptAborted):
		return nil, fmt.Errorf("worker for %s (pid %d) exited before connecting", site, pid)
	case err != nil:
		return nil, fmt.Errorf("worker for %s (pid %d): %w", site, pid, err)
	case client != pid:
		log.Warn("rejected pipe client", "client_pid", client, "worker_pid", pid)
		return nil, fmt.Errorf("%w for %s: pid %d, launched worker is pid %d", ErrUnexpectedClient, site, client, pid)
	}

	br := bufio.NewReaderSize(srv, pipeBuffer)
	t := time.AfterFunc(r.cfg.ConnectTimeout, func() { srv.Close() })
	m, err := readFrame(br)
	t.Stop()
	if err != nil {
		return nil, fmt.Errorf("worker for %s: read hello: %w", site, err)
	}
	h, isHello := m.(helloMsg)
	switch {
	case !isHello:
		return nil, fmt.Errorf("worker for %s: %w: expected hello, got frame type %d", site, errProtocol, m.kind())
	case h.Version != ProtocolVersion:
		return nil, fmt.Errorf("worker for %s speaks protocol version %d, want %d", site, h.Version, ProtocolVersion)
	case h.PID != pid:
		return nil, fmt.Errorf("%w for %s: hello from pid %d, launched worker is pid %d", ErrUnexpectedClient, site, h.PID, pid)
	}
	w := &workerConn{r: r, site: site, log: log.With("worker_pid", pid), conn: srv, br: br, pid: pid,
		handle: wh, id: wid, procs: map[uint64]*process{}, lists: map[uint64]chan listReplyMsg{},
		dead: make(chan struct{})}
	if err := w.send(welcomeMsg{Version: ProtocolVersion}); err != nil {
		return nil, fmt.Errorf("worker for %s: send welcome: %w", site, err)
	}
	ok = true
	go w.readLoop()
	w.log.Info("worker connected")
	return w, nil
}

// workerConn is the main side of one connected worker.
type workerConn struct {
	r      *Runner
	site   string
	log    *slog.Logger
	conn   *pipeConn
	br     *bufio.Reader
	pid    uint32
	handle windows.Handle // the worker process; closed after the reader ends
	id     identity

	wmu sync.Mutex // one frame at a time on the pipe

	mu       sync.Mutex
	procs    map[uint64]*process
	lists    map[uint64]chan listReplyMsg
	nextID   uint64
	stopping bool // shutdown requested: disconnection is expected

	dead     chan struct{} // closed once the worker is gone
	deadErr  error
	deadOnce sync.Once
}

func (w *workerConn) send(m message) error {
	b, err := encodeFrame(m)
	if err != nil {
		return err
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	_, err = w.conn.Write(b)
	return err
}

// sendAsync is for the reader goroutine, which must never block on a write.
func (w *workerConn) sendAsync(m message) {
	go w.send(m)
}

func (w *workerConn) readLoop() {
	var err error
	for {
		var m message
		if m, err = readFrame(w.br); err != nil {
			break
		}
		if err = w.dispatch(m); err != nil {
			break
		}
	}
	w.lost(err)
	windows.CloseHandle(w.handle)
}

func (w *workerConn) get(id uint64) *process {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.procs[id]
}

func (w *workerConn) dispatch(m message) error {
	switch m := m.(type) {
	case createdMsg:
		if p := w.get(m.ID); p != nil {
			return p.control(m)
		}
		w.sendAsync(abortMsg{ID: m.ID}) // the start was given up
	case startedMsg:
		if p := w.get(m.ID); p != nil {
			return p.control(m)
		}
	case startFailedMsg:
		if p := w.get(m.ID); p != nil {
			return p.control(m)
		}
	case dataMsg:
		if p := w.get(m.ID); p != nil {
			return p.enqueue(m)
		}
		w.sendAsync(ackMsg{ID: m.ID, N: uint32(len(m.B))}) // nobody wants it; keep the worker moving
	case exitedMsg:
		if p := w.get(m.ID); p != nil {
			p.outputEnd()
		}
	case listReplyMsg:
		w.mu.Lock()
		ch := w.lists[m.Req]
		delete(w.lists, m.Req)
		w.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	default:
		return fmt.Errorf("%w: unexpected frame type %d from worker", errProtocol, m.kind())
	}
	return nil
}

// lost tears down after the connection ended: every remaining tree is
// terminated through the main process's own jobs and its waiters get err.
func (w *workerConn) lost(err error) {
	w.deadOnce.Do(func() {
		w.mu.Lock()
		expected := w.stopping
		if expected {
			w.deadErr = ErrClosed
		} else {
			w.deadErr = fmt.Errorf("%w (site %s, pid %d): %v", ErrWorkerLost, w.site, w.pid, err)
		}
		procs := make([]*process, 0, len(w.procs))
		for _, p := range w.procs {
			procs = append(procs, p)
		}
		w.lists = map[uint64]chan listReplyMsg{}
		w.mu.Unlock()
		w.conn.Close()
		if !expected {
			w.log.Error("worker lost; terminating its processes", "err", err, "processes", len(procs))
		}
		for _, p := range procs {
			p.workerLost(w.deadErr)
		}
		if !expected {
			// Before dead closes: once it does, a new worker may be launched
			// for the site, and a late Stop would hit that one.
			if serr := w.r.cfg.Launcher.Stop(w.site); serr != nil {
				w.log.Warn("stop lost worker", "err", serr)
			}
		}
		close(w.dead)
	})
}

// shutdown terminates every tree, asks the worker to exit, waits (bounded)
// and finally stops it through the launcher.
func (w *workerConn) shutdown() error {
	w.mu.Lock()
	w.stopping = true
	procs := make([]*process, 0, len(w.procs))
	for _, p := range w.procs {
		if p.running.Load() {
			procs = append(procs, p)
		}
	}
	w.mu.Unlock()
	for _, p := range procs {
		p.Terminate()
	}
	deadline := time.After(drainTimeout + 2*time.Second)
wait:
	for _, p := range procs {
		select {
		case <-p.done:
		case <-deadline:
			break wait
		}
	}
	if w.send(shutdownMsg{}) == nil {
		select {
		case <-w.dead: // worker closed its end after stopping
		case <-time.After(5 * time.Second):
		}
	}
	w.lost(nil)
	return w.r.cfg.Launcher.Stop(w.site)
}

func (w *workerConn) list(ctx context.Context) ([]WorkerProcess, error) {
	ch := make(chan listReplyMsg, 1)
	w.mu.Lock()
	w.nextID++
	req := w.nextID
	w.lists[req] = ch
	w.mu.Unlock()
	select {
	case <-w.dead:
		return nil, w.deadErr
	default:
	}
	if err := w.send(listMsg{Req: req}); err != nil {
		return nil, fmt.Errorf("list processes of %s: %w", w.site, err)
	}
	select {
	case m := <-ch:
		return m.Procs, nil
	case <-w.dead:
		return nil, w.deadErr
	case <-ctx.Done():
		w.mu.Lock()
		delete(w.lists, req)
		w.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (w *workerConn) start(ctx context.Context, spec proc.Spec) (*process, error) {
	p := &process{w: w, ctl: make(chan message, 4), stdout: spec.Stdout, stderr: spec.Stderr,
		outSig: make(chan struct{}, 1), drained: make(chan struct{}), done: make(chan struct{})}
	w.mu.Lock()
	if w.stopping {
		w.mu.Unlock()
		return nil, ErrClosed
	}
	w.nextID++
	p.id = w.nextID
	w.procs[p.id] = p
	w.mu.Unlock()
	unregister := func() {
		w.mu.Lock()
		delete(w.procs, p.id)
		w.mu.Unlock()
	}
	select {
	case <-w.dead:
		unregister()
		return nil, w.deadErr
	default:
	}

	if err := w.send(startMsg{ID: p.id, Path: spec.Path, Dir: spec.Dir, Args: spec.Args, Env: spec.Env,
		Stdout: spec.Stdout != nil, Stderr: spec.Stderr != nil}); err != nil {
		unregister()
		return nil, fmt.Errorf("send start to worker: %w", err)
	}
	await := func(step string) (message, error) {
		t := time.NewTimer(startTimeout)
		defer t.Stop()
		select {
		case m := <-p.ctl:
			if f, ok := m.(startFailedMsg); ok {
				return nil, errors.New(f.Err)
			}
			return m, nil
		case <-w.dead:
			return nil, w.deadErr
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
			return nil, fmt.Errorf("worker did not report %s within %v", step, startTimeout)
		}
	}
	abort := func(err error) (*process, error) {
		unregister()
		w.sendAsync(abortMsg{ID: p.id})
		if p.job != nil {
			p.job.Terminate(0)
			p.job.Close()
		}
		if p.h != 0 {
			windows.CloseHandle(p.h)
		}
		return nil, err
	}
	m, err := await("the process")
	if err != nil {
		return abort(err)
	}
	c, ok := m.(createdMsg)
	if !ok {
		return abort(fmt.Errorf("%w: expected created, got frame type %d", errProtocol, m.kind()))
	}
	// Adopt the suspended process into a job of our own before it runs a
	// single instruction. Our job nests inside the worker's.
	if p.h, err = openChildOf(c.PID, w.id, w.pid); err != nil {
		return abort(err)
	}
	if p.job, err = winjob.New(); err != nil {
		return abort(err)
	}
	if err := p.job.Assign(p.h); err != nil {
		return abort(err)
	}
	p.pid = int(c.PID)
	if err := w.send(resumeMsg{ID: p.id}); err != nil {
		return abort(fmt.Errorf("send resume to worker: %w", err))
	}
	if m, err = await("the resume"); err != nil {
		return abort(err)
	}
	if _, ok := m.(startedMsg); !ok {
		return abort(fmt.Errorf("%w: expected started, got frame type %d", errProtocol, m.kind()))
	}
	p.started = time.Now()
	p.log = w.log.With("pid", p.pid, "exe", spec.Path)
	p.log.Debug("process started")
	p.running.Store(true)
	go p.deliver()
	go p.run()
	select {
	case <-w.dead: // lost while we were finishing the start: lost() may have skipped us
		p.workerLost(w.deadErr)
	default:
	}
	return p, nil
}

// process is the main side of one process tree. It implements
// proc.Process exactly like proc.Direct's processes do.
type process struct {
	w              *workerConn
	id             uint64
	pid            int
	h              windows.Handle // root process, opened by us
	job            *winjob.Job    // our own kill-on-close job for the tree
	stdout, stderr io.Writer
	log            *slog.Logger
	started        time.Time
	ctl            chan message
	terminated     atomic.Bool
	running        atomic.Bool // started successfully; job and handle are set
	done           chan struct{}

	// Output queue, bounded by the protocol's credit window.
	omu       sync.Mutex
	queue     []dataMsg
	queued    int
	ended     bool // no more output will come
	abandoned bool // stop delivering
	outSig    chan struct{}
	drained   chan struct{}

	mu      sync.Mutex
	status  proc.ExitStatus
	final   proc.Stats
	lostErr error
}

func (p *process) control(m message) error {
	select {
	case p.ctl <- m:
		return nil
	default:
		return fmt.Errorf("%w: unexpected control frame type %d for process %d", errProtocol, m.kind(), p.id)
	}
}

func (p *process) signal() {
	select {
	case p.outSig <- struct{}{}:
	default:
	}
}

func (p *process) enqueue(m dataMsg) error {
	p.omu.Lock()
	defer p.omu.Unlock()
	if p.queued+len(m.B) > window {
		return fmt.Errorf("%w: worker exceeded the output window for process %d", errProtocol, p.id)
	}
	if p.ended || p.abandoned {
		p.w.sendAsync(ackMsg{ID: p.id, N: uint32(len(m.B))})
		return nil
	}
	p.queue = append(p.queue, m)
	p.queued += len(m.B)
	p.signal()
	return nil
}

func (p *process) outputEnd() {
	p.omu.Lock()
	p.ended = true
	p.omu.Unlock()
	p.signal()
}

func (p *process) abandonOutput() {
	p.omu.Lock()
	p.abandoned = true
	p.queue, p.queued = nil, 0
	p.omu.Unlock()
	p.signal()
}

// deliver writes queued output to the caller's writers in arrival order and
// returns credit to the worker as the writes complete.
func (p *process) deliver() {
	defer close(p.drained)
	var unacked uint32
	var broken [3]bool // a writer that failed is not written again
	for {
		p.omu.Lock()
		for len(p.queue) == 0 && !p.ended && !p.abandoned {
			p.omu.Unlock()
			if unacked > 0 {
				p.w.send(ackMsg{ID: p.id, N: unacked})
				unacked = 0
			}
			<-p.outSig
			p.omu.Lock()
		}
		if len(p.queue) == 0 || p.abandoned {
			p.omu.Unlock()
			return
		}
		m := p.queue[0]
		p.queue[0] = dataMsg{}
		p.queue = p.queue[1:]
		p.omu.Unlock()

		to := p.stdout
		if m.Stream == streamStderr {
			to = p.stderr
		}
		if to != nil && !broken[m.Stream] {
			if _, err := to.Write(m.B); err != nil {
				broken[m.Stream] = true
				p.log.Warn("output writer failed; discarding the rest of the stream", "stream", m.Stream, "err", err)
			}
		}
		p.omu.Lock()
		p.queued -= len(m.B)
		p.omu.Unlock()
		unacked += uint32(len(m.B))
		if unacked >= ackThreshold {
			p.w.send(ackMsg{ID: p.id, N: unacked})
			unacked = 0
		}
	}
}

// run waits for the root to exit, kills the rest of the tree, waits for the
// output and records the final status.
func (p *process) run() {
	windows.WaitForSingleObject(p.h, windows.INFINITE)
	exited := time.Now()
	var raw uint32
	code := -1
	if err := windows.GetExitCodeProcess(p.h, &raw); err == nil {
		code = int(raw)
	}
	if err := p.job.Terminate(0); err != nil {
		p.log.Warn("terminate process tree after exit", "err", err)
	}
	select {
	case <-p.drained:
	case <-time.After(drainTimeout):
		p.log.Warn("output still pending after tree terminated; dropping it")
		p.abandonOutput()
		<-p.drained
	}
	final, _ := jobStats(p.job)
	final.Processes, final.WorkingSetBytes = 0, 0
	p.job.Close()
	windows.CloseHandle(p.h)
	w := p.w
	w.mu.Lock()
	delete(w.procs, p.id)
	w.mu.Unlock()

	p.mu.Lock()
	st := proc.ExitStatus{Code: code, Terminated: p.terminated.Load(), StartedAt: p.started, ExitedAt: exited}
	if p.lostErr != nil {
		st.Code, st.Terminated = -1, false
	}
	p.status, p.final = st, final
	lost := p.lostErr
	p.mu.Unlock()
	p.log.Debug("process exited", "code", st.Code, "terminated", st.Terminated, "lost", lost != nil)
	close(p.done)
}

// workerLost kills the tree (unless it already finished) and marks the
// status as lost, unless Terminate had been requested (then the outcome is
// what the caller asked for).
func (p *process) workerLost(err error) {
	if !p.running.Load() {
		return // still starting: start sees the dead worker and aborts
	}
	p.mu.Lock()
	if !p.terminated.Load() && err != ErrClosed {
		p.lostErr = err
	}
	p.mu.Unlock()
	select {
	case <-p.done:
		return
	default:
	}
	p.job.Terminate(0)
	p.outputEnd()
}

func (p *process) PID() int              { return p.pid }
func (p *process) Done() <-chan struct{} { return p.done }

// Wait implements proc.Process. If the worker was lost while the tree was
// running, the tree has been terminated, the status has Code -1 and the
// error wraps ErrWorkerLost.
func (p *process) Wait(ctx context.Context) (proc.ExitStatus, error) {
	select {
	case <-p.done:
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.lostErr != nil {
			return p.status, fmt.Errorf("pid %d: %w", p.pid, p.lostErr)
		}
		return p.status, nil
	case <-ctx.Done():
		return proc.ExitStatus{}, fmt.Errorf("wait for pid %d: %w", p.pid, ctx.Err())
	}
}

// Terminate implements proc.Process: the main process kills the tree
// through its own job, without relying on the worker; the worker is told
// as well.
func (p *process) Terminate() error {
	select {
	case <-p.done:
		return nil
	default:
	}
	p.terminated.Store(true)
	if err := p.job.Terminate(0); err != nil && !errors.Is(err, winjob.ErrClosed) {
		return fmt.Errorf("terminate pid %d: %w", p.pid, err)
	}
	p.w.sendAsync(killMsg{ID: p.id})
	return nil
}

// Stats implements proc.Process from the main process's own job.
func (p *process) Stats() (proc.Stats, error) {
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
		return proc.Stats{}, fmt.Errorf("stats of pid %d: %w", p.pid, err)
	}
	return s, nil
}
