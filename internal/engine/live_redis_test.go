//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/secrets"
	"nextserver/internal/shim"
	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// TestLiveRedis runs testdata/redis-app (a Node website using ioredis and
// BullMQ, plus a BullMQ worker as a background process) through the real
// engine in console mode with the real pinned Redis build: inspection says
// the project uses Redis; the site is created with Redis on; the website
// sets and gets a key through the supplied REDIS_URL and a job is processed
// by the worker; a redeploy keeps the same server and the data; a killed
// redis-server is restarted by the engine with the data intact; NextServer
// stopping and starting again keeps the data; turning Redis off with delete
// removes its folder. Opt in with NEXTSERVER_LIVE_TESTS=1 (it downloads
// Node, npm packages and Redis; downloads are cached in .cache\live-tools).
func TestLiveRedis(t *testing.T) {
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 to run a site with its own Redis")
	}
	proj := projectRoot(t)
	root := filepath.Join(proj, ".cache", "live-redis")
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("reset %s: %v", root, err)
	}
	l, _ := paths.New(root)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	toolsLayout, _ := paths.New(filepath.Join(proj, ".cache", "live-tools"))
	toolsLayout.EnsureBase()
	src := filepath.Join(root, "src", "redis-app")
	copyTree(t, filepath.Join(proj, "internal", "engine", "testdata", "redis-app"), src)

	ctx := context.Background()
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box, _ := secrets.NewBox(make([]byte, 32))
	shimPath, err := shim.Install(l.ShimDir())
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	toolMgr := tools.New(tools.Options{Layout: toolsLayout, Logger: logger})
	port := freePort(t)
	newEngine := func() *Engine {
		t.Helper()
		eng, err := New(Options{
			Layout: l, Store: st, Secrets: box, Runner: proc.NewDirect(logger), ShimPath: shimPath,
			Tools: toolMgr, Logger: logger,
			ProxyHost: "127.0.0.1", ProxyPort: port,
			PortRange: store.PortRange{Min: 48300, Max: 48999, Block: 4},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Start(ctx); err != nil {
			t.Fatal(err)
		}
		return eng
	}
	eng := newEngine()
	closeEngine := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		eng.Close(cctx)
	}
	defer func() { closeEngine() }()

	const name = "live-redis"
	client := &http.Client{Timeout: 30 * time.Second}
	get := func(path string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
		req.Host = name + ".localhost"
		resp, err := client.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	waitFor := func(what string, d time.Duration, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(d)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", what)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	deployAndWait := func(id string) Deploy {
		t.Helper()
		var d Deploy
		waitFor("deploy "+id, 15*time.Minute, func() bool {
			var err error
			d, err = eng.GetDeploy(ctx, name, id)
			return err == nil && d.Finished()
		})
		if d.Status != "succeeded" {
			lg, _ := eng.DeployLog(ctx, name, id)
			var text []string
			for _, ln := range lg.Lines {
				text = append(text, ln.Stream+" | "+ln.Text)
			}
			t.Fatalf("deploy failed: %+v\n%s", d.Error, strings.Join(text, "\n"))
		}
		t.Logf("deploy #%d succeeded in %.1fs", d.Number, float64(*d.DurationMs)/1000)
		return d
	}
	redisNow := func() Redis {
		t.Helper()
		r, err := eng.GetRedis(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	serverPID := func() int {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		if in := eng.redisInst[name]; in != nil {
			return in.PID()
		}
		return 0
	}
	expect := func(path, want string) {
		t.Helper()
		var code int
		var body string
		waitFor("GET "+path+" = "+want, 30*time.Second, func() bool {
			code, body = get(path)
			return code == 200 && body == want
		})
	}

	// Inspection.
	ins, err := eng.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil || !ins.NeedsRedis || ins.RedisReason == nil || *ins.RedisReason != "bullmq" {
		t.Fatalf("inspection %+v %v", ins, err)
	}

	// 1. Create with Redis and the worker.
	t0 := time.Now()
	_, dep, err := eng.CreateSite(ctx, CreateSiteRequest{Name: name, Source: SourceInput{Kind: "folder", Path: src}, Redis: true,
		Config: ConfigInput{BackgroundProcesses: &[]BackgroundProcessInput{{Name: "worker", Command: "node worker.js"}}}})
	if err != nil {
		t.Fatal(err)
	}
	deployAndWait(dep.ID)
	r := redisNow()
	if r.State != RedisRunning || r.Port == nil || r.Version == nil || *r.Version != tools.RedisVersion {
		t.Fatalf("redis after create: %+v", r)
	}
	pid1 := serverPID()
	t.Logf("create: Redis %s on port %d (pid %d), site running %.1fs after create", *r.Version, *r.Port, pid1, time.Since(t0).Seconds())
	expect("/", "ok")
	expect("/set?k=greeting&v=hello", "ok")
	expect("/get?k=greeting", "hello")
	// A BullMQ job, processed by the background worker.
	_, id := get("/add?n=21")
	expect("/job?id="+id, `{"state":"completed","returnvalue":42}`)
	expect("/get?k=worker:last", "21")
	t.Logf("set/get and a BullMQ job (id %s) through REDIS_URL: ok", id)

	// The password is in no API object.
	pw := func() string {
		s, _ := st.GetSiteByName(ctx, name)
		rec, _ := st.GetSiteRedis(ctx, s.ID)
		p, _ := box.Open(rec.Password, redisAAD(s.ID))
		return string(p)
	}()
	site, _ := eng.GetSite(ctx, name)
	bs, _ := json.Marshal(site)
	br, _ := json.Marshal(r)
	if len(pw) < 20 || strings.Contains(string(bs), pw) || strings.Contains(string(br), pw) {
		t.Fatal("the password is in an API object")
	}
	if b, err := os.ReadFile(l.SiteRedisLog(name)); err != nil || strings.Contains(string(b), pw) || !strings.Contains(string(b), "Ready to accept connections") {
		t.Fatalf("redis log: %v %d bytes", err, len(b))
	}

	// 2. Redeploy: same server, data intact.
	_, dep2, err := eng.DeploySite(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	deployAndWait(dep2.ID)
	expect("/get?k=greeting", "hello")
	if serverPID() != pid1 {
		t.Fatalf("redeploy restarted Redis: pid %d -> %d", pid1, serverPID())
	}
	t.Logf("redeploy: same redis-server pid %d, data intact", pid1)

	// 3. Kill redis-server: restarted by the engine, data intact.
	expect("/set?k=before-kill&v=kept", "ok")
	time.Sleep(1500 * time.Millisecond) // appendfsync everysec
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid1))
	if err != nil {
		t.Fatal(err)
	}
	killedAt := time.Now()
	windows.TerminateProcess(h, 1)
	windows.CloseHandle(h)
	waitFor("redis restart", 60*time.Second, func() bool {
		r := redisNow()
		return r.State == RedisRunning && r.Restarts == 1 && serverPID() != 0 && serverPID() != pid1
	})
	t.Logf("kill: redis-server %d killed, running again as %d after %s", pid1, serverPID(), time.Since(killedAt).Round(time.Millisecond))
	expect("/get?k=before-kill", "kept")
	expect("/get?k=greeting", "hello")
	_, id = get("/add?n=5")
	expect("/job?id="+id, `{"state":"completed","returnvalue":10}`)

	// 4. NextServer stops and starts: the data is still there.
	expect("/set?k=before-restart&v=still", "ok")
	closeEngine()
	if n := redisServers(t, toolMgr); n != 0 {
		t.Fatalf("%d redis-server.exe left after the engine closed", n)
	}
	eng = newEngine()
	waitFor("site running again", 3*time.Minute, func() bool {
		s, err := eng.GetSite(ctx, name)
		return err == nil && s.State == StateRunning
	})
	expect("/get?k=before-restart", "still")
	expect("/get?k=before-kill", "kept")
	t.Logf("restart of NextServer: Redis back on port %d, data intact", *redisNow().Port)

	// 5. Turn off, deleting the data.
	r, err = eng.DisableRedis(ctx, name, false)
	if err != nil || r.State != RedisOff || r.DataKept {
		t.Fatalf("disable %+v %v", r, err)
	}
	if _, err := os.Stat(l.SiteRedisDir(name)); !os.IsNotExist(err) {
		t.Fatalf("redis folder left: %v", err)
	}
	if n := redisServers(t, toolMgr); n != 0 {
		t.Fatalf("%d redis-server.exe still running after turning it off", n)
	}
	if s, _ := eng.GetSite(ctx, name); s.Pending == nil || s.Pending.Action != "restart" {
		t.Fatalf("no pending restart after turning Redis off: %+v", s.Pending)
	}
	t.Log("turn off with delete: server stopped, folder removed, restart pending")
}

// redisServers counts running redis-server.exe processes of the pinned
// build.
func redisServers(t *testing.T, m *tools.Manager) int {
	t.Helper()
	b, ok := m.InstalledRedis()
	if !ok {
		return 0
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	n := 0
	for err := windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if !strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), "redis-server.exe") {
			continue
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
		if err != nil {
			continue
		}
		buf := make([]uint16, windows.MAX_PATH)
		size := uint32(len(buf))
		if windows.QueryFullProcessImageName(h, 0, &buf[0], &size) == nil && strings.EqualFold(windows.UTF16ToString(buf[:size]), b.Server) {
			n++
		}
		windows.CloseHandle(h)
	}
	return n
}
