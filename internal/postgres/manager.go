//go:build windows

package postgres

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"wisp/internal/logs"
	"wisp/internal/paths"
	"wisp/internal/proc"
	"wisp/internal/proxy"
	"wisp/internal/secrets"
	"wisp/internal/store"
	"wisp/internal/tools"
)

// Settings keys of the default server's superuser password (kept from the
// one-server builds); other servers use "postgres.<major>.superuser".
const (
	settingSuperuser = "postgres.superuser"
	superuserAAD     = "postgres/superuser"
)

// Installer provides PostgreSQL builds (normally *tools.Manager).
type Installer interface {
	InstalledPostgresMajor(major int) (tools.Postgres, bool)
	EnsurePostgresMajor(ctx context.Context, major int, progress tools.ProgressFunc) (tools.Postgres, error)
}

// Host is the account a server runs as. Console mode: this process's
// own (Runner proc.Direct, Site ""). Service mode: the server's own worker
// service (WISP-postgres for the default server,
// WISP-postgres-<major> for the others) on its own virtual account
// (Runner a worker.Runner whose launcher starts that service; Prepare
// grants the account its folders; Release stops the worker).
type Host struct {
	Runner proc.Runner
	// Site is proc.Spec.Site for the server's processes.
	Site string
	// Prepare, if set, gives the server's account what it needs on the
	// data folder (and its run folder). It runs before every start.
	Prepare func(dataDir string) error
	// Release, if set, runs after the server stopped for good (disable,
	// shutdown).
	Release func() error
	// RefuseAdmin makes an elevated caller fail with a plain message
	// (postgres.exe refuses to run with administrator rights). Set in
	// console mode, where the server runs as this process.
	RefuseAdmin bool
}

// SiteEnv sets a site's variables (the engine's PatchEnv: a change records
// the pending restart or rebuild).
type SiteEnv interface {
	SetVar(ctx context.Context, site, key, value string) error
	// SetVarForSite requires the name to still refer to siteID when writing.
	SetVarForSite(ctx context.Context, site string, siteID int64, key, value string) error
	// CommitDatabaseMove saves the local move records and the URL together.
	CommitDatabaseMove(ctx context.Context, move store.DatabaseMove, url string) error
	GetVar(ctx context.Context, site, key string) (string, bool, error)
	DeleteVar(ctx context.Context, site, key string) error
}

// Options configure a Manager.
type Options struct {
	Layout  paths.Layout
	Store   *store.Store
	Secrets *secrets.Box
	Tools   Installer
	// Host is how the default server runs. HostFor, if set, returns how the
	// server of another major version runs (service mode: its own worker
	// service); nil runs those like the default server (console mode).
	Host    Host
	HostFor func(major int) (Host, error)
	Env     SiteEnv
	Logger  *slog.Logger
	// Client runs psql and pg_isready; nil means ExecClient.
	Client Client
	// ReservedPorts returns ports the server must not take (the website
	// and admin ports).
	ReservedPorts func() []int
	// CheckPort reports whether port can be bound now; nil uses the same
	// bind the website port uses (proxy.CheckPort).
	CheckPort func(port int) error
	// MissingRuntime lists missing Visual C++ runtime files; nil checks
	// System32.
	MissingRuntime func() []string
	// FixedDisk reports whether a volume ("D:") is a local fixed disk; nil
	// asks Windows.
	FixedDisk func(vol string) bool
	// Packs is the extension pack list; nil means the embedded one.
	Packs []Pack
	// PackFiles fetches a pack's zip (download and checksum); nil uses
	// Tools when it is a *tools.Manager-like Downloader.
	PackFiles PackFetcher

	// Timings (tests shorten them).
	ReadyTimeout time.Duration // start to ready; default 60 s
	StopTimeout  time.Duration // fast stop; default 60 s
	StatsEvery   time.Duration // size and connection refresh; default 1 min
	Backoff      func(failure int) time.Duration
}

// config is a server's saved settings (its pg_servers row).
type config struct {
	Enabled bool
	DataDir string
	Port    int
	Preload string // shared_preload_libraries, comma-separated
}

// server runs one PostgreSQL server (one major version). It is safe for
// concurrent use.
type server struct {
	o       Options
	major   int
	def     bool // the default server (WISP-postgres)
	host    Host
	fleet   *Manager
	log     *slog.Logger
	client  Client
	srvLog  *logs.Log
	runDir  string // the account's own folder: TEMP, PGSYSCONFDIR, worker.log
	tempDir string
	logPath string
	// outW and errW take the server's output, toolW initdb's and pg_ctl's.
	outW, errW, toolW *logs.StreamWriter

	opMu sync.Mutex // serialises enable, disable, restart, move and close

	mu       sync.Mutex
	cfg      config
	st       Status
	sess     *session
	proc     proc.Process // the running postgres.exe, nil otherwise
	closed   bool
	lastPub  time.Time
	measured map[string]dbStat // database name -> last measurement
	diskUse  int64             // data folder size, -1 until measured
	diskAt   time.Time
}

type dbStat struct {
	size    int64
	conns   int
	offline bool
	at      time.Time
}

type session struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// newServer returns the server of a major version. Call start and close.
func newServer(f *Manager, major int, def bool, host Host) (*server, error) {
	o := f.o
	m := &server{o: o, major: major, def: def, host: host, fleet: f, log: o.Logger.With("pg", major), client: o.Client,
		measured: map[string]dbStat{}, diskUse: -1}
	if def {
		m.runDir, m.tempDir, m.logPath = o.Layout.PostgresRunDir(), o.Layout.PostgresTemp(), o.Layout.PostgresLog()
	} else {
		suffix := "-" + strconv.Itoa(major)
		m.runDir = o.Layout.PostgresRunDir() + suffix
		m.tempDir = filepath.Join(m.runDir, "tmp")
		m.logPath = filepath.Join(o.Layout.LogsDir(), "postgres"+suffix, "server.log")
	}
	if err := os.MkdirAll(filepath.Dir(m.logPath), 0o755); err != nil {
		return nil, err
	}
	l, err := logs.Open(m.logPath, logs.DefaultOptions())
	if err != nil {
		return nil, err
	}
	m.srvLog = l
	m.outW, m.errW, m.toolW = l.Stream("out"), l.Stream("err"), l.Stream("tool")
	m.st = Status{State: StateOff, DefaultDataDir: m.defaultDataDir(), DefaultPort: DefaultPort, Major: major, Default: def}
	return m, nil
}

// defaultDataDir is pgdata\ for the default server and
// data\postgres\<major> for the others.
func (m *server) defaultDataDir() string {
	if m.def {
		return m.o.Layout.PgData()
	}
	return filepath.Join(m.o.Layout.DataDir(), "postgres", strconv.Itoa(m.major))
}

// installed returns this server's build, if installed.
func (m *server) installed() (tools.Postgres, bool) { return m.o.Tools.InstalledPostgresMajor(m.major) }

// ---- status and events ------------------------------------------------------

// Status returns the server's current state.
func (m *server) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *server) statusLocked() Status {
	s := m.st
	s.DataDir, s.Port, s.Major, s.Default = m.cfg.DataDir, m.cfg.Port, m.major, m.def
	if p, ok := m.installed(); ok {
		s.Version = p.Version
	}
	if s.Progress != nil {
		p := *s.Progress
		s.Progress = &p
	}
	if s.Crash != nil {
		c := *s.Crash
		s.Crash = &c
	}
	return s
}

// update changes the state under the lock and publishes it. Progress
// updates within one step are published at most every 500 ms.
func (m *server) update(fn func(s *Status)) {
	m.mu.Lock()
	before := m.st.State
	var step string
	var total int64
	if m.st.Progress != nil {
		step, total = m.st.Progress.Step, m.st.Progress.Total
	}
	fn(&m.st)
	throttled := false
	if m.st.State == before && m.st.Progress != nil && m.st.Progress.Step == step && m.st.Progress.Total == total {
		throttled = time.Since(m.lastPub) < 500*time.Millisecond
	}
	var s Status
	if !throttled {
		m.lastPub = time.Now()
		s = m.statusLocked()
	}
	after := m.st.State
	m.mu.Unlock()
	if !throttled {
		m.fleet.publishServer(s)
	}
	if after != before {
		m.log.Info("database server", "state", after)
		m.srvLog.WriteLine("system", "WISP: "+stateLine(after))
	}
}

func stateLine(state string) string {
	switch state {
	case StateRunning:
		return "server is running"
	case StateOff:
		return "server is turned off"
	}
	return "server is " + strings.ReplaceAll(state, "_", " ")
}

func (m *server) setState(state string, prog *Progress) {
	m.update(func(s *Status) {
		s.State, s.Progress = state, prog
		if state != StateRunning {
			s.StartedAt = time.Time{}
		}
	})
}

func (m *server) fail(code, msg string) {
	m.update(func(s *Status) {
		s.State, s.Progress, s.StartedAt, s.Error = StateFailed, nil, time.Time{}, &Problem{Code: code, Message: msg}
	})
}

func (m *server) publish(e Event) { m.fleet.publish(e) }

// ---- configuration ----------------------------------------------------------

func (m *server) loadConfig(ctx context.Context) error {
	r, err := m.o.Store.GetPGServer(ctx, m.major)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the database server settings: %w", err)
	}
	m.mu.Lock()
	m.cfg = config{Enabled: r.Enabled, DataDir: r.DataDir, Port: r.Port, Preload: r.Preload}
	m.mu.Unlock()
	return nil
}

func (m *server) saveConfig(ctx context.Context, c config) error {
	if err := m.o.Store.PutPGServer(ctx, store.PGServer{Major: m.major, Default: m.def, Enabled: c.Enabled, DataDir: c.DataDir, Port: c.Port, Preload: c.Preload}); err != nil {
		return err
	}
	m.mu.Lock()
	m.cfg = c
	m.mu.Unlock()
	return nil
}

func (m *server) config() config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

func (m *server) superuserKeys() (key, aad string) {
	if m.def {
		return settingSuperuser, superuserAAD
	}
	return fmt.Sprintf("postgres.%d.superuser", m.major), fmt.Sprintf("postgres/%d/superuser", m.major)
}

func (m *server) superuserPassword(ctx context.Context) (string, bool, error) {
	key, aad := m.superuserKeys()
	v, err := m.o.Store.GetSetting(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	ct, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return "", false, fmt.Errorf("read the database superuser password: %w", err)
	}
	pt, err := m.o.Secrets.Open(ct, []byte(aad))
	if err != nil {
		return "", false, fmt.Errorf("read the database superuser password: %w", err)
	}
	return string(pt), true, nil
}

func (m *server) saveSuperuserPassword(ctx context.Context, pw string) error {
	key, aad := m.superuserKeys()
	ct, err := m.o.Secrets.Seal([]byte(pw), []byte(aad))
	if err != nil {
		return err
	}
	return m.o.Store.SetSetting(ctx, key, base64.StdEncoding.EncodeToString(ct))
}

// ---- lifecycle --------------------------------------------------------------

// Start loads the saved settings and, if the server is enabled, starts it
// in the background. It waits up to wait for the server to be running (so
// sites that start next can connect), then returns either way.
func (m *server) Start(ctx context.Context, wait time.Duration) error {
	if err := m.loadConfig(ctx); err != nil {
		return err
	}
	if !m.config().Enabled {
		return nil
	}
	m.opMu.Lock()
	m.startSession()
	m.opMu.Unlock()
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		switch m.Status().State {
		case StateRunning, StateFailed, StateCrashed, StateRuntimeMissing, StateOff:
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

// Close stops the server (it stays enabled and starts again with
// WISP).
func (m *server) Close() error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.stopSession()
	var err error
	if m.host.Release != nil {
		err = m.host.Release()
	}
	for _, w := range []*logs.StreamWriter{m.outW, m.errW, m.toolW} {
		w.Flush()
	}
	m.srvLog.Close()
	return err
}

// startSession runs the server in the background until stopSession. The
// caller holds opMu.
func (m *server) startSession() {
	m.mu.Lock()
	if m.closed || m.sess != nil {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	m.sess = s
	m.mu.Unlock()
	m.setState(StateInstalling, &Progress{Step: StepDownload, Received: 0, Total: -1})
	go func() {
		defer close(s.done)
		m.run(s.ctx)
		m.mu.Lock()
		if m.sess == s {
			m.sess = nil
		}
		m.mu.Unlock()
	}()
}

// stopSession stops the server and waits for it. The caller holds opMu.
func (m *server) stopSession() {
	m.mu.Lock()
	s := m.sess
	m.mu.Unlock()
	if s == nil {
		return
	}
	s.cancel()
	<-s.done
}

// ---- operations ---------------------------------------------------------

// Enable checks dataDir and port (empty and 0 mean the last values, else
// the defaults), saves them and starts the server in the background:
// download, runtime check, cluster creation when the folder is empty, then
// start. Valid while off, failed, runtime_missing or crashed.
func (m *server) Enable(ctx context.Context, dataDir string, port int) (Status, error) {
	if err := m.notMoving(); err != nil {
		return m.Status(), err
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	cur := m.Status()
	switch cur.State {
	case StateOff, StateFailed, StateRuntimeMissing, StateCrashed:
	default:
		return cur, invalidState("The database server is already on.")
	}
	c := m.config()
	if dataDir == "" {
		dataDir = c.DataDir
	}
	if dataDir == "" {
		dataDir = m.defaultDataDir()
	}
	if port == 0 {
		port = c.Port
	}
	if port == 0 {
		port = DefaultPort
	}
	dir, ferr := m.checkDataDir(dataDir, false)
	perr := m.checkPort(port)
	if ferr != nil || perr != nil {
		return cur, joinFieldErrors(ferr, perr)
	}
	m.stopSession() // a crashed session has ended already; this is cheap
	if err := m.saveConfig(ctx, config{Enabled: true, DataDir: dir, Port: port, Preload: c.Preload}); err != nil {
		return cur, err
	}
	m.update(func(s *Status) { s.Error, s.Runtime, s.Crash, s.Restarts = nil, nil, nil, 0 })
	m.startSession()
	return m.Status(), nil
}

// joinFieldErrors merges a data folder and a port refusal into one error
// with both fields.
func joinFieldErrors(errs ...*Error) error {
	var out *Error
	for _, e := range errs {
		if e == nil {
			continue
		}
		if out == nil {
			c := *e
			c.Fields = map[string]string{}
			for k, v := range e.Fields {
				c.Fields[k] = v
			}
			out = &c
			continue
		}
		for k, v := range e.Fields {
			out.Fields[k] = v
		}
		if e.Kind == KindInvalidInput {
			out.Kind = KindInvalidInput // a bad folder outranks a busy port
		}
	}
	return out
}

// Disable stops the server and leaves the data folder as it is.
func (m *server) Disable(ctx context.Context) (Status, error) {
	if err := m.notMoving(); err != nil {
		return m.Status(), err
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	cur := m.Status()
	if cur.State == StateOff || cur.State == StateMoving {
		return cur, invalidState(map[bool]string{true: "The database server is already off.", false: "Wait until the data folder has moved."}[cur.State == StateOff])
	}
	c := m.config()
	c.Enabled = false
	if err := m.saveConfig(ctx, c); err != nil {
		return cur, err
	}
	m.setState(StateStopping, nil)
	m.stopSession()
	if m.host.Release != nil {
		if err := m.host.Release(); err != nil {
			m.log.Warn("stop the database server's worker", "err", err)
		}
	}
	m.update(func(s *Status) {
		*s = Status{State: StateOff, DefaultDataDir: s.DefaultDataDir, DefaultPort: s.DefaultPort}
	})
	m.mu.Lock()
	m.measured = map[string]dbStat{}
	m.mu.Unlock()
	return m.Status(), nil
}

// Restart stops and starts the server and clears the crash count.
func (m *server) Restart(ctx context.Context) (Status, error) {
	if err := m.notMoving(); err != nil {
		return m.Status(), err
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	cur := m.Status()
	switch cur.State {
	case StateRunning, StateStarting, StateCrashed:
	default:
		return cur, invalidState("The database server can't be restarted right now.")
	}
	m.setState(StateStopping, nil)
	m.stopSession()
	m.update(func(s *Status) { s.Crash, s.Restarts, s.Error = nil, 0, nil })
	m.startSession()
	return m.Status(), nil
}

// notMoving refuses an operation while a move holds opMu (so the request
// does not wait for the whole copy).
func (m *server) notMoving() error {
	if m.Status().State == StateMoving {
		return invalidState("Wait until the data folder has moved.")
	}
	return nil
}

// ---- data folder checks -----------------------------------------------------

// checkDataDir validates a data folder: a full path on a local fixed disk,
// not a drive root nor inside Windows; missing, empty, or (unless
// mustBeEmpty) a PostgreSQL 18 data folder. It returns the cleaned path.
func (m *server) checkDataDir(dir string, mustBeEmpty bool) (string, *Error) {
	bad := func(msg string) (string, *Error) { return "", fieldError("dataDir", msg) }
	dir = strings.TrimSpace(dir)
	if !filepath.IsAbs(dir) || strings.HasPrefix(dir, `\\`) {
		return bad("Enter a full folder path on this PC, such as " + m.defaultDataDir() + ".")
	}
	dir = filepath.Clean(dir)
	vol := filepath.VolumeName(dir)
	if len(vol) != 2 || vol[1] != ':' {
		return bad("Use a folder on a local drive with a letter.")
	}
	if dir == vol+`\` {
		return bad("Use a folder, not the whole drive.")
	}
	if rel, err := filepath.Rel(windowsDir(), dir); err == nil && rel != ".." && !strings.HasPrefix(rel, `..\`) {
		return bad("The folder can't be inside the Windows folder.")
	}
	if !m.o.FixedDisk(vol) {
		return bad("Use a folder on a fixed disk in this PC, not a removable, network or virtual drive.")
	}
	fi, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return dir, nil
	case err != nil:
		return bad("WISP can't open this folder.")
	case !fi.IsDir():
		return bad("This is a file, not a folder.")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return bad("WISP can't open this folder.")
	}
	if len(entries) == 0 {
		return dir, nil
	}
	if !mustBeEmpty {
		if v, err := os.ReadFile(filepath.Join(dir, "PG_VERSION")); err == nil && strings.TrimSpace(string(v)) == strconv.Itoa(m.major) {
			return dir, nil
		}
		return bad("Choose an empty folder, or one WISP used before.")
	}
	return bad("Choose an empty folder.")
}

func (m *server) checkPort(port int) *Error {
	msg := ""
	switch {
	case port < 1024 || port > 65535:
		return fieldError("port", "Use a port from 1024 to 65535.")
	case m.o.ReservedPorts != nil && contains(m.o.ReservedPorts(), port):
		return fieldError("port", "WISP already uses this port. Choose another one.")
	case m.fleet.portUsedByOther(m.major, port):
		return fieldError("port", "Another of WISP's PostgreSQL servers uses this port. Choose another one.")
	}
	if err := m.o.CheckPort(port); err != nil {
		msg = "Another program is already using this port."
		if holder := proxy.PortHolder(port); holder != "" {
			msg = holder + " is already using this port."
		}
		return &Error{Kind: KindPortInUse, Field: "port", Message: msg, Fields: map[string]string{"port": msg}}
	}
	return nil
}

func contains(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// ---- running the server -------------------------------------------------

// env is the environment of every PostgreSQL process: built from scratch,
// with the build's bin first on PATH and TEMP inside the run folder.
func (m *server) env(bin string, extra ...string) []string {
	sys := windowsDir()
	e := proc.NewEnv()
	e.Set("SystemRoot", sys)
	e.Set("windir", sys)
	e.Set("ComSpec", filepath.Join(sys, "System32", "cmd.exe"))
	e.Set("PATH", strings.Join([]string{bin, filepath.Join(sys, "System32"), sys}, ";"))
	e.Set("TEMP", m.tempDir)
	e.Set("TMP", m.tempDir)
	e.Set("PGSYSCONFDIR", m.runDir)
	for _, kv := range extra {
		k, v, _ := strings.Cut(kv, "=")
		e.Set(k, v)
	}
	return e.Slice()
}

// run is one session: install, check, initialise, then supervise until ctx
// ends. It leaves the state off, failed, runtime_missing or crashed (or as
// set by the operation that ended it).
func (m *server) run(ctx context.Context) {
	c := m.config()
	m.setState(StateInstalling, &Progress{Step: StepDownload, Received: 0, Total: -1})
	pg, err := m.o.Tools.EnsurePostgresMajor(ctx, m.major, func(p tools.Progress) {
		step := map[string]string{tools.PhaseDownload: StepDownload, tools.PhaseVerify: StepVerify, tools.PhaseUnpack: StepExtract}[p.Phase]
		if step == "" {
			return
		}
		pr := &Progress{Step: step, Received: -1, Total: -1}
		if step == StepDownload {
			pr.Received, pr.Total = p.Done, p.Total
		}
		m.update(func(s *Status) { s.Progress = pr })
	})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		m.log.Warn("download PostgreSQL", "err", err)
		m.fail(ProblemDownload, "The download did not finish. Check the internet connection and try again.")
		return
	}
	if missing := m.o.MissingRuntime(); len(missing) > 0 || m.runtimeBroken(ctx, pg) {
		if len(missing) == 0 {
			missing = append([]string{}, runtimeDLLs...)
		}
		m.update(func(s *Status) {
			s.State, s.Progress = StateRuntimeMissing, nil
			s.Runtime = &Runtime{DownloadURL: RuntimeDownloadURL, Missing: missing}
		})
		return
	}
	if m.host.RefuseAdmin && windows.GetCurrentProcessToken().IsElevated() {
		m.fail(ProblemStart, "The database server can't run with administrator rights. Start WISP without \"Run as administrator\", or install it as a service.")
		return
	}
	if err := m.prepareFolders(c.DataDir); err != nil {
		m.log.Warn("prepare the database folders", "dir", c.DataDir, "err", err)
		m.fail(ProblemFolder, "WISP can't use the data folder "+c.DataDir+".")
		return
	}
	if _, err := os.Stat(filepath.Join(c.DataDir, "PG_VERSION")); err != nil {
		if err := m.initCluster(ctx, pg, c); err != nil {
			if ctx.Err() != nil {
				return
			}
			m.log.Warn("create the database cluster", "err", err)
			m.fail(ProblemInit, "Setting up the database server failed. Details are in "+m.o.Layout.PostgresLog()+".")
			return
		}
	} else if _, ok, err := m.superuserPassword(ctx); err != nil || !ok {
		m.fail(ProblemSignIn, "This data folder belongs to a database server WISP can't sign in to. Choose an empty folder.")
		return
	}
	if err := m.fleet.reapplyPacks(ctx, m, pg); err != nil {
		m.log.Warn("put the extension packs back into the build", "err", err)
	}
	m.supervise(ctx, pg, c)
}

// runtimeBroken runs "postgres --version": a missing or old runtime DLL
// makes it fail to load (spike S2, finding B).
func (m *server) runtimeBroken(ctx context.Context, pg tools.Postgres) bool {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := m.client.Run(cctx, pg.Exe("postgres"), []string{"--version"}, m.env(pg.Bin), "")
	if err != nil {
		return false // cannot tell; the start will report it
	}
	return runtimeExitCode(res.Code)
}

func (m *server) prepareFolders(dataDir string) error {
	for _, d := range []string{m.runDir, m.tempDir, dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if m.host.Prepare != nil {
		return m.host.Prepare(dataDir)
	}
	return nil
}

// initCluster runs initdb as the server's account with the superuser
// password in a short-lived file in the account's own temp folder (initdb
// takes it no other way without a prompt).
func (m *server) initCluster(ctx context.Context, pg tools.Postgres, c config) error {
	m.setState(StateInitializing, &Progress{Step: StepInit, Received: -1, Total: -1})
	pw := NewPassword(32)
	if err := m.saveSuperuserPassword(ctx, pw); err != nil {
		return err
	}
	pwFile := filepath.Join(m.tempDir, "init-"+NewPassword(12)+".txt")
	if err := os.WriteFile(pwFile, []byte(pw+"\n"), 0o600); err != nil {
		return err
	}
	defer os.Remove(pwFile)
	args := []string{"-D", c.DataDir, "-U", SuperUser, "--pwfile=" + pwFile, "-A", "scram-sha-256", "-E", "UTF8",
		"--locale-provider=builtin", "--builtin-locale=C.UTF-8", "--locale=C", "--no-instructions",
		"-c", fmt.Sprintf("port=%d", c.Port), "-c", "listen_addresses=localhost"}
	st, err := proc.Run(ctx, m.host.Runner, proc.Spec{Site: m.host.Site, Path: pg.Exe("initdb"), Args: args,
		Dir: m.runDir, Env: m.env(pg.Bin), Stdout: m.toolW, Stderr: m.toolW})
	if err != nil {
		return err
	}
	if st.Code != 0 {
		return fmt.Errorf("initdb exited with code %d", st.Code)
	}
	return nil
}

// supervise starts the server, waits while it runs and restarts it after a
// crash with backoff; five failures in two minutes mark it crashed.
func (m *server) supervise(ctx context.Context, pg tools.Postgres, c config) {
	var failures []time.Time
	for {
		m.setState(StateStarting, &Progress{Step: StepStart, Received: -1, Total: -1})
		p, err := m.startServer(ctx, pg, c)
		code := -1
		if err == nil {
			m.mu.Lock()
			m.proc = p
			m.mu.Unlock()
			m.update(func(s *Status) { s.State, s.Progress, s.StartedAt = StateRunning, nil, time.Now() })
			statsDone := make(chan struct{})
			sctx, stopStats := context.WithCancel(ctx)
			go func() { defer close(statsDone); m.statsLoop(sctx, pg, c) }()
			select {
			case <-ctx.Done():
				stopStats()
				<-statsDone
				m.stopServer(pg, c, p)
				m.mu.Lock()
				m.proc = nil
				m.mu.Unlock()
				return
			case <-p.Done():
			}
			stopStats()
			<-statsDone
			m.mu.Lock()
			m.proc = nil
			m.mu.Unlock()
			st, _ := p.Wait(context.Background())
			code = st.Code
			m.log.Warn("database server exited", "code", code)
			m.srvLog.WriteLine("system", fmt.Sprintf("WISP: server exited with code %d", code))
		} else {
			if ctx.Err() != nil {
				return
			}
			var pe *Problem
			if errors.As(err, &pe) {
				m.fail(pe.Code, pe.Message)
				return
			}
			m.log.Warn("start the database server", "err", err)
			m.srvLog.WriteLine("system", "WISP: start failed: "+err.Error())
		}
		if n, err := killOrphans(pg.Exe("postgres")); n > 0 || err != nil {
			m.log.Info("ended leftover postgres.exe processes", "count", n, "err", err)
		}
		now := time.Now()
		failures = append(failures, now)
		for len(failures) > 0 && now.Sub(failures[0]) > 2*time.Minute {
			failures = failures[1:]
		}
		if len(failures) >= 5 {
			m.update(func(s *Status) {
				s.State, s.Progress, s.StartedAt = StateCrashed, nil, time.Time{}
				s.Crash = &Crash{ExitCode: code, At: now, Count: len(failures)}
			})
			return
		}
		wait := m.o.Backoff(len(failures))
		m.update(func(s *Status) {
			s.State, s.Progress, s.StartedAt = StateStarting, nil, time.Time{}
			s.Restarts++
			s.Crash = &Crash{ExitCode: code, At: now, Count: len(failures), RetryAt: now.Add(wait)}
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// startServer starts postgres.exe directly (SPEC section 9 step 5) after
// removing a stale postmaster.pid and leftover processes, then confirms
// readiness itself: postmaster.pid names this process and says ready,
// pg_isready answers, and the superuser can sign in.
func (m *server) startServer(ctx context.Context, pg tools.Postgres, c config) (proc.Process, error) {
	exe := pg.Exe("postgres")
	if n, err := killOrphans(exe); n > 0 || err != nil {
		m.log.Info("ended leftover postgres.exe processes before start", "count", n, "err", err)
	}
	if _, err := removeStalePidFile(c.DataDir, exe); err != nil {
		return nil, err
	}
	if err := m.prepareFolders(c.DataDir); err != nil {
		return nil, &Problem{Code: ProblemFolder, Message: "WISP can't use the data folder " + c.DataDir + "."}
	}
	if err := m.o.CheckPort(c.Port); err != nil {
		return nil, fmt.Errorf("port %d is taken: %w", c.Port, err)
	}
	pw, ok, err := m.superuserPassword(ctx)
	if err != nil || !ok {
		return nil, &Problem{Code: ProblemSignIn, Message: "WISP can't sign in to the database server."}
	}
	args := []string{"-D", c.DataDir, "-p", fmt.Sprint(c.Port), "-c", "listen_addresses=localhost"}
	if c.Preload != "" {
		args = append(args, "-c", "shared_preload_libraries="+c.Preload)
	}
	p, err := m.host.Runner.Start(ctx, proc.Spec{Site: m.host.Site, Path: exe,
		Args: args,
		Dir:  m.runDir, Env: m.env(pg.Bin),
		Stdout: m.outW, Stderr: m.errW})
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(m.o.ReadyTimeout)
	for {
		select {
		case <-p.Done():
			st, _ := p.Wait(context.Background())
			return nil, fmt.Errorf("postgres.exe exited with code %d while starting", st.Code)
		case <-ctx.Done():
			m.stopServer(pg, c, p)
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if pf, ok := readPidFile(c.DataDir); ok && pf.PID == p.PID() && pf.Status == "ready" {
			if res, err := m.client.Run(ctx, pg.Exe("pg_isready"), []string{"-h", "localhost", "-p", fmt.Sprint(c.Port), "-t", "5"}, m.env(pg.Bin), ""); err == nil && res.Code == 0 {
				res, err := m.psql(ctx, pg, c.Port, pw, "postgres", "SELECT 1;")
				if err == nil {
					return p, nil
				}
				if strings.Contains(res.Stderr, "password authentication failed") {
					m.stopServer(pg, c, p)
					return nil, &Problem{Code: ProblemSignIn, Message: "This data folder belongs to a database server WISP can't sign in to. Choose an empty folder."}
				}
			}
		}
		if time.Now().After(deadline) {
			m.stopServer(pg, c, p)
			return nil, fmt.Errorf("the server was not ready within %s", m.o.ReadyTimeout)
		}
	}
}

func (p *Problem) Error() string { return p.Code + ": " + p.Message }

// stopServer stops p with pg_ctl stop -m fast (run as the server's
// account), escalating to -m immediate and finally ending the job.
func (m *server) stopServer(pg tools.Postgres, c config, p proc.Process) {
	m.setState(StateStopping, nil)
	for _, mode := range []string{"fast", "immediate"} {
		wait := m.o.StopTimeout
		if mode == "immediate" {
			wait = 10 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), wait+5*time.Second)
		st, err := proc.Run(ctx, m.host.Runner, proc.Spec{Site: m.host.Site, Path: pg.Exe("pg_ctl"),
			Args: []string{"stop", "-D", c.DataDir, "-m", mode, "-w", "-t", fmt.Sprint(int(wait.Seconds()))},
			Dir:  m.runDir, Env: m.env(pg.Bin), Stdout: m.toolW, Stderr: m.toolW})
		cancel()
		if err != nil || st.Code != 0 {
			m.log.Warn("pg_ctl stop", "mode", mode, "code", st.Code, "err", err)
		}
		select {
		case <-p.Done():
			killOrphans(pg.Exe("postgres"))
			return
		case <-time.After(wait):
		}
	}
	m.log.Warn("database server did not stop; ending it")
	p.Terminate()
	<-p.Done()
	killOrphans(pg.Exe("postgres"))
}

// psql runs SQL (on standard input) as role against db. The password is
// in the child's environment only.
func (m *server) psql(ctx context.Context, pg tools.Postgres, port int, password, db, sql string) (Result, error) {
	return m.psqlAs(ctx, pg, port, SuperUser, password, db, sql)
}

// psqlFirst runs a single statement via psql -X -c without prepending any
// SET statement (required by TimescaleDB for ALTER EXTENSION UPDATE, which
// must be the very first statement in a fresh session).
func (m *server) psqlFirst(ctx context.Context, pg tools.Postgres, port int, password, db, stmt string) (Result, error) {
	cctx, cancel := context.WithTimeout(ctx, clientTimeout)
	defer cancel()
	args := []string{"-X", "-w", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-h", "localhost", "-p", fmt.Sprint(port),
		"-U", SuperUser, "-d", db, "-c", stmt}
	res, err := m.client.Run(cctx, pg.Exe("psql"), args, m.env(pg.Bin, "PGPASSWORD="+password, "PGCONNECT_TIMEOUT=5", "PGCLIENTENCODING=UTF8"), "")
	if err != nil {
		return res, err
	}
	if res.Code != 0 {
		return res, fmt.Errorf("psql exited with code %d: %s", res.Code, firstLine(res.Stderr))
	}
	return res, nil
}

func (m *server) psqlAs(ctx context.Context, pg tools.Postgres, port int, role, password, db, sql string) (Result, error) {
	cctx, cancel := context.WithTimeout(ctx, clientTimeout)
	defer cancel()
	args := []string{"-X", "-w", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-h", "localhost", "-p", fmt.Sprint(port),
		"-U", role, "-d", db, "-f", "-"}
	res, err := m.client.Run(cctx, pg.Exe("psql"), args, m.env(pg.Bin, "PGPASSWORD="+password, "PGCONNECT_TIMEOUT=5", "PGCLIENTENCODING=UTF8"),
		"SET standard_conforming_strings = on;\n"+sql)
	if err != nil {
		return res, err
	}
	if res.Code != 0 {
		return res, fmt.Errorf("psql exited with code %d: %s", res.Code, firstLine(res.Stderr))
	}
	return res, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
