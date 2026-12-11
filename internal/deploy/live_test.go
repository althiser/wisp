//go:build windows

package deploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nextserver/internal/store"
)

func TestStepsForLiveFolder(t *testing.T) {
	s := store.Site{Type: store.SiteStatic, SourceKind: store.SourceLocal, LiveFolder: true}
	for _, trig := range []store.DeployTrigger{store.TriggerCreate, store.TriggerManual, store.TriggerRedeploy, store.TriggerRetry} {
		if got := strings.Join(StepsFor(s, trig, true), ","); got != "swap" {
			t.Fatalf("%s: %s", trig, got)
		}
	}
	// LiveFolder no longer applies: a normal deploy (copy, prune).
	for _, c := range []store.Site{
		{Type: store.SiteStatic, SourceKind: store.SourceLocal, LiveFolder: true, Commands: store.Commands{Build: "npm run build"}},
		{Type: store.SiteStatic, SourceKind: store.SourceGitHub, LiveFolder: true},
		{Type: store.SiteStatic, SourceKind: store.SourceLocal},
	} {
		got := strings.Join(StepsFor(c, store.TriggerManual, true), ",")
		if !strings.HasPrefix(got, "fetch,install") || !strings.HasSuffix(got, "swap,prune") {
			t.Fatalf("%+v: %s", c, got)
		}
	}
}

// liveSite makes a static site from a folder that is served live.
func (w *world) liveSite(name string, files map[string]string) (store.Site, string) {
	w.t.Helper()
	site, src := w.site(name, store.SiteStatic, files)
	site.Commands, site.OutputDir, site.LiveFolder = store.Commands{}, "", true
	site, err := w.st.UpdateSite(context.Background(), site)
	if err != nil {
		w.t.Fatal(err)
	}
	return site, src
}

// A live-folder deploy copies nothing, serves the source folder (new files
// at once), and records a placeholder release that can't be rolled back to.
func TestLiveFolderServesSource(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	site, src := w.liveSite("kids", map[string]string{"index.html": "<home>", "a.html": "<a>"})
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error != nil || stepSummary(m) != "swap=succeeded" {
		t.Fatalf("%s %+v", stepSummary(m), m.Error)
	}
	if code, body := w.get("kids.localhost", "/a.html"); code != 200 || body != "<a>" {
		t.Fatalf("serving %d %q", code, body)
	}
	// Dropped into the folder: live with no deploy.
	os.WriteFile(filepath.Join(src, "new.html"), []byte("<new>"), 0o644)
	if code, body := w.get("kids.localhost", "/new.html"); code != 200 || body != "<new>" {
		t.Fatalf("new file %d %q", code, body)
	}
	d, _ = w.st.GetDeploy(ctx, d.ID)
	rel, err := w.st.GetRelease(ctx, d.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	rm := ParseReleaseMeta(rel.Meta)
	if !strings.EqualFold(filepath.Clean(rm.Live), filepath.Clean(src)) {
		t.Fatalf("live %q, want %q", rm.Live, src)
	}
	if !within(w.layout.ReleasesDir("kids"), rel.Folder) || within(src, rel.Folder) || within(rel.Folder, src) {
		t.Fatalf("release folder %q must be a placeholder under the releases folder", rel.Folder)
	}
	if entries, _ := os.ReadDir(rel.Folder); len(entries) != 0 {
		t.Fatalf("placeholder has %d entries; nothing should be copied", len(entries))
	}
	if Rollbackable(rel) {
		t.Fatal("a live release must not be rollbackable")
	}
	if _, _, err := w.dep.Enqueue(ctx, Request{SiteID: site.ID, Trigger: store.TriggerRollback, RollbackTo: rel.ID}); !errors.Is(err, ErrNoRelease) {
		t.Fatalf("rollback of a live site: %v", err)
	}
	if s, _ := w.st.GetSite(ctx, site.ID); s.CurrentReleaseID != rel.ID {
		t.Fatalf("current release %d, want %d", s.CurrentReleaseID, rel.ID)
	}
}

// The root and output folders apply to the source as to a copy.
func TestLiveFolderRootAndOutput(t *testing.T) {
	w := newWorld(t)
	site, src := w.liveSite("sub", map[string]string{"web/public/index.html": "<pub>", "web/index.html": "<web>"})
	site.RootDir, site.OutputDir = "web", "public"
	site, _ = w.st.UpdateSite(context.Background(), site)
	if want := filepath.Join(src, "web", "public"); LiveDir(site) != want {
		t.Fatalf("LiveDir %q, want %q", LiveDir(site), want)
	}
	if _, m := w.deploy(site.ID, store.TriggerManual); m.Error != nil {
		t.Fatalf("%+v", m.Error)
	}
	if code, body := w.get("sub.localhost", "/"); code != 200 || body != "<pub>" {
		t.Fatalf("serving %d %q", code, body)
	}
}

// A missing folder fails the deploy with a clear message and the previous
// version keeps serving.
func TestLiveFolderMissing(t *testing.T) {
	w := newWorld(t)
	site, src := w.liveSite("gone", map[string]string{"index.html": "<v1>"})
	if _, m := w.deploy(site.ID, store.TriggerManual); m.Error != nil {
		t.Fatalf("%+v", m.Error)
	}
	os.RemoveAll(src)
	_, m := w.deploy(site.ID, store.TriggerManual)
	if m.Error == nil || m.Error.Step != StepSwap || !strings.Contains(m.Error.Message, "does not exist") {
		t.Fatalf("missing folder: %+v", m.Error)
	}
	// A folder inside NextServer's own folders is refused.
	if err := CheckLiveDir(w.layout, w.layout.SiteDir("gone")); err == nil {
		t.Fatal("a folder inside NextServer's folders must be refused")
	}
}

// Prune (and recovery) never delete the source folder of a live site: not
// its live releases' placeholders' source, and not even a release row that
// (wrongly) names the source folder itself.
func TestPruneNeverDeletesLiveFolder(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	site, src := w.liveSite("safe", map[string]string{"index.html": "<keep me>", "pics/cat.png": "png"})
	// More live deploys than KeepReleases: prune runs after each.
	for i := 0; i < 6; i++ {
		if _, m := w.deploy(site.ID, store.TriggerManual); m.Error != nil {
			t.Fatalf("deploy %d: %+v", i, m.Error)
		}
	}
	// A stray row pointing at the source folder (it must never be deleted).
	bad, err := w.st.CreateRelease(ctx, store.Release{SiteID: site.ID, Ref: "bad", Folder: src, Status: store.ReleaseRetired,
		Meta: ReleaseMeta{Number: 1, Live: src}.encode()})
	if err != nil {
		t.Fatal(err)
	}
	stray, err := w.st.CreateRelease(ctx, store.Release{SiteID: site.ID, Ref: "stray", Folder: src, Status: store.ReleaseBuilding})
	if err != nil {
		t.Fatal(err)
	}
	// Turn live off: normal deploys copy the folder and prune everything old.
	site, _ = w.st.GetSite(ctx, site.ID)
	site.LiveFolder = false
	site, _ = w.st.UpdateSite(ctx, site)
	for i := 0; i < 5; i++ {
		if _, m := w.deploy(site.ID, store.TriggerManual); m.Error != nil {
			t.Fatalf("copy deploy %d: %+v (%s)", i, m.Error, stepSummary(m))
		}
	}
	if _, err := w.dep.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"index.html", "pics/cat.png"} {
		if _, err := os.Stat(filepath.Join(src, filepath.FromSlash(f))); err != nil {
			t.Fatalf("source file %s was deleted: %v", f, err)
		}
	}
	if r, _ := w.st.GetRelease(ctx, bad.ID); r.Status != store.ReleasePruned {
		t.Fatalf("stray live row: %s", r.Status)
	}
	if r, _ := w.st.GetRelease(ctx, stray.ID); r.Status != store.ReleaseFailed {
		t.Fatalf("stray building row: %s", r.Status)
	}
	if code, body := w.get("safe.localhost", "/"); code != 200 || body != "<keep me>" {
		t.Fatalf("serving %d %q", code, body)
	}
	// Old live placeholders were pruned like any release.
	rels, _ := w.st.ListReleases(ctx, site.ID)
	pruned := 0
	for _, r := range rels {
		if ParseReleaseMeta(r.Meta).Live != "" && r.Status == store.ReleasePruned && r.ID != bad.ID {
			pruned++
			if _, err := os.Stat(r.Folder); err == nil {
				t.Fatalf("pruned placeholder %s still there", r.Folder)
			}
		}
	}
	if pruned == 0 {
		t.Fatal("no live placeholder was pruned")
	}
}

func TestWithin(t *testing.T) {
	for _, c := range []struct {
		root, p string
		want    bool
	}{
		{`C:\a`, `C:\a`, true},
		{`C:\a`, `C:\A\b`, true},
		{`C:\a`, `C:\ab`, false},
		{`C:\a\b`, `C:\a`, false},
		{`C:\a`, `D:\a`, false},
		{`C:\a`, `C:\a\..\b`, false},
		{"", `C:\a`, false},
	} {
		if got := within(c.root, c.p); got != c.want {
			t.Errorf("within(%q, %q) = %v", c.root, c.p, got)
		}
	}
}
