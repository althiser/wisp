//go:build windows

package shim

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"

	"nextserver/internal/proc"
)

//go:embed nextserver-shim.cjs
var script []byte

// ScriptName is the file name of the installed preload script.
const ScriptName = "nextserver-shim.cjs"

// EnvPipe is the variable that carries the pipe name to the script.
const EnvPipe = "NEXTSERVER_SHUTDOWN_PIPE"

// ErrNotConnected is returned by Shutdown when the root process never
// connected (for example the app replaced NODE_OPTIONS). The caller should
// fall back to drain-then-terminate.
var ErrNotConnected = errors.New("shim: root process is not connected to the shutdown pipe")

// Script returns a copy of the embedded preload script.
func Script() []byte { return bytes.Clone(script) }

// Install writes the preload script into dir (creating it), replacing any
// existing copy atomically so a stale or tampered file is never used. It
// returns the script's absolute path.
func Install(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("install shutdown shim: create %s: %w", dir, err)
	}
	dst := filepath.Join(dir, ScriptName)
	if cur, err := os.ReadFile(dst); err == nil && bytes.Equal(cur, script) {
		return dst, nil
	}
	tmp, err := os.CreateTemp(dir, ".shim-*.tmp")
	if err != nil {
		return "", fmt.Errorf("install shutdown shim: %w", err)
	}
	_, werr := tmp.Write(script)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("install shutdown shim: write: %w", errors.Join(werr, cerr))
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("install shutdown shim: %w", err)
	}
	return dst, nil
}

// NodeOptionsRequire returns the NODE_OPTIONS fragment that preloads the
// script. NODE_OPTIONS treats backslashes inside double quotes as escapes, so
// the path is written with forward slashes and quoted (spaces are fine).
func NodeOptionsRequire(shimPath string) string {
	return `--require "` + filepath.ToSlash(shimPath) + `"`
}

// Options configures a pipe.
type Options struct {
	// ExtraSIDs are granted read/write on the pipe in addition to SYSTEM and
	// the running account (service mode: the site's virtual account).
	ExtraSIDs []*windows.SID
	// Logger receives debug and warning messages; nil discards.
	Logger *slog.Logger
	// AllowDescendants accepts, as the root, the first client that is a
	// descendant of the root process (its parent chain reaches the root
	// PID) when the root itself never connects: a package manager or tsx
	// launcher that starts the app in a child, where the script stays inert
	// in the wrapper and the app connects.
	AllowDescendants bool
}

// Result describes the outcome of Shutdown.
type Result struct {
	// Delivered is true when "shutdown" was written to the root's connection.
	Delivered bool
	// Acknowledged is true when the script answered before ctx ended.
	Acknowledged bool
	// Mode is what the script did: "SIGTERM", "SIGINT" or "exit" (no
	// handlers, exits with 143). Empty if not acknowledged.
	Mode string
	// Disconnected is true when the connection closed before an ack (an app
	// exiting immediately may not flush the ack).
	Disconnected bool
}

// Pipe is the server side of one process's shutdown pipe.
type Pipe struct {
	name        string
	sa          *windows.SecurityAttributes
	log         *slog.Logger
	descendants bool

	wg    sync.WaitGroup
	ready chan struct{} // closed when the root said hello
	stop  atomic.Bool   // set by Close before cancelling I/O

	mu       sync.Mutex
	closed   bool
	pending  windows.Handle // instance waiting in ConnectNamedPipe
	conns    []*conn
	rootPID  uint32
	root     *conn
	accepted int
}

type conn struct {
	h       windows.Handle
	pid     uint32 // from GetNamedPipeClientProcessId
	hello   uint32 // pid the client claimed, 0 until hello
	desc    bool   // a verified descendant of the root (AllowDescendants)
	writeMu sync.Mutex
	closed  bool // guarded by writeMu
	stop    atomic.Bool
	acks    chan string
	gone    chan struct{}
}

const (
	pipeAccessDuplex      = 0x3
	fileFlagFirstInstance = 0x00080000
	pipeRejectRemote      = 0x8
	maxInstances          = 4
	maxConns              = 8
)

var procGetNamedPipeClientProcessId = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetNamedPipeClientProcessId")

// Listen creates the pipe \\.\pipe\nextserver-<tag>-<128-bit random> and
// starts accepting. tag should identify the site (and release) for
// diagnostics; it is sanitised.
func Listen(tag string, opts Options) (*Pipe, error) {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("shim: random pipe name: %w", err)
	}
	name := `\\.\pipe\nextserver-` + sanitise(tag) + "-" + hex.EncodeToString(rnd[:])
	sa, err := pipeSecurity(opts.ExtraSIDs)
	if err != nil {
		return nil, err
	}
	p := &Pipe{name: name, sa: sa, log: log.With("pipe", name), ready: make(chan struct{}), descendants: opts.AllowDescendants}
	h, err := p.create(true)
	if err != nil {
		return nil, fmt.Errorf("shim: create pipe %s: %w", name, err)
	}
	p.wg.Add(1)
	go p.acceptLoop(h)
	return p, nil
}

func sanitise(tag string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(tag) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		}
		if b.Len() >= 40 {
			break
		}
	}
	if b.Len() == 0 {
		return "proc"
	}
	return b.String()
}

func pipeSecurity(extra []*windows.SID) (*windows.SecurityAttributes, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("shim: read current account: %w", err)
	}
	sddl := "D:P(A;;GA;;;SY)"
	if s := tu.User.Sid.String(); s != "S-1-5-18" {
		sddl += "(A;;GA;;;" + s + ")"
	}
	for _, sid := range extra {
		if sid == nil || !sid.IsValid() {
			return nil, errors.New("shim: invalid extra SID")
		}
		if sid.Equals(tu.User.Sid) {
			continue // already has full access as the running account
		}
		sddl += "(A;;GRGW;;;" + sid.String() + ")"
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, fmt.Errorf("shim: build pipe security descriptor %q: %w", sddl, err)
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	return sa, nil
}

func (p *Pipe) create(first bool) (windows.Handle, error) {
	n, err := windows.UTF16PtrFromString(p.name)
	if err != nil {
		return 0, err
	}
	flags := uint32(pipeAccessDuplex | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= fileFlagFirstInstance
	}
	return windows.CreateNamedPipe(n, flags, pipeRejectRemote, maxInstances, 4096, 4096, 0, p.sa)
}

// Name is the pipe path to give the child (EnvPipe).
func (p *Pipe) Name() string { return p.name }

// Apply adds the shim to env: NODE_OPTIONS gets the --require fragment
// appended (the site's own NODE_OPTIONS is kept) and EnvPipe is set.
func (p *Pipe) Apply(env *proc.Env, shimPath string) {
	env.AppendSpaced("NODE_OPTIONS", NodeOptionsRequire(shimPath))
	env.Set(EnvPipe, p.name)
}

// SetRootPID tells the pipe which process may use it. Call it right after
// the process starts; a client that connected earlier is checked now.
func (p *Pipe) SetRootPID(pid int) {
	p.mu.Lock()
	p.rootPID = uint32(pid)
	var drop []*conn
	for _, c := range p.conns {
		if c.pid != p.rootPID && !(p.descendants && isDescendant(c.pid, p.rootPID)) {
			drop = append(drop, c)
			continue
		}
		c.desc = c.pid != p.rootPID
		if c.hello == c.pid {
			p.promoteLocked(c)
		}
	}
	p.mu.Unlock()
	for _, c := range drop {
		p.reject(c, "client is not the root process")
	}
}

// Ready is closed once the root process has connected and said hello.
func (p *Pipe) Ready() <-chan struct{} { return p.ready }

// Connections returns how many clients have connected so far (accepted or
// rejected); with the env var stripped by the script it should be 1.
func (p *Pipe) Connections() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.accepted
}

func (p *Pipe) promoteLocked(c *conn) {
	if p.root == nil {
		p.root = c
		close(p.ready)
		p.log.Debug("root process connected", "pid", c.pid)
	}
}

// Shutdown sends "shutdown" to the root process and waits for its ack until
// ctx ends. It does not wait for the process to exit. It returns
// ErrNotConnected at once if the root never connected.
func (p *Pipe) Shutdown(ctx context.Context) (Result, error) {
	p.mu.Lock()
	c := p.root
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return Result{}, errors.New("shim: pipe is closed")
	}
	if c == nil {
		return Result{}, ErrNotConnected
	}
	if err := c.write("shutdown\n"); err != nil {
		select {
		case <-c.gone:
			return Result{Disconnected: true}, nil
		default:
		}
		return Result{}, fmt.Errorf("shim: send shutdown to pid %d: %w", c.pid, err)
	}
	res := Result{Delivered: true}
	select {
	case ack := <-c.acks:
		res.Acknowledged, res.Mode = true, ack
		return res, nil
	case <-c.gone:
		// The reader may have queued an ack just before the close.
		select {
		case ack := <-c.acks:
			res.Acknowledged, res.Mode = true, ack
		default:
			res.Disconnected = true
		}
		return res, nil
	case <-ctx.Done():
		return res, fmt.Errorf("shim: wait for shutdown ack from pid %d: %w", c.pid, ctx.Err())
	}
}

// Close stops accepting, disconnects every client and releases all handles.
// The app keeps running (the script ignores a vanished pipe). Idempotent.
func (p *Pipe) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.stop.Store(true)
	if p.pending != 0 {
		windows.CancelIoEx(p.pending, nil)
	}
	conns := append([]*conn(nil), p.conns...)
	p.mu.Unlock()
	for _, c := range conns {
		c.cancel()
	}
	p.wg.Wait()
	return nil
}

func (p *Pipe) acceptLoop(h windows.Handle) {
	defer p.wg.Done()
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			windows.CloseHandle(h)
			return
		}
		p.pending = h
		p.mu.Unlock()

		_, err := overlapped(h, &p.stop, func(ov *windows.Overlapped) error { return windows.ConnectNamedPipe(h, ov) })
		p.mu.Lock()
		p.pending = 0
		closed := p.closed
		p.mu.Unlock()
		if err != nil || closed {
			windows.CloseHandle(h)
			if err != nil && !closed {
				p.log.Warn("shutdown pipe accept failed", "err", err)
			}
			return
		}
		p.handle(h)
		nh, err := p.create(false)
		if err != nil {
			p.log.Warn("shutdown pipe: cannot create next instance", "err", err)
			return
		}
		h = nh
	}
}

// handle registers a newly connected instance and starts its reader.
func (p *Pipe) handle(h windows.Handle) {
	var pid uint32
	if r, _, e := procGetNamedPipeClientProcessId.Call(uintptr(h), uintptr(unsafe.Pointer(&pid))); r == 0 {
		p.log.Warn("shutdown pipe: cannot identify client; dropping", "err", e)
		windows.DisconnectNamedPipe(h)
		windows.CloseHandle(h)
		return
	}
	c := &conn{h: h, pid: pid, acks: make(chan string, 4), gone: make(chan struct{})}
	p.mu.Lock()
	p.accepted++
	tooMany := len(p.conns) >= maxConns
	wrong := p.rootPID != 0 && pid != p.rootPID
	root := p.rootPID
	closed := p.closed
	p.mu.Unlock()
	if wrong && p.descendants && isDescendant(pid, root) {
		wrong, c.desc = false, true
	}
	p.mu.Lock()
	if !tooMany && !wrong && !closed {
		p.conns = append(p.conns, c)
	}
	p.mu.Unlock()
	if closed {
		windows.DisconnectNamedPipe(h)
		windows.CloseHandle(h)
		return
	}
	if tooMany || wrong {
		p.log.Warn("shutdown pipe: rejected client", "client_pid", pid, "root_pid", p.rootPID, "too_many", tooMany)
		windows.DisconnectNamedPipe(h)
		windows.CloseHandle(h)
		return
	}
	p.wg.Add(1)
	go p.readLoop(c)
}

// isDescendant reports whether process pid is a descendant of root: its
// chain of parent process IDs (from a snapshot of the live processes)
// reaches root. Each parent must have been created before its child, so a
// reused parent ID cannot link an unrelated process.
func isDescendant(pid, root uint32) bool {
	if pid == 0 || root == 0 || pid == root {
		return false
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(snap)
	parent := map[uint32]uint32{}
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		parent[e.ProcessID] = e.ParentProcessID
	}
	child := pid
	for i := 0; i < 32; i++ {
		pp, ok := parent[child]
		if !ok || pp == 0 || pp == child {
			return false
		}
		if !createdBefore(pp, child) {
			return false
		}
		if pp == root {
			return true
		}
		child = pp
	}
	return false
}

// createdBefore reports whether process a was created no later than b
// (true when either cannot be opened: the ID chain is then all there is).
func createdBefore(a, b uint32) bool {
	ct := func(pid uint32) (windows.Filetime, bool) {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			return windows.Filetime{}, false
		}
		defer windows.CloseHandle(h)
		var c, x, k, u windows.Filetime
		if windows.GetProcessTimes(h, &c, &x, &k, &u) != nil {
			return windows.Filetime{}, false
		}
		return c, true
	}
	ta, oka := ct(a)
	tb, okb := ct(b)
	if !oka || !okb {
		return true
	}
	return ta.Nanoseconds() <= tb.Nanoseconds()
}

func (p *Pipe) reject(c *conn, why string) {
	p.log.Warn("shutdown pipe: rejected client", "client_pid", c.pid, "reason", why)
	c.cancel()
}

func (p *Pipe) readLoop(c *conn) {
	defer p.wg.Done()
	defer func() {
		c.writeMu.Lock()
		c.closed = true
		windows.DisconnectNamedPipe(c.h)
		windows.CloseHandle(c.h)
		c.writeMu.Unlock()
		close(c.gone)
		p.mu.Lock()
		for i, x := range p.conns {
			if x == c {
				p.conns = append(p.conns[:i], p.conns[i+1:]...)
				break
			}
		}
		p.mu.Unlock()
	}()
	buf := make([]byte, 512)
	var acc []byte
	for {
		n, err := overlapped(c.h, &c.stop, func(ov *windows.Overlapped) error { return windows.ReadFile(c.h, buf, nil, ov) })
		acc = append(acc, buf[:n]...)
		for {
			i := bytes.IndexByte(acc, '\n')
			if i < 0 {
				break
			}
			line := strings.TrimSpace(string(acc[:i]))
			acc = acc[i+1:]
			if !p.onLine(c, line) {
				return
			}
		}
		if len(acc) > 4096 {
			p.log.Warn("shutdown pipe: oversized line; dropping client", "client_pid", c.pid)
			return
		}
		if err != nil {
			return
		}
	}
}

// onLine handles one line from a client; false drops the client.
func (p *Pipe) onLine(c *conn, line string) bool {
	switch {
	case strings.HasPrefix(line, "hello "):
		claimed, err := strconv.ParseUint(strings.TrimPrefix(line, "hello "), 10, 32)
		if err != nil || uint32(claimed) != c.pid {
			p.log.Warn("shutdown pipe: hello does not match client process", "client_pid", c.pid, "line", line)
			return false
		}
		p.mu.Lock()
		c.hello = c.pid
		if p.rootPID != 0 && (p.rootPID == c.pid || c.desc) {
			p.promoteLocked(c)
		}
		p.mu.Unlock()
		return true
	case strings.HasPrefix(line, "ack "):
		select {
		case c.acks <- strings.TrimPrefix(line, "ack "):
		default:
		}
		return true
	default:
		p.log.Debug("shutdown pipe: ignored line", "client_pid", c.pid, "line", line)
		return true
	}
}

func (c *conn) write(s string) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return errors.New("connection closed")
	}
	_, err := overlapped(c.h, &c.stop, func(ov *windows.Overlapped) error { return windows.WriteFile(c.h, []byte(s), nil, ov) })
	return err
}

// cancel aborts the reader's pending I/O; the reader then closes the handle.
// The flag closes the race with an operation that is about to be issued.
func (c *conn) cancel() {
	c.stop.Store(true)
	windows.CancelIoEx(c.h, nil)
}

var errStopped = errors.New("shim: stopped")

// overlapped runs one overlapped operation on h and waits for it. Setting
// stop and then calling CancelIoEx on h makes it return promptly: either the
// operation was pending and is cancelled, or it sees stop right after being
// issued and cancels itself.
func overlapped(h windows.Handle, stop *atomic.Bool, op func(*windows.Overlapped) error) (uint32, error) {
	if stop.Load() {
		return 0, errStopped
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(ev)
	ov := &windows.Overlapped{HEvent: ev}
	err = op(ov)
	switch {
	case err == nil, err == windows.ERROR_IO_PENDING:
	case err == windows.ERROR_PIPE_CONNECTED: // client connected between create and connect
		return 0, nil
	default:
		return 0, err
	}
	if stop.Load() {
		windows.CancelIoEx(h, ov)
	}
	var n uint32
	err = windows.GetOverlappedResult(h, ov, &n, true)
	return n, err
}
