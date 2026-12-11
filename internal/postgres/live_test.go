//go:build windows

package postgres

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/secrets"
	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// TestLivePostgres runs the real pinned PostgreSQL build in console mode
// (as the current user, on a high port): enable with a real download and
// initdb, two site databases with real sign-ins, isolation between them,
// size and connection reporting, stop and start, an unclean kill, drop and
// disable. Opt in with NEXTSERVER_LIVE_TESTS=1. The download goes to
// .cache\live-postgres\tools and is removed afterwards unless it was there
// before. No password or connection string is printed.
func TestLivePostgres(t *testing.T) {
	if os.Getenv("NEXTSERVER_LIVE_TESTS") != "1" {
		t.Skip("set NEXTSERVER_LIVE_TESTS=1 to run against a real PostgreSQL download")
	}
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("PostgreSQL refuses administrator rights; run the live test unelevated")
	}
	ctx := context.Background()
	_, file, _, _ := runtime.Caller(0)
	cacheRoot := filepath.Join(filepath.Dir(file), "..", "..", ".cache", "live-postgres")
	cacheRoot = filepath.Clean(cacheRoot)
	_, rootErr := os.Stat(cacheRoot)
	hadRoot := rootErr == nil
	cacheLayout, _ := paths.New(cacheRoot)
	if err := cacheLayout.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	toolDir := cacheLayout.PostgresDir(tools.PostgresVersion)
	_, statErr := os.Stat(toolDir)
	hadTools := statErr == nil
	t.Cleanup(func() {
		gone := toolDir
		if !hadRoot {
			gone = cacheRoot
		}
		if !hadTools {
			if err := os.RemoveAll(gone); err != nil {
				t.Errorf("remove the downloaded server: %v", err)
			}
		}
	})
	tm := tools.New(tools.Options{Layout: cacheLayout})

	root := t.TempDir()
	l, _ := paths.New(root)
	l.EnsureBase()
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := make([]byte, 32)
	rand.Read(key)
	box, _ := secrets.NewBox(key)
	env := &fakeEnv{vars: map[string]map[string]string{}}
	port := freePort(t)
	opts := Options{Layout: l, Store: st, Secrets: box, Tools: tm, Env: env,
		Host: Host{Runner: proc.NewDirect(nil), RefuseAdmin: true}, StatsEvery: time.Hour}
	newMgr := func() *Manager {
		m, err := New(opts)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := newMgr()
	defer func() { m.Close() }()
	waitFor := func(state string, d time.Duration) time.Duration {
		t.Helper()
		t0 := time.Now()
		for time.Since(t0) < d {
			s := m.Status()
			if s.State == state {
				return time.Since(t0)
			}
			if s.State == StateFailed || s.State == StateCrashed || s.State == StateRuntimeMissing {
				t.Fatalf("server %s: %+v (see %s)", s.State, s.Error, l.PostgresLog())
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("server %s after %s, want %s", m.Status().State, d, state)
		return 0
	}

	// 1. Enable: download (unless cached), check, initdb, start.
	data := filepath.Join(root, "pgdata")
	t0 := time.Now()
	if _, err := m.Enable(ctx, data, port); err != nil {
		t.Fatal(err)
	}
	var tDownload, tInit time.Duration
	for m.Status().State == StateInstalling {
		time.Sleep(20 * time.Millisecond)
	}
	tDownload = time.Since(t0)
	t1 := time.Now()
	for s := m.Status().State; s == StateInitializing || s == StateInstalling; s = m.Status().State {
		time.Sleep(20 * time.Millisecond)
	}
	tInit = time.Since(t1)
	tStart := waitFor(StateRunning, 2*time.Minute)
	t.Logf("enable: download+verify+unpack %s (cached before: %v), initdb %s, start %s, total %s",
		tDownload.Round(time.Millisecond), hadTools, tInit.Round(time.Millisecond), tStart.Round(time.Millisecond), time.Since(t0).Round(time.Millisecond))
	pg, _ := tm.InstalledPostgres()

	hba, _ := os.ReadFile(filepath.Join(data, "pg_hba.conf"))
	for _, line := range strings.Split(string(hba), "\n") {
		if f := strings.Fields(line); len(f) > 0 && !strings.HasPrefix(f[0], "#") && f[len(f)-1] == "trust" {
			t.Fatalf("pg_hba.conf allows trust: %s", line)
		}
	}
	su, _, _ := m.def().superuserPassword(ctx)
	settings := func() string {
		res, err := m.def().psql(ctx, pg, port, su, "postgres", "SELECT current_setting('listen_addresses') || ',' || current_setting('password_encryption') || ',' || datcollate || ',' || pg_encoding_to_char(encoding) FROM pg_database WHERE datname = 'postgres';")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(res.Stdout)
	}()
	if settings != "localhost,scram-sha-256,C,UTF8" {
		t.Fatalf("cluster settings %q", settings)
	}
	if res, _ := m.def().psql(ctx, pg, port, "wrong-password", "postgres", "SELECT 1;"); res.Code == 0 {
		t.Fatal("a wrong superuser password was accepted")
	}

	// 2. Two site databases.
	mk := func(name string) {
		if _, err := st.CreateSite(ctx, store.Site{Name: name, Type: store.SiteNode, SourceKind: store.SourceLocal,
			SourceLocation: `C:\src\` + name, Enabled: true}, store.PortRange{}); err != nil {
			t.Fatal(err)
		}
	}
	mk("alpha")
	mk("beta-site")
	t2 := time.Now()
	for _, s := range []string{"alpha", "beta-site"} {
		if _, err := m.CreateDatabase(ctx, s, ""); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("create two databases: %s", time.Since(t2).Round(time.Millisecond))
	creds := func(site string) (role, pw, db string) {
		raw, _, _ := env.GetVar(ctx, site, "DATABASE_URL")
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("site %s: bad DATABASE_URL", site)
		}
		pw, _ = u.User.Password()
		return u.User.Username(), pw, strings.TrimPrefix(u.Path, "/")
	}
	aRole, aPW, aDB := creds("alpha")
	bRole, bPW, bDB := creds("beta-site")
	if aDB != "alpha" || bDB != "beta_site" || aRole != aDB || bRole != bDB {
		t.Fatalf("names %s/%s %s/%s", aRole, aDB, bRole, bDB)
	}
	as := func(role, pw, db, sql string) (Result, error) { return m.def().psqlAs(ctx, pg, port, role, pw, db, sql) }
	if _, err := as(aRole, aPW, aDB, "CREATE TABLE notes (id int primary key, body text); INSERT INTO notes SELECT g, repeat('x', 200) FROM generate_series(1, 5000) g;"); err != nil {
		t.Fatalf("role alpha cannot use database alpha: %v", err)
	}
	if res, err := as(aRole, aPW, bDB, "SELECT 1;"); err == nil || !strings.Contains(res.Stderr, "permission denied for database") {
		t.Fatalf("role alpha reached database beta_site: %v %q", err, firstLine(res.Stderr))
	}
	if res, err := as(bRole, bPW, aDB, "SELECT 1;"); err == nil || !strings.Contains(res.Stderr, "permission denied") {
		t.Fatalf("role beta_site reached database alpha: %v", err)
	}
	if _, err := as(bRole, bPW, "postgres", "SELECT 1;"); err == nil {
		t.Fatal("a site role can connect to the postgres database")
	}
	if _, err := as(aRole, "not-the-password", aDB, "SELECT 1;"); err == nil {
		t.Fatal("wrong site password accepted")
	}
	if res, err := as(bRole, bPW, bDB, "SELECT current_user;"); err != nil || strings.TrimSpace(res.Stdout) != "beta_site" {
		t.Fatalf("role beta_site in its database: %v", err)
	}

	// 2b. A foreign archive (an import from Docker, 2026-11-17): made by a
	// role this server's sites do not have, with pgcrypto. RestoreDatabase
	// keeps its owners and fails with "role does not exist";
	// RestoreForeignDatabase leaves them out, so beta_site owns it all.
	foreignSQL := "CREATE ROLE shop LOGIN PASSWORD 'shop-pw';\nCREATE DATABASE shopsrc OWNER shop;\n"
	if _, err := m.def().psql(ctx, pg, port, su, "postgres", foreignSQL); err != nil {
		t.Fatalf("make the foreign source: %v", err)
	}
	if _, err := m.def().psqlAs(ctx, pg, port, "shop", "shop-pw", "shopsrc",
		"CREATE EXTENSION pgcrypto; CREATE TABLE items (id int primary key, h text); INSERT INTO items SELECT g, encode(digest(g::text, 'sha256'), 'hex') FROM generate_series(1, 1000) g; GRANT SELECT ON items TO PUBLIC;"); err != nil {
		t.Fatalf("fill the foreign source: %v", err)
	}
	foreignDump := filepath.Join(root, "foreign.dump")
	if err := m.Dump(ctx, "shopsrc", foreignDump); err != nil {
		t.Fatalf("dump the foreign source: %v", err)
	}
	// Drop the role, as it would be on another server.
	if _, err := m.def().psql(ctx, pg, port, su, "postgres", "DROP DATABASE shopsrc;\nDROP ROLE shop;\n"); err != nil {
		t.Fatalf("drop the foreign source: %v", err)
	}
	if err := m.RestoreDatabase(ctx, bDB, foreignDump); err == nil {
		t.Fatal("RestoreDatabase of a foreign archive worked; the test no longer shows the problem")
	}
	if err := m.RestoreForeignDatabase(ctx, bDB, foreignDump); err != nil {
		t.Fatalf("RestoreForeignDatabase: %v", err)
	}
	res, err := as(bRole, bPW, bDB, "SELECT count(*) || ',' || (SELECT tableowner FROM pg_tables WHERE tablename = 'items') || ',' || ((SELECT h FROM items WHERE id = 7) = encode(digest('7', 'sha256'), 'hex')) FROM items;")
	if err != nil || strings.TrimSpace(res.Stdout) != "1000,beta_site,true" {
		t.Fatalf("foreign restore: %v %q", err, strings.TrimSpace(res.Stdout))
	}
	if _, err := as(bRole, bPW, bDB, "DROP TABLE items; DROP EXTENSION pgcrypto;"); err != nil {
		t.Fatalf("beta_site does not own what the foreign restore made: %v", err)
	}

	// 3. Size and connections (one connection held open by alpha).
	hold := make(chan struct{})
	go func() { as(aRole, aPW, aDB, "SELECT pg_sleep(4);"); close(hold) }()
	var d *Database
	deadline := time.Now().Add(3 * time.Second)
	for {
		m.def().refreshStats(ctx)
		d, _ = m.SiteDatabase(ctx, "alpha")
		if d != nil && d.Connections >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if d == nil || d.Connections < 1 || d.SizeBytes < 1<<20 || d.MeasuredAt.IsZero() {
		t.Fatalf("alpha measured %+v", d)
	}
	t.Logf("alpha: %d bytes, %d connection(s)", d.SizeBytes, d.Connections)
	<-hold

	count := func() string {
		res, err := as(aRole, aPW, aDB, "SELECT count(*) FROM notes;")
		if err != nil {
			t.Fatalf("read alpha: %v", err)
		}
		return strings.TrimSpace(res.Stdout)
	}

	// 4. Clean stop and start: data survives.
	t3 := time.Now()
	m.Close()
	tStop := time.Since(t3)
	if n := ourServers(pg); n != 0 {
		t.Fatalf("%d postgres.exe left after a clean stop", n)
	}
	if _, err := os.Stat(filepath.Join(data, "postmaster.pid")); !os.IsNotExist(err) {
		t.Fatal("postmaster.pid left after a clean stop")
	}
	m = newMgr()
	t4 := time.Now()
	if err := m.Start(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	waitFor(StateRunning, time.Minute)
	t.Logf("clean stop %s, start %s", tStop.Round(time.Millisecond), time.Since(t4).Round(time.Millisecond))
	if c := count(); c != "5000" {
		t.Fatalf("after restart: %s rows", c)
	}

	// 5. Unclean kill of the postmaster: the supervisor recovers.
	pf, ok := readPidFile(data)
	if !ok {
		t.Fatal("no postmaster.pid")
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(pf.PID))
	if err != nil {
		t.Fatal(err)
	}
	t5 := time.Now()
	windows.TerminateProcess(h, 1)
	windows.WaitForSingleObject(h, 5000)
	windows.CloseHandle(h)
	deadline = time.Now().Add(time.Minute)
	for {
		s := m.Status()
		if s.State == StateRunning && s.Restarts == 1 {
			break
		}
		if time.Now().After(deadline) || s.State == StateCrashed {
			t.Fatalf("no recovery after a kill: %+v", s)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("recovered from a killed postmaster in %s", time.Since(t5).Round(time.Millisecond))
	if c := count(); c != "5000" {
		t.Fatalf("after kill: %s rows", c)
	}

	// 5b. An unclean stop with NextServer gone too: every postgres.exe is
	// killed at once (what the kill-on-close job does when NextServer dies),
	// postmaster.pid stays behind, and a fresh NextServer starts.
	m.def().o.Backoff = func(int) time.Duration { return time.Hour } // this manager must not restart it
	killAll(t, pg)
	deadline = time.Now().Add(30 * time.Second)
	for s := m.Status(); s.Crash == nil || s.Crash.RetryAt.IsZero(); s = m.Status() {
		if time.Now().After(deadline) {
			t.Fatalf("kill not noticed: %+v", s)
		}
		time.Sleep(50 * time.Millisecond)
	}
	m.Close()
	if _, err := os.Stat(filepath.Join(data, "postmaster.pid")); err != nil {
		t.Logf("note: postmaster.pid did not survive the kill (%v)", err)
	}
	stale, _ := readPidFile(data)
	m = newMgr()
	t6 := time.Now()
	m.Start(ctx, time.Minute)
	waitFor(StateRunning, time.Minute)
	if pf2, _ := readPidFile(data); pf2.PID == stale.PID {
		t.Fatal("still the old postmaster")
	}
	t.Logf("start after an unclean stop: %s", time.Since(t6).Round(time.Millisecond))
	if c := count(); c != "5000" {
		t.Fatalf("after unclean stop: %s rows", c)
	}

	// 6. Drop beta_site.
	if err := m.DropDatabase(ctx, "beta-site", "beta_site"); err != nil {
		t.Fatal(err)
	}
	if _, err := as(bRole, bPW, bDB, "SELECT 1;"); err == nil {
		t.Fatal("dropped database still reachable")
	}
	if res, _ := m.def().psql(ctx, pg, port, su, "postgres", "SELECT count(*) FROM pg_roles WHERE rolname = 'beta_site';"); strings.TrimSpace(res.Stdout) != "0" {
		t.Fatal("dropped role still exists")
	}
	if _, set, _ := env.GetVar(ctx, "beta-site", "DATABASE_URL"); set {
		t.Fatal("DATABASE_URL kept after drop")
	}

	// 7. Disable: stopped, data kept.
	if _, err := m.Disable(ctx); err != nil {
		t.Fatal(err)
	}
	if n := ourServers(pg); n != 0 {
		t.Fatalf("%d postgres.exe left after disable", n)
	}
	if _, err := os.Stat(filepath.Join(data, "PG_VERSION")); err != nil {
		t.Fatal("data folder removed by disable")
	}
}

// killAll ends every postgres.exe of this build, the postmaster first.
func killAll(t *testing.T, pg tools.Postgres) {
	if n, err := killOrphans(pg.Exe("postgres")); err != nil || n == 0 {
		t.Fatalf("kill: %d, %v", n, err)
	}
}

func freePort(t *testing.T) int {
	for p := 55433; p < 55533; p++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			ln.Close()
			return p
		}
	}
	t.Fatal("no free port")
	return 0
}

// ourServers counts live postgres.exe processes of this build.
func ourServers(pg tools.Postgres) int {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return -1
	}
	defer windows.CloseHandle(snap)
	var pe windows.ProcessEntry32
	pe.Size = 568
	n := 0
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		if img := imageOf(pe.ProcessID); img != "" && samePath(img, pg.Exe("postgres")) {
			n++
		}
	}
	return n
}
