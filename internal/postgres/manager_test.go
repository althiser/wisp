//go:build windows

package postgres

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"wisp/internal/paths"
	"wisp/internal/proc"
	"wisp/internal/secrets"
	"wisp/internal/store"
	"wisp/internal/tools"
)

// ---- fakes ----------------------------------------------------------------

type fakeTools struct {
	dir       string
	installed bool
	fail      bool
}

func (f *fakeTools) pg() tools.Postgres {
	return tools.Postgres{Version: tools.PostgresVersion, Dir: f.dir, Bin: filepath.Join(f.dir, "bin")}
}
func (f *fakeTools) InstalledPostgres() (tools.Postgres, bool) { return f.pg(), f.installed }
func (f *fakeTools) EnsurePostgres(_ context.Context, report tools.ProgressFunc) (tools.Postgres, error) {
	if f.fail {
		return tools.Postgres{}, errors.New("network down")
	}
	if !f.installed {
		for i := int64(0); i <= 4; i++ {
			report(tools.Progress{Tool: "postgres", Phase: tools.PhaseDownload, Done: i * 10, Total: 40})
		}
		report(tools.Progress{Phase: tools.PhaseVerify})
		report(tools.Progress{Phase: tools.PhaseUnpack})
		report(tools.Progress{Phase: tools.PhaseDone})
		f.installed = true
	}
	return f.pg(), nil
}

// The manager asks by major version; this fake only has the default one.
func (f *fakeTools) InstalledPostgresMajor(major int) (tools.Postgres, bool) {
	if major != tools.PostgresMajor {
		return tools.Postgres{}, false
	}
	return f.InstalledPostgres()
}
func (f *fakeTools) EnsurePostgresMajor(ctx context.Context, major int, report tools.ProgressFunc) (tools.Postgres, error) {
	if major != tools.PostgresMajor {
		return tools.Postgres{}, errors.New("not offered")
	}
	return f.EnsurePostgres(ctx, report)
}

type fakeProc struct {
	pid  int
	done chan struct{}
	once sync.Once
	code int
}

func (p *fakeProc) exit(code int) {
	p.once.Do(func() { p.code = code; close(p.done) })
}
func (p *fakeProc) PID() int              { return p.pid }
func (p *fakeProc) Done() <-chan struct{} { return p.done }
func (p *fakeProc) Wait(ctx context.Context) (proc.ExitStatus, error) {
	select {
	case <-p.done:
		return proc.ExitStatus{Code: p.code}, nil
	case <-ctx.Done():
		return proc.ExitStatus{}, ctx.Err()
	}
}
func (p *fakeProc) Terminate() error           { p.exit(1); return nil }
func (p *fakeProc) Stats() (proc.Stats, error) { return proc.Stats{}, nil }

// fakeCluster plays initdb, postgres, pg_ctl, pg_isready and psql.
type fakeCluster struct {
	t  *testing.T
	mu sync.Mutex

	nextPID   int
	server    *fakeProc
	port      string   // of the last started server
	startArgs []string // postgres.exe's arguments at the last start
	dataDir   string
	sites     []string // proc.Spec.Site of every process
	initArgs  []string
	pwFile    string
	pwSeen    string
	stops     []string // pg_ctl stop modes
	sql       []string
	dbs       map[string]bool
	roles     map[string]bool
	password  string // what initdb was given; psql must send it

	runtimeCode int    // exit code of postgres --version
	failStartIn string // postgres.exe exits at once for this data folder
	rejectAuth  bool
	failStarts  int    // the next n starts exit at once with code 3
	failSQL     string // psql fails when a statement contains this
}

func newFakeCluster(t *testing.T) *fakeCluster {
	return &fakeCluster{t: t, nextPID: 999000, dbs: map[string]bool{}, roles: map[string]bool{}}
}

func argAfter(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return v
		}
	}
	return ""
}

func (c *fakeCluster) Start(_ context.Context, spec proc.Spec) (proc.Process, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sites = append(c.sites, spec.Site)
	c.nextPID += 4
	p := &fakeProc{pid: c.nextPID, done: make(chan struct{})}
	switch filepath.Base(spec.Path) {
	case "initdb.exe":
		c.initArgs = spec.Args
		c.pwFile = argAfter(spec.Args, "--pwfile")
		b, err := os.ReadFile(c.pwFile)
		if err != nil {
			p.exit(1)
			return p, nil
		}
		c.password = strings.TrimSpace(string(b))
		dir := argAfter(spec.Args, "-D")
		major := "18"
		if n := majorOfExe(spec.Path); n > 0 {
			major = strconv.Itoa(n) // the fleet tests' builds are in tools\postgres\<major>
		}
		os.WriteFile(filepath.Join(dir, "PG_VERSION"), []byte(major+"\n"), 0o600)
		p.exit(0)
	case "postgres.exe":
		dir := argAfter(spec.Args, "-D")
		if _, err := os.Stat(filepath.Join(dir, "postmaster.pid")); err == nil {
			p.exit(1) // like the real one: lock file exists
			return p, nil
		}
		if dir == c.failStartIn || c.failStarts > 0 {
			if c.failStarts > 0 {
				c.failStarts--
			}
			p.exit(3)
			return p, nil
		}
		c.dataDir, c.server, c.port, c.startArgs = dir, p, argAfter(spec.Args, "-p"), spec.Args
		os.WriteFile(filepath.Join(dir, "postmaster.pid"), []byte(fmt.Sprintf("%d\n%s\n0\n%s\n\nlocalhost\n\nready   \n", p.pid, dir, argAfter(spec.Args, "-p"))), 0o600)
		go func() {
			<-p.done
			os.Remove(filepath.Join(dir, "postmaster.pid"))
		}()
	case "pg_ctl.exe":
		c.stops = append(c.stops, argAfter(spec.Args, "-m"))
		if c.server != nil {
			c.server.exit(0)
			c.server = nil
		}
		p.exit(0)
	default:
		c.t.Errorf("unexpected program %s", spec.Path)
		p.exit(1)
	}
	return p, nil
}

// crash makes the running server exit by itself.
func (c *fakeCluster) crash(code int) {
	c.mu.Lock()
	s := c.server
	c.server = nil
	c.mu.Unlock()
	if s != nil {
		s.exit(code)
	}
}

func (c *fakeCluster) env(env []string, k string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, k+"="); ok {
			return v
		}
	}
	return ""
}

var createRE = regexp.MustCompile(`^CREATE DATABASE "([a-z0-9_]+)"`)
var dropRE = regexp.MustCompile(`^DROP DATABASE IF EXISTS "([a-z0-9_]+)"`)
var createRoleRE = regexp.MustCompile(`^CREATE ROLE "([a-z0-9_]+)"`)
var dropRoleRE = regexp.MustCompile(`^DROP ROLE IF EXISTS "([a-z0-9_]+)"`)

func (c *fakeCluster) Run(_ context.Context, exe string, args, env []string, stdin string) (Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range args {
		if strings.Contains(a, "PASSWORD") || (c.password != "" && strings.Contains(a, c.password)) {
			c.t.Errorf("secret on a command line: %q", a)
		}
	}
	switch filepath.Base(exe) {
	case "postgres.exe":
		return Result{Code: c.runtimeCode}, nil
	case "pg_isready.exe":
		if c.server == nil {
			return Result{Code: 2}, nil
		}
		return Result{}, nil
	case "psql.exe":
		if c.server == nil {
			return Result{Code: 2, Stderr: "connection refused"}, nil
		}
		if c.rejectAuth || c.env(env, "PGPASSWORD") != c.password {
			return Result{Code: 2, Stderr: `psql: error: FATAL:  password authentication failed for user "postgres"`}, nil
		}
		c.sql = append(c.sql, stdin)
		var stdout strings.Builder
		for _, stmt := range strings.Split(stdin, "\n") {
			if c.failSQL != "" && strings.Contains(stmt, c.failSQL) {
				return Result{Code: 3, Stdout: stdout.String(), Stderr: "ERROR: boom"}, nil
			}
			if m := createRoleRE.FindStringSubmatch(stmt); m != nil {
				if c.roles[m[1]] {
					return Result{Code: 3, Stdout: stdout.String(), Stderr: "ERROR: role already exists"}, nil
				}
				c.roles[m[1]] = true
			}
			if m := createRE.FindStringSubmatch(stmt); m != nil {
				if c.dbs[m[1]] {
					return Result{Code: 3, Stdout: stdout.String(), Stderr: "ERROR: database already exists"}, nil
				}
				c.dbs[m[1]] = true
			}
			if m := dropRE.FindStringSubmatch(stmt); m != nil {
				delete(c.dbs, m[1])
			}
			if m := dropRoleRE.FindStringSubmatch(stmt); m != nil {
				delete(c.roles, m[1])
			}
			if marker, ok := strings.CutPrefix(stmt, `\echo `); ok {
				stdout.WriteString(marker + "\r\n")
			}
		}
		if strings.Contains(stdin, "pg_database_size") {
			out := "postgres|7000000|1\n"
			for db := range c.dbs {
				out += db + "|8716288|3\n"
			}
			return Result{Stdout: out}, nil
		}
		if stdout.Len() != 0 {
			return Result{Stdout: stdout.String()}, nil
		}
		return Result{Stdout: "1\n"}, nil
	}
	c.t.Errorf("unexpected client program %s", exe)
	return Result{Code: 1}, nil
}

type fakeEnv struct {
	mu   sync.Mutex
	vars map[string]map[string]string
	st   *store.Store
}

func (e *fakeEnv) SetVar(_ context.Context, site, k, v string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.vars[site] == nil {
		e.vars[site] = map[string]string{}
	}
	e.vars[site][k] = v
	return nil
}

func (e *fakeEnv) SetVarForSite(ctx context.Context, site string, siteID int64, k, v string) error {
	s, err := e.st.GetSiteByName(ctx, site)
	if err != nil {
		return err
	}
	if s.ID != siteID {
		return store.ErrNotFound
	}
	return e.SetVar(ctx, site, k, v)
}

func (e *fakeEnv) CommitDatabaseMove(ctx context.Context, move store.DatabaseMove, url string) error {
	if err := e.st.CommitDatabaseMove(ctx, move, store.EnvPatch{SiteID: move.Source.SiteID}); err != nil {
		return err
	}
	return e.SetVar(ctx, move.Site, move.Source.EnvKey, url)
}

func (e *fakeEnv) GetVar(_ context.Context, site, k string) (string, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v, ok := e.vars[site][k]
	return v, ok, nil
}
func (e *fakeEnv) DeleteVar(_ context.Context, site, k string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.vars[site], k)
	return nil
}

type harness struct {
	t        *testing.T
	m        *Manager
	c        *fakeCluster
	tools    *fakeTools
	env      *fakeEnv
	st       *store.Store
	layout   paths.Layout
	missing  []string
	busy     map[int]bool
	prepared []string
}

func newHarness(t *testing.T, edit ...func(*Options)) *harness {
	t.Helper()
	root := t.TempDir()
	l, _ := paths.New(root)
	l.EnsureBase()
	st, err := store.Open(context.Background(), l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := make([]byte, 32)
	rand.Read(key)
	box, _ := secrets.NewBox(key)
	h := &harness{t: t, c: newFakeCluster(t), tools: &fakeTools{dir: filepath.Join(root, "tools", "postgres", "x")},
		env: &fakeEnv{vars: map[string]map[string]string{}, st: st}, st: st, layout: l, busy: map[int]bool{}}
	o := Options{Layout: l, Store: st, Secrets: box, Tools: h.tools, Env: h.env, Client: h.c,
		Host: Host{Runner: h.c, Site: "postgres", Prepare: func(d string) error {
			h.prepared = append(h.prepared, d)
			return nil
		}},
		ReservedPorts: func() []int { return []int{80, 7080} },
		CheckPort: func(p int) error {
			if h.busy[p] {
				return errors.New("in use")
			}
			return nil
		},
		MissingRuntime: func() []string { return h.missing },
		FixedDisk:      func(string) bool { return true },
		ReadyTimeout:   5 * time.Second, StopTimeout: 2 * time.Second, StatsEvery: 50 * time.Millisecond,
		Backoff: func(int) time.Duration { return 10 * time.Millisecond },
	}
	for _, e := range edit {
		e(&o)
	}
	m, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	h.m = m
	t.Cleanup(func() { m.Close() })
	return h
}

func (h *harness) waitState(want string) Status {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := h.m.Status(); s.State == want {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("state %q, want %q (error %+v)", h.m.Status().State, want, h.m.Status().Error)
	return Status{}
}

func (h *harness) site(name string) store.Site {
	s, err := h.st.CreateSite(context.Background(), store.Site{Name: name, Type: store.SiteNext, SourceKind: store.SourceLocal,
		SourceLocation: `C:\src\` + name, Enabled: true}, store.PortRange{})
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

// ---- tests ----------------------------------------------------------------

func TestEnableValidation(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "f")
	os.WriteFile(file, []byte("x"), 0o600)
	full := t.TempDir()
	os.WriteFile(filepath.Join(full, "x"), nil, 0o600)
	for _, c := range []struct {
		dir  string
		port int
		kind string
		want []string
	}{
		{`relative\dir`, 5433, KindInvalidInput, []string{"dataDir"}},
		{`\\nas\share\pg`, 5433, KindInvalidInput, []string{"dataDir"}},
		{`C:\`, 5433, KindInvalidInput, []string{"dataDir"}},
		{filepath.Join(windowsDir(), "pg"), 5433, KindInvalidInput, []string{"dataDir"}},
		{file, 5433, KindInvalidInput, []string{"dataDir"}},
		{full, 5433, KindInvalidInput, []string{"dataDir"}},
		{t.TempDir(), 80, KindInvalidInput, []string{"port"}},
		{t.TempDir(), 99, KindInvalidInput, []string{"port"}},
		{t.TempDir(), 5432, KindPortInUse, []string{"port"}},
		{full, 5432, KindInvalidInput, []string{"dataDir", "port"}},
	} {
		h.busy[5432] = true
		_, err := h.m.Enable(ctx, c.dir, c.port)
		var e *Error
		if !errors.As(err, &e) || e.Kind != c.kind {
			t.Errorf("%s %d: %v", c.dir, c.port, err)
			continue
		}
		var got []string
		for k := range e.Fields {
			got = append(got, k)
		}
		slices.Sort(got)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s %d: fields %v, want %v", c.dir, c.port, e.Fields, c.want)
		}
	}
	if s := h.m.Status(); s.State != StateOff || s.DataDir != "" {
		t.Fatalf("refused enable changed state: %+v", s)
	}
	// A removable disk is refused.
	h2 := newHarness(t, func(o *Options) { o.FixedDisk = func(string) bool { return false } })
	if _, err := h2.m.Enable(ctx, t.TempDir(), 5433); err == nil {
		t.Fatal("non-fixed disk accepted")
	}
}

func TestEnableCreateDropDisable(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	events, cancel := h.m.Subscribe(1000)
	defer cancel()
	data := filepath.Join(t.TempDir(), "pgdata")
	if _, err := h.m.Enable(ctx, data, 5544); err != nil {
		t.Fatal(err)
	}
	s := h.waitState(StateRunning)
	if s.Port != 5544 || s.DataDir != data || s.Version != tools.PostgresVersion || s.StartedAt.IsZero() {
		t.Fatalf("status %+v", s)
	}
	// initdb: the brief's flags, and the password file is gone.
	args := strings.Join(h.c.initArgs, " ")
	for _, want := range []string{"-A scram-sha-256", "-E UTF8", "--locale=C", "--builtin-locale=C.UTF-8", "-c listen_addresses=localhost", "-c port=5544", "-U postgres"} {
		if !strings.Contains(args, want) {
			t.Errorf("initdb args lack %q: %s", want, args)
		}
	}
	if _, err := os.Stat(h.c.pwFile); !os.IsNotExist(err) {
		t.Errorf("password file left behind: %v", err)
	}
	for _, site := range h.c.sites {
		if site != "postgres" {
			t.Errorf("a server process ran outside the host's account: %q", site)
		}
	}
	if len(h.prepared) == 0 || h.prepared[0] != data {
		t.Errorf("folders not prepared: %v", h.prepared)
	}
	// Events: installing with download progress, then running.
	var states []string
	sawDownload := false
	for len(events) > 0 {
		ev := <-events
		if ev.Kind == EventPostgres {
			if len(states) == 0 || states[len(states)-1] != ev.Status.State {
				states = append(states, ev.Status.State)
			}
			if ev.Status.Progress != nil && ev.Status.Progress.Step == StepDownload && ev.Status.Progress.Total == 40 {
				sawDownload = true
			}
		}
	}
	if !sawDownload || !slices.Contains(states, StateInstalling) || !slices.Contains(states, StateInitializing) || states[len(states)-1] != StateRunning {
		t.Fatalf("states %v, download %v", states, sawDownload)
	}

	shop := h.site("my-shop")
	_ = shop
	if _, err := h.m.CreateDatabase(ctx, "my-shop", "1BAD"); err == nil {
		t.Fatal("bad variable name accepted")
	}
	if _, err := h.m.CreateDatabase(ctx, "my-shop", "PATH"); err == nil {
		t.Fatal("reserved variable name accepted")
	}
	h.env.SetVar(ctx, "my-shop", "OTHER_URL", "x")
	if _, err := h.m.CreateDatabase(ctx, "my-shop", "OTHER_URL"); err == nil {
		t.Fatal("existing variable overwritten")
	}
	// The site's own DATABASE_URL is replaced only when asked to.
	h.env.SetVar(ctx, "my-shop", "DATABASE_URL", "postgres://me:hunter2@10.0.0.249:5432/app")
	_, err := h.m.CreateDatabase(ctx, "my-shop", "")
	var pe *Error
	if !errors.As(err, &pe) || pe.Kind != KindVariableExists || pe.Fields["envKey"] == "" || strings.Contains(pe.Message, "hunter2") || strings.Contains(pe.Message, "10.0.0.249") {
		t.Fatalf("own DATABASE_URL: %v", err)
	}
	if v, _, _ := h.env.GetVar(ctx, "my-shop", "DATABASE_URL"); v != "postgres://me:hunter2@10.0.0.249:5432/app" {
		t.Fatal("own DATABASE_URL changed by a refused create")
	}
	db, err := h.m.CreateDatabaseReplacing(ctx, "my-shop", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if db.Name != "my_shop" || db.Role != "my_shop" || db.EnvKey != "DATABASE_URL" {
		t.Fatalf("database %+v", db)
	}
	url, _, _ := h.env.GetVar(ctx, "my-shop", "DATABASE_URL")
	got, err := h.m.ConnectionString(ctx, "my-shop")
	if err != nil || got != url || !strings.HasPrefix(url, "postgres://my_shop:") || !strings.HasSuffix(url, "@localhost:5544/my_shop") {
		t.Fatalf("url %q, connection %q %v", url, got, err)
	}
	pw := strings.TrimSuffix(strings.TrimPrefix(url, "postgres://my_shop:"), "@localhost:5544/my_shop")
	script := h.c.sql[len(h.c.sql)-1]
	if strings.Contains(script, pw) {
		t.Fatal("the role's password was sent to the server instead of its verifier")
	}
	for _, want := range []string{`CREATE ROLE "my_shop" WITH LOGIN NOSUPERUSER`, `PASSWORD 'SCRAM-SHA-256$4096:`, `CREATE DATABASE "my_shop" OWNER "my_shop"`,
		`REVOKE ALL ON DATABASE "my_shop" FROM PUBLIC`, `GRANT CONNECT, TEMPORARY ON DATABASE "my_shop" TO "my_shop"`} {
		if !strings.Contains(script, want) {
			t.Errorf("create script lacks %q:\n%s", want, script)
		}
	}
	if _, err := h.m.CreateDatabase(ctx, "my-shop", ""); err == nil {
		t.Fatal("second database for one site")
	}
	if _, err := h.m.CreateDatabase(ctx, "ghost", ""); err == nil {
		t.Fatal("database for a missing site")
	}
	// Size and connections arrive by event.
	deadline := time.Now().Add(3 * time.Second)
	for {
		d, _ := h.m.SiteDatabase(ctx, "my-shop")
		if d != nil && d.SizeBytes == 8716288 && d.Connections == 3 && !d.MeasuredAt.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not measured: %+v", d)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if d, err := h.m.SiteDatabase(ctx, "other"); d != nil || err == nil {
		t.Fatalf("missing site: %v %v", d, err)
	}

	// Drop needs the database name.
	if err := h.m.DropDatabase(ctx, "my-shop", "my-shop"); err == nil {
		t.Fatal("drop with the site name")
	}
	if err := h.m.DropDatabase(ctx, "my-shop", "my_shop"); err != nil {
		t.Fatal(err)
	}
	if _, set, _ := h.env.GetVar(ctx, "my-shop", "DATABASE_URL"); set {
		t.Fatal("variable kept after drop")
	}
	if h.c.dbs["my_shop"] {
		t.Fatal("database still in the server")
	}
	if d, _ := h.m.SiteDatabase(ctx, "my-shop"); d != nil {
		t.Fatal("record kept after drop")
	}

	// Disable: fast stop, data kept, values kept for the form.
	if _, err := h.m.Disable(ctx); err != nil {
		t.Fatal(err)
	}
	s = h.m.Status()
	if s.State != StateOff || s.DataDir != data || s.Port != 5544 || h.c.stops[len(h.c.stops)-1] != "fast" {
		t.Fatalf("after disable %+v, stops %v", s, h.c.stops)
	}
	if _, err := os.Stat(filepath.Join(data, "PG_VERSION")); err != nil {
		t.Fatal("data folder touched")
	}
	if _, err := h.m.CreateDatabase(ctx, "my-shop", ""); err == nil {
		t.Fatal("create while off")
	}
	// Enable again reuses the cluster: no second initdb.
	h.c.initArgs = nil
	if _, err := h.m.Enable(ctx, "", 0); err != nil {
		t.Fatal(err)
	}
	h.waitState(StateRunning)
	if h.c.initArgs != nil {
		t.Fatal("initdb ran on an existing cluster")
	}
}

func TestCrashRestartsThenGivesUp(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.m.Enable(ctx, filepath.Join(t.TempDir(), "d"), 5433)
	h.waitState(StateRunning)
	h.c.crash(1)
	deadline := time.Now().Add(5 * time.Second)
	for h.m.Status().Restarts != 1 || h.m.Status().State != StateRunning {
		if time.Now().After(deadline) {
			t.Fatalf("no restart: %+v", h.m.Status())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Four more failures within two minutes: crashed.
	h.c.mu.Lock()
	h.c.failStarts = 10
	h.c.mu.Unlock()
	h.c.crash(1)
	s := h.waitState(StateCrashed)
	if s.Crash == nil || s.Crash.Count != 5 || !s.Crash.RetryAt.IsZero() {
		t.Fatalf("crash %+v", s.Crash)
	}
	h.c.mu.Lock()
	h.c.failStarts = 0
	h.c.mu.Unlock()
	if _, err := h.m.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	s = h.waitState(StateRunning)
	if s.Crash != nil || s.Restarts != 0 {
		t.Fatalf("after restart %+v", s)
	}
}

func TestStalePidFileRemoved(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	data := filepath.Join(t.TempDir(), "d")
	h.m.Enable(ctx, data, 5433)
	h.waitState(StateRunning)
	h.m.Close()
	// An unclean stop leaves postmaster.pid naming a dead process.
	os.WriteFile(filepath.Join(data, "postmaster.pid"), []byte("424242\n"+data+"\n0\n5433\n\nlocalhost\n\nready   \n"), 0o600)
	h2 := &harness{t: t}
	_ = h2
	m2, err := New(h.m.o)
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	h.m = m2
	if err := m2.Start(ctx, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if s := m2.Status(); s.State != StateRunning || s.Restarts != 0 {
		t.Fatalf("after stale pid file: %+v", s)
	}
}

func TestRuntimeMissingThenCheckAgain(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.missing = []string{"msvcp140.dll"}
	h.m.Enable(ctx, filepath.Join(t.TempDir(), "d"), 5433)
	s := h.waitState(StateRuntimeMissing)
	if s.Runtime == nil || s.Runtime.DownloadURL != RuntimeDownloadURL || !slices.Equal(s.Runtime.Missing, []string{"msvcp140.dll"}) {
		t.Fatalf("runtime %+v", s.Runtime)
	}
	// The DLLs are there but do not load: still missing.
	h.missing = nil
	h.c.runtimeCode = int(int32(-1073741515)) // 0xC0000135
	h.m.Enable(ctx, "", 0)
	h.waitState(StateRuntimeMissing)
	h.c.runtimeCode = 0
	if _, err := h.m.Enable(ctx, "", 0); err != nil {
		t.Fatal(err)
	}
	if s := h.waitState(StateRunning); s.Runtime != nil {
		t.Fatalf("runtime still set: %+v", s)
	}
}

func TestDownloadFailureAndSignInFailure(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.tools.fail = true
	h.m.Enable(ctx, filepath.Join(t.TempDir(), "d"), 5433)
	if s := h.waitState(StateFailed); s.Error == nil || s.Error.Code != ProblemDownload {
		t.Fatalf("error %+v", s.Error)
	}
	// A cluster whose superuser password WISP lacks.
	h2 := newHarness(t)
	foreign := t.TempDir()
	os.WriteFile(filepath.Join(foreign, "PG_VERSION"), []byte("18\n"), 0o600)
	h2.m.Enable(ctx, foreign, 5433)
	if s := h2.waitState(StateFailed); s.Error == nil || s.Error.Code != ProblemSignIn {
		t.Fatalf("error %+v", s.Error)
	}
	// Another major version is refused up front.
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "PG_VERSION"), []byte("16\n"), 0o600)
	if _, err := h2.m.Enable(ctx, other, 5433); err == nil {
		t.Fatal("PostgreSQL 16 folder accepted")
	}
}

func TestKeptDatabaseIsReattached(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.m.Enable(ctx, filepath.Join(t.TempDir(), "d"), 5433)
	h.waitState(StateRunning)
	s := h.site("blog")
	if _, err := h.m.CreateDatabase(ctx, "blog", "DB"); err != nil {
		t.Fatal(err)
	}
	old, _ := h.m.ConnectionString(ctx, "blog")
	h.st.DeleteSite(ctx, s.ID) // site deleted, database kept
	h.site("blog")
	h.env.vars["blog"] = nil
	d, err := h.m.CreateDatabase(ctx, "blog", "")
	if err != nil {
		t.Fatal(err)
	}
	script := h.c.sql[len(h.c.sql)-1]
	if !strings.Contains(script, `ALTER ROLE "blog"`) || strings.Contains(script, `CREATE DATABASE "blog"`) {
		t.Fatalf("not a reattach:\n%s", script)
	}
	now, _ := h.m.ConnectionString(ctx, "blog")
	if d.Name != "blog" || now == old {
		t.Fatalf("password not rotated on reattach: %+v", d)
	}
	// DropSiteDatabase (site delete with dropDatabase) needs no confirm.
	if err := h.m.DropSiteDatabase(ctx, "blog"); err != nil {
		t.Fatal(err)
	}
	if h.c.dbs["blog"] {
		t.Fatal("not dropped")
	}
}

func TestCreateFailureCleansUp(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.m.Enable(ctx, filepath.Join(t.TempDir(), "d"), 5433)
	h.waitState(StateRunning)
	h.site("api")
	h.c.mu.Lock()
	h.c.failSQL = "GRANT CONNECT"
	h.c.mu.Unlock()
	if _, err := h.m.CreateDatabase(ctx, "api", ""); err == nil {
		t.Fatal("create succeeded")
	}
	h.c.mu.Lock()
	h.c.failSQL = ""
	db, role := h.c.dbs["api"], h.c.roles["api"]
	h.c.mu.Unlock()
	if db || role {
		t.Fatalf("half-made database or role left in the server (database=%v, role=%v)", db, role)
	}
	if _, set, _ := h.env.GetVar(ctx, "api", "DATABASE_URL"); set {
		t.Fatal("variable set after failure")
	}
	if _, err := h.m.CreateDatabase(ctx, "api", ""); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestMoveAndRollback(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	old := filepath.Join(t.TempDir(), "old")
	h.m.Enable(ctx, old, 5433)
	h.waitState(StateRunning)
	os.MkdirAll(filepath.Join(old, "base", "1"), 0o700)
	os.WriteFile(filepath.Join(old, "base", "1", "1259"), []byte(strings.Repeat("x", 5000)), 0o600)

	if _, err := h.m.Move(ctx, old); err == nil {
		t.Fatal("move to the same folder")
	}
	if _, err := h.m.Move(ctx, filepath.Join(old, "inner")); err == nil {
		t.Fatal("move into itself")
	}
	// A failing start from the new folder rolls back.
	bad := filepath.Join(t.TempDir(), "bad")
	h.c.failStartIn = bad
	if _, err := h.m.Move(ctx, bad); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		s := h.m.Status()
		if s.State == StateRunning && s.Error != nil {
			if s.Error.Code != ProblemMove || s.DataDir != old {
				t.Fatalf("after failed move %+v", s)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no rollback: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Fatal("failed copy left behind")
	}
	if _, err := os.Stat(filepath.Join(old, "base", "1", "1259")); err != nil {
		t.Fatal("old folder damaged")
	}
	// A good move.
	good := filepath.Join(t.TempDir(), "good")
	if _, err := h.m.Move(ctx, good); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		s := h.m.Status()
		if s.State == StateRunning && s.DataDir == good {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not moved: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if b, _ := os.ReadFile(filepath.Join(good, "base", "1", "1259")); len(b) != 5000 {
		t.Fatal("file not copied")
	}
	deadline = time.Now().Add(5 * time.Second)
	for _, err := os.Stat(old); !os.IsNotExist(err); _, err = os.Stat(old) {
		if time.Now().After(deadline) {
			t.Fatal("old folder kept after a good move")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if h.m.Status().Error != nil {
		t.Fatal("error kept after a good move")
	}
}

func TestCloseStopsAndKeepsEnabled(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	released := 0
	h.m.def().host.Release = func() error { released++; return nil }
	h.m.Enable(ctx, filepath.Join(t.TempDir(), "d"), 5433)
	h.waitState(StateRunning)
	h.m.Close()
	if len(h.c.stops) == 0 || h.c.stops[0] != "fast" || released != 1 {
		t.Fatalf("stops %v, released %d", h.c.stops, released)
	}
	if r, err := h.st.GetPGServer(ctx, tools.PostgresMajor); err != nil || !r.Enabled || !r.Default {
		t.Fatalf("server row %+v %v", r, err)
	}
}
