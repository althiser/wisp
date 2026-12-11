//go:build windows

package worker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/proc"
	"nextserver/internal/winjob"
)

const (
	// drainTimeout bounds how long output may keep flowing after a tree has
	// been terminated (same rule as proc.Direct).
	drainTimeout = 5 * time.Second
	// handshakeTimeout bounds each side's wait for the other's first frame.
	handshakeTimeout = 30 * time.Second
	// resumeTimeout bounds how long a created process waits, suspended, for
	// the main process to adopt it.
	resumeTimeout = 60 * time.Second
	// outQueue is the worker's outbound frame queue length. Frames are at
	// most chunkSize plus a few bytes, so this bounds queued output at about
	// 2 MiB however many processes are running.
	outQueue = 64
)

// ErrDisconnected is wrapped by [Serve] when the pipe to the main process
// closed without a shutdown request (for example because the main process
// died).
var ErrDisconnected = errors.New("disconnected from the main process")

// Serve is the whole worker. It connects to the main process's pipe,
// announces itself, then runs the processes the main process asks for and
// streams their output and exits back. It returns when the main process
// asks it to shut down (nil), when ctx ends (nil), or when the pipe closes
// (an error wrapping [ErrDisconnected]); in every case it first kills every
// process tree it started. log may be nil.
func Serve(ctx context.Context, pipeName string, log *slog.Logger) error {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	conn, err := dialPipe(ctx, pipeName)
	if err != nil {
		return fmt.Errorf("worker: connect to %s: %w", pipeName, err)
	}
	defer conn.Close()
	s := &server{conn: conn, log: log, procs: map[uint64]*wproc{},
		out: make(chan []byte, outQueue), dead: make(chan struct{})}
	if err := s.handshake(); err != nil {
		return fmt.Errorf("worker: %w", err)
	}
	log.Info("worker connected", "pipe", pipeName, "pid", os.Getpid())
	go s.writer()
	stop := context.AfterFunc(ctx, s.kill)
	defer stop()

	shutdown, rerr := s.readLoop()
	s.stopAll()
	s.kill()
	switch {
	case shutdown:
		log.Info("worker shut down by the main process")
		return nil
	case ctx.Err() != nil:
		return nil
	}
	log.Warn("worker lost the main process", "err", rerr)
	return fmt.Errorf("worker: %w: %v", ErrDisconnected, rerr)
}

type server struct {
	conn *pipeConn
	log  *slog.Logger
	out  chan []byte
	dead chan struct{} // closed when the connection is unusable
	once sync.Once

	mu    sync.Mutex
	procs map[uint64]*wproc
	wg    sync.WaitGroup // process goroutines
}

func (s *server) handshake() error {
	b, _ := encodeFrame(helloMsg{Version: ProtocolVersion, PID: uint32(os.Getpid())})
	if _, err := s.conn.Write(b); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}
	t := time.AfterFunc(handshakeTimeout, func() { s.conn.Close() })
	m, err := readFrame(s.conn)
	t.Stop()
	if err != nil {
		return fmt.Errorf("read welcome: %w", err)
	}
	w, ok := m.(welcomeMsg)
	if !ok {
		return fmt.Errorf("%w: expected welcome, got frame type %d", errProtocol, m.kind())
	}
	if w.Version != ProtocolVersion {
		return fmt.Errorf("main process speaks protocol version %d, worker speaks %d", w.Version, ProtocolVersion)
	}
	return nil
}

// kill makes the connection unusable; the reader and writer then stop.
func (s *server) kill() {
	s.once.Do(func() {
		close(s.dead)
		s.conn.Close()
	})
}

func (s *server) writer() {
	for {
		select {
		case b := <-s.out:
			if _, err := s.conn.Write(b); err != nil {
				s.log.Debug("write to main process failed", "err", err)
				s.kill()
				return
			}
		case <-s.dead:
			return
		}
	}
}

// send queues m. It blocks while the queue is full (the main process reads
// continuously, so this is brief) and gives up once the connection is dead.
func (s *server) send(m message) bool {
	b, err := encodeFrame(m)
	if err != nil {
		s.log.Error("encode frame", "err", err)
		return false
	}
	select {
	case s.out <- b:
		return true
	case <-s.dead:
		return false
	}
}

// readLoop dispatches requests. It never blocks on anything but the pipe:
// work that may block runs on its own goroutine.
func (s *server) readLoop() (shutdown bool, err error) {
	br := bufio.NewReaderSize(s.conn, pipeBuffer)
	for {
		m, err := readFrame(br)
		if err != nil {
			return false, err
		}
		switch m := m.(type) {
		case startMsg:
			s.wg.Add(1)
			go s.start(m)
		case resumeMsg:
			if p := s.get(m.ID); p != nil {
				p.decide(true)
			}
		case abortMsg:
			if p := s.get(m.ID); p != nil {
				p.decide(false)
			}
		case killMsg:
			if p := s.get(m.ID); p != nil {
				p.job.Terminate(0)
			}
		case ackMsg:
			if p := s.get(m.ID); p != nil {
				p.credit.release(int(m.N))
			}
		case listMsg:
			go s.send(s.list(m.Req))
		case shutdownMsg:
			return true, nil
		default:
			return false, fmt.Errorf("%w: unexpected frame type %d from main process", errProtocol, m.kind())
		}
	}
}

func (s *server) get(id uint64) *wproc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.procs[id]
}

func (s *server) list(req uint64) listReplyMsg {
	s.mu.Lock()
	ps := make([]*wproc, 0, len(s.procs))
	for _, p := range s.procs {
		ps = append(ps, p)
	}
	s.mu.Unlock()
	r := listReplyMsg{Req: req}
	for _, p := range ps {
		st, err := p.job.Stats()
		if err != nil {
			continue // finished meanwhile
		}
		r.Procs = append(r.Procs, WorkerProcess{PID: p.pid, Processes: st.ActiveProcesses,
			CPUNanos: uint64(st.CPU), CommitBytes: st.CommitBytes, PeakCommitBytes: st.PeakCommitBytes})
	}
	return r
}

// stopAll kills every tree and waits (bounded) for their goroutines.
func (s *server) stopAll() {
	s.mu.Lock()
	for _, p := range s.procs {
		p.decide(false)
		p.job.Terminate(0)
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(drainTimeout + 2*time.Second):
		s.log.Warn("process goroutines still running at worker exit")
	}
}

// wproc is one process tree on the worker side.
type wproc struct {
	id       uint64
	pid      uint32
	job      *winjob.Job
	credit   *credit
	decision chan bool // true: resume, false: abort
}

func (p *wproc) decide(resume bool) {
	select {
	case p.decision <- resume:
	default:
	}
}

func (s *server) start(m startMsg) {
	defer s.wg.Done()
	fail := func(err error) {
		s.log.Warn("start failed", "id", m.ID, "exe", m.Path, "err", err)
		s.send(startFailedMsg{ID: m.ID, Err: err.Error()})
	}
	if err := validateStart(m.Path, m.Env); err != nil {
		fail(err)
		return
	}
	job, err := winjob.New()
	if err != nil {
		fail(err)
		return
	}
	defer job.Close() // kill-on-close: nothing of the tree outlives this function

	type stream struct {
		id   uint8
		r, w *os.File
	}
	var streams []stream
	closeAll := func() {
		for _, st := range streams {
			st.r.Close()
			st.w.Close()
		}
	}
	cmd := &exec.Cmd{
		Path: m.Path,
		Args: append([]string{m.Path}, m.Args...),
		Dir:  m.Dir,
		Env:  m.Env,
		SysProcAttr: &syscall.SysProcAttr{
			CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_SUSPENDED,
			HideWindow:    true,
		},
	}
	cmd.SysProcAttr.CmdLine = proc.CmdLine(m.Path, m.Args) // "" = the usual escaping
	for _, want := range []struct {
		on bool
		id uint8
	}{{m.Stdout, streamStdout}, {m.Stderr, streamStderr}} {
		if !want.on {
			continue // os/exec connects the null device
		}
		r, w, err := os.Pipe()
		if err != nil {
			closeAll()
			fail(fmt.Errorf("create output pipe: %w", err))
			return
		}
		streams = append(streams, stream{id: want.id, r: r, w: w})
		if want.id == streamStdout {
			cmd.Stdout = w
		} else {
			cmd.Stderr = w
		}
	}
	if err := cmd.Start(); err != nil {
		closeAll()
		fail(err)
		return
	}
	reap := func() {
		cmd.Process.Kill()
		cmd.Wait()
		closeAll()
	}
	var aerr error
	if herr := cmd.Process.WithHandle(func(h uintptr) { aerr = job.Assign(windows.Handle(h)) }); herr != nil {
		aerr = herr
	}
	if aerr != nil {
		reap()
		fail(aerr)
		return
	}
	for _, st := range streams {
		st.w.Close() // only the tree holds the write ends now
	}

	p := &wproc{id: m.ID, pid: uint32(cmd.Process.Pid), job: job, credit: newCredit(window), decision: make(chan bool, 1)}
	s.mu.Lock()
	s.procs[p.id] = p
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.procs, p.id)
		s.mu.Unlock()
	}()
	log := s.log.With("id", p.id, "pid", p.pid, "exe", m.Path)

	if !s.send(createdMsg{ID: p.id, PID: p.pid}) {
		reap()
		return
	}
	resume := false
	select {
	case resume = <-p.decision:
	case <-time.After(resumeTimeout):
		log.Warn("main process never adopted the process; aborting")
	case <-s.dead:
	}
	if resume {
		if herr := cmd.Process.WithHandle(func(h uintptr) { aerr = resumeProcess(windows.Handle(h)) }); herr != nil {
			aerr = herr
		}
		if aerr != nil {
			reap()
			fail(aerr)
			return
		}
	}
	if !resume {
		reap()
		log.Debug("process aborted before it ran")
		return
	}
	s.send(startedMsg{ID: p.id})
	log.Debug("process started")

	var readers sync.WaitGroup
	for _, st := range streams {
		readers.Add(1)
		go func() {
			defer readers.Done()
			s.pump(p, st.id, st.r)
		}()
	}
	werr := cmd.Wait()
	code := uint32(0xFFFFFFFF)
	if cmd.ProcessState != nil {
		code = uint32(cmd.ProcessState.ExitCode())
	} else {
		log.Warn("wait for process failed", "err", werr)
	}
	// Root is gone: kill the rest of the tree so orphans cannot hold the
	// pipes (SPEC section 5). The main process does the same with its job.
	job.Terminate(0)
	drained := make(chan struct{})
	go func() { readers.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(drainTimeout):
		log.Warn("output still pending after tree terminated; dropping it")
		p.credit.abandon()
		for _, st := range streams {
			st.r.Close()
		}
		<-drained
	}
	for _, st := range streams {
		st.r.Close()
	}
	s.send(exitedMsg{ID: p.id, Code: code})
	log.Debug("process exited", "code", code)
}

// pump forwards one output stream, never holding more than the process's
// credit in flight.
func (s *server) pump(p *wproc, id uint8, r *os.File) {
	buf := make([]byte, chunkSize)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if !p.credit.acquire(n, s.dead) {
				return
			}
			if !s.send(dataMsg{ID: p.id, Stream: id, B: buf[:n]}) {
				return
			}
		}
		if err != nil {
			return // EOF once every holder in the tree is gone
		}
	}
}

// credit is a byte semaphore for one process's unacknowledged output.
type credit struct {
	mu        sync.Mutex
	avail     int
	max       int
	signal    chan struct{}
	abandoned chan struct{}
	once      sync.Once
}

func newCredit(n int) *credit {
	return &credit{avail: n, max: n, signal: make(chan struct{}, 1), abandoned: make(chan struct{})}
}

// acquire waits for n bytes of credit; false once abandoned or dead closes.
func (c *credit) acquire(n int, dead <-chan struct{}) bool {
	for {
		c.mu.Lock()
		if c.avail >= n {
			c.avail -= n
			c.mu.Unlock()
			return true
		}
		c.mu.Unlock()
		select {
		case <-c.signal:
		case <-c.abandoned:
			return false
		case <-dead:
			return false
		}
	}
}

func (c *credit) release(n int) {
	c.mu.Lock()
	c.avail = min(c.avail+n, c.max)
	c.mu.Unlock()
	select {
	case c.signal <- struct{}{}:
	default:
	}
}

func (c *credit) abandon() { c.once.Do(func() { close(c.abandoned) }) }
