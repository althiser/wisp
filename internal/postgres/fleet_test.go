//go:build windows

package postgres

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"wisp/internal/store"
	"wisp/internal/tools"
)

// ---- fakes for several servers ------------------------------------------------

// multiTools installs any pinned major into root\<major>.
type multiTools struct {
	root      string
	mu        sync.Mutex
	installed map[int]bool
}

func (f *multiTools) pg(major int) tools.Postgres {
	b, _ := tools.PostgresBuildFor(major)
	dir := filepath.Join(f.root, strconv.Itoa(major))
	return tools.Postgres{Version: b.Version, Dir: dir, Bin: filepath.Join(dir, "bin")}
}

func (f *multiTools) InstalledPostgresMajor(major int) (tools.Postgres, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pg(major), f.installed[major]
}

func (f *multiTools) EnsurePostgresMajor(_ context.Context, major int, _ tools.ProgressFunc) (tools.Postgres, error) {
	if _, ok := tools.PostgresBuildFor(major); !ok {
		return tools.Postgres{}, errors.New("not offered")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pg(major)
	os.MkdirAll(filepath.Join(p.Dir, "share", "extension"), 0o755)
	os.MkdirAll(filepath.Join(p.Dir, "lib"), 0o755)
	f.installed[major] = true
	return p, nil
}

// clientCall is one pg_dump or pg_restore run.
type clientCall struct {
	tool  string // pg_dump, pg_restore, pg_restore --list
	major int    // whose build
	port  string
	db    string
	file  string
}

// router is the Client for several fake clusters: psql and pg_isready go to
// the cluster on the -p port (or of the build), pg_dump and pg_restore are
// played here.
type router struct {
	t        *testing.T
	mu       sync.Mutex
	clusters map[int]*fakeCluster
	calls    []clientCall
	// listFails: pg_restore --list of these majors cannot read archives.
	listFails map[int]bool
	// restoreErr: pg_restore fails with this output.
	restoreErr string
}

func majorOfExe(exe string) int {
	n, _ := strconv.Atoi(filepath.Base(filepath.Dir(filepath.Dir(exe))))
	return n
}

func (r *router) cluster(port string, major int) *fakeCluster {
	r.mu.Lock()
	defer r.mu.Unlock()
	if port != "" {
		for _, c := range r.clusters {
			c.mu.Lock()
			p := c.port
			c.mu.Unlock()
			if p == port {
				return c
			}
		}
	}
	return r.clusters[major]
}

func (r *router) Run(ctx context.Context, exe string, args, env []string, stdin string) (Result, error) {
	major, port := majorOfExe(exe), argAfter(args, "-p")
	switch filepath.Base(exe) {
	case "pg_dump.exe":
		r.mu.Lock()
		r.calls = append(r.calls, clientCall{tool: "pg_dump", major: major, port: port, db: argAfter(args, "-d"), file: argAfter(args, "-f")})
		r.mu.Unlock()
		os.WriteFile(argAfter(args, "-f"), []byte("PGDMP"), 0o600)
		return Result{}, nil
	case "pg_restore.exe":
		r.mu.Lock()
		defer r.mu.Unlock()
		if slices.Contains(args, "--list") {
			r.calls = append(r.calls, clientCall{tool: "pg_restore --list", major: major})
			if r.listFails[major] {
				return Result{Code: 1, Stderr: "pg_restore: error: unsupported version (1.16) in file header"}, nil
			}
			return Result{Stdout: ";\n1; 2 TABLE public t postgres\n"}, nil
		}
		r.calls = append(r.calls, clientCall{tool: "pg_restore", major: major, port: port, db: argAfter(args, "-d"), file: args[len(args)-1]})
		if r.restoreErr != "" {
			return Result{Code: 1, Stderr: r.restoreErr}, nil
		}
		return Result{}, nil
	}
	return r.cluster(port, major).Run(ctx, exe, args, env, stdin)
}

func (r *router) callsOf(tool string) []clientCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []clientCall
	for _, c := range r.calls {
		if c.tool == tool {
			out = append(out, c)
		}
	}
	return out
}

// zipFetcher serves pack zips made by the test.
type zipFetcher struct {
	zips  map[string]string // URL -> local zip
	calls int
}

func (z *zipFetcher) Download(_ context.Context, url, path, _ string, _ int64, _, _ string, _ tools.ProgressFunc) error {
	z.calls++
	src, ok := z.zips[url]
	if !ok {
		return errors.New("404")
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func makeZip(t *testing.T, files map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pack.zip")
	f, _ := os.Create(p)
	zw := zip.NewWriter(f)
	for n, c := range files {
		w, _ := zw.Create(n)
		w.Write([]byte(c))
	}
	zw.Close()
	f.Close()
	return p
}

// testPacks: a preload pack (like TimescaleDB) for 18 and 17, and a plain
// one (like pgvector) for 18 only.
func testPacks() []Pack {
	ts := func(major int) Pack {
		return Pack{ID: fmt.Sprintf("tsdb-1.0-pg%d", major), Name: "TSDB", Extension: "tsdb", Version: "1.0", PGMajor: major,
			URL: fmt.Sprintf("https://example.test/tsdb-pg%d.zip", major), SHA256: "x", Strip: "tsdb/", Preload: "tsdb",
			Files:       []PackFiles{{From: "", To: "lib", Include: []string{"*.dll"}, Flat: true}, {From: "", To: "share/extension", Include: []string{"*.control", "*.sql"}, Flat: true}},
			PreRestore:  []string{"CREATE EXTENSION IF NOT EXISTS tsdb;", "SELECT tsdb_pre_restore();"},
			PostRestore: []string{"SELECT tsdb_post_restore();"},
			License:     PackLicense{Name: "Test", URL: "https://example.test/license"}}
	}
	return []Pack{ts(18), ts(17), {ID: "vec-0.8-pg18", Name: "Vec", Extension: "vec", Version: "0.8", PGMajor: 18,
		URL: "https://example.test/vec.zip", SHA256: "y", Files: []PackFiles{{From: "lib/", To: "lib"}, {From: "ext/", To: "share/extension"}}}}
}

type fleetHarness struct {
	*harness
	tools *multiTools
	r     *router
	c17   *fakeCluster
	fetch *zipFetcher
	hosts []int
}

func newFleet(t *testing.T) *fleetHarness {
	t.Helper()
	fh := &fleetHarness{c17: newFakeCluster(t)}
	tsZip := makeZip(t, map[string]string{"tsdb/tsdb.dll": "dll", "tsdb/tsdb.control": "ctl", "tsdb/tsdb--1.0.sql": "sql", "tsdb/setup.exe": "exe"})
	vecZip := makeZip(t, map[string]string{"lib/vec.dll": "dll", "ext/vec.control": "ctl"})
	fh.fetch = &zipFetcher{zips: map[string]string{"https://example.test/tsdb-pg18.zip": tsZip, "https://example.test/tsdb-pg17.zip": tsZip, "https://example.test/vec.zip": vecZip}}
	fh.harness = newHarness(t, func(o *Options) {
		fh.tools = &multiTools{root: filepath.Join(o.Layout.Root(), "tools", "postgres"), installed: map[int]bool{}}
		fh.r = &router{t: t, clusters: map[int]*fakeCluster{18: o.Client.(*fakeCluster), 17: fh.c17}, listFails: map[int]bool{}}
		o.Tools, o.Client, o.Packs, o.PackFiles = fh.tools, fh.r, testPacks(), fh.fetch
		o.HostFor = func(major int) (Host, error) {
			fh.hosts = append(fh.hosts, major)
			fh.r.mu.Lock()
			defer fh.r.mu.Unlock()
			c, ok := fh.r.clusters[major]
			if !ok {
				c = newFakeCluster(t)
				fh.r.clusters[major] = c
			}
			return Host{Runner: c, Site: "postgres"}, nil
		}
	})
	return fh
}

func (fh *fleetHarness) waitServer(major int, want string) {
	fh.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := fh.m.get(major); ok && s.Status().State == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	s, _ := fh.m.get(major)
	fh.t.Fatalf("PostgreSQL %d: want %s, have %+v", major, want, s.Status())
}

// twoServers: the default 18 on 5433 and 17 on the next free port.
func (fh *fleetHarness) twoServers() {
	fh.t.Helper()
	ctx := context.Background()
	if _, err := fh.m.Enable(ctx, filepath.Join(fh.t.TempDir(), "pg18"), 5433); err != nil {
		fh.t.Fatal(err)
	}
	fh.waitServer(18, StateRunning)
	st, err := fh.m.InstallServer(ctx, 17, 0)
	if err != nil {
		fh.t.Fatal(err)
	}
	if st.Port != 5434 || st.Major != 17 || st.Default {
		fh.t.Fatalf("installed %+v", st)
	}
	fh.waitServer(17, StateRunning)
}

// ---- tests --------------------------------------------------------------------

func TestInstallAnotherVersion(t *testing.T) {
	fh := newFleet(t)
	ctx := context.Background()
	if _, err := fh.m.InstallServer(ctx, 17, 0); err == nil {
		t.Fatal("installed a version before the default server was on")
	}
	fh.twoServers()
	if _, err := fh.m.InstallServer(ctx, 17, 0); err == nil {
		t.Fatal("installed 17 twice")
	}
	var e *Error
	if _, err := fh.m.InstallServer(ctx, 12, 0); !errors.As(err, &e) || e.Field != "major" {
		t.Fatalf("version 12: %v", err)
	}
	if _, err := fh.m.InstallServer(ctx, 16, 5434); !errors.As(err, &e) || e.Field != "port" {
		t.Fatalf("taken port: %v", err)
	}
	if got := fh.m.Ports(); len(got) != 2 {
		t.Fatalf("ports %v", got)
	}
	srv := fh.m.Servers(ctx)
	if len(srv) != 2 || !srv[0].Default || srv[0].Major != 18 || srv[1].Major != 17 || srv[1].Port != 5434 {
		t.Fatalf("servers %+v", srv)
	}
	if want := filepath.Join(fh.layout.DataDir(), "postgres", "17"); srv[1].DataDir != want {
		t.Fatalf("data folder %s, want %s", srv[1].DataDir, want)
	}
	if av := fh.m.AvailableVersions(); slices.ContainsFunc(av, func(v AvailableVersion) bool { return v.Major == 17 || v.Major == 18 }) {
		t.Fatalf("available %+v", av)
	}
	// Its own superuser password, and its own log.
	k18, _ := fh.st.GetSetting(ctx, "postgres.superuser")
	k17, _ := fh.st.GetSetting(ctx, "postgres.17.superuser")
	if k18 == "" || k17 == "" || k18 == k17 {
		t.Fatal("superuser passwords not kept apart")
	}
	if _, err := os.Stat(filepath.Join(fh.layout.LogsDir(), "postgres-17", "server.log")); err != nil {
		t.Fatal(err)
	}
	// After a restart of WISP both come back.
	fh.m.Close()
	m2, err := New(fh.m.o)
	if err != nil {
		t.Fatal(err)
	}
	fh.m = m2
	t.Cleanup(func() { m2.Close() })
	if err := m2.Start(ctx, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	fh.waitServer(17, StateRunning)
	fh.waitServer(18, StateRunning)
	if fh.hosts[len(fh.hosts)-1] != 17 {
		t.Fatalf("hosts asked for %v", fh.hosts)
	}
	// Stop, start, remove.
	if _, err := m2.StopServer(ctx, 17); err != nil {
		t.Fatal(err)
	}
	if r, _ := fh.st.GetPGServer(ctx, 17); r.Enabled {
		t.Fatal("stopped server still enabled")
	}
	if err := m2.RemoveServer(ctx, 18); err == nil {
		t.Fatal("removed the default server")
	}
	if err := m2.RemoveServer(ctx, 17); err != nil {
		t.Fatal(err)
	}
	if _, err := fh.st.GetPGServer(ctx, 17); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("row left: %v", err)
	}
}

func TestDatabasesLiveOnTheirServer(t *testing.T) {
	fh := newFleet(t)
	ctx := context.Background()
	fh.twoServers()
	fh.site("shop")
	fh.site("blog")
	d, err := fh.m.CreateDatabaseOn(ctx, "shop", "", false, 17)
	if err != nil {
		t.Fatal(err)
	}
	if d.Server != 17 || !fh.c17.dbs["shop"] || fh.c.dbs["shop"] {
		t.Fatalf("created %+v on 17 %v", d, fh.c17.dbs)
	}
	if _, err := fh.m.CreateDatabase(ctx, "blog", ""); err != nil {
		t.Fatal(err)
	}
	if !fh.c.dbs["blog"] {
		t.Fatal("blog not on the default server")
	}
	u, _ := fh.m.ConnectionString(ctx, "shop")
	if !strings.Contains(u, ":5434/") || !strings.Contains(fh.env.vars["shop"]["DATABASE_URL"], ":5434/") {
		t.Fatalf("connection %s", u)
	}
	if got, _ := fh.m.SiteDatabase(ctx, "shop"); got == nil || got.Server != 17 {
		t.Fatalf("site database %+v", got)
	}
	dbs, _, _ := fh.m.Databases(ctx)
	if len(dbs) != 2 || dbs[0].Name != "blog" || dbs[0].Server != 18 || dbs[1].Site != "shop" {
		t.Fatalf("databases %+v", dbs)
	}
	// Stopping 17 makes only shop's server unavailable to backups.
	fh.m.StopServer(ctx, 17)
	if fh.m.DatabaseServerState("shop") != StateOff || fh.m.DatabaseServerState("blog") != StateRunning {
		t.Fatal("database server states")
	}
	if err := fh.m.RemoveServer(ctx, 17); err == nil {
		t.Fatal("removed a server with a database")
	}
	fh.m.StartServer(ctx, 17)
	fh.waitServer(17, StateRunning)
	if err := fh.m.DropDatabase(ctx, "shop", "shop"); err != nil {
		t.Fatal(err)
	}
	if fh.c17.dbs["shop"] {
		t.Fatal("dropped on the wrong server")
	}
}

func TestBackupClientsNewestDumpTargetRestore(t *testing.T) {
	fh := newFleet(t)
	ctx := context.Background()
	fh.twoServers()
	fh.site("shop")
	fh.m.CreateDatabaseOn(ctx, "shop", "", false, 17)
	file := filepath.Join(t.TempDir(), "x.dump")
	if err := fh.m.Dump(ctx, "shop", file); err != nil {
		t.Fatal(err)
	}
	if c := fh.r.callsOf("pg_dump"); len(c) != 1 || c[0].major != 18 || c[0].port != "5434" {
		t.Fatalf("pg_dump %+v", c)
	}
	if _, err := fh.m.CheckArchive(ctx, file); err != nil {
		t.Fatal(err)
	}
	if c := fh.r.callsOf("pg_restore --list"); c[len(c)-1].major != 18 {
		t.Fatalf("check with %+v", c)
	}
	if err := fh.m.RestoreDatabase(ctx, "shop", file); err != nil {
		t.Fatal(err)
	}
	if c := fh.r.callsOf("pg_restore"); len(c) != 1 || c[0].major != 17 || c[0].port != "5434" {
		t.Fatalf("restore %+v", c)
	}
	// An archive the target's pg_restore can't read: the newest one.
	fh.r.listFails[17] = true
	if err := fh.m.RestoreDatabase(ctx, "shop", file); err != nil {
		t.Fatal(err)
	}
	if c := fh.r.callsOf("pg_restore"); len(c) != 2 || c[1].major != 18 || c[1].port != "5434" {
		t.Fatalf("restore with the newest %+v", c)
	}
	if v, packs, err := fh.m.DatabaseDetails(ctx, "shop"); err != nil || v != "17.12.0" || packs != nil {
		t.Fatalf("details %s %v %v", v, packs, err)
	}
}

func TestMoveRollsBackWhenOldCopyCannotBeRecorded(t *testing.T) {
	fh := newFleet(t)
	ctx := context.Background()
	fh.twoServers()
	fh.site("shop")
	if _, err := fh.m.CreateDatabase(ctx, "shop", ""); err != nil {
		t.Fatal(err)
	}
	before, _, _ := fh.env.GetVar(ctx, "shop", DefaultEnvKey)
	db, err := sql.Open("sqlite", fh.layout.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER fail_old BEFORE INSERT ON pg_old_databases
		BEGIN SELECT RAISE(ABORT, 'old copy failed'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := fh.m.MoveDatabase(ctx, "shop", 17, false); err == nil || !strings.Contains(err.Error(), "old copy failed") {
		t.Fatalf("expected a failed move commit, got %v", err)
	}
	if d, err := fh.st.GetDatabase(ctx, "shop"); err != nil || fh.m.majorOf(d) != 18 {
		t.Fatalf("source was displaced: %v", err)
	}
	after, _, _ := fh.env.GetVar(ctx, "shop", DefaultEnvKey)
	if !fh.c.dbs["shop"] || fh.c17.dbs["shop"] || after != before {
		t.Fatal("failed move changed the source, destination or connection string")
	}
	if _, err := db.Exec("DROP TRIGGER fail_old"); err != nil {
		t.Fatal(err)
	}
	if _, err := fh.m.MoveDatabase(ctx, "shop", 17, false); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
}

func TestMoveToAnotherVersion(t *testing.T) {
	fh := newFleet(t)
	ctx := context.Background()
	fh.twoServers()
	fh.site("shop")
	fh.m.CreateDatabase(ctx, "shop", "")
	before := fh.env.vars["shop"]["DATABASE_URL"]
	// Down from 18 to 17, but the restore fails: nothing changes.
	fh.r.restoreErr = "pg_restore: error: could not execute query: ERROR:  syntax error at or near \")\"\nCommand was: CREATE TABLE ..."
	_, err := fh.m.MoveDatabase(ctx, "shop", 17, false)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindMoveFailed || !strings.Contains(e.Message, `syntax error at or near ")"`) || !strings.Contains(e.Message, "PostgreSQL 17 doesn't have") {
		t.Fatalf("failed move: %v", err)
	}
	if d, _ := fh.st.GetDatabase(ctx, "shop"); fh.m.majorOf(d) != 18 || fh.c17.dbs["shop"] || fh.env.vars["shop"]["DATABASE_URL"] != before {
		t.Fatalf("failed move changed things: %+v %v", d, fh.c17.dbs)
	}
	// Now it works.
	fh.r.restoreErr = ""
	res, err := fh.m.MoveDatabase(ctx, "shop", 17, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.From != 18 || res.To != 17 || res.Site != "shop" || res.Database.Server != 17 {
		t.Fatalf("result %+v", res)
	}
	if c := fh.r.callsOf("pg_dump"); c[len(c)-1].major != 18 || c[len(c)-1].port != "5433" {
		t.Fatalf("dump %+v", c)
	}
	if c := fh.r.callsOf("pg_restore"); c[len(c)-1].major != 18 || c[len(c)-1].port != "5434" || c[len(c)-1].db != "shop" {
		t.Fatalf("restore %+v (older target: the newest pg_restore)", c)
	}
	if d, _ := fh.st.GetDatabase(ctx, "shop"); d.Server != 17 {
		t.Fatalf("record %+v", d)
	}
	after := fh.env.vars["shop"]["DATABASE_URL"]
	if !strings.Contains(after, ":5434/") || strings.TrimSuffix(strings.Split(after, "@")[0], "") != strings.Split(before, "@")[0] {
		t.Fatalf("setting %s (before %s): same login and password, new port", after, before)
	}
	_, old, _ := fh.m.Databases(ctx)
	if len(old) != 1 || old[0].Server != 18 || old[0].MovedTo != 17 || !fh.c.dbs["shop"] {
		t.Fatalf("old copy %+v", old)
	}
	if _, err := fh.m.MoveDatabase(ctx, "shop", 18, false); err == nil {
		t.Fatal("moved back over its own old copy")
	}
	if err := fh.m.DropOldDatabase(ctx, 18, "shop", "nope"); err == nil {
		t.Fatal("dropped without confirmation")
	}
	if err := fh.m.DropOldDatabase(ctx, 18, "shop", "shop"); err != nil {
		t.Fatal(err)
	}
	if fh.c.dbs["shop"] || !fh.c17.dbs["shop"] {
		t.Fatal("dropped the wrong copy")
	}
	// Up again (17 -> 18): the target's own pg_restore.
	if _, err := fh.m.MoveDatabase(ctx, "shop", 18, false); err != nil {
		t.Fatal(err)
	}
	if c := fh.r.callsOf("pg_restore"); c[len(c)-1].major != 18 || c[len(c)-1].port != "5433" {
		t.Fatalf("restore %+v", c)
	}
}

func TestPackInstall(t *testing.T) {
	fh := newFleet(t)
	ctx := context.Background()
	fh.twoServers()
	fh.site("shop")
	fh.site("blog")
	fh.m.CreateDatabase(ctx, "shop", "")
	fh.m.CreateDatabase(ctx, "blog", "")
	build := fh.tools.pg(18).Dir

	// A plain pack: files, CREATE EXTENSION, no restart.
	stops := len(fh.c.stops)
	plan, err := fh.m.PlanPack(ctx, "shop", "vec")
	if err != nil || plan.RestartNeeded || plan.Pack.ID != "vec-0.8-pg18" {
		t.Fatalf("plan %+v %v", plan, err)
	}
	d, err := fh.m.InstallPack(ctx, "shop", "vec", false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.Packs, []string{"vec-0.8-pg18"}) || len(fh.c.stops) != stops {
		t.Fatalf("packs %v, stops %v", d.Packs, fh.c.stops)
	}
	for _, f := range []string{`lib\vec.dll`, `share\extension\vec.control`} {
		if _, err := os.Stat(filepath.Join(build, f)); err != nil {
			t.Fatalf("%s not placed: %v", f, err)
		}
	}
	if !slices.ContainsFunc(fh.c.sql, func(s string) bool { return strings.Contains(s, `CREATE EXTENSION IF NOT EXISTS "vec" CASCADE;`) }) {
		t.Fatal("no CREATE EXTENSION")
	}

	// A preload pack: refused until the restart is confirmed, naming the
	// sites; nothing copied before that.
	plan, _ = fh.m.PlanPack(ctx, "shop", "tsdb")
	if !plan.RestartNeeded || !slices.Equal(plan.Sites, []string{"blog", "shop"}) {
		t.Fatalf("plan %+v", plan)
	}
	_, err = fh.m.InstallPack(ctx, "shop", "tsdb", false)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindRestartRequired || !slices.Equal(e.Sites, []string{"blog", "shop"}) || !strings.Contains(e.Message, "blog, shop") {
		t.Fatalf("unconfirmed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(build, "lib", "tsdb.dll")); err == nil {
		t.Fatal("files copied before the confirmation")
	}
	if _, err := fh.m.InstallPack(ctx, "shop", "tsdb", true); err != nil {
		t.Fatal(err)
	}
	if len(fh.c.stops) == stops {
		t.Fatal("server not restarted")
	}
	if !slices.Contains(fh.c.startArgs, "shared_preload_libraries=tsdb") {
		t.Fatalf("start args %v", fh.c.startArgs)
	}
	if _, err := os.Stat(filepath.Join(build, "share", "extension", "setup.exe")); err == nil {
		t.Fatal("an excluded file was copied")
	}
	if r, _ := fh.st.GetPGServer(ctx, 18); r.Preload != "tsdb" {
		t.Fatalf("preload %q", r.Preload)
	}
	if d, _ := fh.st.GetDatabase(ctx, "shop"); !slices.Equal(d.Packs, []string{"tsdb-1.0-pg18", "vec-0.8-pg18"}) {
		t.Fatalf("recorded %v", d.Packs)
	}
	// Installing it in another database needs no second restart.
	stops = len(fh.c.stops)
	if _, err := fh.m.InstallPack(ctx, "blog", "tsdb", false); err != nil || len(fh.c.stops) != stops {
		t.Fatalf("second database: %v", err)
	}
	// Restores of a database with the pack run its steps around pg_restore.
	fh.c.sql = nil
	if err := fh.m.RestoreDatabase(ctx, "shop", filepath.Join(t.TempDir(), "x")); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(fh.c.sql, "\n")
	if !strings.Contains(joined, "tsdb_pre_restore") || !strings.Contains(joined, "tsdb_post_restore") ||
		strings.Index(joined, "tsdb_pre_restore") > strings.Index(joined, "tsdb_post_restore") {
		t.Fatalf("restore steps:\n%s", joined)
	}
	// The files come back into a build downloaded again.
	os.Remove(filepath.Join(build, "lib", "tsdb.dll"))
	fh.m.RestartServer(ctx, 18)
	fh.waitServer(18, StateRunning)
	if _, err := os.Stat(filepath.Join(build, "lib", "tsdb.dll")); err != nil {
		t.Fatal("pack files not put back at start")
	}
}

func TestPackMissingForVersion(t *testing.T) {
	fh := newFleet(t)
	ctx := context.Background()
	fh.twoServers()
	fh.site("shop")
	fh.m.CreateDatabaseOn(ctx, "shop", "", false, 17)
	_, err := fh.m.InstallPack(ctx, "shop", "vec", false)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindPackMissing || !strings.Contains(e.Message, "PostgreSQL 18") {
		t.Fatalf("vec on 17: %v", err)
	}
	if _, err := fh.m.InstallPack(ctx, "shop", "vec-0.8-pg18", false); !errors.As(err, &e) || e.Kind != KindPackMissing {
		t.Fatalf("an 18 pack on 17: %v", err)
	}
	// A database with vec cannot move to 17: stopped before anything.
	fh.site("blog")
	fh.m.CreateDatabase(ctx, "blog", "")
	if _, err := fh.m.InstallPack(ctx, "blog", "vec", false); err != nil {
		t.Fatal(err)
	}
	dumps := len(fh.r.callsOf("pg_dump"))
	_, err = fh.m.MoveDatabase(ctx, "blog", 17, true)
	if !errors.As(err, &e) || e.Kind != KindPackMissing || !strings.Contains(e.Message, "Vec") || !strings.Contains(e.Message, "Nothing was changed") {
		t.Fatalf("move: %v", err)
	}
	if len(fh.r.callsOf("pg_dump")) != dumps || fh.c17.dbs["blog"] {
		t.Fatal("the move started")
	}
	// A backup's packs: mapped to the target's version, or refused.
	if err := fh.m.EnsurePacks(ctx, "shop", []string{"vec-0.8-pg18"}); !errors.As(err, &e) || e.Kind != KindPackMissing {
		t.Fatalf("ensure vec on 17: %v", err)
	}
	if err := fh.m.EnsurePacks(ctx, "shop", []string{"tsdb-1.0-pg18"}); !errors.As(err, &e) || e.Kind != KindRestartRequired {
		t.Fatalf("ensure tsdb on 17 (needs a restart): %v", err)
	}
}

func TestPackFinder(t *testing.T) {
	if ok, name := (PackFinder{}).Find("timescaledb", 18); !ok || name != "timescaledb-2.32.1-pg18" {
		t.Fatalf("timescaledb 18: %v %s", ok, name)
	}
	if ok, name := (PackFinder{}).Find("postgis_topology", 18); !ok || name != "postgis-3.7.0-pg18" {
		t.Fatalf("postgis_topology: %v %s", ok, name)
	}
	if ok, _ := (PackFinder{}).Find("timescaledb", 17); ok {
		t.Fatal("no 17 pack is listed (its spike did not run)")
	}
	if ok, _ := (PackFinder{}).Find("vector", 18); ok {
		t.Fatal("pgvector has no reputable Windows build")
	}
	for _, p := range EmbeddedPacks() {
		if len(p.SHA256) != 64 || p.Size <= 0 || !strings.HasPrefix(p.URL, "https://") || p.License.Name == "" || p.Spike == "" {
			t.Fatalf("pack %s incomplete", p.ID)
		}
	}
}

func TestPackTargets(t *testing.T) {
	ps := EmbeddedPacks()
	pg, _ := packByID(ps, "postgis-3.7.0-pg18")
	ts, _ := packByID(ps, "timescaledb-2.32.1-pg18")
	for _, c := range []struct {
		p          Pack
		in, target string
	}{
		{pg, "postgis-bundle-pg18-3.7.0x64/bin/libgeos_c.dll", "bin/libgeos_c.dll"},
		{pg, "postgis-bundle-pg18-3.7.0x64/bin/libcrypto-3-x64.dll", ""},
		{pg, "postgis-bundle-pg18-3.7.0x64/bin/shp2pgsql.exe", ""},
		{pg, "postgis-bundle-pg18-3.7.0x64/bin/postgisgui/x.dll", ""},
		{pg, "postgis-bundle-pg18-3.7.0x64/lib/postgis-3.dll", "lib/postgis-3.dll"},
		{pg, "postgis-bundle-pg18-3.7.0x64/share/extension/postgis.control", "share/extension/postgis.control"},
		{pg, "postgis-bundle-pg18-3.7.0x64/share/contrib/postgis-3.7/proj/proj.db", "share/contrib/postgis-3.7/proj/proj.db"},
		{pg, "postgis-bundle-pg18-3.7.0x64/utils/x.pl", ""},
		{ts, "timescaledb/timescaledb-2.32.1.dll", "lib/timescaledb-2.32.1.dll"},
		{ts, "timescaledb/timescaledb--2.32.1.sql", "share/extension/timescaledb--2.32.1.sql"},
		{ts, "timescaledb/timescaledb.control", "share/extension/timescaledb.control"},
		{ts, "timescaledb/setup.exe", ""},
		{ts, "timescaledb/../evil.dll", ""},
	} {
		if got := c.p.target(c.in); got != c.target {
			t.Errorf("%s: %q, want %q", c.in, got, c.target)
		}
	}
	evil := makeZip(t, map[string]string{"timescaledb/../evil.dll": "x"})
	if _, err := unpackPack(ts, evil, t.TempDir()); err == nil {
		t.Fatal("unsafe name unpacked")
	}
}
