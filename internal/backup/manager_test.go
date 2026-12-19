package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"wisp/internal/paths"
	"wisp/internal/secrets"
	"wisp/internal/store"
)

// ---- fakes -------------------------------------------------------------

type fakePG struct {
	mu         sync.Mutex
	state      string
	dumps      []string
	restored   []string
	data       map[string]string // database -> what a dump writes
	restoreErr error
	events     *[]string
}

func (f *fakePG) ServerState() string { f.mu.Lock(); defer f.mu.Unlock(); return f.state }

func (f *fakePG) Dump(_ context.Context, db, file string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dumps = append(f.dumps, db)
	if f.events != nil {
		*f.events = append(*f.events, "dump "+db)
	}
	return os.WriteFile(file, []byte("PGDMP "+db+" "+f.data[db]), 0o600)
}

func (f *fakePG) CheckArchive(_ context.Context, file string) (int, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, err
	}
	if !bytes.HasPrefix(b, []byte("PGDMP")) {
		return 0, errors.New("not an archive")
	}
	return 3, nil
}

type restoreErr struct{ state string }

func (e restoreErr) Error() string        { return "restore failed: " + e.state }
func (e restoreErr) RestoreState() string { return e.state }

func (f *fakePG) RestoreDatabase(_ context.Context, db, file string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := os.ReadFile(file)
	f.restored = append(f.restored, string(b))
	if f.events != nil {
		*f.events = append(*f.events, "restore "+db)
	}
	if f.restoreErr != nil {
		return f.restoreErr
	}
	_, data, _ := strings.Cut(strings.TrimPrefix(string(b), "PGDMP "), " ")
	f.data[db] = data
	return nil
}

// fakeSites is the engine side: variables, Redis data and site control.
type fakeSites struct {
	mu        sync.Mutex
	st        *store.Store
	events    *[]string
	running   bool
	stopErr   error
	beginErr  error
	redisErr  error
	env       map[string]map[string]string
	redis     map[string]string // site -> its Redis data
	configs   []SiteConfig
	restoring bool
}

func (s *fakeSites) ev(e string) { *s.events = append(*s.events, e) }

func (s *fakeSites) StopForRestore(_ context.Context, site string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopErr != nil {
		return false, s.stopErr
	}
	s.ev("stop " + site)
	was := s.running
	s.running = false
	return was, nil
}

func (s *fakeSites) StartAfterRestore(_ context.Context, site string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ev("start " + site)
	s.running = true
	return nil
}

func (s *fakeSites) BeginRestore(_ context.Context, site string) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.beginErr != nil {
		return nil, s.beginErr
	}
	s.restoring = true
	return func() { s.mu.Lock(); s.restoring = false; s.mu.Unlock() }, nil
}

func (s *fakeSites) Settings(_ context.Context, site string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for k, v := range s.env[site] {
		out[k] = v
	}
	return out, nil
}

func (s *fakeSites) ApplySettings(_ context.Context, site string, set map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.env[site] == nil {
		s.env[site] = map[string]string{}
	}
	keys := make([]string, 0, len(set))
	for k, v := range set {
		s.env[site][k] = v
		keys = append(keys, k)
	}
	slices.Sort(keys)
	s.ev("settings " + site + " " + strings.Join(keys, ","))
	return nil
}

func (s *fakeSites) SnapshotRedis(_ context.Context, site, dst string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.redis[site]
	if !ok {
		return false, nil
	}
	s.ev("redis snapshot " + site)
	return true, os.WriteFile(dst, []byte("REDIS0012"+d), 0o600)
}

func (s *fakeSites) RestoreRedis(_ context.Context, site, src string, maxMemory int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.redisErr != nil {
		return s.redisErr
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	s.redis[site] = strings.TrimPrefix(string(b), "REDIS0012")
	s.ev("redis restore " + site)
	return nil
}

func (s *fakeSites) ApplyConfig(_ context.Context, site string, c SiteConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configs = append(s.configs, c)
	s.ev("config " + site)
	return nil
}

func (s *fakeSites) CreateFromBackup(ctx context.Context, name string, c SiteConfig) ([]string, error) {
	_, err := s.st.CreateSite(ctx, store.Site{Name: name, Type: store.SiteType(c.Type), SourceKind: store.SourceKind(c.Source.Kind),
		SourceLocation: c.Source.Location, SourceBranch: c.Source.Branch, TagPattern: c.Source.TagPattern, Enabled: true}, store.PortRange{})
	s.mu.Lock()
	s.ev("create " + name)
	s.mu.Unlock()
	return nil, err
}

func (s *fakeSites) CreateDatabase(ctx context.Context, site, envKey string) (string, error) {
	st, err := s.st.GetSiteByName(ctx, site)
	if err != nil {
		return "", err
	}
	db := strings.ReplaceAll(site, "-", "_")
	if envKey == "" {
		envKey = "DATABASE_URL"
	}
	s.mu.Lock()
	s.ev("create database " + db)
	s.mu.Unlock()
	return db, s.st.PutDatabase(ctx, store.Database{Name: db, SiteID: st.ID, EnvKey: envKey, Password: []byte{1}})
}

type fakeNet struct {
	mu          sync.Mutex
	calls       []string
	passwords   []string
	err         error
	disconnects int
}

func (n *fakeNet) Connect(share, user, password string) (func() error, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, share+" as "+user)
	n.passwords = append(n.passwords, password)
	if n.err != nil {
		return nil, n.err
	}
	return func() error { n.mu.Lock(); n.disconnects++; n.mu.Unlock(); return nil }, nil
}

type harness struct {
	m      *Manager
	st     *store.Store
	pg     *fakePG
	sites  *fakeSites
	net    *fakeNet
	layout paths.Layout
	dest   string
	now    time.Time
	nowMu  sync.Mutex
	logs   *bytes.Buffer
	events []string
	shop   store.Site
}

func (h *harness) clock() time.Time { h.nowMu.Lock(); defer h.nowMu.Unlock(); return h.now }
func (h *harness) set(t time.Time)  { h.nowMu.Lock(); h.now = t; h.nowMu.Unlock() }

const (
	testPassword  = "first backup password"
	testPassword2 = "second backup password"
	secretValue   = "s3cret-value-that-must-not-leak"
)

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	l, _ := paths.New(root)
	l.EnsureBase()
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := make([]byte, 32)
	rand.Read(key)
	box, _ := secrets.NewBox(key)
	h := &harness{st: st, layout: l, dest: filepath.Join(root, "dest"), logs: &bytes.Buffer{},
		now: time.Date(2027, 6, 10, 12, 0, 0, 0, time.UTC)}
	h.pg = &fakePG{state: "running", data: map[string]string{"shop": "v1"}, events: &h.events}
	h.sites = &fakeSites{st: st, events: &h.events, running: true,
		env:   map[string]map[string]string{"shop": {"API_KEY": secretValue, "SITE_URL": "https://shop.example"}},
		redis: map[string]string{"shop": "r1"}}
	h.net = &fakeNet{}
	m, err := New(Options{Store: st, Secrets: box, Layout: l, Postgres: h.pg, Sites: h.sites, Network: h.net,
		DriveType: func(string) uint32 { return driveFixed }, Now: h.clock, Location: time.UTC,
		Version: "0.1.0", PostgresVersion: "18.7.0", RedisVersion: "8.10.3",
		Export: secrets.ExportParams{Time: 1, Memory: 8 * 1024, Threads: 1},
		Logger: slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		t.Fatal(err)
	}
	h.m = m
	site, err := st.CreateSite(ctx, store.Site{Name: "shop", Type: store.SiteNode, SourceKind: store.SourceLocal, SourceLocation: `C:\src\shop`,
		Enabled: true, Commands: store.Commands{Install: "pnpm install", Build: "pnpm build", Start: "pnpm start"}, HealthPath: "/"}, store.PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	h.shop = site
	if err := st.PutDatabase(ctx, store.Database{Name: "shop", SiteID: site.ID, EnvKey: "DATABASE_URL", Password: []byte{1},
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSiteRedis(ctx, store.SiteRedis{SiteID: site.ID, Port: 6380, Password: []byte{1}, MaxMemory: 64 << 20, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"API_KEY", "SITE_URL"} {
		st.SetEnvVar(ctx, site.ID, k, []byte{1})
	}
	l.EnsureSite("shop")
	h.writeStorage(t, map[string]string{"uploads/a.txt": "file a", "secrets/app-secrets.json": `{"key":"generated"}`})
	os.MkdirAll(filepath.Join(l.SiteStorage("shop"), "empty"), 0o755)
	if _, err := m.SetGlobal(ctx, Settings{Schedule: Schedule{Kind: ScheduleDaily, At: "03:00"}, Destination: h.dest, Keep: 3}); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) writeStorage(t *testing.T, files map[string]string) {
	t.Helper()
	for p, c := range files {
		full := filepath.Join(h.layout.SiteStorage("shop"), filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h.m.forgetSize("shop")
}

func (h *harness) readStorage(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	root := h.layout.SiteStorage("shop")
	filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			rel, _ := filepath.Rel(root, p)
			b, _ := os.ReadFile(p)
			out[filepath.ToSlash(rel)] = string(b)
		}
		return nil
	})
	return out
}

// runJob runs one job synchronously, as the worker would.
func (h *harness) runJob(t *testing.T, j *job) {
	t.Helper()
	h.m.mu.Lock()
	h.m.active = j
	j.status = StatusRunning
	h.m.mu.Unlock()
	h.m.runJob(context.Background(), j)
	h.m.mu.Lock()
	h.m.active = nil
	h.m.mu.Unlock()
}

// drain runs whatever is queued.
func (h *harness) drain(t *testing.T) int {
	t.Helper()
	n := 0
	for {
		h.m.mu.Lock()
		if len(h.m.queue) == 0 {
			h.m.mu.Unlock()
			return n
		}
		j := h.m.queue[0]
		h.m.queue = h.m.queue[1:]
		h.m.mu.Unlock()
		h.runJob(t, j)
		n++
	}
}

func (h *harness) backUp(t *testing.T) Run {
	t.Helper()
	h.set(h.clock().Add(time.Minute))
	h.runJob(t, &job{site: "shop", kind: KindManual})
	st, err := h.m.State(context.Background(), "shop")
	if err != nil || len(st.Runs) == 0 {
		t.Fatalf("state %+v %v", st, err)
	}
	return st.Runs[0]
}

func (h *harness) lastRestore(t *testing.T) Run {
	t.Helper()
	st, _ := h.m.State(context.Background(), "shop")
	for _, r := range st.Runs {
		if r.Kind == KindRestore {
			return r
		}
	}
	t.Fatal("no restore run")
	return Run{}
}

func readManifest(t *testing.T, file string) Manifest {
	t.Helper()
	a, err := openArchive(file)
	if err != nil {
		t.Fatalf("open %s: %v", file, err)
	}
	defer a.Close()
	return a.mf
}

// ---- tests ---------------------------------------------------------------

func TestBackupHoldsEveryPart(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.m.SetPassword(ctx, testPassword); err != nil {
		t.Fatal(err)
	}
	r := h.backUp(t)
	want := SiteFileName("shop", h.clock())
	if r.Status != StatusSucceeded || r.File != want || r.Destination != h.dest || r.SizeBytes == 0 || len(r.Warnings) != 0 {
		t.Fatalf("run %+v %+v", r, r.Error)
	}
	if !slices.Equal(r.Parts, AllParts) {
		t.Fatalf("parts %v", r.Parts)
	}
	// Redis first, then the database right after it.
	if strings.Join(h.events, "|") != "redis snapshot shop|dump shop" {
		t.Fatalf("order %v", h.events)
	}
	file := filepath.Join(h.dest, want)
	mf := readManifest(t, file)
	if mf.Site != "shop" || mf.Version != archiveVersion || mf.WISP != "0.1.0" || mf.Postgres != "18.7.0" || mf.Redis != "8.10.3" ||
		mf.Database != "shop" || mf.KeyID == "" || len(mf.Storage) != 2 || !slices.Contains(mf.Folders, "empty") || mf.Kind != KindManual {
		t.Fatalf("manifest %+v", mf)
	}
	// Every part checks out; the settings open with the password only.
	a, _ := openArchive(file)
	defer a.Close()
	if err := a.verify(AllParts); err != nil {
		t.Fatal(err)
	}
	sealed, _ := a.partBytes(PartSettings, settingsLimit)
	if _, err := secrets.OpenExport(sealed, "wrong password!!"); !errors.Is(err, secrets.ErrWrongPassphrase) {
		t.Fatalf("wrong password: %v", err)
	}
	plain, err := secrets.OpenExport(sealed, testPassword)
	if err != nil || !strings.Contains(string(plain), secretValue) {
		t.Fatalf("settings %v", err)
	}
	cfg, err := a.siteConfig()
	if err != nil || cfg.Name != "shop" || cfg.Commands.Build != "pnpm build" || cfg.Source.Location != `C:\src\shop` || cfg.RedisMaxMemory != 64<<20 {
		t.Fatalf("site.json %+v %v", cfg, err)
	}
	// No secret anywhere but sealed: not in the manifest, site.json, the
	// file's plain bytes, the state or the log.
	raw, _ := os.ReadFile(file)
	st, _ := h.m.State(ctx, "shop")
	sb, _ := json.Marshal(st)
	for name, b := range map[string][]byte{"file": raw, "state": sb, "log": h.logs.Bytes()} {
		if bytes.Contains(b, []byte(secretValue)) || bytes.Contains(b, []byte(testPassword)) {
			t.Fatalf("%s holds a secret", name)
		}
	}
	// Staging is left empty; only the file is at the destination.
	if left, _ := os.ReadDir(h.layout.BackupStaging()); len(left) != 0 {
		t.Fatalf("staging left: %v", left)
	}
	if entries, _ := os.ReadDir(h.dest); len(entries) != 1 {
		t.Fatalf("destination: %v", entries)
	}
	files, err := h.m.Files(ctx, "shop")
	if err != nil || len(files) != 1 || files[0].Name != want || files[0].KeyMatches == nil || !*files[0].KeyMatches || files[0].Format != FormatSite {
		t.Fatalf("files %+v %v", files, err)
	}
	if st.Contents.Database != "shop" || !st.Contents.Redis || st.Contents.Settings != 2 || st.Contents.Storage.Files != 2 || st.Empty || !st.PasswordSet || !st.IncludeStorage {
		t.Fatalf("contents %+v", st)
	}
}

func TestBackupWithoutPasswordLeavesSettingsOut(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	inc := false
	if err := h.m.SetOverride(ctx, "shop", Override{}, &inc); err != nil {
		t.Fatal(err)
	}
	r := h.backUp(t)
	if r.Status != StatusSucceeded || slices.Contains(r.Parts, PartSettings) || slices.Contains(r.Parts, PartStorage) ||
		len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "no backup password") {
		t.Fatalf("run %+v", r)
	}
	files, _ := h.m.Files(ctx, "shop")
	if len(files) != 1 || files[0].Warnings != 1 || files[0].KeyMatches != nil {
		t.Fatalf("files %+v", files)
	}
	if st, _ := h.m.State(ctx, "shop"); st.IncludeStorage || st.PasswordSet {
		t.Fatalf("state %+v", st)
	}
}

func TestStorageSkipsLinks(t *testing.T) {
	h := newHarness(t)
	dir := h.layout.SiteStorage("shop")
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "elsewhere.txt"), []byte("not ours"), 0o600)
	linked := os.Symlink(outside, filepath.Join(dir, "link")) == nil
	if !linked {
		t.Log("symbolic links not allowed here (no developer mode); only the unreadable case is checked")
	}
	r := h.backUp(t)
	if r.Status != StatusSucceeded {
		t.Fatalf("run %+v", r.Error)
	}
	mf := readManifest(t, filepath.Join(h.dest, r.File))
	for _, s := range mf.Storage {
		if strings.Contains(s.Path, "elsewhere") {
			t.Fatalf("followed a link: %+v", mf.Storage)
		}
	}
	if linked {
		hasLinkWarn := false
		for _, w := range r.Warnings {
			if strings.Contains(w, "links are never followed") {
				hasLinkWarn = true
				break
			}
		}
		if len(mf.Skipped) != 1 || mf.Skipped[0].Reason != "link" || !hasLinkWarn {
			t.Fatalf("skipped %+v warnings %v", mf.Skipped, r.Warnings)
		}
	}
}

func TestBackupFailsPlainlyWhenServerIsDown(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, c := range []struct{ state, msg string }{
		{"off", "turned off"},
		{"crashed", "crashed"},
		{"starting", "isn't running"},
	} {
		h.pg.state = c.state
		h.runJob(t, &job{site: "shop", kind: KindScheduled})
		st, _ := h.m.State(ctx, "shop")
		if st.Failing == nil || st.Failing.Error == nil || st.Failing.Error.Code != CodeServerOff || !strings.Contains(st.Failing.Error.Message, c.msg) {
			t.Fatalf("%s: %+v", c.state, st.Failing)
		}
	}
	if len(h.pg.dumps) != 0 {
		t.Fatalf("dumped while down: %v", h.pg.dumps)
	}
	h.pg.state = "running"
	h.sites.redisErr = nil
	h.runJob(t, &job{site: "shop", kind: KindManual})
	if st, _ := h.m.State(ctx, "shop"); st.Failing != nil || st.LastOK == nil || len(st.Runs) != 4 {
		t.Fatalf("after a good run: %+v", st)
	}
}

func TestOneJobPerSite(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.m.BackUpNow(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	var be *Error
	if _, err := h.m.BackUpNow(ctx, "shop"); !errors.As(err, &be) || be.Kind != KindInvalidState {
		t.Fatalf("second request: %v", err)
	}
	st, _ := h.m.State(ctx, "shop")
	if st.Active == nil || st.Active.Status != StatusQueued || st.Active.Kind != KindManual {
		t.Fatalf("active %+v", st.Active)
	}
	if n := h.drain(t); n != 1 {
		t.Fatalf("ran %d jobs", n)
	}
	if _, err := h.m.BackUpNow(ctx, "nope"); !errors.As(err, &be) || be.Kind != KindNotFound {
		t.Fatalf("unknown site: %v", err)
	}
}

func TestWorkerRunsJobsOneAtATime(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	site, _ := h.st.CreateSite(ctx, store.Site{Name: "blog", Type: store.SiteNode, SourceKind: store.SourceLocal, SourceLocation: `C:\src\blog`, Enabled: true}, store.PortRange{})
	h.st.PutDatabase(ctx, store.Database{Name: "blog", SiteID: site.ID, EnvKey: "DATABASE_URL", Password: []byte{1}})
	block := make(chan struct{})
	var mu sync.Mutex
	running, most := 0, 0
	h.m.o.Postgres = &countingPG{fakePG: h.pg, enter: func() {
		mu.Lock()
		running++
		most = max(most, running)
		mu.Unlock()
		<-block
		mu.Lock()
		running--
		mu.Unlock()
	}}
	if err := h.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer h.m.Close()
	h.m.BackUpNow(ctx, "shop")
	h.m.BackUpNow(ctx, "blog")
	time.Sleep(200 * time.Millisecond)
	close(block)
	deadline := time.Now().Add(10 * time.Second)
	for {
		a, _ := h.st.ListBackupRuns(ctx, "shop", 5)
		b, _ := h.st.ListBackupRuns(ctx, "blog", 5)
		if len(a) == 1 && len(b) == 1 && a[0].Status != StatusRunning && b[0].Status != StatusRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runs did not finish: %+v %+v", a, b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if most != 1 {
		t.Fatalf("%d backups ran at once", most)
	}
}

type countingPG struct {
	*fakePG
	enter func()
}

func (c *countingPG) Dump(ctx context.Context, db, file string) error {
	c.enter()
	return c.fakePG.Dump(ctx, db, file)
}

func TestScheduleMissedRunsOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	// The defaults changed at 12:00 on June 10 (newHarness); the last
	// scheduled run was before that, on June 1.
	h.st.AddBackupRun(ctx, store.BackupRun{Site: "shop", Kind: KindScheduled, Status: StatusSucceeded,
		StartedAt: time.Date(2027, 6, 1, 3, 0, 0, 0, time.UTC), FinishedAt: time.Date(2027, 6, 1, 3, 0, 5, 0, time.UTC)})
	if next := h.m.checkDue(ctx); !next.Equal(time.Date(2027, 6, 11, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("next %v", next)
	}
	if n := h.drain(t); n != 0 {
		t.Fatalf("ran %d", n)
	}
	h.set(time.Date(2027, 6, 15, 9, 0, 0, 0, time.UTC))
	h.m.checkDue(ctx)
	h.m.checkDue(ctx)
	if n := h.drain(t); n != 1 {
		t.Fatalf("missed slots ran %d times, want once", n)
	}
	if next := h.m.checkDue(ctx); !next.Equal(time.Date(2027, 6, 16, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("next after catching up %v", next)
	}
	if n := h.drain(t); n != 0 {
		t.Fatalf("ran %d more", n)
	}
	h.runJob(t, &job{site: "shop", kind: KindManual})
	if next := h.m.checkDue(ctx); !next.Equal(time.Date(2027, 6, 16, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("next after a manual run %v", next)
	}
	off := Schedule{Kind: ScheduleOff}
	if err := h.m.SetOverride(ctx, "shop", Override{Schedule: &off}, nil); err != nil {
		t.Fatal(err)
	}
	h.set(time.Date(2027, 6, 20, 9, 0, 0, 0, time.UTC))
	if next := h.m.checkDue(ctx); !next.IsZero() || h.drain(t) != 0 {
		t.Fatalf("off: next %v", next)
	}
	if err := h.m.SetOverride(ctx, "shop", Override{}, nil); err != nil {
		t.Fatal(err)
	}
	if next := h.m.checkDue(ctx); !next.Equal(time.Date(2027, 6, 21, 3, 0, 0, 0, time.UTC)) || h.drain(t) != 0 {
		t.Fatalf("back on: next %v", next)
	}
}

// An empty site is not scheduled by the defaults, but by its own schedule;
// the first start of site backups does not make old sites due at once.
func TestEmptySiteAndFirstStart(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	site, _ := h.st.CreateSite(ctx, store.Site{Name: "docs", Type: store.SiteStatic, SourceKind: store.SourceLocal, SourceLocation: `C:\src\docs`, Enabled: true}, store.PortRange{})
	st, err := h.m.State(ctx, "docs")
	if err != nil || !st.Empty || !st.NextAt.IsZero() {
		t.Fatalf("empty site %+v %v", st, err)
	}
	daily := Schedule{Kind: ScheduleDaily, At: "04:00"}
	if err := h.m.SetOverride(ctx, "docs", Override{Schedule: &daily}, nil); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.m.State(ctx, "docs"); st.NextAt.IsZero() {
		t.Fatal("own schedule not used")
	}
	// Back up now works: site.json only.
	h.runJob(t, &job{site: "docs", kind: KindManual})
	if st, _ := h.m.State(ctx, "docs"); len(st.Runs) != 1 || !slices.Equal(st.Runs[0].Parts, []string{PartSite}) {
		t.Fatalf("empty backup %+v", st.Runs)
	}
	_ = site
	// An old site with no scheduled run: the first start is the base.
	h.set(time.Date(2027, 7, 1, 12, 0, 0, 0, time.UTC))
	if err := h.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	h.m.Close()
	if st, _ := h.m.State(ctx, "shop"); !st.NextAt.Equal(time.Date(2027, 7, 2, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("next after first start %v", st.NextAt)
	}
}

// writeOwnLegacy writes a legacy .dump backup with its sidecar.
func writeOwnLegacy(dir, db string, t0 time.Time, content string) string {
	name := FileName(db, t0)
	os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
	sum := sha256.Sum256([]byte(content))
	writeSidecar(filepath.Join(dir, name+sidecarExt), sidecar{Product: sidecarProd, Database: db, File: name, Kind: KindScheduled,
		CreatedAt: t0, SizeBytes: int64(len(content)), SHA256: hex.EncodeToString(sum[:])})
	return name
}

func TestRetentionOnlyTouchesOwnFiles(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	os.MkdirAll(h.dest, 0o755)
	day := func(d int) time.Time { return time.Date(2027, 6, d, 3, 0, 0, 0, time.UTC) }
	legacy := []string{writeOwnLegacy(h.dest, "shop", day(1), "PGDMP shop old1"), writeOwnLegacy(h.dest, "shop", day(2), "PGDMP shop old2")}
	// Another site's backup, and a copy of it renamed to look like ours
	// (its manifest still names the other site).
	blog, _ := h.st.CreateSite(ctx, store.Site{Name: "blog", Type: store.SiteNode, SourceKind: store.SourceLocal, SourceLocation: `C:\b`, Enabled: true}, store.PortRange{})
	_ = blog
	h.set(time.Date(2027, 6, 3, 3, 0, 0, 0, time.UTC))
	h.runJob(t, &job{site: "blog", kind: KindManual})
	blogFile := SiteFileName("blog", h.clock())
	renamed := SiteFileName("shop", day(3).Add(time.Hour))
	b, _ := os.ReadFile(filepath.Join(h.dest, blogFile))
	os.WriteFile(filepath.Join(h.dest, renamed), b, 0o600)
	foreign := map[string]string{
		"wisp-shop-20260601T030000Z.wispbak.partial": "partial",
		"wisp-shop-2026-06-01.wispbak":               "other shape",
		"important.wispbak":                          "user file",
		"WISP-SHOP-20260601T020000Z.NSBACKUP":        "case",
		SiteFileName("shop", day(4).Add(time.Hour)):  "not a zip",
		FileName("shop", day(2).Add(time.Hour)):      "legacy without sidecar",
	}
	for n, c := range foreign {
		os.WriteFile(filepath.Join(h.dest, n), []byte(c), 0o600)
	}
	os.Mkdir(filepath.Join(h.dest, SiteFileName("shop", day(1).Add(2*time.Hour))), 0o755)
	// Five backups of our own (keep is 3).
	var mine []string
	for d := 5; d <= 9; d++ {
		h.set(day(d))
		h.runJob(t, &job{site: "shop", kind: KindManual})
		mine = append(mine, SiteFileName("shop", day(d)))
	}
	files, err := ownFiles(h.dest, "shop", "shop")
	if err != nil || len(files) != 3 || files[0].Name != mine[4] || files[2].Name != mine[2] {
		t.Fatalf("own %+v %v", files, err)
	}
	for _, n := range append(append([]string{}, mine[:2]...), legacy...) {
		if _, err := os.Stat(filepath.Join(h.dest, n)); err == nil {
			t.Errorf("%s not deleted", n)
		}
	}
	for _, n := range legacy {
		if _, err := os.Stat(filepath.Join(h.dest, n+sidecarExt)); err == nil {
			t.Errorf("sidecar of %s left", n)
		}
	}
	for n := range foreign {
		if _, err := os.Stat(filepath.Join(h.dest, n)); err != nil {
			t.Errorf("foreign file %s touched: %v", n, err)
		}
	}
	for _, n := range []string{blogFile, renamed} {
		if _, err := os.Stat(filepath.Join(h.dest, n)); err != nil {
			t.Errorf("%s touched: %v", n, err)
		}
	}
	if _, err := applyRetention(h.dest, "shop", "shop", KindManual, 0); err == nil {
		t.Error("keep 0 accepted")
	}
}

func TestSafetyBackupRetention(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	keep := 1
	if err := h.m.SetOverride(ctx, "shop", Override{Keep: &keep}, nil); err != nil {
		t.Fatal(err)
	}
	full := h.backUp(t)
	var safety string
	for range 2 {
		if _, err := h.m.Restore(ctx, "shop", full.File, "", []string{PartDatabase}, "", "shop"); err != nil {
			t.Fatal(err)
		}
		h.drain(t)
		r := h.lastRestore(t)
		if r.Status != StatusSucceeded || r.SafetyFile == "" || r.SafetyFile == safety {
			t.Fatalf("restore %+v", r)
		}
		safety = r.SafetyFile
	}
	verify := func(regular string) {
		t.Helper()
		files, err := ownFiles(h.dest, "shop", "shop")
		if err != nil || len(files) != 2 {
			t.Fatalf("files %+v, err %v", files, err)
		}
		for _, f := range files {
			if f.Kind == KindSafety {
				if f.Name != safety || !slices.Equal(f.Parts, []string{PartDatabase, PartSite}) {
					t.Errorf("safety backup %+v", f)
				}
			} else if f.Name != regular || !slices.Contains(f.Parts, PartStorage) {
				t.Errorf("regular backup %+v", f)
			}
		}
	}
	verify(full.File)
	verify(h.backUp(t).File)
}

func TestFileNames(t *testing.T) {
	ts := time.Date(2026, 11, 14, 9, 30, 12, 512, time.FixedZone("x", 3600))
	if n := FileName("shop_db", ts); n != "wisp-shop_db-20261114T083012Z.dump" {
		t.Fatalf("name %s", n)
	}
	if n := SiteFileName("my-shop", ts); n != "wisp-my-shop-20261114T083012Z.wispbak" {
		t.Fatalf("site name %s", n)
	}
	if _, ok := parseSiteFileName("my", "wisp-my-shop-20261114T083012Z.wispbak"); ok {
		t.Error("my matched my-shop's file")
	}
	if site, _, ok := parseAnySiteFileName("wisp-my-shop-20261114T083012Z.wispbak"); !ok || site != "my-shop" {
		t.Errorf("any: %q %v", site, ok)
	}
	if site, stamp, ok := parseAnySiteFileName("wisp-my-shop-20261114T083012Z.nsbackup"); !ok || site != "my-shop" || !stamp.Equal(ts.Truncate(time.Second)) {
		t.Errorf("earlier WISP backup: %q %v %v", site, stamp, ok)
	}
	for _, bad := range []string{`..\wisp-shop-20261114T083012Z.wispbak`, "wisp--20261114T083012Z.wispbak", "wisp-Shop-20261114T083012Z.wispbak", "wisp-shop-20261114T083012Z.wispbakx"} {
		if _, _, ok := parseAnySiteFileName(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	good := "wisp-shop-20261114T083012Z.dump"
	if !ValidFileName("shop", good) {
		t.Error("good name refused")
	}
	for _, bad := range []string{
		`..\wisp-shop-20261114T083012Z.dump`,
		"wisp-shop-20261114T083012Z.dump.json",
		"wisp-shop-20261114T253012Z.dump",
		"wisp-shop_x-20261114T083012Z.dump",
		"",
	} {
		if ValidFileName("shop", bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, bad := range []string{"../x", "a/../b", `a\b`, "c:x", "/abs", "a//b", "NUL", "a/CON", "x:stream"} {
		if safeRel(bad) {
			t.Errorf("safeRel accepted %q", bad)
		}
	}
	if !safeRel("uploads/a b/ü.txt") {
		t.Error("safeRel refused a normal path")
	}
}

// rewriteEntry copies the zip file with one entry's bytes changed by fn.
func rewriteEntry(t *testing.T, file, entry string, fn func([]byte) []byte) {
	t.Helper()
	zr, err := zip.OpenReader(file)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		if f.Name == entry {
			b = fn(b)
		}
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: f.Name, Method: zip.Store})
		w.Write(b)
	}
	zr.Close()
	zw.Close()
	if err := os.WriteFile(file, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTamperedFileRefused(t *testing.T) {
	for _, c := range []struct {
		name, entry string
		parts       []string
		fn          func([]byte) []byte
	}{
		{"database", "database.dump", []string{PartDatabase}, func(b []byte) []byte { return append(b, 'x') }},
		{"storage", "storage/uploads/a.txt", []string{PartStorage}, func(b []byte) []byte { return []byte("file A") }},
		{"manifest checksum", manifestName, []string{PartRedis}, func(b []byte) []byte {
			var mf Manifest
			json.Unmarshal(b, &mf)
			mf.Parts[1].SHA256 = strings.Repeat("0", 64)
			out, _ := json.Marshal(mf)
			return out
		}},
		{"not a zip", "", []string{PartDatabase}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			r := h.backUp(t)
			file := filepath.Join(h.dest, r.File)
			if c.fn == nil {
				os.WriteFile(file, []byte("PK not really"), 0o600)
			} else {
				rewriteEntry(t, file, c.entry, c.fn)
			}
			before := h.readStorage(t)
			h.events = nil
			_, err := h.m.Restore(ctx, "shop", "", file, c.parts, "", "shop")
			if err == nil {
				h.drain(t)
				lr := h.lastRestore(t)
				if lr.Status != StatusFailed || lr.Error.Code != CodeBadFile {
					t.Fatalf("restore %+v %+v", lr, lr.Error)
				}
			}
			if len(h.events) != 0 || h.pg.data["shop"] != "v1" || fmt.Sprint(h.readStorage(t)) != fmt.Sprint(before) {
				t.Fatalf("something changed: %v", h.events)
			}
		})
	}
}

func TestPasswordsEarlierAndWrong(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var be *Error
	if _, err := h.m.SetPassword(ctx, "too short"); !errors.As(err, &be) || be.Fields["password"] == "" {
		t.Fatalf("short password: %v", err)
	}
	h.m.SetPassword(ctx, testPassword)
	first := h.backUp(t)
	h.m.SetPassword(ctx, testPassword2)
	second := h.backUp(t)
	files, _ := h.m.Files(ctx, "shop")
	if len(files) != 2 || files[0].Name != second.File || !*files[0].KeyMatches || *files[1].KeyMatches {
		t.Fatalf("files %+v", files)
	}
	// Change the settings so the plan has something to say.
	h.sites.env["shop"] = map[string]string{"API_KEY": "changed", "NEW_ONLY": "x"}
	plan, err := h.m.Plan(ctx, "shop", first.File, "", "")
	if err != nil || plan.Settings == nil || plan.Settings.State != SettingsPasswordNeeded || !plan.Settings.EarlierPassword || len(plan.Settings.Add) != 0 {
		t.Fatalf("plan %+v %v", plan.Settings, err)
	}
	plan, _ = h.m.Plan(ctx, "shop", first.File, "", "not the right one")
	if plan.Settings.State != SettingsWrongPassword {
		t.Fatalf("wrong: %+v", plan.Settings)
	}
	plan, _ = h.m.Plan(ctx, "shop", first.File, "", testPassword)
	if plan.Settings.State != SettingsReady || !slices.Equal(plan.Settings.Add, []string{"SITE_URL"}) || !slices.Equal(plan.Settings.Replace, []string{"API_KEY"}) || plan.Settings.Unchanged != 0 {
		t.Fatalf("ready: %+v", plan.Settings)
	}
	plan, _ = h.m.Plan(ctx, "shop", second.File, "", "")
	if plan.Settings.State != SettingsReady {
		t.Fatalf("current password: %+v", plan.Settings)
	}
	// A restore of the settings needs the earlier password.
	if _, err := h.m.Restore(ctx, "shop", first.File, "", []string{PartSettings}, "", "shop"); !errors.As(err, &be) || be.Fields["password"] == "" {
		t.Fatalf("no password: %v", err)
	}
	if _, err := h.m.Restore(ctx, "shop", first.File, "", []string{PartSettings}, "nope nope nope", "shop"); !errors.As(err, &be) || !strings.Contains(be.Fields["password"], "doesn't open") {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := h.m.Restore(ctx, "shop", first.File, "", []string{PartSettings}, testPassword, "shop"); err != nil {
		t.Fatal(err)
	}
	h.events = nil
	h.drain(t)
	if r := h.lastRestore(t); r.Status != StatusSucceeded {
		t.Fatalf("restore %+v %+v", r, r.Error)
	}
	// Settings only: the site is not stopped; NEW_ONLY is kept.
	if h.sites.env["shop"]["API_KEY"] != secretValue || h.sites.env["shop"]["NEW_ONLY"] != "x" || slices.Contains(h.events, "stop shop") {
		t.Fatalf("settings %v events %v", h.sites.env["shop"], h.events)
	}
	if strings.Contains(h.logs.String(), testPassword) || strings.Contains(h.logs.String(), secretValue) {
		t.Fatal("the log holds a secret")
	}
	// On "another PC": the same password set again gets a new salt, and a
	// file is still recognised as made with it.
	h.m.SetPassword(ctx, testPassword)
	files, _ = h.m.Files(ctx, "shop")
	for _, f := range files {
		if f.Name == first.File && (f.KeyMatches == nil || !*f.KeyMatches) {
			t.Fatalf("same password, new salt: %+v", f)
		}
	}
}

func TestRestoreEveryPart(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.m.SetPassword(ctx, testPassword)
	r := h.backUp(t)
	// Change all four, and the configuration.
	h.pg.data["shop"] = "v2"
	h.sites.redis["shop"] = "r2"
	h.sites.env["shop"]["API_KEY"] = "changed"
	os.RemoveAll(h.layout.SiteStorage("shop"))
	h.writeStorage(t, map[string]string{"uploads/new.txt": "new"})
	h.shop.Commands.Build = "pnpm run build"
	h.st.UpdateSite(ctx, h.shop)

	plan, err := h.m.Plan(ctx, "shop", r.File, "", "")
	if err != nil || len(plan.Parts) != 5 || len(plan.SiteChanges) != 1 || plan.SiteChanges[0].Field != "Build command" || plan.Source == nil || plan.Source.Kind != "folder" {
		t.Fatalf("plan %+v %v", plan, err)
	}
	var be *Error
	if _, err := h.m.Restore(ctx, "shop", r.File, "", AllParts, "", "wrong"); !errors.As(err, &be) || be.Fields["confirm"] == "" {
		t.Fatalf("confirm: %v", err)
	}
	if _, err := h.m.Restore(ctx, "shop", "../x.wispbak", "", AllParts, "", "shop"); !errors.As(err, &be) || be.Fields["file"] == "" {
		t.Fatalf("bad file: %v", err)
	}
	if _, err := h.m.Restore(ctx, "shop", r.File, "", nil, "", "shop"); !errors.As(err, &be) || be.Fields["parts"] == "" {
		t.Fatalf("no parts: %v", err)
	}
	h.set(h.clock().Add(time.Hour))
	if _, err := h.m.Restore(ctx, "shop", r.File, "", AllParts, "", "shop"); err != nil {
		t.Fatal(err)
	}
	h.events = nil
	h.drain(t)
	got := h.lastRestore(t)
	if got.Status != StatusSucceeded || got.SafetyFile == "" || len(got.PartResults) != 5 {
		t.Fatalf("restore %+v %+v", got, got.Error)
	}
	want := "stop shop|redis snapshot shop|dump shop|restore shop|redis restore shop|settings shop API_KEY|config shop|start shop"
	if strings.Join(h.events, "|") != want {
		t.Fatalf("order\n got %s\nwant %s", strings.Join(h.events, "|"), want)
	}
	if h.pg.data["shop"] != "v1" || h.sites.redis["shop"] != "r1" || h.sites.env["shop"]["API_KEY"] != secretValue {
		t.Fatalf("not back: %v %v %v", h.pg.data, h.sites.redis, h.sites.env)
	}
	if s := h.readStorage(t); len(s) != 2 || s["uploads/a.txt"] != "file a" || s["secrets/app-secrets.json"] == "" {
		t.Fatalf("storage %v", s)
	}
	if _, err := os.Stat(filepath.Join(h.layout.SiteStorage("shop"), "empty")); err != nil {
		t.Fatal("empty folder not restored")
	}
	var before string
	for _, pr := range got.PartResults {
		if pr.Part == PartStorage {
			before = pr.Message
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(h.layout.SiteStorage("shop")))
	kept := ""
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "storage.before-restore-") {
			kept = e.Name()
		}
		if strings.HasPrefix(e.Name(), "storage.restore-") {
			t.Fatalf("unpack folder left: %s", e.Name())
		}
	}
	if kept == "" || !strings.Contains(before, kept) {
		t.Fatalf("previous storage %q, message %q", kept, before)
	}
	if b, _ := os.ReadFile(filepath.Join(filepath.Dir(h.layout.SiteStorage("shop")), kept, "uploads", "new.txt")); string(b) != "new" {
		t.Fatal("previous files not kept")
	}
	if len(h.sites.configs) != 1 || h.sites.configs[0].Commands.Build != "pnpm build" {
		t.Fatalf("config %+v", h.sites.configs)
	}
	if h.sites.restoring {
		t.Fatal("deploys still blocked")
	}
	if left, _ := os.ReadDir(h.layout.BackupStaging()); len(left) != 0 {
		t.Fatalf("staging left: %v", left)
	}
}

func TestRestoreBlockedAndPartFailures(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	r := h.backUp(t)
	// A deploy is running: nothing happens.
	h.sites.beginErr = &Error{Kind: KindInvalidState, Message: "The site is being deployed. Restore when the deploy has finished."}
	h.m.Restore(ctx, "shop", r.File, "", []string{PartDatabase, PartRedis}, "", "shop")
	h.events = nil
	h.drain(t)
	if lr := h.lastRestore(t); lr.Error == nil || lr.Error.Code != CodeSiteBusy || len(h.events) != 0 || lr.PartResults[0].Status != PartSkipped {
		t.Fatalf("busy: %+v %v", lr, h.events)
	}
	// Redis fails: reported for that part; the database is still restored
	// and the site started again.
	h.sites.beginErr = nil
	h.sites.redisErr = errors.New("redis would not start")
	h.pg.data["shop"] = "v2"
	h.set(h.clock().Add(time.Hour))
	h.m.Restore(ctx, "shop", r.File, "", []string{PartDatabase, PartRedis}, "", "shop")
	h.events = nil
	h.drain(t)
	lr := h.lastRestore(t)
	if lr.Status != StatusFailed || lr.Error.Code != CodeRestoreFailed || !strings.Contains(lr.Error.Message, "Redis") || h.pg.data["shop"] != "v1" ||
		lr.PartResults[0].Status != PartRestored || lr.PartResults[1].Status != PartFailed || h.events[len(h.events)-1] != "start shop" {
		t.Fatalf("redis failed: %+v %v", lr, h.events)
	}
	// A database left missing says so and names the safety backup.
	h.sites.redisErr = nil
	h.pg.restoreErr = restoreErr{state: DatabaseMissing}
	h.set(h.clock().Add(time.Hour))
	h.m.Restore(ctx, "shop", r.File, "", []string{PartDatabase}, "", "shop")
	h.drain(t)
	lr = h.lastRestore(t)
	if lr.DatabaseState != DatabaseMissing || !strings.Contains(lr.PartResults[0].Message, lr.SafetyFile) {
		t.Fatalf("missing: %+v", lr)
	}
	// If the safety backup fails, nothing is restored.
	h.pg.restoreErr = nil
	h.m.o.Postgres = &failingDump{h.pg}
	h.events = nil
	h.set(h.clock().Add(time.Hour))
	h.m.Restore(ctx, "shop", r.File, "", []string{PartDatabase}, "", "shop")
	h.drain(t)
	if lr := h.lastRestore(t); lr.Error == nil || lr.Error.Code != CodeSafetyFailed || slices.Contains(h.events, "restore shop") {
		t.Fatalf("safety failed: %+v %v", lr, h.events)
	}
}

type failingDump struct{ *fakePG }

func (failingDump) Dump(context.Context, string, string) error { return errors.New("pg_dump failed") }

func TestLegacyDumpListedAndRestorable(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	os.MkdirAll(h.dest, 0o755)
	old := writeOwnLegacy(h.dest, "shop", time.Date(2027, 6, 1, 3, 0, 0, 0, time.UTC), "PGDMP shop v0")
	files, err := h.m.Files(ctx, "shop")
	if err != nil || len(files) != 1 || files[0].Format != FormatDatabase || !slices.Equal(files[0].Parts, []string{PartDatabase}) {
		t.Fatalf("files %+v %v", files, err)
	}
	plan, err := h.m.Plan(ctx, "shop", old, "", "")
	if err != nil || plan.Format != FormatDatabase || len(plan.Parts) != 1 || plan.Settings != nil {
		t.Fatalf("plan %+v %v", plan, err)
	}
	var be *Error
	if _, err := h.m.Restore(ctx, "shop", old, "", []string{PartDatabase, PartStorage}, "", "shop"); !errors.As(err, &be) || be.Fields["parts"] == "" {
		t.Fatalf("storage from a dump: %v", err)
	}
	if _, err := h.m.Restore(ctx, "shop", old, "", []string{PartDatabase}, "", "shop"); err != nil {
		t.Fatal(err)
	}
	h.drain(t)
	if lr := h.lastRestore(t); lr.Status != StatusSucceeded || h.pg.data["shop"] != "v0" {
		t.Fatalf("restore %+v %+v %v", lr, lr.Error, h.pg.data)
	}
}

func TestRestoreAsNewSite(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	const tagPattern, envKey = "release-*", "SHOP_DATABASE_URL"
	source := h.shop
	source.SourceKind, source.SourceLocation, source.SourceBranch = store.SourceGitHub, "acme/shop", "main"
	source.TagPattern = tagPattern
	if _, err := h.st.UpdateSite(ctx, source); err != nil {
		t.Fatal(err)
	}
	db, err := h.st.GetSiteDatabase(ctx, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	db.EnvKey = envKey
	if err := h.st.PutDatabase(ctx, db); err != nil {
		t.Fatal(err)
	}
	h.m.SetPassword(ctx, testPassword)
	r := h.backUp(t)
	path := filepath.Join(h.dest, r.File)
	plan, err := h.m.Inspect(ctx, path, "")
	if err != nil || plan.Site != "shop" || plan.NameTaken == nil || !*plan.NameTaken || plan.Settings.State != SettingsReady || len(plan.Settings.Add) != 2 {
		t.Fatalf("inspect %+v %v", plan, err)
	}
	var be *Error
	if _, err := h.m.RestoreSite(ctx, path, "shop", AllParts, ""); !errors.As(err, &be) || be.Kind != KindNameTaken {
		t.Fatalf("taken: %v", err)
	}
	if _, err := h.m.Inspect(ctx, filepath.Join(h.dest, "x.zip"), ""); !errors.As(err, &be) || be.Fields["path"] == "" {
		t.Fatalf("bad path: %v", err)
	}
	h.events = nil
	if _, err := h.m.RestoreSite(ctx, path, "shop-copy", []string{PartDatabase, PartRedis, PartSettings, PartStorage}, ""); err != nil {
		t.Fatal(err)
	}
	h.drain(t)
	st, _ := h.m.State(ctx, "shop-copy")
	var lr Run
	for _, x := range st.Runs {
		if x.Kind == KindRestore {
			lr = x
		}
	}
	if lr.Status != StatusSucceeded || lr.SafetyFile != "" || len(lr.PartResults) != 5 {
		t.Fatalf("restore %+v %+v", lr, lr.Error)
	}
	want := "create shop-copy|create database shop_copy|restore shop_copy|redis restore shop-copy|settings shop-copy API_KEY,SITE_URL"
	if strings.Join(h.events, "|") != want {
		t.Fatalf("events %v", h.events)
	}
	b, _ := os.ReadFile(filepath.Join(h.layout.SiteStorage("shop-copy"), "uploads", "a.txt"))
	if string(b) != "file a" || h.sites.env["shop-copy"]["API_KEY"] != secretValue {
		t.Fatal("new site not filled")
	}
	copy, err := h.st.GetSiteByName(ctx, "shop-copy")
	if err != nil || copy.SourceBranch != "main" || copy.TagPattern != tagPattern {
		t.Fatalf("copied site source %+v, %v", copy, err)
	}
	copiedDB, err := h.st.GetSiteDatabase(ctx, copy.ID)
	if err != nil || copiedDB.EnvKey != envKey || h.pg.data[copiedDB.Name] != h.pg.data[db.Name] {
		t.Fatalf("copied database name %q, env key %q, err %v", copiedDB.Name, copiedDB.EnvKey, err)
	}
}

func TestRestoreAsNewSiteFromArchiveWithoutDatabaseEnvKey(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	r := h.backUp(t)
	path := filepath.Join(h.dest, r.File)
	rewriteEntry(t, path, manifestName, func(b []byte) []byte {
		var mf Manifest
		if err := json.Unmarshal(b, &mf); err != nil {
			t.Fatal(err)
		}
		mf.DatabaseEnvKey = ""
		b, err := json.Marshal(mf)
		if err != nil {
			t.Fatal(err)
		}
		return b
	})
	if _, err := h.m.RestoreSite(ctx, path, "shop-copy", []string{PartDatabase}, ""); err != nil {
		t.Fatal(err)
	}
	h.drain(t)
	s, err := h.st.GetSiteByName(ctx, "shop-copy")
	if err != nil || s.TagPattern != "" {
		t.Fatalf("copied site %+v, %v", s, err)
	}
	db, err := h.st.GetSiteDatabase(ctx, s.ID)
	if err != nil || db.EnvKey != "DATABASE_URL" || h.pg.data[db.Name] != "v1" {
		t.Fatalf("copied database name %q, env key %q, err %v", db.Name, db.EnvKey, err)
	}
}

func TestParseDestination(t *testing.T) {
	types := map[string]uint32{`C:\`: driveFixed, `E:\`: driveRemovable, `Z:\`: driveRemote, `D:\`: driveCDROM, `Q:\`: driveNoRootDir}
	dt := func(root string) uint32 { return types[root] }
	ok := []struct{ in, path, server, share string }{
		{`C:\Backups`, `C:\Backups`, "", ""},
		{`c:/Backups/site/`, `C:\Backups\site`, "", ""},
		{` E:\ `, `E:\`, "", ""},
		{`\\NAS\backups`, `\\NAS\backups`, "nas", `\\NAS\backups`},
		{`\\nas.local\backups\shop\`, `\\nas.local\backups\shop`, "nas.local", `\\nas.local\backups`},
		{`//nas/backups`, `\\nas\backups`, "nas", `\\nas\backups`},
	}
	for _, c := range ok {
		d, msg := ParseDestination(c.in, dt)
		if msg != "" || d.Path != c.path || d.Server != c.server || d.Share != c.share || d.Network != (c.server != "") {
			t.Errorf("%q: %+v %q", c.in, d, msg)
		}
	}
	bad := []struct{ in, want string }{
		{"", "Enter a folder"},
		{`Backups`, "full folder path"},
		{`Z:\Backups`, "mapped network drive"},
		{`Q:\Backups`, "can't see drive Q:"},
		{`D:\Backups`, "CD or DVD"},
		{`C:\a\..\b`, "can't contain"},
		{`\\nas`, `\\server\folder`},
		{`\\?\C:\x`, "normal folder path"},
		{`\\na s\share`, "server name"},
	}
	for _, c := range bad {
		if _, msg := ParseDestination(c.in, dt); !strings.Contains(msg, c.want) {
			t.Errorf("%q: %q, want it to mention %q", c.in, msg, c.want)
		}
	}
}

func TestSettingsValidationAndOverride(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var be *Error
	_, err := h.m.SetGlobal(ctx, Settings{Schedule: Schedule{Kind: ScheduleHours}, Destination: "rel", Keep: 0})
	if !errors.As(err, &be) || be.Fields["schedule.hours"] == "" || be.Fields["destination"] == "" || be.Fields["keep"] == "" {
		t.Fatalf("bad settings: %+v", err)
	}
	g, err := h.m.SetGlobal(ctx, Settings{Schedule: DefaultSchedule(), Destination: h.layout.BackupsDir(), Keep: DefaultKeep})
	if err != nil || g.Destination != h.layout.BackupsDir() {
		t.Fatalf("global %+v %v", g, err)
	}
	keep := 5
	dest := `\\nas\backups\shop`
	if err := h.m.SetOverride(ctx, "shop", Override{Keep: &keep, Destination: &dest}, nil); err != nil {
		t.Fatal(err)
	}
	st, _ := h.m.State(ctx, "shop")
	if st.Settings.Keep != 5 || st.Settings.Destination != dest || st.Override.Schedule != nil || *st.Override.Keep != 5 || st.Network == nil || st.Network.SignedIn {
		t.Fatalf("effective %+v override %+v", st.Settings, st.Override)
	}
	bad := -1
	if err := h.m.SetOverride(ctx, "shop", Override{Keep: &bad}, nil); !errors.As(err, &be) || be.Fields["keep"] == "" {
		t.Fatalf("bad override %v", err)
	}
	h.runJob(t, &job{site: "shop", kind: KindManual})
	st, _ = h.m.State(ctx, "shop")
	if st.Failing == nil || st.Failing.Error.Code != CodeSignInMissing || len(h.net.calls) != 0 {
		t.Fatalf("no sign-in: %+v %v", st.Failing, h.net.calls)
	}
	if err := h.m.SetOverride(ctx, "shop", Override{}, nil); err != nil {
		t.Fatal(err)
	}
	if st, _ := h.m.State(ctx, "shop"); st.Settings.Destination != h.layout.BackupsDir() || st.Network != nil || !st.Override.IsZero() {
		t.Fatalf("cleared %+v", st)
	}
}

func TestSigninNeverLeaks(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	const secret = "Pa55-word!that-must-not-leak"
	if _, err := h.m.SaveSignin(ctx, "NAS", "", ""); err == nil {
		t.Fatal("empty sign-in accepted")
	}
	s, err := h.m.SaveSignin(ctx, "127.0.0.1", `NAS\backup`, secret)
	if err != nil || s.Server != "127.0.0.1" {
		t.Fatalf("save %+v %v", s, err)
	}
	all, _ := h.st.ListSettings(ctx)
	for k, v := range all {
		if strings.Contains(v, secret) || strings.Contains(k, secret) {
			t.Fatalf("password stored in the clear under %s", k)
		}
	}
	dest := `\\127.0.0.1\wisp-no-such-share`
	h.m.SetOverride(ctx, "shop", Override{Destination: &dest}, nil)
	res := h.m.TestDestination(ctx, `\\127.0.0.1\wisp-no-such-share\x`)
	h.runJob(t, &job{site: "shop", kind: KindManual})
	h.net.err = &NetError{Op: "connect", Code: errLogonFailure}
	res2 := h.m.TestDestination(ctx, dest)
	if res.OK || res2.OK || res2.Problem.Code != CodeSignInRefused || h.net.disconnects != 2 {
		t.Fatalf("results %+v %+v, %d disconnects", res, res2.Problem, h.net.disconnects)
	}
	for _, p := range h.net.passwords {
		if p != secret {
			t.Fatalf("connector got %q", p)
		}
	}
	st, _ := h.m.State(ctx, "shop")
	states, _ := h.m.States(ctx)
	for name, v := range map[string]any{"state": st, "states": states, "result": res, "result2": res2} {
		b, _ := json.Marshal(v)
		if strings.Contains(string(b), secret) {
			t.Fatalf("%s contains the password", name)
		}
	}
	if strings.Contains(h.logs.String(), secret) {
		t.Fatal("the log contains the password")
	}
	if err := h.m.DeleteSignin(ctx, "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
}

func TestConnectProblems(t *testing.T) {
	for code, want := range map[uint32]string{
		errBadNetpath: CodeNotFound, errBadNetName: CodeNotFound, errInvalidPassword: CodeSignInRefused,
		errLogonFailure: CodeSignInRefused, errAccountLocked: CodeSignInRefused, errSessionConflict: CodeSignInConflict,
		errAccessDenied: CodeSignInRefused, 9999: CodeNetwork,
	} {
		if p := connectProblem(&NetError{Code: code}, "nas"); p.Code != want || !strings.HasSuffix(p.Message, ".") {
			t.Errorf("%d: %+v", code, p)
		}
	}
	for code, want := range map[syscall.Errno]string{
		errAccessDenied: CodeNoPermission, errDiskFull: CodeDiskFull, errPathNotFound: CodeNotFound,
	} {
		if p := writeProblem(&os.PathError{Op: "open", Path: "x", Err: code}, `\\nas\b`); p.Code != want {
			t.Errorf("write %d: %+v", code, p)
		}
	}
}

func TestTestDestination(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	good := filepath.Join(t.TempDir(), "new", "folder")
	if r := h.m.TestDestination(ctx, good); !r.OK {
		t.Fatalf("good folder: %+v", r.Problem)
	}
	if entries, _ := os.ReadDir(good); len(entries) != 0 {
		t.Fatalf("test file left: %v", entries)
	}
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, []byte("x"), 0o600)
	if r := h.m.TestDestination(ctx, filepath.Join(file, "sub")); r.OK {
		t.Fatal("folder under a file passed")
	}
}

func TestStartClosesInterruptedRuns(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.st.AddBackupRun(ctx, store.BackupRun{Site: "shop", Kind: KindManual, Status: StatusRunning})
	if err := h.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	h.m.Close()
	st, _ := h.m.State(ctx, "shop")
	if st.Failing == nil || st.Failing.Error.Code != CodeInterrupted {
		t.Fatalf("%+v", st.Failing)
	}
}
