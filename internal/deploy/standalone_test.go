//go:build windows

package deploy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nextserver/internal/proc"
	"nextserver/internal/store"
	"nextserver/internal/supervisor"
	"nextserver/internal/supervisor/fakerunner"
)

// appStarts lists the app processes started so far: "next" for next
// start, "standalone" for node server.js.
func appStarts(w *world) []string {
	var out []string
	for _, sp := range w.run.Specs() {
		if fakerunner.Env(sp, "PORT") == "" {
			continue
		}
		out = append(out, startKind(sp))
	}
	return out
}

func startKind(sp proc.Spec) string {
	if len(sp.Args) > 1 && sp.Args[1] == "start" {
		return "next"
	}
	if len(sp.Args) > 0 && strings.HasSuffix(sp.Args[0], "server.js") {
		return "standalone"
	}
	return strings.Join(sp.Args, " ")
}

func lastRelease(t *testing.T, w *world, id int64) store.Release {
	t.Helper()
	d, _ := w.st.GetDeploy(context.Background(), id)
	rel, err := w.st.GetRelease(context.Background(), d.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func standaloneFiles(extra ...string) map[string]string {
	files := nextFiles("v1")
	files["standalone.txt"] = "x"
	files["public/robots.txt"] = "robots"
	for _, e := range extra {
		files[e] = "x"
	}
	return files
}

// Next.js output: "standalone": the site starts with next start by default;
// the standalone server is only recorded, and nothing is copied next to it.
// With "Start from the standalone build" on, .next/static and public are
// copied next to server.js and the site starts with node server.js, HOSTNAME
// and PORT set. A start command the user changed keeps next start.
func TestStandaloneDefaultAndSetting(t *testing.T) {
	w := newWorld(t)
	site, _ := w.site("sa", store.SiteNext, standaloneFiles())
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error != nil {
		t.Fatalf("%+v (%s)", m.Error, stepSummary(m))
	}
	rel := lastRelease(t, w, d.ID)
	if rm := ParseReleaseMeta(rel.Meta); rm.Standalone != ".next/standalone/server.js" {
		t.Fatalf("release meta %+v", rm)
	}
	sa := filepath.Join(rel.Folder, ".next", "standalone")
	if _, err := os.Stat(filepath.Join(sa, ".next", "static")); err == nil {
		t.Fatal("static files copied although the site starts with next start")
	}
	if got := appStarts(w); strings.Join(got, ",") != "next" {
		t.Fatalf("starts %v", got)
	}
	if _, log := deployLog(t, w, d.ID); !strings.Contains(log, "keeps the standalone server in case next start does not") || strings.Contains(log, "did not come up") {
		t.Fatalf("log:\n%s", log)
	}
	if code, _ := w.get("sa.localhost", "/"); code != 200 {
		t.Fatalf("not serving: %d", code)
	}

	// The setting on: a restart of the same release prepares and uses the
	// standalone server.
	site, _ = w.st.GetSite(context.Background(), site.ID)
	site.Standalone = true
	w.st.UpdateSite(context.Background(), site)
	l, err := w.dep.Launch(context.Background(), "sa", rel.ID)
	if err != nil || !l.Standalone || l.NextStart || l.Dir != sa || l.Args[0] != filepath.Join(sa, "server.js") {
		t.Fatalf("launch %+v %v", l, err)
	}
	if h, _ := l.Env.Get("HOSTNAME"); h != "localhost" {
		t.Fatalf("HOSTNAME %q", h)
	}
	for _, p := range []string{".next/static/chunks/a.js", "public/robots.txt"} {
		if _, err := os.Stat(filepath.Join(sa, filepath.FromSlash(p))); err != nil {
			t.Fatalf("%s not copied: %v", p, err)
		}
	}
	// A deploy with the setting on copies at build time and starts it.
	d, m = w.deploy(site.ID, store.TriggerManual)
	if m.Error != nil {
		t.Fatalf("%+v (%s)", m.Error, stepSummary(m))
	}
	rel = lastRelease(t, w, d.ID)
	sa = filepath.Join(rel.Folder, ".next", "standalone")
	if _, err := os.Stat(filepath.Join(sa, ".next", "static", "chunks", "a.js")); err != nil {
		t.Fatal(err)
	}
	if got := appStarts(w); strings.Join(got, ",") != "next,standalone" {
		t.Fatalf("starts %v", got)
	}
	var last proc.Spec
	for _, sp := range w.run.Specs() {
		if fakerunner.Env(sp, "PORT") != "" {
			last = sp
		}
	}
	if last.Dir != sa || fakerunner.Env(last, "HOSTNAME") != "localhost" {
		t.Fatalf("standalone start %q %q", last.Dir, fakerunner.Env(last, "HOSTNAME"))
	}
	// A start command of the user's own: next start stays.
	site, _ = w.st.GetSite(context.Background(), site.ID)
	site.Commands.Start = "next start --keepAliveTimeout 70000"
	w.st.UpdateSite(context.Background(), site)
	l, err = w.dep.Launch(context.Background(), "sa", rel.ID)
	if err != nil || !l.NextStart || l.Standalone {
		t.Fatalf("launch %+v %v", l, err)
	}
}

// next start exits at once: the deploy starts the standalone server, which
// works; the deploy succeeds, the setting is turned on, Next's warning is
// replaced in the app log, and the next deploy starts standalone at once.
func TestStandaloneFallbackWorks(t *testing.T) {
	w := newWorld(t)
	site, _ := w.site("fb", store.SiteNext, standaloneFiles("nextstart-exit.txt"))
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error != nil {
		t.Fatalf("%+v (%s)", m.Error, stepSummary(m))
	}
	if got := appStarts(w); strings.Join(got, ",") != "next,standalone" {
		t.Fatalf("starts %v", got)
	}
	_, log := deployLog(t, w, d.ID)
	if !strings.Contains(log, "The app did not come up with next start (The app exited with code 1 before it answered)") ||
		!strings.Contains(log, fallbackWorked) || strings.Count(log, "Deploy succeeded.") != 1 {
		t.Fatalf("log:\n%s", log)
	}
	s, _ := w.st.GetSite(context.Background(), site.ID)
	if !s.Standalone {
		t.Fatal("setting not turned on")
	}
	if _, ok := w.dep.standaloneTry.Load(lastRelease(t, w, d.ID).ID); ok {
		t.Fatal("override left behind")
	}
	if code, _ := w.get("fb.localhost", "/"); code != 200 {
		t.Fatalf("not serving: %d", code)
	}
	app, _ := os.ReadFile(w.layout.AppLog("fb"))
	if strings.Contains(string(app), `does not work with "output: standalone"`) || !strings.Contains(string(app), supervisor.NextStandaloneLine) {
		t.Fatalf("app log:\n%s", app)
	}
	// Later deploys start from the standalone build at once.
	d, m = w.deploy(site.ID, store.TriggerManual)
	if m.Error != nil {
		t.Fatal(m.Error)
	}
	if got := appStarts(w); strings.Join(got, ",") != "next,standalone,standalone" {
		t.Fatalf("starts %v", got)
	}
	if _, log := deployLog(t, w, d.ID); strings.Contains(log, "did not come up") {
		t.Fatalf("second deploy:\n%s", log)
	}
}

// Both fail: the deploy fails with next start's failure and a note, the
// setting stays off, and the live version keeps serving.
func TestStandaloneFallbackBothFail(t *testing.T) {
	w := newWorld(t)
	site, src := w.site("both", store.SiteNext, standaloneFiles())
	if _, m := w.deploy(site.ID, store.TriggerCreate); m.Error != nil {
		t.Fatal(m.Error)
	}
	os.WriteFile(filepath.Join(src, "page.txt"), []byte("v2"), 0o644)
	os.WriteFile(filepath.Join(src, "nextstart-exit.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(src, "standalone-500.txt"), []byte("x"), 0o644)
	d, m := w.deploy(site.ID, store.TriggerManual)
	if m.Error == nil || m.Error.Code != ErrHealthFailed {
		t.Fatalf("error %+v", m.Error)
	}
	if !strings.HasPrefix(m.Error.Message, "The app exited with code 1 before it answered.") ||
		!strings.Contains(m.Error.Message, strings.TrimSpace(fallbackNote)) || !strings.HasSuffix(m.Error.Message, "The previous version is still running.") {
		t.Fatalf("message %q", m.Error.Message)
	}
	_, log := deployLog(t, w, d.ID)
	if !strings.Contains(log, "The standalone server did not start either (The app did not answer / with a success within 3s (last: answered 500))") {
		t.Fatalf("log:\n%s", log)
	}
	if s, _ := w.st.GetSite(context.Background(), site.ID); s.Standalone {
		t.Fatal("setting turned on")
	}
	if code, body := w.get("both.localhost", "/"); code != 200 || !strings.HasPrefix(body, "v1|") {
		t.Fatalf("live version: %d %q", code, body)
	}
	w.dep.standaloneTry.Range(func(k, v any) bool { t.Fatalf("override left: %v", k); return false })
}

// next start keeps answering 500: after EarlySwitchAfter and
// EarlySwitchErrors errors in a row the deploy switches without waiting the
// whole health timeout.
func TestStandaloneEarlySwitch(t *testing.T) {
	w := newWorld(t)
	w.dep.o.HealthTimeout = 30 * time.Second
	after := EarlySwitchAfter
	EarlySwitchAfter = time.Second
	t.Cleanup(func() { EarlySwitchAfter = after })
	site, _ := w.site("early", store.SiteNext, standaloneFiles("nextstart-500.txt"))
	t0 := time.Now()
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error != nil {
		t.Fatalf("%+v (%s)", m.Error, stepSummary(m))
	}
	if took := time.Since(t0); took > 15*time.Second {
		t.Fatalf("took %s", took)
	}
	_, log := deployLog(t, w, d.ID)
	if !strings.Contains(log, "The app did not come up with next start (The app answered / with an error") || !strings.Contains(log, "(last: answered 500))") {
		t.Fatalf("log:\n%s", log)
	}
	if s, _ := w.st.GetSite(context.Background(), site.ID); !s.Standalone {
		t.Fatal("setting not on")
	}
}

// The early-switch rule itself.
func TestEarlySwitchRule(t *testing.T) {
	for _, c := range []struct {
		p    supervisor.HealthProbe
		want bool
	}{
		{supervisor.HealthProbe{Elapsed: 2 * time.Second, Errors: 10, Status: 500}, false}, // too soon
		{supervisor.HealthProbe{Elapsed: time.Minute, Errors: 2, Status: 500}, false},      // not enough in a row
		{supervisor.HealthProbe{Elapsed: time.Minute, Errors: 0, Status: 500}, false},      // not answering now
		{supervisor.HealthProbe{Elapsed: 10 * time.Second, Errors: 3, Status: 502}, true},
	} {
		if got := earlySwitch(c.p); got != c.want {
			t.Errorf("%+v: %v", c.p, got)
		}
	}
}

// No fallback without a standalone server, or for a start command the user
// changed.
func TestStandaloneNoFallback(t *testing.T) {
	w := newWorld(t)
	files := nextFiles("v1")
	files["nextstart-exit.txt"] = "x"
	site, _ := w.site("plain", store.SiteNext, files)
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error == nil || strings.Contains(m.Error.Message, "standalone") {
		t.Fatalf("error %+v", m.Error)
	}
	if _, log := deployLog(t, w, d.ID); strings.Contains(log, "did not come up") {
		t.Fatalf("log:\n%s", log)
	}
	site2, _ := w.site("own", store.SiteNext, standaloneFiles("nextstart-exit.txt"))
	site2.Commands.Start = "next start --keepAliveTimeout 70000"
	w.st.UpdateSite(context.Background(), site2)
	if _, m := w.deploy(site2.ID, store.TriggerCreate); m.Error == nil || strings.Contains(m.Error.Message, "standalone") {
		t.Fatalf("error %+v", m.Error)
	}
	for _, k := range appStarts(w) {
		if k == "standalone" {
			t.Fatal("standalone tried")
		}
	}
}
