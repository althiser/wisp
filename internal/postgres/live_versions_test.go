//go:build windows

package postgres

import (
	"context"
	"crypto/rand"
	"errors"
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

// TestLiveTwoVersions runs PostgreSQL 18 (the default server) and 17 side by
// side in console mode, as the current user on high ports (no Windows
// service is made): a site's database moves from 18 to 17 and back with
// its rows, the site's setting follows, the old copy is kept and deleted;
// a database using an 18-only feature is refused by 17 with pg_restore's
// own reason and stays where it was; the TimescaleDB pack is installed for
// real (licence-gated restart confirmed, CREATE EXTENSION, a hypertable)
// and survives a dump and restore. Opt in with NEXTSERVER_LIVE_PG=1.
// Downloads (two builds, the pack) go to .cache\live-postgres and are kept
// only if they were there before.
func TestLiveTwoVersions(t *testing.T) {
	if os.Getenv("NEXTSERVER_LIVE_PG") != "1" {
		t.Skip("set NEXTSERVER_LIVE_PG=1 to run two real PostgreSQL versions side by side")
	}
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("PostgreSQL refuses administrator rights; run the live test unelevated")
	}
	ctx := context.Background()
	_, file, _, _ := runtime.Caller(0)
	cacheRoot := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".cache", "live-postgres"))
	_, rootErr := os.Stat(cacheRoot)
	hadRoot := rootErr == nil
	cacheLayout, _ := paths.New(cacheRoot)
	if err := cacheLayout.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	var created []string
	for _, b := range []string{tools.PostgresVersion, "17.12.0"} {
		if _, err := os.Stat(cacheLayout.PostgresDir(b)); err != nil {
			created = append(created, cacheLayout.PostgresDir(b))
		}
	}
	t.Cleanup(func() {
		if !hadRoot {
			os.RemoveAll(cacheRoot)
			return
		}
		for _, d := range created {
			os.RemoveAll(d)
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
	m, err := New(Options{Layout: l, Store: st, Secrets: box, Tools: tm, Env: env, PackFiles: tm,
		Host: Host{Runner: proc.NewDirect(nil), RefuseAdmin: true}, StatsEvery: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	wait := func(major int) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Minute)
		for time.Now().Before(deadline) {
			s, _ := m.get(major)
			st := s.Status()
			switch st.State {
			case StateRunning:
				return
			case StateFailed, StateCrashed, StateRuntimeMissing:
				t.Fatalf("PostgreSQL %d %s: %+v", major, st.State, st.Error)
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("PostgreSQL %d did not start", major)
	}
	t0 := time.Now()
	if _, err := m.Enable(ctx, filepath.Join(root, "pgdata"), freePort(t)); err != nil {
		t.Fatal(err)
	}
	wait(18)
	if _, err := m.InstallServer(ctx, 17, freePort(t)); err != nil {
		t.Fatal(err)
	}
	wait(17)
	t.Logf("18 and 17 running after %s", time.Since(t0).Round(time.Millisecond))
	for _, in := range m.Servers(ctx) {
		t.Logf("server %d: %s port %d data %s", in.Major, in.Version, in.Port, in.DataDir)
	}

	site := func(name string) {
		if _, err := st.CreateSite(ctx, store.Site{Name: name, Type: store.SiteNext, SourceKind: store.SourceLocal,
			SourceLocation: `C:\src\` + name, Enabled: true}, store.PortRange{}); err != nil {
			t.Fatal(err)
		}
	}
	// asSite runs SQL as the site's own login, through its setting.
	asSite := func(name, sql string) string {
		t.Helper()
		u, err := url.Parse(env.vars[name]["DATABASE_URL"])
		if err != nil {
			t.Fatal(err)
		}
		pw, _ := u.User.Password()
		pg, _ := m.def().installed()
		res, err := m.def().psqlAs(ctx, pg, atoiPort(u.Port()), u.User.Username(), pw, strings.TrimPrefix(u.Path, "/"), sql)
		if err != nil {
			t.Fatalf("%s: %v %s", name, err, firstLine(res.Stderr))
		}
		return strings.TrimSpace(res.Stdout)
	}

	// 1. Move 18 -> 17 -> 18 with the rows.
	site("shop")
	if _, err := m.CreateDatabase(ctx, "shop", ""); err != nil {
		t.Fatal(err)
	}
	asSite("shop", "CREATE TABLE orders (id serial primary key, total int); INSERT INTO orders(total) SELECT g FROM generate_series(1, 20000) g; CREATE INDEX ON orders(total);")
	res, err := m.MoveDatabase(ctx, "shop", 17, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := asSite("shop", "SELECT count(*) || ',' || sum(total) || ',' || current_setting('server_version_num')::int / 10000 FROM orders;"); got != "20000,200010000,17" {
		t.Fatalf("after the move to 17: %s", got)
	}
	_, old, _ := m.Databases(ctx)
	if res.To != 17 || len(old) != 1 || old[0].Server != 18 {
		t.Fatalf("move %+v old %+v", res, old)
	}
	if err := m.DropOldDatabase(ctx, 18, "shop", "shop"); err != nil {
		t.Fatal(err)
	}
	asSite("shop", "INSERT INTO orders(total) VALUES (5);")
	if _, err := m.MoveDatabase(ctx, "shop", 18, false); err != nil {
		t.Fatal(err)
	}
	if got := asSite("shop", "SELECT count(*) || ',' || current_setting('server_version_num')::int / 10000 FROM orders;"); got != "20001,18" {
		t.Fatalf("after the move back: %s", got)
	}
	m.DropOldDatabase(ctx, 17, "shop", "shop")

	// 2. An 18-only feature (a virtual generated column): 17 refuses it,
	// nothing changes.
	site("blog")
	m.CreateDatabase(ctx, "blog", "")
	asSite("blog", "CREATE TABLE t (a int, b int GENERATED ALWAYS AS (a * 2) VIRTUAL); INSERT INTO t(a) VALUES (1), (2);")
	_, err = m.MoveDatabase(ctx, "blog", 17, false)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindMoveFailed {
		t.Fatalf("move with a virtual column: %v", err)
	}
	t.Logf("refused as expected: %s", e.Message)
	if d, _ := st.GetDatabase(ctx, "blog"); m.majorOf(d) != 18 || asSite("blog", "SELECT sum(b) FROM t;") != "6" {
		t.Fatal("blog changed after a refused move")
	}

	// 3. The TimescaleDB pack, for real.
	plan, err := m.PlanPack(ctx, "shop", "timescaledb")
	if err != nil || !plan.RestartNeeded || len(plan.Sites) != 2 {
		t.Fatalf("plan %+v %v", plan, err)
	}
	if _, err := m.InstallPack(ctx, "shop", "timescaledb", false); !errors.As(err, &e) || e.Kind != KindRestartRequired {
		t.Fatalf("unconfirmed: %v", err)
	}
	t1 := time.Now()
	if _, err := m.InstallPack(ctx, "shop", "timescaledb", true); err != nil {
		t.Fatal(err)
	}
	t.Logf("TimescaleDB pack installed (download, copy, restart, CREATE EXTENSION) in %s", time.Since(t1).Round(time.Millisecond))
	asSite("shop", "CREATE TABLE metrics (time timestamptz NOT NULL, v double precision); SELECT create_hypertable('metrics', by_range('time', INTERVAL '1 day')); INSERT INTO metrics SELECT now() - g * INTERVAL '1 hour', g FROM generate_series(1, 2000) g;")
	dump := filepath.Join(root, "shop.dump")
	if err := m.Dump(ctx, "shop", dump); err != nil {
		t.Fatal(err)
	}
	asSite("shop", "DELETE FROM metrics;")
	if err := m.RestoreDatabase(ctx, "shop", dump); err != nil {
		t.Fatal(err)
	}
	if got := asSite("shop", "SELECT count(*) || ',' || (SELECT count(*) FROM timescaledb_information.hypertables) FROM metrics;"); got != "2000,1" {
		t.Fatalf("after restore: %s", got)
	}
	// 17 has no TimescaleDB pack: the move stops before anything.
	if _, err := m.MoveDatabase(ctx, "shop", 17, true); !errors.As(err, &e) || e.Kind != KindPackMissing {
		t.Fatalf("move with timescaledb to 17: %v", err)
	}
	t.Logf("pack refusal: %s", e.Message)
}

func atoiPort(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}
