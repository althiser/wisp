//go:build windows

package engine

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wisp/internal/logs"
	"wisp/internal/proc"
	"wisp/internal/store"
	"wisp/internal/supervisor/fakerunner"
)

// bgTracker records every fake background process's life and fails on two
// copies of one process alive at once.
type bgTracker struct {
	mu      sync.Mutex
	alive   map[string]int
	overlap []string
	events  []string // "start worker 3", "stop worker 3"
	crash   map[string]bool
}

func (b *bgTracker) add(ev string) {
	b.mu.Lock()
	b.events = append(b.events, ev)
	b.mu.Unlock()
}

func (b *bgTracker) snapshot() ([]string, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.events...), append([]string(nil), b.overlap...)
}

// bgBehave serves the website (500 when its page.txt says "unhealthy") and
// runs background processes until they are terminated; a process named in
// crash exits at once with code 2 after printing a line to stderr.
func (b *bgTracker) decide(spec proc.Spec) fakerunner.Behavior {
	name := fakerunner.Env(spec, "WISP_PROCESS")
	if name == "" {
		if fakerunner.Env(spec, "PORT") != "" {
			page, _ := os.ReadFile(filepath.Join(spec.Dir, "page.txt"))
			rel := fakerunner.Env(spec, "WISP_RELEASE_ID")
			return fakerunner.Behavior{Serve: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.TrimSpace(string(page)) == "unhealthy" {
					w.WriteHeader(500)
				}
				fmt.Fprintf(w, "%s|%s", strings.TrimSpace(string(page)), rel)
			})}
		}
		return behave(spec)
	}
	rel := fakerunner.Env(spec, "WISP_RELEASE_ID")
	return fakerunner.Behavior{Run: func(ctx context.Context, spec proc.Spec, stdout, stderr io.Writer) int {
		b.mu.Lock()
		crash := b.crash[name]
		b.alive[name]++
		if b.alive[name] > 1 {
			b.overlap = append(b.overlap, fmt.Sprintf("%s: %d alive at release %s", name, b.alive[name], rel))
		}
		b.events = append(b.events, "start "+name+" "+rel)
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			b.alive[name]--
			b.events = append(b.events, "stop "+name+" "+rel)
			b.mu.Unlock()
		}()
		if crash {
			fmt.Fprintln(stderr, "Error: connect ECONNREFUSED 127.0.0.1:5432")
			return 2
		}
		fmt.Fprintf(stdout, "%s working on release %s\n", name, rel)
		<-ctx.Done()
		return 0
	}}
}

func workerSource(t *testing.T) string {
	dir := filepath.Join(t.TempDir(), "mono")
	writeFiles(t, dir, map[string]string{
		"package.json":                 `{"private":true,"packageManager":"pnpm@12.18.0","devDependencies":{"turbo":"^2"}}`,
		"turbo.json":                   `{"tasks":{"build":{"dependsOn":["^build"]}}}`,
		"pnpm-workspace.yaml":          "packages:\n  - apps/*\n  - packages/*\n",
		"pnpm-lock.yaml":               "lockfileVersion: '9.0'\n",
		".nvmrc":                       "22\n",
		"apps/web/package.json":        `{"name":"@m/web","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16","@m/shared":"workspace:*"}}`,
		"apps/web/page.txt":            "web",
		"apps/worker/package.json":     `{"name":"@m/worker","scripts":{"build":"tsc","start":"node dist/index.js"},"dependencies":{"@m/shared":"workspace:*"}}`,
		"apps/worker/dist/index.js":    "// the build's output (the fake build makes none)",
		"apps/loadtest/package.json":   `{"name":"loadtest","scripts":{"start":"node run.js"}}`,
		"packages/shared/package.json": `{"name":"@m/shared","scripts":{"build":"tsc"}}`,
	})
	return dir
}

func newBgEnv(t *testing.T) (*env, *bgTracker) {
	tr := &bgTracker{alive: map[string]int{}, crash: map[string]bool{}}
	en := newEnvWith(t, "", func(o *Options) {
		o.BackgroundSettle = 300 * time.Millisecond
		o.Supervisor.ShimWait = 10 * time.Millisecond
	})
	en.run.Decide = tr.decide
	return en, tr
}

func (en *env) waitProcess(site, name, state string) SiteProcess {
	en.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, err := en.e.GetSite(context.Background(), site)
		if err != nil {
			en.t.Fatal(err)
		}
		for _, p := range s.Processes {
			if p.Name == name && p.State == state {
				return p
			}
		}
		if time.Now().After(deadline) {
			en.t.Fatalf("site %s: process %s never %s: %+v", site, name, state, s.Processes)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestEngineBackgroundProcesses(t *testing.T) {
	en, tr := newBgEnv(t)
	ctx := context.Background()
	src := workerSource(t)

	// Inspection: the worker is suggested, loadtest is not; web is no
	// candidate.
	in, err := en.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	if in.Workspace == nil || len(in.Workspace.Background) != 2 {
		t.Fatalf("background candidates: %+v", in.Workspace)
	}
	for _, c := range in.Workspace.Background {
		want := c.Folder == "apps/worker"
		if c.Suggested != want || (want && c.Process != "worker") {
			t.Fatalf("candidate %+v", c)
		}
	}
	if !in.Workspace.Apps[0].Website || in.Workspace.Apps[0].Folder != "apps/web" {
		t.Fatalf("apps %+v", in.Workspace.Apps)
	}

	// Create with the worker: one build for both, a background step.
	site, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "mono", Source: SourceInput{Kind: "folder", Path: src},
		Config: ConfigInput{BackgroundProcesses: &[]BackgroundProcessInput{{Folder: "apps/worker"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := *site.Config.BuildCommand; got != "pnpm exec turbo run build --filter=@m/web... --filter=@m/worker... --env-mode=loose" {
		t.Fatalf("build command %q", got)
	}
	if len(site.Config.BackgroundProcesses) != 1 || site.Config.BackgroundProcesses[0].Name != "worker" ||
		*site.Config.BackgroundProcesses[0].Folder != "apps/worker" || site.Config.BackgroundProcesses[0].Command != "pnpm start" {
		t.Fatalf("background config %+v", site.Config.BackgroundProcesses)
	}
	var names []string
	for _, s := range dep.Steps {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "fetch,install,build,start,health,swap,background,prune" {
		t.Fatalf("steps %v", names)
	}
	if d := en.waitDeploy("mono", dep.ID); d.Status != "succeeded" {
		t.Fatalf("deploy %+v", d)
	}
	w1 := en.waitProcess("mono", "worker", "running")
	var wspec *proc.Spec
	for _, s := range en.run.Specs() {
		if fakerunner.Env(s, "WISP_PROCESS") == "worker" {
			s := s
			wspec = &s
		}
	}
	if wspec == nil || fakerunner.Env(*wspec, "PORT") != "" || filepath.Base(wspec.Dir) != "worker" ||
		strings.Join(wspec.Args, " ") != "dist/index.js" || fakerunner.Env(*wspec, "WISP_RELEASE_ID") == "" {
		t.Fatalf("worker spec %+v", wspec)
	}
	status, body := en.get("mono.localhost", "/")
	if status != 200 || !strings.HasPrefix(body, "web|") {
		t.Fatalf("GET %d %q", status, body)
	}
	web1 := strings.TrimPrefix(body, "web|")

	// Redeploy: the old worker stops before the new one starts.
	_, dep2, err := en.e.DeploySite(ctx, "mono")
	if err != nil {
		t.Fatal(err)
	}
	d2 := en.waitDeploy("mono", dep2.ID)
	if d2.Status != "succeeded" {
		t.Fatalf("deploy 2 %+v", d2)
	}
	w2 := en.waitProcess("mono", "worker", "running")
	if *w2.PID == *w1.PID {
		t.Fatal("worker not replaced")
	}
	_, body2 := en.get("mono.localhost", "/")
	web2 := strings.TrimPrefix(body2, "web|")
	events, overlap := tr.snapshot()
	if len(overlap) > 0 {
		t.Fatalf("overlap: %v", overlap)
	}
	stopOld, startNew := -1, -1
	for i, e := range events {
		if e == "stop worker "+web1 {
			stopOld = i
		}
		if e == "start worker "+web2 {
			startNew = i
		}
	}
	if stopOld < 0 || startNew < 0 || stopOld > startNew {
		t.Fatalf("order: %v (old %s new %s)", events, web1, web2)
	}
	dlog, _ := en.e.DeployLog(ctx, "mono", dep2.ID)
	if !strings.Contains(linesText(dlog.Lines), "Background processes paused for") {
		t.Fatalf("deploy log: %s", linesText(dlog.Lines))
	}

	// A failed health check leaves the old website and worker untouched.
	os.WriteFile(filepath.Join(src, "apps", "web", "page.txt"), []byte("unhealthy"), 0o644)
	_, dep3, err := en.e.DeploySite(ctx, "mono")
	if err != nil {
		t.Fatal(err)
	}
	if d := en.waitDeploy("mono", dep3.ID); d.Status != "failed" || d.Error.Step != "health" {
		t.Fatalf("deploy 3 %+v %+v", d, d.Error)
	}
	if w := en.waitProcess("mono", "worker", "running"); *w.PID != *w2.PID {
		t.Fatal("failed deploy touched the worker")
	}
	if _, b := en.get("mono.localhost", "/"); b != body2 {
		t.Fatalf("failed deploy touched the website: %q", b)
	}
	os.WriteFile(filepath.Join(src, "apps", "web", "page.txt"), []byte("web"), 0o644)

	// A worker crash restarts the worker only.
	s, _ := en.e.GetSite(ctx, "mono")
	webPID := *s.Processes[0].PID
	en.run.Kill(*w2.PID, 1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		s, _ = en.e.GetSite(ctx, "mono")
		if p := s.Processes[1]; p.State == "running" && *p.PID != *w2.PID {
			if p.Restarts != 1 || p.Crash == nil {
				t.Fatalf("after crash %+v", p)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker not restarted: %+v", s.Processes)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if *s.Processes[0].PID != webPID || s.State != "running" {
		t.Fatalf("website touched by the worker crash: %+v", s.Processes[0])
	}

	// A worker that keeps crashing: the site warns, stays running, and the
	// worker alone can be restarted once fixed.
	tr.mu.Lock()
	tr.crash["worker"] = true
	tr.mu.Unlock()
	en.run.Kill(*en.waitProcess("mono", "worker", "running").PID, 1)
	cp := en.waitProcess("mono", "worker", "crashed")
	if cp.LastError == nil || !strings.Contains(*cp.LastError, "ECONNREFUSED") {
		t.Fatalf("crashed worker %+v", cp)
	}
	s, _ = en.e.GetSite(ctx, "mono")
	if s.State != "running" || s.Warning == nil || s.Warning.Code != WarningBackgroundCrashed || s.Warning.Process != "worker" {
		t.Fatalf("site %s warning %+v", s.State, s.Warning)
	}
	tr.mu.Lock()
	tr.crash["worker"] = false
	tr.mu.Unlock()
	if _, err := en.e.RestartProcess(ctx, "mono", "nope"); code(err) != CodeNotFound {
		t.Fatalf("unknown process: %v", err)
	}
	if _, err := en.e.RestartProcess(ctx, "mono", "worker"); err != nil {
		t.Fatal(err)
	}
	en.waitProcess("mono", "worker", "running")
	if s, _ = en.e.GetSite(ctx, "mono"); s.Warning != nil || *s.Processes[0].PID != webPID {
		t.Fatalf("after restart: %+v %+v", s.Warning, s.Processes[0])
	}

	// Logs: the worker's lines are tagged and can be filtered.
	al, _ := en.e.AppLog("mono")
	wl, _ := al.TailMatch(100, logs.ProcessFilter("worker"))
	webl, _ := al.TailMatch(100, logs.ProcessFilter("web"))
	if len(wl) == 0 || len(webl) == 0 {
		t.Fatalf("filtered logs: worker %d web %d", len(wl), len(webl))
	}
	for _, l := range wl {
		if _, p := l.Split(); p != "worker" {
			t.Fatalf("worker filter let through %+v", l)
		}
	}
	if !strings.Contains(linesText(wl), "worker working on release") {
		t.Fatalf("worker log: %s", linesText(wl))
	}

	// Rollback: the worker comes from the release rolled back to.
	_, rb, err := en.e.RollbackSite(ctx, "mono", *site0Release(t, en, dep.ID))
	if err != nil {
		t.Fatal(err)
	}
	if d := en.waitDeploy("mono", rb.ID); d.Status != "succeeded" {
		t.Fatalf("rollback %+v", d)
	}
	en.waitProcess("mono", "worker", "running")
	events, overlap = tr.snapshot()
	if len(overlap) > 0 || events[len(events)-1] != "start worker "+web1 {
		t.Fatalf("rollback events %v overlap %v", events[len(events)-4:], overlap)
	}

	// Stop: both processes end.
	if _, err := en.e.StopSite(ctx, "mono"); err != nil {
		t.Fatal(err)
	}
	en.waitState("mono", "stopped")
	en.waitProcess("mono", "worker", "stopped")
	if n := len(en.run.Running()); n != 0 {
		t.Fatalf("%d processes still running after stop", n)
	}
	if _, err := en.e.StartSite(ctx, "mono"); err != nil {
		t.Fatal(err)
	}
	en.waitProcess("mono", "worker", "running")
	en.waitState("mono", "running")
}

func site0Release(t *testing.T, en *env, depID string) *string {
	d, err := en.e.GetDeploy(context.Background(), "mono", depID)
	if err != nil || d.ReleaseID == nil {
		t.Fatalf("release of %s: %v", depID, err)
	}
	return d.ReleaseID
}

func linesText(ls []logs.Line) string {
	var b strings.Builder
	for _, l := range ls {
		b.WriteString(l.Stream + " | " + l.Text + "\n")
	}
	return b.String()
}

func TestEngineBackgroundSettingsAndOldSites(t *testing.T) {
	en, _ := newBgEnv(t)
	ctx := context.Background()

	// A site without background processes looks and deploys as before.
	src := nextApp(t, "v1")
	writeFiles(t, src, map[string]string{"jobs.js": "// jobs"})
	site, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "plain", Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range dep.Steps {
		if s.Name == "background" {
			t.Fatal("background step on a plain site")
		}
	}
	en.waitDeploy("plain", dep.ID)
	s := en.waitState("plain", "running")
	if len(s.Processes) != 1 || s.Processes[0].Name != "web" || s.Warning != nil || len(s.Config.BackgroundProcesses) != 0 || site.Config.BackgroundProcesses == nil {
		t.Fatalf("plain site processes %+v", s.Processes)
	}

	// Adding a background command to a non-workspace site: restart pending,
	// the restart starts it from the site's folder.
	bad := []struct {
		in    []BackgroundProcessInput
		field string
	}{
		{[]BackgroundProcessInput{{Name: "web", Command: "node w.js"}}, "config.backgroundProcesses.0.name"},
		{[]BackgroundProcessInput{{Name: "a", Command: "node a.js"}, {Name: "a", Command: "node b.js"}}, "config.backgroundProcesses.1.name"},
		{[]BackgroundProcessInput{{Name: "a"}}, "config.backgroundProcesses.0.command"},
		{[]BackgroundProcessInput{{Name: "a", Folder: "../x", Command: "node a.js"}}, "config.backgroundProcesses.0.folder"},
	}
	for i, c := range bad {
		_, err := en.e.UpdateSite(ctx, "plain", UpdateSiteRequest{Config: ConfigInput{BackgroundProcesses: &c.in}})
		if code(err) != CodeInvalidInput || AsError(err).Fields[c.field] == "" {
			t.Fatalf("case %d: %v", i, err)
		}
	}
	upd, err := en.e.UpdateSite(ctx, "plain", UpdateSiteRequest{Config: ConfigInput{BackgroundProcesses: &[]BackgroundProcessInput{{Name: "jobs", Command: "node jobs.js"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if upd.Pending == nil || upd.Pending.Action != "restart" || len(upd.Processes) != 2 || upd.Processes[1].State != "stopped" {
		t.Fatalf("after adding: %+v %+v", upd.Pending, upd.Processes)
	}
	if _, err := en.e.RestartSite(ctx, "plain"); err != nil {
		t.Fatal(err)
	}
	en.waitProcess("plain", "jobs", "running")
	// The worker can come up while the website is still stopping.
	en.waitState("plain", StateRunning)
	// Removing it stops it at the next restart.
	if _, err := en.e.UpdateSite(ctx, "plain", UpdateSiteRequest{Config: ConfigInput{BackgroundProcesses: &[]BackgroundProcessInput{}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := en.e.RestartSite(ctx, "plain"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		s, _ := en.e.GetSite(ctx, "plain")
		if len(s.Processes) == 1 && s.State == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("removed process still listed: %+v", s.Processes)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// A workspace site: changing the list re-detects the build command.
	wsrc := workerSource(t)
	if _, d, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "mono", Source: SourceInput{Kind: "folder", Path: wsrc}}); err != nil {
		t.Fatal(err)
	} else {
		en.waitDeploy("mono", d.ID)
	}
	m, err := en.e.UpdateSite(ctx, "mono", UpdateSiteRequest{Config: ConfigInput{BackgroundProcesses: &[]BackgroundProcessInput{{Name: "worker", Folder: "apps/worker", Command: "pnpm start"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if *m.Config.BuildCommand != "pnpm exec turbo run build --filter=@m/web... --filter=@m/worker... --env-mode=loose" || m.Pending == nil || m.Pending.Action != "rebuild" {
		t.Fatalf("workspace update: %q %+v", *m.Config.BuildCommand, m.Pending)
	}
	// Static sites can't have them.
	if _, err := validateBackground(storeStatic(), []BackgroundProcessInput{{Name: "a", Command: "node a"}}, false, "npm"); code(err) != CodeInvalidInput {
		t.Fatalf("static: %v", err)
	}
}

func storeStatic() store.Site { return store.Site{Type: store.SiteStatic} }
