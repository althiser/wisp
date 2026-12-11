//go:build windows

package engine

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/logs"
	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/secrets"
	"nextserver/internal/shim"
	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// heartbeat is one line of the fixture worker's heartbeat file.
type heartbeat struct {
	at      time.Time
	kind    string // start, beat, stop
	release string
	process string
	pid     int
}

func readHeartbeats(t *testing.T, path string) []heartbeat {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []heartbeat
	for _, ln := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(ln)
		if len(f) != 5 {
			continue
		}
		ms, _ := strconv.ParseInt(f[0], 10, 64)
		pid, _ := strconv.Atoi(strings.TrimPrefix(f[4], "pid="))
		out = append(out, heartbeat{at: time.UnixMilli(ms), kind: f[1], release: strings.TrimPrefix(f[2], "release="),
			process: strings.TrimPrefix(f[3], "process="), pid: pid})
	}
	return out
}

// workerRun is the life of one worker process as the heartbeat file shows it.
type workerRun struct {
	pid         int
	release     string
	first, last time.Time
	stopped     bool // wrote its stop line (graceful SIGTERM)
	beats       int
}

func workerRuns(hb []heartbeat) []workerRun {
	byPID := map[int]*workerRun{}
	for _, h := range hb {
		r := byPID[h.pid]
		if r == nil {
			r = &workerRun{pid: h.pid, release: h.release, first: h.at}
			byPID[h.pid] = r
		}
		r.last = h.at
		switch h.kind {
		case "stop":
			r.stopped = true
		case "beat":
			r.beats++
		}
	}
	var out []workerRun
	for _, r := range byPID {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].first.Before(out[j].first) })
	return out
}

// TestLiveBackground deploys testdata/pnpm-workspace-worker (the pnpm +
// Turborepo fixture plus apps/worker, a tsc-built worker that imports
// packages/shared and writes a heartbeat file, and apps/loadtest, which
// must not be suggested) end to end with the real Direct runner in console
// mode: inspection suggests exactly the worker; the site runs the website
// and the worker; a redeploy replaces the worker with no overlap (the
// heartbeat file proves it and gives the gap); a killed worker restarts
// without touching the website; a stop ends both cleanly.
func TestLiveBackground(t *testing.T) {
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 to install, build and run the pnpm workspace fixture with a worker")
	}
	proj := projectRoot(t)
	root := filepath.Join(proj, ".cache", "live-background")
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("reset %s: %v", root, err)
	}
	l, _ := paths.New(root)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	toolsLayout, _ := paths.New(filepath.Join(proj, ".cache", "live-tools"))
	toolsLayout.EnsureBase()
	src := filepath.Join(root, "src", "ws")
	copyTree(t, filepath.Join(proj, "internal", "engine", "testdata", "pnpm-workspace-worker"), src)
	hbFile := filepath.Join(root, "heartbeat.log")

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
	port := freePort(t)
	eng, err := New(Options{
		Layout: l, Store: st, Secrets: box, Runner: proc.NewDirect(logger), ShimPath: shimPath,
		Tools:     tools.New(tools.Options{Layout: toolsLayout, Logger: logger}),
		Logger:    logger,
		ProxyHost: "127.0.0.1", ProxyPort: port,
		PortRange: store.PortRange{Min: 48200, Max: 48999, Block: 4},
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
	const name = "live-bg"
	client := &http.Client{Timeout: 30 * time.Second}
	get := func() (int, string, error) {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/", port), nil)
		req.Host = name + ".localhost"
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), err
	}
	checkWeb := func() {
		t.Helper()
		code, body, err := get()
		if err != nil || code != 200 || !strings.Contains(body, "Shared package says hello to workspace") {
			t.Fatalf("GET /: %d %v %.300q", code, err, body)
		}
	}
	logText := func(id string) string {
		lg, _ := eng.DeployLog(ctx, name, id)
		var text []string
		for _, ln := range lg.Lines {
			text = append(text, ln.Stream+" | "+ln.Text)
		}
		return strings.Join(text, "\n")
	}
	deployAndWait := func(id string) (Deploy, string) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Minute)
		for {
			d, err := eng.GetDeploy(ctx, name, id)
			if err != nil {
				t.Fatal(err)
			}
			if d.Finished() {
				log := logText(id)
				var steps []string
				for _, s := range d.Steps {
					ms := int64(0)
					if s.DurationMs != nil {
						ms = *s.DurationMs
					}
					steps = append(steps, fmt.Sprintf("%s %.1fs", s.Name, float64(ms)/1000))
				}
				t.Logf("deploy #%d: %s in %.1fs [%s]", d.Number, d.Status, float64(*d.DurationMs)/1000, strings.Join(steps, ", "))
				if d.Status != "succeeded" {
					t.Fatalf("deploy failed: %+v\n%s", d.Error, log)
				}
				return d, log
			}
			if time.Now().After(deadline) {
				t.Fatalf("deploy %s did not finish", id)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	procOf := func(want string) SiteProcess {
		t.Helper()
		s, err := eng.GetSite(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range s.Processes {
			if p.Name == want {
				return p
			}
		}
		t.Fatalf("no process %s: %+v", want, s.Processes)
		return SiteProcess{}
	}
	waitFor := func(what string, d time.Duration, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(d)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", what)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	beatsOf := func(release string) int {
		n := 0
		for _, h := range readHeartbeats(t, hbFile) {
			if h.release == release && h.kind == "beat" {
				n++
			}
		}
		return n
	}

	// Inspect: the worker, and only the worker, is suggested.
	ins, err := eng.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	if ins.Workspace == nil || ins.RootDir == nil || *ins.RootDir != "apps/web" {
		t.Fatalf("inspection %+v", ins)
	}
	var suggested, listed []string
	for _, c := range ins.Workspace.Background {
		listed = append(listed, c.Folder)
		if c.Suggested {
			suggested = append(suggested, c.Folder)
		}
	}
	t.Logf("inspect: website %s, background candidates %v, suggested %v", *ins.RootDir, listed, suggested)
	if strings.Join(suggested, ",") != "apps/worker" || !strings.Contains(strings.Join(listed, ","), "apps/loadtest") {
		t.Fatalf("suggestions: listed %v suggested %v", listed, suggested)
	}

	// 1. Create with the worker: one install, one build of web + worker.
	site, dep, err := eng.CreateSite(ctx, CreateSiteRequest{Name: name, Source: SourceInput{Kind: "folder", Path: src},
		Env:    map[string]string{"HEARTBEAT_FILE": hbFile},
		Config: ConfigInput{BackgroundProcesses: &[]BackgroundProcessInput{{Folder: "apps/worker"}}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("build command: %s", *site.Config.BuildCommand)
	d1, log1 := deployAndWait(dep.ID)
	if strings.Contains(log1, "loadtest") && strings.Contains(log1, "must not") {
		t.Fatalf("loadtest ran:\n%s", log1)
	}
	checkWeb()
	rel1 := *d1.ReleaseID
	waitFor("worker heartbeats of release "+rel1, 30*time.Second, func() bool { return beatsOf(rel1) >= 3 })
	w1 := procOf("worker")
	web1 := procOf("web")
	t.Logf("deploy 1: web pid %d, worker pid %d (%s), %d beats", *web1.PID, *w1.PID, w1.State, beatsOf(rel1))
	al, _ := eng.AppLog(name)
	wl, _ := al.TailMatch(50, logs.ProcessFilter("worker"))
	if !strings.Contains(linesText(wl), "Shared package says hello to worker worker of release "+rel1) {
		t.Fatalf("worker log:\n%s", linesText(wl))
	}

	// 2. Redeploy: the old worker stops before the new one starts.
	_, dep2, err := eng.DeploySite(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	d2, log2 := deployAndWait(dep2.ID)
	checkWeb()
	rel2 := *d2.ReleaseID
	waitFor("worker heartbeats of release "+rel2, 30*time.Second, func() bool { return beatsOf(rel2) >= 3 })
	runs := workerRuns(readHeartbeats(t, hbFile))
	if len(runs) != 2 || runs[0].release != rel1 || runs[1].release != rel2 || !runs[0].stopped {
		t.Fatalf("worker runs after redeploy: %+v", runs)
	}
	if !runs[0].last.Before(runs[1].first) {
		t.Fatalf("workers overlapped: old last line %s, new first line %s", runs[0].last.Format(time.StampMilli), runs[1].first.Format(time.StampMilli))
	}
	gap := runs[1].first.Sub(runs[0].last)
	t.Logf("redeploy: old worker (release %s) wrote its stop line at %s, new worker (release %s) its start line at %s: gap %s",
		rel1, runs[0].last.Format("15:04:05.000"), rel2, runs[1].first.Format("15:04:05.000"), gap.Round(time.Millisecond))
	for _, ln := range strings.Split(log2, "\n") {
		if strings.Contains(ln, "Background processes paused") {
			t.Logf("deploy log: %s", strings.TrimSpace(ln))
		}
	}
	if gap > 10*time.Second {
		t.Fatalf("background gap too long: %s", gap)
	}

	// 3. Kill the worker: it restarts, the website is not touched.
	w2 := procOf("worker")
	webBefore := procOf("web")
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(*w2.PID))
	if err != nil {
		t.Fatal(err)
	}
	windows.TerminateProcess(h, 1)
	windows.CloseHandle(h)
	waitFor("worker restart", 30*time.Second, func() bool {
		p := procOf("worker")
		return p.State == "running" && p.PID != nil && *p.PID != *w2.PID
	})
	w3 := procOf("worker")
	webAfter := procOf("web")
	if *webAfter.PID != *webBefore.PID || webAfter.Restarts != webBefore.Restarts {
		t.Fatalf("website touched by the worker crash: before %+v after %+v", webBefore, webAfter)
	}
	checkWeb()
	t.Logf("kill: worker %d killed, restarted as %d (restarts %d, crash exit code %d); web pid %d unchanged",
		*w2.PID, *w3.PID, w3.Restarts, w3.Crash.ExitCode, *webAfter.PID)
	waitFor("restarted worker beats", 30*time.Second, func() bool {
		for _, r := range workerRuns(readHeartbeats(t, hbFile)) {
			if r.pid == *w3.PID && r.beats >= 2 {
				return true
			}
		}
		return false
	})

	// 4. Stop the site: both exit cleanly.
	if _, err := eng.StopSite(ctx, name); err != nil {
		t.Fatal(err)
	}
	waitFor("site stopped", 60*time.Second, func() bool {
		s, _ := eng.GetSite(ctx, name)
		return s.State == "stopped" && len(s.Processes) == 2 && s.Processes[1].State == "stopped"
	})
	var last workerRun
	for _, r := range workerRuns(readHeartbeats(t, hbFile)) {
		if r.pid == *w3.PID {
			last = r
		}
	}
	if !last.stopped {
		t.Fatalf("the worker did not stop gracefully: %+v", last)
	}
	tail, _ := al.Tail(400)
	var stops []string
	for _, ln := range tail {
		if strings.HasPrefix(ln.Text, "Stopped ") {
			stops = append(stops, ln.Stream+" | "+ln.Text)
		}
	}
	t.Logf("stop: %s", strings.Join(stops, "; "))
	text := strings.Join(stops, "\n")
	if !strings.Contains(text, "sys:worker | Stopped worker (version") || !strings.Contains(text, "exit code 0") {
		t.Fatalf("stop lines:\n%s", text)
	}
	if code, _, _ := get(); code == 200 {
		t.Fatal("stopped site still answers")
	}
}
