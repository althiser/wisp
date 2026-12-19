//go:build windows

package redis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"wisp/internal/proc"
)

// Options configure an Instance.
type Options struct {
	// Server is redis-server.exe (tools.Redis.Server). Its folder holds the
	// msys2 DLLs and goes first on the server's PATH.
	Server string
	// Config is the instance's port, password, folder and limits.
	Config Config
	// Runner starts the server; nil runs it as this process's account
	// (proc.Direct). In service mode it is a worker.Runner: either the
	// site's own (Site = the site name: the server runs in the site's worker
	// service on the site's account) or a dedicated one (Site = its key,
	// such as "redis").
	Runner proc.Runner
	// Site is proc.Spec.Site for the server process.
	Site string
	// Output receives the server's log, one redacted line per Write, from
	// two goroutines' worth of output serialised by the Instance (a
	// logs.StreamWriter fits). nil keeps only the last lines in memory.
	Output io.Writer
	// Prepare, if set, runs before every start, after the folders exist and
	// before the config is written (service mode: grant the server's
	// account Modify on Config.Dir).
	Prepare func(Config) error
	// CheckPort reports whether the port can be bound now; nil uses
	// CheckPort. PortHolder names the program on a port; nil uses
	// PortHolder.
	CheckPort  func(port int) error
	PortHolder func(port int) string
	// ReadyTimeout bounds start to first authenticated PING (default 30 s;
	// a large AOF is replayed before the server answers). StopTimeout
	// bounds SHUTDOWN before the process is ended (default 15 s; the spike
	// measured about 2 s).
	ReadyTimeout time.Duration
	StopTimeout  time.Duration
	Logger       *slog.Logger
}

// Errors returned by Instance.
var (
	ErrRunning    = errors.New("redis: the server is already running")
	ErrNotRunning = errors.New("redis: the server is not running")
	// ErrForcedStop is returned by Stop when SHUTDOWN did not end the
	// server in time and the process tree was ended (appendfsync everysec
	// loses at most about one second of writes).
	ErrForcedStop = errors.New("redis: the server did not shut down in time and was ended")
)

// StartError is a failed start with the server's last output lines
// (password removed).
type StartError struct {
	Reason string
	Log    []string
}

func (e *StartError) Error() string {
	if len(e.Log) == 0 {
		return "redis: " + e.Reason
	}
	return "redis: " + e.Reason + "; last server output:\n  " + strings.Join(e.Log, "\n  ")
}

// Instance is one site's redis-server process. Start and Stop are
// serialised; the other methods may be called at any time. Supervision
// (restart after a crash, with backoff) is the caller's: watch Done.
type Instance struct {
	o   Options
	log *slog.Logger

	opMu sync.Mutex // serialises Start, Stop and Kill

	mu  sync.Mutex
	p   proc.Process
	out *outputWriter
}

// New returns an Instance; nothing is started.
func New(o Options) (*Instance, error) {
	if !filepath.IsAbs(o.Server) {
		return nil, fmt.Errorf("redis: server path %q is not absolute", o.Server)
	}
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	if o.Runner == nil {
		o.Runner = proc.NewDirect(o.Logger)
	}
	if o.CheckPort == nil {
		o.CheckPort = CheckPort
	}
	if o.PortHolder == nil {
		o.PortHolder = PortHolder
	}
	if o.ReadyTimeout <= 0 {
		o.ReadyTimeout = 30 * time.Second
	}
	if o.StopTimeout <= 0 {
		o.StopTimeout = 15 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return &Instance{o: o, log: o.Logger.With("port", o.Config.Port), out: newOutputWriter(o.Config.Password, nil)}, nil
}

// Config returns the instance's configuration.
func (i *Instance) Config() Config { return i.o.Config }

// URL is the instance's REDIS_URL. Never log it; use RedactURL.
func (i *Instance) URL() string { return URL(i.o.Config.Password, i.o.Config.Port) }

// Tail returns up to n of the server's last output lines (password
// removed).
func (i *Instance) Tail(n int) []string {
	i.mu.Lock()
	w := i.out
	i.mu.Unlock()
	return w.Tail(n)
}

func (i *Instance) process() proc.Process {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.p
}

// Running reports whether the server process is alive (started by Start
// and not exited).
func (i *Instance) Running() bool {
	p := i.process()
	if p == nil {
		return false
	}
	select {
	case <-p.Done():
		return false
	default:
		return true
	}
}

var closedCh = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// Done is closed when the server started by the last successful Start
// exits (closed already if none is running).
func (i *Instance) Done() <-chan struct{} {
	if p := i.process(); p != nil {
		return p.Done()
	}
	return closedCh
}

// PID is the server's process ID (0 if not started).
func (i *Instance) PID() int {
	if p := i.process(); p != nil {
		return p.PID()
	}
	return 0
}

// ExitStatus returns how the last server exited; ok is false while it
// runs or if none was started.
func (i *Instance) ExitStatus() (proc.ExitStatus, bool) {
	p := i.process()
	if p == nil {
		return proc.ExitStatus{}, false
	}
	select {
	case <-p.Done():
		st, _ := p.Wait(context.Background())
		return st, true
	default:
		return proc.ExitStatus{}, false
	}
}

// env is the server's environment, built from scratch: the build's folder
// first on PATH, TEMP, TMP and HOME inside the instance folder (so the msys2
// runtime never looks for a user profile).
func (i *Instance) env() ([]string, error) {
	sys, err := proc.WindowsDir()
	if err != nil {
		return nil, err
	}
	c := i.o.Config
	e := proc.NewEnv()
	e.Set("SystemRoot", sys)
	e.Set("windir", sys)
	e.Set("PATH", strings.Join([]string{filepath.Dir(i.o.Server), filepath.Join(sys, "System32"), sys}, ";"))
	e.Set("TEMP", c.TempDir())
	e.Set("TMP", c.TempDir())
	e.Set("HOME", c.Dir)
	return e.Slice(), nil
}

// Start writes redis.conf and users.acl, starts redis-server and waits
// until it answers PING after AUTH with the instance's password. Before
// starting it re-checks the port: a server there that accepts the
// password is a leftover of this instance and is shut down (it saves its
// data first); anything else is a *PortInUseError. A server that exits or
// does not answer within ReadyTimeout is ended and reported as a
// *StartError with its last output.
func (i *Instance) Start(ctx context.Context) error {
	i.opMu.Lock()
	defer i.opMu.Unlock()
	return i.start(ctx, false)
}

// Restore replaces the stopped instance's data with an RDB snapshot and
// leaves the server running. It keeps the previous data until the restored
// server has loaded the RDB and written its new AOF.
func (i *Instance) Restore(ctx context.Context, rdb io.Reader) (err error) {
	i.opMu.Lock()
	defer i.opMu.Unlock()
	if i.Running() {
		return ErrRunning
	}
	c := i.o.Config
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return fmt.Errorf("redis: create %s: %w", c.Dir, err)
	}
	work, err := os.MkdirTemp(c.Dir, "data.restore-")
	if err != nil {
		return fmt.Errorf("redis: stage the restore: %w", err)
	}
	data := c.DataDir()
	fresh, previous := filepath.Join(work, "new"), filepath.Join(work, "previous")
	var saved, installed bool
	defer func() {
		if err != nil {
			// The candidate is stopped before rollback, so it no longer
			// holds any handles to the files or directories being moved.
			if installed {
				if moveErr := os.Rename(data, fresh); moveErr != nil {
					err = errors.Join(err, fmt.Errorf("redis: move failed restore aside (restore workspace %s): %w", work, moveErr))
					return
				}
			}
			if saved {
				if moveErr := os.Rename(previous, data); moveErr != nil {
					err = errors.Join(err, fmt.Errorf("redis: move previous data back from %s: %w", previous, moveErr))
					return
				}
			}
		}
		if cleanupErr := os.RemoveAll(work); cleanupErr != nil {
			i.log.Warn("clean up the Redis restore workspace", "path", work, "err", cleanupErr)
		}
	}()
	if err := writeRDB(fresh, rdb); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A leftover process must finish writing to the old data directory
	// before we move it.
	if err := i.freePort(ctx); err != nil {
		return err
	}
	if err := os.Rename(data, previous); err == nil {
		saved = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("redis: set aside previous data: %w", err)
	}
	if err := os.Rename(fresh, data); err != nil {
		return fmt.Errorf("redis: put staged RDB in place: %w", err)
	}
	installed = true

	// A start with appendonly yes would ignore the RDB. Turn AOF on after
	// the load and wait for the initial rewrite before committing.
	if err := i.start(ctx, true); err != nil {
		return err
	}
	if err := i.enableAOF(ctx); err != nil {
		p := i.process()
		p.Terminate()
		<-p.Done()
		return fmt.Errorf("redis: turn the AOF back on after the restore: %w", err)
	}
	return nil
}

func writeRDB(dir string, rdb io.Reader) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fmt.Errorf("redis: stage the restore: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "dump.rdb"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("redis: write dump.rdb: %w", err)
	}
	_, err = io.Copy(f, rdb)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("redis: write dump.rdb: %w", err)
	}
	return nil
}

func (i *Instance) enableAOF(ctx context.Context) error {
	c := i.o.Config
	conn, err := DialAuth(ctx, c.Port, c.Password, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.Do("CONFIG", "SET", "appendonly", "yes"); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		m, err := conn.Info("persistence")
		if err != nil {
			return err
		}
		if m["aof_last_bgrewrite_status"] != "ok" {
			return errors.New("the AOF rewrite failed; see the server log")
		}
		if m["aof_enabled"] == "1" && m["aof_rewrite_in_progress"] == "0" && m["aof_rewrite_scheduled"] == "0" {
			return nil
		}
	}
}

func (i *Instance) start(ctx context.Context, rdbOnly bool) error {
	if i.Running() {
		return ErrRunning
	}
	c := i.o.Config
	for _, d := range []string{c.Dir, c.DataDir(), c.TempDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("redis: create %s: %w", d, err)
		}
	}
	if i.o.Prepare != nil {
		if err := i.o.Prepare(c); err != nil {
			return fmt.Errorf("redis: prepare %s: %w", c.Dir, err)
		}
	}
	if err := i.freePort(ctx); err != nil {
		return err
	}
	conf, err := renderConfig(c, rdbOnly)
	if err != nil {
		return err
	}
	acl, err := RenderACL(c.Password)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(c.ConfigPath(), conf); err != nil {
		return err
	}
	if err := writeFileAtomic(c.ACLPath(), acl); err != nil {
		return err
	}
	env, err := i.env()
	if err != nil {
		return err
	}
	out := newOutputWriter(c.Password, i.o.Output)
	i.mu.Lock()
	i.out = out
	i.mu.Unlock()
	// The config path is relative to Dir, the working directory, so the
	// command line holds no user path at all (and never a secret).
	p, err := i.o.Runner.Start(ctx, proc.Spec{Site: i.o.Site, Path: i.o.Server, Args: []string{ConfigFileName},
		Dir: c.Dir, Env: env, Stdout: out, Stderr: out})
	if err != nil {
		return fmt.Errorf("redis: start redis-server: %w", err)
	}
	go func() { <-p.Done(); out.Flush() }()
	started := time.Now()
	if err := i.waitReady(ctx, p, out); err != nil {
		p.Terminate()
		<-p.Done()
		return err
	}
	i.log.Info("redis server ready", "pid", p.PID(), "startup", time.Since(started).Round(time.Millisecond))
	i.mu.Lock()
	i.p = p
	i.mu.Unlock()
	return nil
}

// freePort makes sure the port can be bound, shutting down a leftover
// server of this instance if one holds it.
func (i *Instance) freePort(ctx context.Context) error {
	c := i.o.Config
	if i.o.CheckPort(c.Port) == nil {
		return nil
	}
	conn, err := DialAuth(ctx, c.Port, c.Password, 2*time.Second)
	if err != nil {
		return &PortInUseError{Port: c.Port, Holder: i.o.PortHolder(c.Port)}
	}
	i.log.Warn("a leftover server of this instance holds its port; shutting it down")
	serr := conn.Shutdown(false)
	conn.Close()
	if serr != nil {
		i.log.Warn("SHUTDOWN of the leftover server", "err", serr)
	}
	deadline := time.Now().Add(i.o.StopTimeout)
	for time.Now().Before(deadline) {
		if i.o.CheckPort(c.Port) == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("redis: a leftover server of this instance on port %d did not shut down", c.Port)
}

func (i *Instance) waitReady(ctx context.Context, p proc.Process, out *outputWriter) error {
	c := i.o.Config
	deadline := time.Now().Add(i.o.ReadyTimeout)
	var last error
	for {
		select {
		case <-p.Done():
			st, _ := p.Wait(context.Background())
			out.Flush()
			return &StartError{Reason: fmt.Sprintf("redis-server exited with code %d while starting", st.Code), Log: out.Tail(15)}
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
		conn, err := DialAuth(ctx, c.Port, c.Password, 2*time.Second)
		if err == nil {
			err = conn.Ping()
			conn.Close()
			if err == nil {
				return nil
			}
		}
		last = err
		if time.Now().After(deadline) {
			return &StartError{Reason: fmt.Sprintf("the server did not answer within %s (%v)", i.o.ReadyTimeout, last), Log: out.Tail(15)}
		}
	}
}

// Stop sends SHUTDOWN (the server writes its RDB snapshot, fsyncs the AOF
// and exits) and waits up to StopTimeout, then ends the process tree and
// returns ErrForcedStop. Stopping a server that is not running is not an
// error.
func (i *Instance) Stop(ctx context.Context) error {
	i.opMu.Lock()
	defer i.opMu.Unlock()
	p := i.process()
	if p == nil || !i.Running() {
		return nil
	}
	c := i.o.Config
	sctx, cancel := context.WithTimeout(ctx, i.o.StopTimeout)
	defer cancel()
	conn, err := DialAuth(sctx, c.Port, c.Password, 5*time.Second)
	if err == nil {
		err = conn.Shutdown(false)
		conn.Close()
	}
	if err != nil {
		i.log.Warn("SHUTDOWN failed; waiting, then ending the server", "err", err)
	}
	select {
	case <-p.Done():
		i.log.Info("redis server stopped")
		return nil
	case <-sctx.Done():
	}
	p.Terminate()
	<-p.Done()
	i.log.Warn("redis server did not shut down in time; ended it")
	return ErrForcedStop
}

// Kill ends the server's process tree at once, without SHUTDOWN (the AOF
// keeps everything but the last second or so). For tests and as a last
// resort.
func (i *Instance) Kill() error {
	i.opMu.Lock()
	defer i.opMu.Unlock()
	p := i.process()
	if p == nil {
		return nil
	}
	err := p.Terminate()
	<-p.Done()
	return err
}

// Dial connects to the running server and signs in as the default user.
func (i *Instance) Dial(ctx context.Context) (*Conn, error) {
	if !i.Running() {
		return nil, ErrNotRunning
	}
	return DialAuth(ctx, i.o.Config.Port, i.o.Config.Password, 5*time.Second)
}

// SetMaxMemory changes the memory cap: at once on a running server
// (CONFIG SET maxmemory), and in the config written at the next start.
func (i *Instance) SetMaxMemory(ctx context.Context, bytes int64) error {
	c := i.o.Config
	c.MaxMemory = bytes
	if err := c.Validate(); err != nil {
		return err
	}
	if i.Running() {
		conn, err := i.Dial(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		if _, err := conn.Do("CONFIG", "SET", "maxmemory", strconv.FormatInt(c.maxMemory(), 10)); err != nil {
			return err
		}
	}
	i.opMu.Lock()
	i.o.Config.MaxMemory = bytes
	i.opMu.Unlock()
	return nil
}

// Info reads version, memory, key counts and persistence status (INFO
// server clients memory persistence keyspace, then DBSIZE of database 0).
func (i *Instance) Info(ctx context.Context) (Info, error) {
	conn, err := i.Dial(ctx)
	if err != nil {
		return Info{}, err
	}
	defer conn.Close()
	m, err := conn.Info("server", "clients", "memory", "persistence", "keyspace")
	if err != nil {
		return Info{}, err
	}
	in := infoFrom(m)
	if in.Keys, err = conn.DBSize(); err != nil {
		return Info{}, err
	}
	return in, nil
}

// Snapshot writes a fresh RDB snapshot (BGSAVE SCHEDULE, which waits for a
// running AOF rewrite) and waits for it to finish, so data\dump.rdb is a
// complete copy for a backup. It fails if the save failed.
func (i *Instance) Snapshot(ctx context.Context) error {
	conn, err := i.Dial(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// A save already running may predate the latest writes: wait for it
	// and ask again.
	var before int64
	for {
		m, err := conn.Info("persistence")
		if err != nil {
			return err
		}
		before, _ = strconv.ParseInt(m["rdb_saves"], 10, 64)
		_, err = conn.Do("BGSAVE", "SCHEDULE")
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "already in progress") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if !i.Running() {
			return ErrNotRunning
		}
		m, err := conn.Info("persistence")
		if err != nil {
			return err
		}
		n, _ := strconv.ParseInt(m["rdb_saves"], 10, 64)
		if m["rdb_bgsave_in_progress"] == "1" {
			continue
		}
		if m["rdb_last_bgsave_status"] != "ok" {
			return errors.New("redis: the background save failed; see the server log")
		}
		if n > before {
			return nil
		}
	}
}

// writeFileAtomic replaces path with content (written next to it, then
// renamed).
func writeFileAtomic(path, content string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return fmt.Errorf("redis: write %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("redis: write %s: %w", path, err)
	}
	return nil
}
