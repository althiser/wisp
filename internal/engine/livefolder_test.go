//go:build windows

package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func boolp(b bool) *bool { return &b }

func fieldOf(err error) string {
	if e := AsError(err); e != nil {
		for f := range e.Fields {
			return f
		}
	}
	return ""
}

// "Serve live from this folder": only for a static site from a folder with
// no build command; a change that rules it out is refused unless it turns
// it off too.
func TestLiveFolderValidation(t *testing.T) {
	en := newEnv(t, "")
	ctx := context.Background()

	// A Next.js site can't be live.
	_, _, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "app", Source: SourceInput{Kind: "folder", Path: nextApp(t, "a")},
		Config: ConfigInput{LiveFolder: boolp(true)}})
	if code(err) != CodeInvalidInput || fieldOf(err) != "config.liveFolder" {
		t.Fatalf("next.js live: %v", err)
	}
	// A static site with a build command can't be live.
	vite := filepath.Join(t.TempDir(), "vite")
	writeFiles(t, vite, map[string]string{"package.json": `{"scripts":{"build":"vite build"},"devDependencies":{"vite":"6"}}`, "package-lock.json": "{}"})
	_, _, err = en.e.CreateSite(ctx, CreateSiteRequest{Name: "vite", Source: SourceInput{Kind: "folder", Path: vite}, Config: ConfigInput{LiveFolder: boolp(true)}})
	if code(err) != CodeInvalidInput || fieldOf(err) != "config.liveFolder" || !strings.Contains(AsError(err).Message, "build command") {
		t.Fatalf("build command live: %v", err)
	}

	// A plain folder of pages is served live.
	src := filepath.Join(t.TempDir(), "kids")
	writeFiles(t, src, map[string]string{"index.html": "<home>"})
	site, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "kids", Source: SourceInput{Kind: "folder", Path: src}, Config: ConfigInput{LiveFolder: boolp(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if !site.Config.LiveFolder {
		t.Fatal("liveFolder not saved")
	}
	if d := en.waitDeploy("kids", dep.ID); d.Status != "succeeded" || len(d.Steps) != 1 || d.Steps[0].Name != "swap" {
		t.Fatalf("live deploy %+v", d)
	}
	writeFiles(t, src, map[string]string{"drawing.html": "<drawing>"})
	if c, body := en.get("kids.localhost", "/drawing.html"); c != 200 || body != "<drawing>" {
		t.Fatalf("new file %d %q", c, body)
	}
	site, _ = en.e.GetSite(ctx, "kids")
	if site.Release == nil || site.Release.LiveFolder == nil || !strings.EqualFold(*site.Release.LiveFolder, filepath.Clean(src)) {
		t.Fatalf("release %+v", site.Release)
	}
	if rels, _ := en.e.ListReleases(ctx, "kids"); len(rels) != 0 {
		t.Fatalf("a live site lists %d rollback targets", len(rels))
	}
	if _, _, err := en.e.RollbackSite(ctx, "kids", site.Release.ID); code(err) != CodeInvalidState {
		t.Fatalf("rollback: %v", err)
	}

	// Adding a build command while live is refused...
	_, err = en.e.UpdateSite(ctx, "kids", UpdateSiteRequest{Config: ConfigInput{BuildCommand: ptr("npm run build")}})
	if code(err) != CodeInvalidInput || fieldOf(err) != "config.buildCommand" {
		t.Fatalf("build command on a live site: %v", err)
	}
	// ...and so is turning it on together with one.
	_, err = en.e.UpdateSite(ctx, "kids", UpdateSiteRequest{Config: ConfigInput{BuildCommand: ptr("npm run build"), LiveFolder: boolp(true)}})
	if fieldOf(err) != "config.liveFolder" {
		t.Fatalf("live with a build command: %v", err)
	}
}

// Turning live off copies the folder (a deploy is queued at once); turning
// it on points the site back at the folder; a restart serves it again.
func TestLiveFolderToggleAndRestart(t *testing.T) {
	root := t.TempDir()
	en := newEnv(t, root)
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "drop")
	writeFiles(t, src, map[string]string{"index.html": "<v1>"})
	_, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "drop", Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	if d := en.waitDeploy("drop", dep.ID); d.Status != "succeeded" || len(d.Steps) < 3 {
		t.Fatalf("copy deploy %+v", d)
	}
	writeFiles(t, src, map[string]string{"index.html": "<v2>"})
	if _, body := en.get("drop.localhost", "/"); body != "<v1>" {
		t.Fatalf("a copied site changed without a deploy: %q", body)
	}

	// On: a deploy is queued and the folder is served at once.
	site, err := en.e.UpdateSite(ctx, "drop", UpdateSiteRequest{Config: ConfigInput{LiveFolder: boolp(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if site.Pending != nil {
		t.Fatalf("pending %+v", site.Pending)
	}
	waitBody(t, en, "drop.localhost", "/", "<v2>")
	en.waitState("drop", StateRunning)

	// A restart serves the live folder again.
	en.close()
	en2 := newEnv(t, root)
	writeFiles(t, src, map[string]string{"index.html": "<v3>"})
	if c, body := en2.get("drop.localhost", "/"); c != 200 || body != "<v3>" {
		t.Fatalf("after restart %d %q", c, body)
	}

	// Off: a normal deploy copies the folder again.
	if _, err := en2.e.UpdateSite(ctx, "drop", UpdateSiteRequest{Config: ConfigInput{LiveFolder: boolp(false)}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		s, _ := en2.e.GetSite(ctx, "drop")
		if s.Release != nil && s.Release.LiveFolder == nil && s.State == StateRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not copied again: %+v", s.Release)
		}
		time.Sleep(20 * time.Millisecond)
	}
	writeFiles(t, src, map[string]string{"index.html": "<v4>"})
	if _, body := en2.get("drop.localhost", "/"); body != "<v3>" {
		t.Fatalf("copied site served %q", body)
	}
	if _, err := os.Stat(filepath.Join(src, "index.html")); err != nil {
		t.Fatal("source folder touched")
	}
}

func waitBody(t *testing.T, en *env, host, path, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if c, body := en.get(host, path); c == 200 && body == want {
			return
		}
		if time.Now().After(deadline) {
			c, body := en.get(host, path)
			t.Fatalf("%s%s: %d %q, want %q", host, path, c, body, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
