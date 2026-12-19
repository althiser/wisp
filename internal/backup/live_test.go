//go:build windows

package backup

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"wisp/internal/paths"
	"wisp/internal/postgres"
	"wisp/internal/proc"
	"wisp/internal/redis"
	"wisp/internal/secrets"
	"wisp/internal/store"
	"wisp/internal/tools"
)

// liveEnv is a site variable store for the live test (postgres.Env and the
// settings of Sites).
type liveEnv struct {
	mu   sync.Mutex
	vars map[string]string
	st   *store.Store
}

func (e *liveEnv) SetVar(_ context.Context, site, key, value string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vars[site+"/"+key] = value
	return nil
}

func (e *liveEnv) SetVarForSite(ctx context.Context, site string, siteID int64, key, value string) error {
	s, err := e.st.GetSiteByName(ctx, site)
	if err != nil {
		return err
	}
	if s.ID != siteID {
		return store.ErrNotFound
	}
	return e.SetVar(ctx, site, key, value)
}

func (e *liveEnv) CommitDatabaseMove(ctx context.Context, move store.DatabaseMove, url string) error {
	if err := e.st.CommitDatabaseMove(ctx, move, store.EnvPatch{SiteID: move.Source.SiteID}); err != nil {
		return err
	}
	return e.SetVar(ctx, move.Site, move.Source.EnvKey, url)
}

func (e *liveEnv) GetVar(_ context.Context, site, key string) (string, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v, ok := e.vars[site+"/"+key]
	return v, ok, nil
}

func (e *liveEnv) DeleteVar(_ context.Context, site, key string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.vars, site+"/"+key)
	return nil
}

// liveSites is the engine side for the live test: variables in liveEnv
// (DATABASE_URL left out, as package app does), and one real Redis server.
type liveSites struct {
	mu     sync.Mutex
	events []string
	env    *liveEnv
	redis  *redis.Instance
}

func (s *liveSites) ev(e string) { s.mu.Lock(); s.events = append(s.events, e); s.mu.Unlock() }

func (s *liveSites) StopForRestore(_ context.Context, site string) (bool, error) {
	s.ev("stop " + site)
	return true, nil
}

func (s *liveSites) StartAfterRestore(_ context.Context, site string) error {
	s.ev("start " + site)
	return nil
}

func (s *liveSites) BeginRestore(context.Context, string) (func(), error) { return func() {}, nil }

func (s *liveSites) Settings(_ context.Context, site string) (map[string]string, error) {
	s.env.mu.Lock()
	defer s.env.mu.Unlock()
	out := map[string]string{}
	for k, v := range s.env.vars {
		if name, ok := strings.CutPrefix(k, site+"/"); ok && name != "DATABASE_URL" {
			out[name] = v
		}
	}
	return out, nil
}

func (s *liveSites) ApplySettings(ctx context.Context, site string, set map[string]string) error {
	for k, v := range set {
		s.env.SetVar(ctx, site, k, v)
	}
	return nil
}

func (s *liveSites) SnapshotRedis(ctx context.Context, site, dst string) (bool, error) {
	if err := s.redis.Snapshot(ctx); err != nil {
		return false, err
	}
	b, err := os.ReadFile(filepath.Join(s.redis.Config().DataDir(), "dump.rdb"))
	if err != nil {
		return false, err
	}
	return true, os.WriteFile(dst, b, 0o600)
}

func (s *liveSites) RestoreRedis(ctx context.Context, site, src string, _ int64) error {
	if err := s.redis.Stop(ctx); err != nil {
		return err
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	s.ev("redis restore " + site)
	return s.redis.Restore(ctx, f)
}

func (s *liveSites) ApplyConfig(context.Context, string, SiteConfig) error { return nil }
func (s *liveSites) CreateFromBackup(context.Context, string, SiteConfig) ([]string, error) {
	return nil, fmt.Errorf("not in the live test")
}
func (s *liveSites) CreateDatabase(context.Context, string, string) (string, error) {
	return "", fmt.Errorf("not in the live test")
}

// TestLiveBackupRestore runs whole-site backups against the real pinned
// PostgreSQL and Redis builds in console mode (as the current user, on high
// ports), to a local temporary folder: a site with a database, Redis, a
// storage file and settings is backed up, all four are changed, the backup
// is restored and all four are back. Then retention, Test destination and a
// backup with the server off. Opt in with WISP_LIVE_TESTS=1. The
// downloads go to .cache\live-backup\tools (removed afterwards unless they
// were there before) and .cache\live-tools (Redis, shared with package
// redis). No password or connection string is printed.
func TestLiveBackupRestore(t *testing.T) {
	if os.Getenv("WISP_LIVE_TESTS") != "1" {
		t.Skip("set WISP_LIVE_TESTS=1 to run against real PostgreSQL and Redis downloads")
	}
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("PostgreSQL refuses administrator rights; run the live test unelevated")
	}
	ctx := context.Background()
	_, file, _, _ := runtime.Caller(0)
	cacheRoot := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".cache", "live-backup"))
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
		if !hadTools && os.Getenv("WISP_KEEP_LIVE_CACHE") != "1" {
			os.RemoveAll(gone)
		}
	})
	tm := tools.New(tools.Options{Layout: cacheLayout})
	redisCache, _ := paths.New(filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".cache", "live-tools")))
	redisCache.EnsureBase()
	rb, err := tools.New(tools.Options{Layout: redisCache}).EnsureRedis(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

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
	env := &liveEnv{vars: map[string]string{}, st: st}
	port := livePort(t)
	pgm, err := postgres.New(postgres.Options{Layout: l, Store: st, Secrets: box, Tools: tm, Env: env,
		Host: postgres.Host{Runner: proc.NewDirect(nil), RefuseAdmin: true}, StatsEvery: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer pgm.Close()
	t0 := time.Now()
	if _, err := pgm.Enable(ctx, filepath.Join(root, "pgdata"), port); err != nil {
		t.Fatal(err)
	}
	for s := pgm.Status(); s.State != postgres.StateRunning; s = pgm.Status() {
		if s.State == postgres.StateFailed || s.State == postgres.StateCrashed || s.State == postgres.StateRuntimeMissing {
			t.Fatalf("server %s: %+v", s.State, s.Error)
		}
		if time.Since(t0) > 5*time.Minute {
			t.Fatalf("server not running after 5 minutes: %s", s.State)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("database server running after %s (download cached before: %v)", time.Since(t0).Round(time.Millisecond), hadTools)
	pg, _ := tm.InstalledPostgres()

	site, err := st.CreateSite(ctx, store.Site{Name: "shop", Type: store.SiteNode, SourceKind: store.SourceLocal,
		SourceLocation: `C:\src\shop`, Enabled: true}, store.PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	l.EnsureSite("shop")
	if _, err := pgm.CreateDatabase(ctx, "shop", ""); err != nil {
		t.Fatal(err)
	}
	connURL, _, _ := env.GetVar(ctx, "shop", "DATABASE_URL")
	sql := func(conn, q string) (string, error) {
		u, err := url.Parse(conn)
		if err != nil {
			return "", err
		}
		pw, _ := u.User.Password()
		cmd := exec.Command(pg.Exe("psql"), "-X", "-w", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-h", "localhost", "-p", u.Port(),
			"-U", u.User.Username(), "-d", strings.TrimPrefix(u.Path, "/"), "-c", q)
		cmd.Env = append(os.Environ(), "PGPASSWORD="+pw, "PGCONNECT_TIMEOUT=5")
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	must := func(q string) string {
		t.Helper()
		out, err := sql(connURL, q)
		if err != nil {
			t.Fatalf("query failed: %v: %s", err, firstLine(out))
		}
		return out
	}
	must("CREATE TABLE notes (id int PRIMARY KEY, body text NOT NULL); INSERT INTO notes SELECT g, 'note ' || g || ' ' || repeat('x', 150) FROM generate_series(1, 20000) g;")
	fingerprint := func() string {
		return must("SELECT count(*) || ':' || md5(string_agg(id::text || body, ',' ORDER BY id)) FROM notes;")
	}
	original := fingerprint()

	// Redis for the site: a real server in the site's redis folder.
	rport, err := redis.PickPort(26380, 26479, nil, redis.CheckPort)
	if err != nil {
		t.Fatal(err)
	}
	ri, err := redis.New(redis.Options{Server: rb.Server, Config: redis.Config{Port: rport, Password: redis.NewPassword(redis.PasswordLength),
		Dir: l.SiteRedisDir("shop"), MaxMemory: 64 << 20}, StopTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := ri.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer ri.Kill()
	st.PutSiteRedis(ctx, store.SiteRedis{SiteID: site.ID, Port: rport, Password: []byte{1}, MaxMemory: 64 << 20, Enabled: true})
	rset := func(k, v string) {
		t.Helper()
		c, err := ri.Dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Do("SET", k, v); err != nil {
			t.Fatal(err)
		}
	}
	rget := func(k string) string {
		t.Helper()
		c, err := ri.Dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		r, err := c.Do("GET", k)
		if err != nil {
			t.Fatal(err)
		}
		return r.Str
	}
	rset("queue:job", "first")

	// Settings and a storage file (a generated secret, as an app would).
	env.SetVar(ctx, "shop", "API_KEY", "live-secret-value-1")
	st.SetEnvVar(ctx, site.ID, "API_KEY", []byte{1})
	storeFile := filepath.Join(l.SiteStorage("shop"), "secrets", "app-secrets.json")
	os.MkdirAll(filepath.Dir(storeFile), 0o755)
	os.WriteFile(storeFile, []byte(`{"encryptionKey":"generated-1"}`), 0o600)

	sites := &liveSites{env: env, redis: ri}
	m, err := New(Options{Store: st, Secrets: box, Layout: l, Postgres: pgm, Sites: sites, Version: "live",
		PostgresVersion: tools.PostgresVersion, RedisVersion: tools.RedisVersion})
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "backups")
	if _, err := m.SetGlobal(ctx, Settings{Schedule: Schedule{Kind: ScheduleOff}, Destination: dest, Keep: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetPassword(ctx, "live backup password"); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	wait := func(kind string) Run {
		t.Helper()
		deadline := time.Now().Add(5 * time.Minute)
		for time.Now().Before(deadline) {
			s, err := m.State(ctx, "shop")
			if err != nil {
				t.Fatal(err)
			}
			if s.Active == nil {
				for _, r := range s.Runs {
					if r.Kind == kind {
						return r
					}
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("no %s run finished", kind)
		return Run{}
	}

	// 1. Back up now.
	t1 := time.Now()
	if _, err := m.BackUpNow(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	r := wait(KindManual)
	if r.Status != StatusSucceeded || r.Error != nil || len(r.Parts) != 5 {
		t.Fatalf("backup %+v %+v", r, r.Error)
	}
	size, _, err := hashFile(filepath.Join(dest, r.File))
	if err != nil || size != r.SizeBytes {
		t.Fatalf("file %d bytes (%v), run says %d", size, err, r.SizeBytes)
	}
	if left, _ := os.ReadDir(l.BackupStaging()); len(left) != 0 {
		t.Fatalf("staging not emptied: %v", left)
	}
	raw, _ := os.ReadFile(filepath.Join(dest, r.File))
	if strings.Contains(string(raw), "live-secret-value-1") {
		t.Fatal("the backup file holds a setting in plain text")
	}
	t.Logf("backup: %s, %d bytes, parts %v", time.Since(t1).Round(time.Millisecond), size, r.Parts)

	// 2. Change all four.
	must("DELETE FROM notes WHERE id % 2 = 0; UPDATE notes SET body = 'changed'; CREATE TABLE extra (x int);")
	rset("queue:job", "second")
	rset("later", "x")
	env.SetVar(ctx, "shop", "API_KEY", "changed")
	os.WriteFile(storeFile, []byte(`{"encryptionKey":"generated-2"}`), 0o600)
	os.WriteFile(filepath.Join(l.SiteStorage("shop"), "new.txt"), []byte("new"), 0o600)
	if fingerprint() == original {
		t.Fatal("the change did not change anything")
	}

	// 3. Restore every part.
	t2 := time.Now()
	if _, err := m.Restore(ctx, "shop", r.File, "", []string{PartDatabase, PartRedis, PartSettings, PartStorage}, "", "shop"); err != nil {
		t.Fatal(err)
	}
	rr := wait(KindRestore)
	if rr.Status != StatusSucceeded || rr.SafetyFile == "" {
		t.Fatalf("restore %+v %+v %+v", rr, rr.Error, rr.PartResults)
	}
	if got := fingerprint(); got != original {
		t.Fatalf("database after restore %s, want %s", got, original)
	}
	if out, err := sql(connURL, "SELECT count(*) FROM extra;"); err == nil {
		t.Fatalf("a table made after the backup survived the restore: %s", out)
	}
	if v := rget("queue:job"); v != "first" {
		t.Fatalf("redis after restore: %q", v)
	}
	if v := rget("later"); v != "" {
		t.Fatalf("a key made after the backup survived: %q", v)
	}
	if v, _, _ := env.GetVar(ctx, "shop", "API_KEY"); v != "live-secret-value-1" {
		t.Fatal("the setting did not come back")
	}
	if b, _ := os.ReadFile(storeFile); string(b) != `{"encryptionKey":"generated-1"}` {
		t.Fatalf("storage file after restore: %s", b)
	}
	if _, err := os.Stat(filepath.Join(l.SiteStorage("shop"), "new.txt")); err == nil {
		t.Fatal("a storage file made after the backup is still in the storage folder")
	}
	if now, _, _ := env.GetVar(ctx, "shop", "DATABASE_URL"); now != connURL {
		t.Fatal("the connection string changed")
	}
	t.Logf("restore of four parts: %s, results %+v", time.Since(t2).Round(time.Millisecond), rr.PartResults)

	// 4. Retention keeps three regular backups and the safety backup.
	for i := 0; i < 3; i++ {
		if _, err := m.BackUpNow(ctx, "shop"); err != nil {
			t.Fatal(err)
		}
		if r := wait(KindManual); r.Status != StatusSucceeded {
			t.Fatalf("backup %d: %+v", i, r.Error)
		}
	}
	files, _ := m.Files(ctx, "shop")
	entries, _ := os.ReadDir(dest)
	if len(files) != 4 || len(entries) != 4 {
		t.Fatalf("retention: %d backups, %d files in the folder", len(files), len(entries))
	}

	// 5. Test destination.
	if res := m.TestDestination(ctx, filepath.Join(t.TempDir(), "elsewhere")); !res.OK {
		t.Fatalf("good folder: %+v", res.Problem)
	}

	// 6. With the server off, a backup fails plainly.
	if _, err := pgm.Disable(ctx); err != nil {
		t.Fatal(err)
	}
	m.BackUpNow(ctx, "shop")
	if r := wait(KindManual); r.Status != StatusFailed || r.Error.Code != CodeServerOff {
		t.Fatalf("server off: %+v", r)
	}
	if err := ri.Stop(ctx); err != nil {
		t.Logf("stop redis: %v", err)
	}
}

func livePort(t *testing.T) int {
	for p := 56433; p < 56533; p++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			ln.Close()
			return p
		}
	}
	t.Fatal("no free port")
	return 0
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
