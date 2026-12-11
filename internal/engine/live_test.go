//go:build windows

package engine

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/secrets"
	"nextserver/internal/shim"
	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// EnvLiveTests enables the end-to-end test that installs, builds and runs
// the real Next.js fixture with the real Direct runner. Tools are cached in
// <project>/.cache/live-tools (shared with package tools' live test), sites
// and state live in <project>/.cache/live-engine and are reset each run.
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
			if d.Name() == "node_modules" || d.Name() == ".next" || d.Name() == "dist" {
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

func TestLiveEndToEnd(t *testing.T) {
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 to install, build and run the real Next.js fixture (tools cached in .cache)")
	}
	proj := projectRoot(t)
	root := filepath.Join(proj, ".cache", "live-engine")
	// Reset everything but leave nothing running from a previous run (the
	// Direct runner's jobs die with their test process).
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("reset %s: %v", root, err)
	}
	l, _ := paths.New(root)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	toolsLayout, _ := paths.New(filepath.Join(proj, ".cache", "live-tools"))
	toolsLayout.EnsureBase()

	srcRoot := filepath.Join(root, "src")
	nextSrc := filepath.Join(srcRoot, "next-app")
	copyTree(t, filepath.Join(proj, "scripts", "fixtures", "next-app"), nextSrc)
	staticSrc := filepath.Join(srcRoot, "static-site")
	copyTree(t, filepath.Join(proj, "internal", "engine", "testdata", "static-site"), staticSrc)

	ctx := context.Background()
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	box, err := secrets.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	shimPath, err := shim.Install(l.ShimDir())
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if os.Getenv("NEXTSERVER_LIVE_VERBOSE") == "1" {
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	port := freePort(t)
	eng, err := New(Options{
		Layout: l, Store: st, Secrets: box, Runner: proc.NewDirect(logger), ShimPath: shimPath,
		Tools:     tools.New(tools.Options{Layout: toolsLayout, Logger: logger}),
		Logger:    logger,
		ProxyHost: "127.0.0.1", ProxyPort: port,
		PortRange: store.PortRange{Min: 48100, Max: 48999, Block: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		eng.Close(cctx)
	}()

	client := &http.Client{Timeout: 30 * time.Second}
	get := func(host, path string) (int, string, error) {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
		req.Host = host
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), err
	}
	waitDeploy := func(name, id string, limit time.Duration) Deploy {
		t.Helper()
		deadline := time.Now().Add(limit)
		for {
			d, err := eng.GetDeploy(ctx, name, id)
			if err != nil {
				t.Fatal(err)
			}
			if d.Finished() {
				var steps []string
				for _, s := range d.Steps {
					ms := int64(0)
					if s.DurationMs != nil {
						ms = *s.DurationMs
					}
					steps = append(steps, fmt.Sprintf("%s %s %.1fs", s.Name, s.Status, float64(ms)/1000))
				}
				t.Logf("%s deploy #%d (%s): %s in %.1fs [%s]", name, d.Number, d.Trigger, d.Status, float64(*d.DurationMs)/1000, strings.Join(steps, ", "))
				if d.Status != "succeeded" {
					lg, _ := eng.DeployLog(ctx, name, id)
					var text []string
					for _, ln := range lg.Lines {
						text = append(text, ln.Stream+" | "+ln.Text)
					}
					t.Fatalf("deploy failed: %+v\n%s", d.Error, strings.Join(text, "\n"))
				}
				return d
			}
			if time.Now().After(deadline) {
				t.Fatalf("deploy %s did not finish in %s: %+v", id, limit, d)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	// 1. Add the Next.js site from a folder and deploy it.
	t0 := time.Now()
	_, dep, err := eng.CreateSite(ctx, CreateSiteRequest{Name: "live-next", Source: SourceInput{Kind: "folder", Path: nextSrc},
		Env: map[string]string{"NEXT_PUBLIC_GREETING": "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	d1 := waitDeploy("live-next", dep.ID, 10*time.Minute)
	code, body, err := get("live-next.localhost", "/")
	if err != nil || code != 200 || !strings.Contains(body, "S1 fixture OK") {
		t.Fatalf("first deploy: %d %v %.200q", code, err, body)
	}
	t.Logf("add site -> HTTP 200 through the proxy: %.1fs", time.Since(t0).Seconds())

	// 2. Static site.
	t0 = time.Now()
	_, sdep, err := eng.CreateSite(ctx, CreateSiteRequest{Name: "live-static", Source: SourceInput{Kind: "folder", Path: staticSrc},
		Env: map[string]string{"SITE_TITLE": "Live static"}})
	if err != nil {
		t.Fatal(err)
	}
	waitDeploy("live-static", sdep.ID, 5*time.Minute)
	code, body, err = get("live-static.localhost", "/some/client/route")
	if err != nil || code != 200 || !strings.Contains(body, "<h1>Live static</h1>") {
		t.Fatalf("static: %d %v %q", code, err, body)
	}
	t.Logf("static site -> HTTP 200: %.1fs", time.Since(t0).Seconds())

	// 3. Change a file, redeploy while a client loops requests.
	page := filepath.Join(nextSrc, "app", "page.js")
	b, _ := os.ReadFile(page)
	if err := os.WriteFile(page, []byte(strings.Replace(string(b), "S1 fixture OK", "Second version", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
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
				code, body, err := get("live-next.localhost", "/")
				if err != nil || code != 200 || !(strings.Contains(body, "S1 fixture OK") || strings.Contains(body, "Second version")) {
					failN.Add(1)
					firstFail.CompareAndSwap(nil, fmt.Sprintf("%d %v %.100q", code, err, body))
				} else {
					okN.Add(1)
				}
			}
		}()
	}
	_, dep2, err := eng.DeploySite(ctx, "live-next")
	if err != nil {
		t.Fatal(err)
	}
	waitDeploy("live-next", dep2.ID, 10*time.Minute)
	time.Sleep(500 * time.Millisecond)
	close(stop)
	wg.Wait()
	t.Logf("requests during redeploy: %d ok, %d failed", okN.Load(), failN.Load())
	if failN.Load() != 0 {
		t.Fatalf("%d requests failed during the swap; first: %v", failN.Load(), firstFail.Load())
	}
	if _, body, _ := get("live-next.localhost", "/"); !strings.Contains(body, "Second version") {
		t.Fatalf("redeploy not live: %.200q", body)
	}

	// Job Object stats arrive with the 5-second ticks.
	t0 = time.Now()
	for {
		s, _ := eng.GetSite(ctx, "live-next")
		if s.Process != nil && s.Process.MemoryBytes > 0 && time.Since(t0) > 6*time.Second {
			t.Logf("stats: memory %d MB, CPU %.1f%%, pid %d, port %d", s.Process.MemoryBytes>>20, s.Process.CPUPercent, s.Process.PID, s.Process.Port)
			break
		}
		if time.Since(t0) > 20*time.Second {
			t.Fatalf("no stats sample: %+v", s.Process)
		}
		time.Sleep(250 * time.Millisecond)
	}

	// 4. Kill the app process: automatic restart.
	site, _ := eng.GetSite(ctx, "live-next")
	if site.Process == nil {
		t.Fatal("no process")
	}
	oldPID := site.Process.PID
	p, err := os.FindProcess(oldPID)
	if err != nil {
		t.Fatal(err)
	}
	t0 = time.Now()
	p.Kill()
	p.Release()
	for {
		s, _ := eng.GetSite(ctx, "live-next")
		if s.State == StateRunning && s.Process != nil && s.Process.PID != oldPID {
			t.Logf("killed pid %d -> restarted as pid %d in %.1fs (restarts=%d)", oldPID, s.Process.PID, time.Since(t0).Seconds(), s.Process.Restarts)
			break
		}
		if time.Since(t0) > 90*time.Second {
			t.Fatalf("no automatic restart: %+v", s)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code, _, err := get("live-next.localhost", "/"); err != nil || code != 200 {
		t.Fatalf("after restart: %d %v", code, err)
	}

	// 5. Roll back to the first release.
	t0 = time.Now()
	_, rb, err := eng.RollbackSite(ctx, "live-next", *d1.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	waitDeploy("live-next", rb.ID, 3*time.Minute)
	if _, body, _ := get("live-next.localhost", "/"); !strings.Contains(body, "S1 fixture OK") {
		t.Fatalf("rollback not live: %.200q", body)
	}
	t.Logf("rollback: %.1fs", time.Since(t0).Seconds())

	// 6. Stop.
	t0 = time.Now()
	if _, err := eng.StopSite(ctx, "live-next"); err != nil {
		t.Fatal(err)
	}
	for {
		s, _ := eng.GetSite(ctx, "live-next")
		if s.State == StateStopped {
			break
		}
		if time.Since(t0) > 60*time.Second {
			t.Fatalf("stop: %+v", s)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("graceful stop: %.1fs", time.Since(t0).Seconds())
	if code, _, _ := get("live-next.localhost", "/"); code != 503 {
		t.Fatalf("stopped site answered %d", code)
	}
	tail, _ := eng.AppLog("live-next")
	lines, _ := tail.Tail(400)
	var sys []string
	for _, ln := range lines {
		if ln.Stream == "sys" {
			sys = append(sys, ln.Text)
		}
	}
	t.Logf("app log system lines:\n  %s", strings.Join(sys, "\n  "))
}
