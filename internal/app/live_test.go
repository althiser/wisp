//go:build windows

package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/worker"
)

// EnvLiveTests enables TestLiveHTTPFlow, which downloads Node and pnpm (once;
// cached in <project>/.cache/live-app/tools), installs, builds and runs the
// real Next.js fixture, and drives the whole flow over the HTTP API only.
const EnvLiveTests = "NEXTSERVER_LIVE_TESTS"

func projectRoot(t *testing.T) string {
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			if d.Name() == "node_modules" || d.Name() == ".next" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// apiClient is a browser-like client: cookie jar plus the CSRF header.
type apiClient struct {
	t    *testing.T
	base string
	c    *http.Client
	csrf string
}

func (a *apiClient) do(method, path string, body any, out any) int {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		req.Header.Set("X-CSRF-Token", a.csrf)
	}
	resp, err := a.c.Do(req)
	if err != nil {
		a.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		a.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			a.t.Fatalf("%s %s: decode %v: %s", method, path, err, b)
		}
	}
	return resp.StatusCode
}

type sseEvent struct {
	name string
	data []byte
}

// events follows GET /api/events until ctx ends.
func (a *apiClient) events(ctx context.Context) <-chan sseEvent {
	a.t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, a.base+"/api/events", nil)
	resp, err := a.c.Do(req)
	if err != nil || resp.StatusCode != 200 {
		a.t.Fatalf("events: %v %v", resp, err)
	}
	ch := make(chan sseEvent, 1024)
	go func() {
		defer resp.Body.Close()
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				ev.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				ev.data = []byte(strings.TrimPrefix(line, "data: "))
			case line == "" && ev.name != "":
				select {
				case ch <- ev:
				case <-ctx.Done():
					return
				}
				ev = sseEvent{}
			}
		}
	}()
	return ch
}

type deployJSON struct {
	ID        string  `json:"id"`
	Status    string  `json:"status"`
	ReleaseID *string `json:"releaseId"`
	Error     *struct {
		Code, Message string
	} `json:"error"`
	Steps []struct {
		Name, Status string
		Detail       *string
	} `json:"steps"`
}

// waitDeploy reads deploy events until deploy id finishes.
func waitDeploy(t *testing.T, evs <-chan sseEvent, id string, limit time.Duration) deployJSON {
	t.Helper()
	deadline := time.After(limit)
	var details []string
	for {
		select {
		case ev, ok := <-evs:
			if !ok {
				t.Fatal("event stream ended")
			}
			if ev.name != "deploy" {
				continue
			}
			var d deployJSON
			json.Unmarshal(ev.data, &d)
			if d.ID != id {
				continue
			}
			for _, s := range d.Steps {
				if s.Status == "running" && s.Detail != nil && (len(details) == 0 || details[len(details)-1] != *s.Detail) {
					details = append(details, *s.Detail)
				}
			}
			switch d.Status {
			case "succeeded":
				if len(details) > 0 {
					t.Logf("deploy %s progress: %s", id, strings.Join(details, " | "))
				}
				return d
			case "failed", "cancelled":
				t.Fatalf("deploy %s %s: %+v", id, d.Status, d.Error)
			}
		case <-deadline:
			t.Fatalf("deploy %s did not finish in %s", id, limit)
		}
	}
}

// TestLiveHTTPFlow runs the real application in-process and performs the
// core flow purely over the HTTP API: setup, create a site, wait for the
// deploy on the event stream, request it through the proxy, change an
// environment variable, redeploy under load with zero failed requests,
// roll back, stop gracefully, delete. It runs twice: with the direct runner
// (console mode) and with helper processes (run --helpers, the worker path
// of service mode).
func TestLiveHTTPFlow(t *testing.T) {
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 to run the full flow against real Node, pnpm and Next.js (tools cached in .cache/live-app/tools)")
	}
	t.Run("direct", func(t *testing.T) { liveFlow(t, false) })
	t.Run("helpers", func(t *testing.T) { liveFlow(t, true) })
}

func liveFlow(t *testing.T, helpers bool) {
	proj := projectRoot(t)
	root := filepath.Join(proj, ".cache", "live-app")
	// Fresh state every run; the tools folder is kept as a download cache.
	for _, d := range []string{"data", "sites", "logs", "backups", "src"} {
		if err := os.RemoveAll(filepath.Join(root, d)); err != nil {
			t.Fatalf("reset %s: %v", d, err)
		}
	}
	src := filepath.Join(root, "src", "shop")
	copyTree(t, filepath.Join(proj, "scripts", "fixtures", "next-app"), src)
	route := filepath.Join(src, "app", "api", "hello", "route.js")
	os.WriteFile(route, []byte("export const dynamic = 'force-dynamic';\nexport function GET() {\n  return Response.json({ greeting: process.env.GREETING ?? null });\n}\n"), 0o644)

	adminPort, proxyPort := freePort(t), freePort(t)
	cfg := Config{Root: root, AdminAddr: fmt.Sprintf("127.0.0.1:%d", adminPort), ProxyHost: "127.0.0.1", ProxyPort: proxyPort,
		Version: "test", LogTo: testLogWriter(t)}
	var runner *worker.Runner
	if helpers {
		// This test binary is the helper (TestMain serves "worker").
		build := HelperRuntime("")
		cfg.NewRuntime = func(log *slog.Logger, l paths.Layout) (Runtime, error) {
			rt, err := build(log, l)
			runner, _ = rt.Runner.(*worker.Runner)
			return rt, err
		}
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan Info, 1)
	a.cfg.Ready = func(i Info) { ready <- i }
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(90 * time.Second):
			t.Error("app did not stop")
		}
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("app stopped: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("app not ready")
	}

	jar, _ := cookiejar.New(nil)
	c := &apiClient{t: t, base: fmt.Sprintf("http://127.0.0.1:%d", adminPort), c: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
	var sess struct {
		SetupRequired bool   `json:"setupRequired"`
		CSRFToken     string `json:"csrfToken"`
	}
	c.do("GET", "/api/session", nil, &sess)
	if !sess.SetupRequired {
		t.Fatal("fresh root should need setup")
	}
	c.csrf = sess.CSRFToken
	c.do("POST", "/api/setup", map[string]string{"password": "live-test-password"}, nil)

	evCtx, evCancel := context.WithCancel(ctx)
	defer evCancel()
	evs := c.events(evCtx)

	proxyGet := func(path string) (int, string, error) {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", proxyPort, path), nil)
		req.Host = fmt.Sprintf("shop.localhost:%d", proxyPort)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), err
	}

	// Create.
	t0 := time.Now()
	var created struct {
		Deploy deployJSON `json:"deploy"`
	}
	c.do("POST", "/api/sites", map[string]any{"name": "shop", "source": map[string]any{"kind": "folder", "path": src}}, &created)
	d1 := waitDeploy(t, evs, created.Deploy.ID, 15*time.Minute)
	if code, body, err := proxyGet("/"); err != nil || code != 200 || !strings.Contains(body, "S1 fixture OK") {
		t.Fatalf("through the proxy: %d %v %.200q", code, err, body)
	}
	t.Logf("create -> 200 through the proxy in %.1fs", time.Since(t0).Seconds())
	if helpers {
		trees, err := runner.Processes(ctx, "shop")
		if err != nil || len(trees) == 0 {
			t.Fatalf("the site's process does not run in its helper: %v %v", trees, err)
		}
		t.Logf("helper runs %d process tree(s) for the site", len(trees))
	}

	// Environment variable: a restart is pending; redeploy applies it.
	var patched struct {
		Pending *struct{ Action string } `json:"pending"`
	}
	c.do("PATCH", "/api/sites/shop/env", map[string]any{"set": map[string]string{"GREETING": "hello"}}, &patched)
	if patched.Pending == nil || patched.Pending.Action != "restart" {
		t.Fatalf("pending after env change: %+v", patched.Pending)
	}

	// Redeploy while requests keep coming: none may fail.
	var okN, failN atomic.Int64
	var firstFail atomic.Value
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				code, body, err := proxyGet("/")
				if err != nil || code != 200 || !strings.Contains(body, "S1 fixture OK") {
					failN.Add(1)
					firstFail.CompareAndSwap(nil, fmt.Sprintf("%d %v %.100q", code, err, body))
				} else {
					okN.Add(1)
				}
			}
		}()
	}
	var re struct {
		Deploy deployJSON `json:"deploy"`
	}
	c.do("POST", "/api/sites/shop/redeploy", map[string]any{}, &re)
	waitDeploy(t, evs, re.Deploy.ID, 10*time.Minute)
	time.Sleep(500 * time.Millisecond)
	close(stop)
	wg.Wait()
	t.Logf("requests during redeploy: %d ok, %d failed", okN.Load(), failN.Load())
	if failN.Load() != 0 || okN.Load() == 0 {
		t.Fatalf("%d requests failed during the swap (first: %v)", failN.Load(), firstFail.Load())
	}
	if _, body, _ := proxyGet("/api/hello"); !strings.Contains(body, `"greeting":"hello"`) {
		t.Fatalf("variable not applied: %q", body)
	}
	var site struct {
		Pending *struct{} `json:"pending"`
		Release *struct {
			ID string `json:"id"`
		} `json:"release"`
	}
	c.do("GET", "/api/sites/shop", nil, &site)
	if site.Pending != nil {
		t.Fatal("pending not cleared by the redeploy")
	}

	// Roll back to the first release.
	if d1.ReleaseID == nil || site.Release == nil || site.Release.ID == *d1.ReleaseID {
		t.Fatalf("releases: first %v, current %+v", d1.ReleaseID, site.Release)
	}
	var rb struct {
		Deploy deployJSON `json:"deploy"`
	}
	c.do("POST", "/api/sites/shop/rollback", map[string]string{"releaseId": *d1.ReleaseID}, &rb)
	waitDeploy(t, evs, rb.Deploy.ID, 3*time.Minute)
	c.do("GET", "/api/sites/shop", nil, &site)
	if site.Release == nil || site.Release.ID != *d1.ReleaseID {
		t.Fatalf("rollback did not switch: %+v", site.Release)
	}
	if code, _, err := proxyGet("/"); err != nil || code != 200 {
		t.Fatalf("after rollback: %d %v", code, err)
	}

	// Graceful stop: the app exits by itself after the shutdown message
	// ("Stopped <release> (exit code N)."), not by being terminated.
	t1 := time.Now()
	c.do("POST", "/api/sites/shop/stop", map[string]any{}, nil)
	for {
		var st struct {
			State string `json:"state"`
		}
		c.do("GET", "/api/sites/shop", nil, &st)
		if st.State == "stopped" {
			break
		}
		if time.Since(t1) > 45*time.Second {
			t.Fatalf("site did not stop: %s", st.State)
		}
		time.Sleep(100 * time.Millisecond)
	}
	var logLines struct {
		Lines []struct {
			Text string `json:"text"`
		} `json:"lines"`
	}
	c.do("GET", "/api/sites/shop/logs?q=Stopped&limit=50", nil, &logLines)
	graceful := ""
	for _, l := range logLines.Lines {
		if strings.Contains(l.Text, "(exit code") {
			graceful = l.Text
		}
	}
	if graceful == "" {
		t.Fatalf("the stop was not graceful (the app was terminated): %+v", logLines.Lines)
	}
	t.Logf("graceful stop in %.1fs: %s", time.Since(t1).Seconds(), graceful)
	if code, _, _ := proxyGet("/"); code == 200 {
		t.Fatal("stopped site still answers")
	}

	// Delete.
	c.do("DELETE", "/api/sites/shop", map[string]string{"confirm": "shop"}, nil)
	deadline := time.After(30 * time.Second)
	for deleted := false; !deleted; {
		select {
		case ev := <-evs:
			deleted = ev.name == "site.deleted" && strings.Contains(string(ev.data), `"shop"`)
		case <-deadline:
			t.Fatal("no site.deleted event")
		}
	}
	if code, _, _ := proxyGet("/"); code != http.StatusNotFound {
		t.Fatalf("deleted site answered %d", code)
	}
	if helpers {
		if trees, _ := runner.Processes(ctx, "shop"); len(trees) != 0 {
			t.Fatalf("the deleted site's helper still runs %d trees", len(trees))
		}
	}
	for _, d := range []string{"sites/shop", "logs/shop"} {
		deadline := time.Now().Add(15 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(root, d)); os.IsNotExist(err) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s still exists after delete", d)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
}

// testLogWriter sends the service log to the test log with -v and
// NEXTSERVER_LIVE_VERBOSE=1, else nowhere (it is still in logs/service.log).
func testLogWriter(t *testing.T) io.Writer {
	if os.Getenv("NEXTSERVER_LIVE_VERBOSE") == "1" {
		return os.Stderr
	}
	return nil
}
