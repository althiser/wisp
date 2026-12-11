//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/logs"
	"nextserver/internal/proc"
	"nextserver/internal/redis"
	"nextserver/internal/store"
	"nextserver/internal/supervisor/fakerunner"
	"nextserver/internal/tools"
)

// fakeRedisTools is a Redis build that "downloads" on first use.
type fakeRedisTools struct {
	mu        sync.Mutex
	dir       string
	installed bool
	downloads int
}

func (f *fakeRedisTools) InstalledRedis() (tools.Redis, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.installed {
		return tools.Redis{}, false
	}
	return tools.Redis{Version: tools.RedisVersion, Dir: f.dir, Server: filepath.Join(f.dir, "redis-server.exe")}, true
}

func (f *fakeRedisTools) EnsureRedis(ctx context.Context, progress tools.ProgressFunc) (tools.Redis, error) {
	f.mu.Lock()
	if !f.installed {
		f.downloads++
		f.installed = true
		f.mu.Unlock()
		if progress != nil {
			progress(tools.Progress{Tool: "redis", Version: tools.RedisVersion, Phase: tools.PhaseDownload, Done: 10, Total: 100})
			progress(tools.Progress{Tool: "redis", Version: tools.RedisVersion, Phase: tools.PhaseDone})
		}
	} else {
		f.mu.Unlock()
	}
	r, _ := f.InstalledRedis()
	return r, nil
}

// fakeRedis is the world of fake Redis servers: which ports other programs
// hold, every server made, and the order of events.
type fakeRedis struct {
	mu      sync.Mutex
	taken   map[int]bool
	servers []*fakeRedisServer
	events  []string
	used    int64
	// before, if set, is called at each start; its result is recorded as
	// the start event's suffix.
	before func() string
}

func (w *fakeRedis) event(s string) {
	w.mu.Lock()
	w.events = append(w.events, s)
	w.mu.Unlock()
}

func (w *fakeRedis) newServer(o redis.Options) (RedisServer, error) {
	if o.Site == "" || !strings.HasSuffix(o.Config.Dir, filepath.Join(o.Site, "redis")) || o.Config.Password == "" {
		return nil, errors.New("fake redis: bad options")
	}
	s := &fakeRedisServer{w: w, o: o, done: make(chan struct{})}
	close(s.done) // not running yet
	w.mu.Lock()
	w.servers = append(w.servers, s)
	w.mu.Unlock()
	return s, nil
}

func (w *fakeRedis) last() *fakeRedisServer {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.servers) == 0 {
		return nil
	}
	return w.servers[len(w.servers)-1]
}

func (w *fakeRedis) starts() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, s := range w.servers {
		if s.started {
			n++
		}
	}
	return n
}

type fakeRedisServer struct {
	w       *fakeRedis
	o       redis.Options
	mu      sync.Mutex
	done    chan struct{}
	started bool
	stopped bool
	code    int
	maxMem  int64
}

func (s *fakeRedisServer) Start(ctx context.Context) error {
	s.w.mu.Lock()
	taken := s.w.taken[s.o.Config.Port]
	s.w.mu.Unlock()
	if taken {
		return &redis.PortInUseError{Port: s.o.Config.Port, Holder: "node.exe"}
	}
	os.MkdirAll(s.o.Config.DataDir(), 0o700)
	os.WriteFile(filepath.Join(s.o.Config.DataDir(), "appendonly.aof"), []byte("x"), 0o600)
	s.mu.Lock()
	s.done, s.started = make(chan struct{}), true
	s.mu.Unlock()
	ev := "redis start " + s.o.Site
	if s.w.before != nil {
		ev += " after:" + s.w.before()
	}
	s.w.event(ev)
	return nil
}

func (s *fakeRedisServer) exit(code int, stopped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.done:
		return
	default:
	}
	s.code, s.stopped = code, stopped
	close(s.done)
}

func (s *fakeRedisServer) Stop(ctx context.Context) error {
	s.w.event("redis stop " + s.o.Site)
	s.exit(0, true)
	return nil
}

// Kill is a crash.
func (s *fakeRedisServer) Kill() error { s.exit(1, false); return nil }

func (s *fakeRedisServer) Done() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

func (s *fakeRedisServer) Running() bool {
	select {
	case <-s.Done():
		return false
	default:
		return true
	}
}

func (s *fakeRedisServer) ExitStatus() (proc.ExitStatus, bool) {
	if s.Running() {
		return proc.ExitStatus{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return proc.ExitStatus{Code: s.code}, true
}

func (s *fakeRedisServer) Info(ctx context.Context) (redis.Info, error) {
	if !s.Running() {
		return redis.Info{}, redis.ErrNotRunning
	}
	s.w.mu.Lock()
	used := s.w.used
	s.w.mu.Unlock()
	return redis.Info{Version: tools.RedisVersion, UsedMemory: used, MaxMemory: s.o.Config.MaxMemory, Keys: 3}, nil
}

func (s *fakeRedisServer) SetMaxMemory(ctx context.Context, bytes int64) error {
	s.mu.Lock()
	s.maxMem = bytes
	s.mu.Unlock()
	return nil
}

func (s *fakeRedisServer) PID() int { return 4242 }

// Snapshot writes the fake's "data" as dump.rdb.
func (s *fakeRedisServer) Snapshot(ctx context.Context) error {
	if !s.Running() {
		return redis.ErrNotRunning
	}
	s.w.event("redis snapshot " + s.o.Site)
	return os.WriteFile(filepath.Join(s.o.Config.DataDir(), "dump.rdb"), []byte("REDIS0012 "+s.o.Site), 0o600)
}

// Restore puts rdb in place and leaves the server running, as the real one.
func (s *fakeRedisServer) Restore(ctx context.Context, rdb io.Reader) error {
	if s.Running() {
		return redis.ErrRunning
	}
	b, err := io.ReadAll(rdb)
	if err != nil {
		return err
	}
	os.RemoveAll(s.o.Config.DataDir())
	os.MkdirAll(s.o.Config.DataDir(), 0o700)
	if err := os.WriteFile(filepath.Join(s.o.Config.DataDir(), "dump.rdb"), b, 0o600); err != nil {
		return err
	}
	s.w.event("redis restore " + s.o.Site)
	return s.Start(ctx)
}

func redisApp(t *testing.T, page string) string {
	dir := nextApp(t, page)
	writeFiles(t, dir, map[string]string{
		"package.json": `{"packageManager":"pnpm@12.18.0","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16","bullmq":"5","ioredis":"5"}}`,
		".env.example": "NEXT_PUBLIC_X=\n# Queue\nREDIS_URL=redis://localhost:6379\n",
	})
	return dir
}

func newRedisEnv(t *testing.T) (*env, *fakeRedis, *fakeRedisTools) {
	w := &fakeRedis{taken: map[int]bool{}, used: 1 << 20}
	rt := &fakeRedisTools{dir: filepath.Join(t.TempDir(), "redis")}
	en := newEnvWith(t, "", func(o *Options) {
		o.RedisTools, o.NewRedis = rt, w.newServer
		o.RedisPorts = [2]int{46380, 46479}
		o.RedisCheckPort = func(port int) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.taken[port] {
				return errors.New("taken")
			}
			return nil
		}
		o.RedisBackoff = func(int) time.Duration { return 20 * time.Millisecond }
		o.RedisStatsEvery = 50 * time.Millisecond
		o.ReservedPorts = func() []int { return []int{46380} }
	})
	return en, w, rt
}

func (en *env) waitRedis(name string, ok func(Redis) bool) Redis {
	en.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		r, err := en.e.GetRedis(context.Background(), name)
		if err != nil {
			en.t.Fatal(err)
		}
		if ok(r) {
			return r
		}
		if time.Now().After(deadline) {
			en.t.Fatalf("redis of %s: %+v", name, r)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// appRedisURL is REDIS_URL of the site's newest website process.
func (en *env) appRedisURL() string {
	var last string
	for _, sp := range en.run.Specs() {
		if fakerunner.Env(sp, "PORT") != "" {
			last = fakerunner.Env(sp, "REDIS_URL")
		}
	}
	return last
}

func TestEngineRedis(t *testing.T) {
	en, w, rt := newRedisEnv(t)
	ctx := context.Background()
	src := redisApp(t, "v1")
	// What site code ran before each Redis start.
	w.before = func() string {
		var ran []string
		for _, sp := range en.run.Specs() {
			ran = append(ran, strings.Join(sp.Args, " "))
		}
		return strings.Join(ran, ";")
	}

	in, err := en.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil || !in.NeedsRedis || in.RedisReason == nil || *in.RedisReason != "bullmq" {
		t.Fatalf("inspection %+v %v", in, err)
	}
	site, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "queue", Source: SourceInput{Kind: "folder", Path: src}, Redis: true,
		Env: map[string]string{"NEXT_PUBLIC_X": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if !site.Redis.Needed || site.Redis.Reason == nil || *site.Redis.Reason != "bullmq" {
		t.Fatalf("site redis %+v", site.Redis)
	}
	if d := en.waitDeploy("queue", dep.ID); d.Status != "succeeded" {
		t.Fatalf("deploy %+v", d)
	}
	en.waitState("queue", StateRunning)
	if rt.downloads != 1 {
		t.Fatalf("downloads %d", rt.downloads)
	}
	r := en.waitRedis("queue", func(r Redis) bool { return r.State == RedisRunning && r.Keys != nil })
	if r.Port == nil || *r.Port == 46380 || *r.Port < 46380 || *r.Port > 46479 || r.MaxMemoryBytes != 256<<20 || r.Version == nil ||
		r.UsedMemoryBytes == nil || *r.UsedMemoryBytes != 1<<20 || r.Full || r.OwnURL || r.EnvKey != "REDIS_URL" {
		t.Fatalf("redis %+v", r)
	}
	port := *r.Port
	// The app got REDIS_URL with the server's port and password; the API
	// object never carries the password.
	u, err := url.Parse(en.appRedisURL())
	if err != nil || u.Host != "127.0.0.1:"+itoa(port) || u.User.Username() != "default" || u.Path != "/0" {
		t.Fatalf("app REDIS_URL %q %v", en.appRedisURL(), err)
	}
	pw, _ := u.User.Password()
	b, _ := json.Marshal(r)
	sb, _ := json.Marshal(en.siteNow("queue"))
	if len(pw) != redis.PasswordLength || strings.Contains(string(b), pw) || strings.Contains(string(sb), pw) {
		t.Fatalf("password leaked or wrong: %s", b)
	}
	if w.last().o.Config.Password != pw || w.last().o.Site != "queue" || w.last().o.Runner == nil {
		t.Fatal("server options")
	}
	// The server started before the install, build and app (only pnpm's
	// version check ran before it).
	if ev := w.events[0]; !strings.HasPrefix(ev, "redis start queue after:") || strings.Contains(ev, "install") || strings.Contains(ev, "build") {
		t.Fatalf("events %v", w.events)
	}
	// REDIS_URL is supplied: read-only on the environment page, not missing.
	s := en.siteNow("queue")
	if s.Redis.State != RedisRunning || s.ProjectEnv == nil {
		t.Fatalf("site %+v", s.Redis)
	}
	for _, l := range s.ProjectEnv.Lines {
		if l.Name == "REDIS_URL" && (!l.Provided || l.Set) {
			t.Fatalf("REDIS_URL line %+v", l)
		}
	}

	// A redeploy and an app restart keep the same server.
	starts := w.starts()
	_, rd, err := en.e.RedeploySite(ctx, "queue")
	if err != nil {
		t.Fatal(err)
	}
	if d := en.waitDeploy("queue", rd.ID); d.Status != "succeeded" {
		t.Fatalf("redeploy %+v", d)
	}
	if _, err := en.e.RestartSite(ctx, "queue"); err != nil {
		t.Fatal(err)
	}
	en.waitState("queue", StateRunning)
	if w.starts() != starts {
		t.Fatalf("server restarted by a deploy: %d -> %d", starts, w.starts())
	}

	// A crash: restarted with backoff, same port, a restart counted.
	w.last().Kill()
	r = en.waitRedis("queue", func(r Redis) bool { return r.State == RedisRunning && r.Restarts == 1 })
	if *r.Port != port || w.starts() != starts+1 {
		t.Fatalf("after crash %+v", r)
	}

	// Its port taken by another program at the next start: a new port, the
	// app restarted with the new URL, a plain line in the app log.
	w.mu.Lock()
	w.taken[port] = true
	w.mu.Unlock()
	appStarts := len(en.run.Specs())
	w.last().Kill()
	r = en.waitRedis("queue", func(r Redis) bool { return r.State == RedisRunning && *r.Port != port })
	newPort := *r.Port
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(en.appRedisURL(), ":"+itoa(newPort)+"/") || len(en.run.Specs()) == appStarts {
		if time.Now().After(deadline) {
			t.Fatalf("app not restarted with the new port: %q", en.appRedisURL())
		}
		time.Sleep(20 * time.Millisecond)
	}
	en.waitState("queue", StateRunning)
	if lines, _ := en.e.sup.Log("queue").Tail(200); !strings.Contains(joinLines(lines), "Redis port "+itoa(port)+" is used by node.exe, so Redis moved to port "+itoa(newPort)) {
		t.Fatalf("app log: %s", joinLines(lines))
	}

	// Nearly full.
	w.mu.Lock()
	w.used = 250 << 20
	w.mu.Unlock()
	en.waitRedis("queue", func(r Redis) bool { return r.Full })
	if r, err := en.e.SetRedisMemory(ctx, "queue", 512); err != nil || r.MaxMemoryBytes != 512<<20 || w.last().maxMem != 512<<20 {
		t.Fatalf("memory cap %+v %v", r, err)
	}
	if _, err := en.e.SetRedisMemory(ctx, "queue", 8); code(err) != CodeInvalidInput {
		t.Fatalf("tiny cap: %v", err)
	}
	en.waitRedis("queue", func(r Redis) bool { return !r.Full })

	// The site's own REDIS_URL wins.
	if _, _, err := en.e.PatchEnv(ctx, "queue", EnvPatch{Set: map[string]string{"REDIS_URL": "redis://elsewhere:6379"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := en.e.RestartSite(ctx, "queue"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); en.appRedisURL() != "redis://elsewhere:6379"; {
		if time.Now().After(deadline) {
			t.Fatalf("own REDIS_URL not used: %q", en.appRedisURL())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if r, _ := en.e.GetRedis(ctx, "queue"); !r.OwnURL || !en.siteNow("queue").Redis.OwnURL {
		t.Fatal("ownUrl not reported")
	}
	en.e.PatchEnv(ctx, "queue", EnvPatch{Delete: []string{"REDIS_URL"}})

	// Stopping the site stops Redis after the app; starting starts it first.
	if _, err := en.e.StopSite(ctx, "queue"); err != nil {
		t.Fatal(err)
	}
	en.waitState("queue", StateStopped)
	en.waitRedis("queue", func(r Redis) bool { return r.State == RedisStopped })
	if _, err := en.e.StartSite(ctx, "queue"); err != nil {
		t.Fatal(err)
	}
	en.waitState("queue", StateRunning)
	en.waitRedis("queue", func(r Redis) bool { return r.State == RedisRunning })

	// Turn off, keeping the data: a pending restart; on again: same port and
	// password.
	r, err = en.e.DisableRedis(ctx, "queue", true)
	if err != nil || r.State != RedisOff || !r.DataKept {
		t.Fatalf("disable keep %+v %v", r, err)
	}
	if s := en.siteNow("queue"); s.Pending == nil || s.Pending.Action != "restart" || s.Redis.State != RedisOff {
		t.Fatalf("site after disable %+v %+v", s.Pending, s.Redis)
	}
	if _, err := en.e.DisableRedis(ctx, "queue", true); code(err) != CodeInvalidState {
		t.Fatalf("disable twice: %v", err)
	}
	if _, err := os.Stat(filepath.Join(en.l.SiteRedisDir("queue"), "data", "appendonly.aof")); err != nil {
		t.Fatal("data not kept")
	}
	if _, err := en.e.EnableRedis(ctx, "queue", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := en.e.EnableRedis(ctx, "queue", 0); code(err) != CodeInvalidState {
		t.Fatalf("enable twice: %v", err)
	}
	r = en.waitRedis("queue", func(r Redis) bool { return r.State == RedisRunning })
	if *r.Port != newPort || w.last().o.Config.Password != pw || r.MaxMemoryBytes != 512<<20 {
		t.Fatalf("re-enabled %+v", r)
	}
	// Turn off deleting the data.
	if r, err = en.e.DisableRedis(ctx, "queue", false); err != nil || r.DataKept || r.State != RedisOff {
		t.Fatalf("disable delete %+v %v", r, err)
	}
	if _, err := os.Stat(en.l.SiteRedisDir("queue")); !os.IsNotExist(err) {
		t.Fatal("data not deleted")
	}
	if _, ok, _ := en.e.redisRecord(ctx, en.siteRow("queue").ID); ok {
		t.Fatal("record kept")
	}

	// Static sites can't have it.
	stat := filepath.Join(t.TempDir(), "static")
	writeFiles(t, stat, map[string]string{"package.json": `{"scripts":{"build":"node build.js"},"dependencies":{"vite":"6","ioredis":"5"}}`, "package-lock.json": "{}"})
	if _, _, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "flat", Source: SourceInput{Kind: "folder", Path: stat}, Redis: true}); code(err) != CodeInvalidInput {
		t.Fatalf("static with redis: %v", err)
	}
}

// Deleting a site stops its Redis before the site's isolation is removed;
// the data goes with the site folder.
func TestEngineRedisSiteDelete(t *testing.T) {
	w := &fakeRedis{taken: map[int]bool{}}
	rt := &fakeRedisTools{dir: filepath.Join(t.TempDir(), "redis"), installed: true}
	iso := &fakeIsolation{}
	en := newEnvWith(t, "", func(o *Options) {
		o.RedisTools, o.NewRedis, o.RedisPorts = rt, w.newServer, [2]int{46480, 46579}
		o.Isolation = iso
		iso.l = o.Layout
		iso.onRemove = func() { w.event("remove site") }
	})
	ctx := context.Background()
	_, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "gone", Source: SourceInput{Kind: "folder", Path: redisApp(t, "v1")}, Redis: true})
	if err != nil {
		t.Fatal(err)
	}
	en.waitDeploy("gone", dep.ID)
	en.waitRedis("gone", func(r Redis) bool { return r.State == RedisRunning })
	if err := en.e.DeleteSite(ctx, "gone", "gone"); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	events := strings.Join(w.events, ",")
	w.mu.Unlock()
	if !strings.HasSuffix(events, "redis stop gone,remove site") {
		t.Fatalf("order %s", events)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(en.l.SiteRedisDir("gone")); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("redis folder left")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Five failed starts in two minutes: crashed until the user restarts it.
func TestEngineRedisCrashLoop(t *testing.T) {
	en, w, _ := newRedisEnv(t)
	ctx := context.Background()
	_, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "loop", Source: SourceInput{Kind: "folder", Path: redisApp(t, "v1")}, Redis: true})
	if err != nil {
		t.Fatal(err)
	}
	en.waitDeploy("loop", dep.ID)
	en.waitRedis("loop", func(r Redis) bool { return r.State == RedisRunning })
	for i := 0; i < 5; i++ {
		w.last().Kill()
		time.Sleep(60 * time.Millisecond)
	}
	r := en.waitRedis("loop", func(r Redis) bool { return r.State == RedisCrashed || r.State == RedisRunning && r.Restarts >= 4 })
	for r.State != RedisCrashed {
		w.last().Kill()
		r = en.waitRedis("loop", func(r Redis) bool { return r.State == RedisCrashed || r.State == RedisRunning })
	}
	if r.Crash == nil || r.Crash.Count != 5 || r.Error == nil {
		t.Fatalf("crashed %+v", r)
	}
	// Site code starting now does not wait for it.
	if url, err := (envSource{en.e}).SuppliedEnv(ctx, en.siteRow("loop"), true); err != nil || url["REDIS_URL"] == "" {
		t.Fatalf("supplied while crashed %v %v", url, err)
	}
	if r := en.waitRedis("loop", func(Redis) bool { return true }); r.State != RedisCrashed {
		t.Fatalf("a site start restarted a crashed Redis: %s", r.State)
	}
	if _, err := en.e.RestartRedis(ctx, "loop"); err != nil {
		t.Fatal(err)
	}
	if r := en.waitRedis("loop", func(r Redis) bool { return r.State == RedisRunning }); r.Crash != nil || r.Restarts != 0 {
		t.Fatalf("after restart %+v", r)
	}
}

func (en *env) siteNow(name string) Site {
	s, err := en.e.GetSite(context.Background(), name)
	if err != nil {
		en.t.Fatal(err)
	}
	return s
}

func (en *env) siteRow(name string) store.Site {
	s, err := en.st.GetSiteByName(context.Background(), name)
	if err != nil {
		en.t.Fatal(err)
	}
	return s
}

func itoa(n int) string { return strconv.Itoa(n) }

func joinLines(lines []logs.Line) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.Text)
		b.WriteByte('\n')
	}
	return b.String()
}
