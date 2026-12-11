//go:build windows

package supervisor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/proxy"
	"nextserver/internal/shim"
	"nextserver/internal/supervisor/fakerunner"
)

type harness struct {
	sup     *Supervisor
	px      *proxy.Proxy
	run     *fakerunner.Runner
	changes atomic.Int64
	stats   atomic.Int64
	crashy  atomic.Bool // processes exit at once
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	l, _ := paths.New(t.TempDir())
	h := &harness{px: proxy.New(proxy.Options{})}
	h.run = fakerunner.New(func(spec proc.Spec) fakerunner.Behavior {
		if h.crashy.Load() {
			return fakerunner.Behavior{Run: func(ctx context.Context, _ proc.Spec, _, stderr io.Writer) int {
				fmt.Fprintln(stderr, "boom")
				return 3
			}}
		}
		rel := fakerunner.Env(spec, "NEXTSERVER_RELEASE_ID")
		return fakerunner.Behavior{Serve: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				time.Sleep(200 * time.Millisecond)
			}
			fmt.Fprintf(w, "release %s", rel)
		})}
	})
	resolver := ResolverFunc(func(ctx context.Context, site string, releaseID int64) (Launch, error) {
		env := proc.NewEnv()
		env.Set("SystemRoot", `C:\Windows`)
		env.Set("NEXTSERVER_RELEASE_ID", fmt.Sprint(releaseID))
		return Launch{ReleaseID: releaseID, Exe: `C:\fake\node.exe`, Args: []string{"server.js"}, Dir: `C:\fake`, Env: env, HealthPath: "/"}, nil
	})
	h.sup = New(Options{
		Layout: l, Runner: h.run, Proxy: h.px, ShimPath: `C:\fake\shim.cjs`, Resolver: resolver,
		OnChange: func(string) { h.changes.Add(1) }, OnStats: func(s []Stat) { h.stats.Add(int64(len(s))) },
		StopTimeout: time.Second, DrainTimeout: 2 * time.Second, HealthTimeout: 3 * time.Second,
		BackoffBase: 20 * time.Millisecond, BackoffMax: 100 * time.Millisecond, StatsInterval: 50 * time.Millisecond,
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		h.sup.Close(ctx)
	})
	return h
}

func (h *harness) get(t *testing.T, site, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("GET", "http://"+site+".localhost"+path, nil)
	rec := httptest.NewRecorder()
	h.px.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func waitStatus(t *testing.T, s *Supervisor, site string, want Status) State {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := s.Snapshot(site)
		if st.Status == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("site %s: status %s, want %s (%+v)", site, st.Status, want, st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartStopRestartAndCrashRecovery(t *testing.T) {
	h := newHarness(t)
	if err := h.sup.Register(SiteConfig{Name: "shop", PortBase: 45210, PortCount: 4}); err != nil {
		t.Fatal(err)
	}
	if err := h.sup.Start("shop", 7); err != nil {
		t.Fatal(err)
	}
	if err := h.sup.Start("shop", 7); err != ErrInvalidState {
		t.Fatalf("double start: %v", err)
	}
	st := waitStatus(t, h.sup, "shop", StatusRunning)
	if !st.Serving || st.Process == nil || st.Process.Port < 45210 || st.Process.Port > 45213 || st.ReleaseID != 7 {
		t.Fatalf("%+v %+v", st, st.Process)
	}
	if code, body := h.get(t, "shop", "/"); code != 200 || body != "release 7" {
		t.Fatalf("%d %q", code, body)
	}
	spec := h.run.Specs()[0]
	if fakerunner.Env(spec, "PORT") == "" || fakerunner.Env(spec, shim.EnvPipe) == "" || !strings.Contains(fakerunner.Env(spec, "NODE_OPTIONS"), "shim.cjs") || spec.Site != "shop" {
		t.Fatalf("spec env %v", spec.Env)
	}

	// Crash: restarted automatically, restarts counted.
	pid := st.Process.PID
	h.run.Kill(pid, 1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ = h.sup.Snapshot("shop")
		if st.Status == StatusRunning && st.Process != nil && st.Process.PID != pid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no restart after crash: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.Process.Restarts != 1 || st.Crash == nil || st.Crash.ExitCode != 1 {
		t.Fatalf("after crash: %+v %+v", st.Process, st.Crash)
	}
	// Stats ticks arrive.
	time.Sleep(150 * time.Millisecond)
	if h.stats.Load() == 0 {
		t.Fatal("no stats ticks")
	}
	if st, _ = h.sup.Snapshot("shop"); st.Process.MemoryBytes == 0 {
		t.Fatal("no memory sample")
	}

	// Restart: new process, restarts and crash reset.
	pid = st.Process.PID
	if err := h.sup.Restart("shop"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		st, _ = h.sup.Snapshot("shop")
		if st.Status == StatusRunning && st.Process.PID != pid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restart: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.Process.Restarts != 0 || st.Crash != nil {
		t.Fatalf("restart did not reset counters: %+v", st)
	}

	// Stop.
	done, err := h.sup.Stop("shop")
	if err != nil {
		t.Fatal(err)
	}
	<-done
	st = waitStatus(t, h.sup, "shop", StatusStopped)
	if st.Serving || st.Process != nil || len(h.run.Running()) != 0 {
		t.Fatalf("after stop: %+v running=%d", st, len(h.run.Running()))
	}
	if code, _ := h.get(t, "shop", "/"); code != 503 {
		t.Fatalf("stopped site answered %d", code)
	}
	if h.changes.Load() == 0 {
		t.Fatal("no change notifications")
	}
	tail, _ := h.sup.Log("shop").Tail(50)
	var text []string
	for _, l := range tail {
		text = append(text, l.Stream+":"+l.Text)
	}
	joined := strings.Join(text, "\n")
	for _, want := range []string{"out:listening on", "sys:Exited with code 1.", "sys:Restarting in", "sys:Stopped release 7"} {
		if !strings.Contains(joined, want) {
			t.Errorf("app log lacks %q:\n%s", want, joined)
		}
	}
}

func TestCrashLoopMarksCrashed(t *testing.T) {
	h := newHarness(t)
	h.crashy.Store(true)
	h.sup.Register(SiteConfig{Name: "bad", PortBase: 45220, PortCount: 2})
	h.sup.Start("bad", 1)
	st := waitStatus(t, h.sup, "bad", StatusCrashed)
	if st.Crash == nil || st.Crash.Count != 5 || !st.Crash.RetryAt.IsZero() || st.Crash.ExitCode != 3 || st.Serving {
		t.Fatalf("%+v %+v", st, st.Crash)
	}
	if n := len(h.run.Specs()); n != 5 {
		t.Fatalf("%d attempts, want 5", n)
	}
	// From crashed, start works again once fixed.
	h.crashy.Store(false)
	if err := h.sup.Start("bad", 1); err != nil {
		t.Fatal(err)
	}
	st = waitStatus(t, h.sup, "bad", StatusRunning)
	if st.Crash != nil {
		t.Fatalf("crash not cleared: %+v", st.Crash)
	}
}

func TestLaunchPromoteRetireSwap(t *testing.T) {
	h := newHarness(t)
	h.sup.Register(SiteConfig{Name: "app", PortBase: 45230, PortCount: 4})
	h.sup.Start("app", 1)
	waitStatus(t, h.sup, "app", StatusRunning)

	// Requests in flight on the old release during the swap must finish.
	var wg sync.WaitGroup
	var fails atomic.Int64
	stop := make(chan struct{})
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
				req := httptest.NewRequest("GET", "http://app.localhost/slow", nil)
				rec := httptest.NewRecorder()
				h.px.ServeHTTP(rec, req)
				if rec.Code != 200 {
					fails.Add(1)
				}
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	ctx := context.Background()
	cand, err := h.sup.Launch(ctx, "app", 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := WaitHealthy(ctx, cand, "app.localhost", "/", 3*time.Second, nil); err != nil {
		t.Fatal(err)
	}
	old, err := h.sup.Promote("app", cand)
	if err != nil || old == nil || old.ReleaseID != 1 {
		t.Fatalf("promote: %+v %v", old, err)
	}
	if code, body := h.get(t, "app", "/"); code != 200 || body != "release 2" {
		t.Fatalf("after swap %d %q", code, body)
	}
	if left := h.sup.Retire(ctx, old); left != 0 {
		t.Fatalf("retire left %d", left)
	}
	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()
	if fails.Load() != 0 {
		t.Fatalf("%d requests failed across the swap", fails.Load())
	}
	select {
	case <-old.Done():
	default:
		t.Fatal("old instance still running")
	}
	st, _ := h.sup.Snapshot("app")
	if st.ReleaseID != 2 || st.Status != StatusRunning || st.Process.PID != cand.PID {
		t.Fatalf("%+v", st)
	}
	// A crash of the promoted instance is supervised.
	h.run.Kill(cand.PID, 9)
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ = h.sup.Snapshot("app")
		if st.Status == StatusRunning && st.Process != nil && st.Process.PID != cand.PID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("promoted instance not supervised: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.ReleaseID != 2 {
		t.Fatalf("restarted wrong release %d", st.ReleaseID)
	}

	// A failed candidate is discarded without touching the live one.
	h.crashy.Store(true)
	bad, err := h.sup.Launch(ctx, "app", 3)
	if err != nil {
		t.Fatal(err)
	}
	herr := WaitHealthy(ctx, bad, "app.localhost", "/", 2*time.Second, nil)
	if he, ok := herr.(*HealthError); !ok || !he.Exited || he.ExitCode != 3 {
		t.Fatalf("health on crashing candidate: %v", herr)
	}
	h.sup.Discard(bad)
	if code, body := h.get(t, "app", "/"); code != 200 || body != "release 2" {
		t.Fatalf("live release disturbed: %d %q", code, body)
	}
}

func TestStaticAndUnregister(t *testing.T) {
	h := newHarness(t)
	h.sup.Register(SiteConfig{Name: "docs", Static: true, PortBase: 45240, PortCount: 1})
	dir := t.TempDir()
	if err := h.sup.ServeStatic("docs", 4, dir); err != nil {
		t.Fatal(err)
	}
	st, _ := h.sup.Snapshot("docs")
	if st.Status != StatusRunning || !st.Serving || st.ReleaseID != 4 {
		t.Fatalf("%+v", st)
	}
	if err := h.sup.Start("docs", 4); err == nil {
		t.Fatal("Start on static site accepted")
	}
	done, err := h.sup.Stop("docs")
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if st, _ := h.sup.Snapshot("docs"); st.Status != StatusStopped || st.Serving {
		t.Fatalf("%+v", st)
	}
	if err := h.sup.Unregister(context.Background(), "docs"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sup.Snapshot("docs"); err == nil {
		t.Fatal("unregistered site still known")
	}
}

// Next's warning that next start runs a standalone build is replaced in
// the app log of a site started with next start; other lines are kept.
func TestNextStandaloneNote(t *testing.T) {
	warn := "\x1b[33m ⚠\x1b[39m \"next start\" does not work with \"output: standalone\" configuration. Use \"node .next/standalone/server.js\" instead."
	if got := NextStandaloneNote(warn); got != NextStandaloneLine {
		t.Fatalf("%q", got)
	}
	if got := NextStandaloneNote("Error: output: standalone missing"); got != "Error: output: standalone missing" {
		t.Fatalf("%q", got)
	}
}
