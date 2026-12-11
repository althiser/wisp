package engine

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"nextserver/internal/source"
	"nextserver/internal/store"
)

// Three deploys of a local folder with unchanged assets shared between
// releases, a rollback, "Copy every file", and a site delete.
func TestEngineFolderDeploysShareAssets(t *testing.T) {
	en := newEnv(t, "")
	ctx := context.Background()
	src := nextApp(t, "v1")
	writeFiles(t, src, map[string]string{
		"public/logo.png":   "logo",
		"public/hero.jpg":   "hero-1",
		"fonts/inter.woff2": "font",
		"public/icon.svg":   "<svg/>",
	})
	deploy := func(start func() (Site, Deploy, error)) (Deploy, store.Release, string) {
		t.Helper()
		_, d, err := start()
		if err != nil {
			t.Fatal(err)
		}
		d = en.waitDeploy("shop", d.ID)
		if d.Status != "succeeded" {
			t.Fatalf("deploy #%d: %s %+v", d.Number, d.Status, d.Error)
		}
		s, _ := en.st.GetSiteByName(ctx, "shop")
		rel, err := en.st.GetRelease(ctx, s.CurrentReleaseID)
		if err != nil {
			t.Fatal(err)
		}
		lg, err := en.e.DeployLog(ctx, "shop", d.ID)
		if err != nil {
			t.Fatal(err)
		}
		if lg.Live != nil {
			lg.Live.Close()
		}
		var text []string
		for _, l := range lg.Lines {
			text = append(text, l.Text)
		}
		return d, rel, strings.Join(text, "\n")
	}
	file := func(rel store.Release, p string) string { return filepath.Join(rel.Folder, filepath.FromSlash(p)) }
	same := func(a, b string) bool {
		fa, err1 := os.Stat(a)
		fb, err2 := os.Stat(b)
		return err1 == nil && err2 == nil && os.SameFile(fa, fb)
	}
	ro := func(p string) bool { fi, err := os.Stat(p); return err == nil && fi.Mode().Perm()&0o200 == 0 }

	_, r1, log1 := deploy(func() (Site, Deploy, error) {
		return en.e.CreateSite(ctx, CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "folder", Path: src}})
	})
	if strings.Contains(log1, "Reused") || !ro(file(r1, "public/logo.png")) || ro(file(r1, "public/icon.svg")) {
		t.Fatalf("first deploy:\n%s", log1)
	}
	if _, err := os.Stat(source.ManifestPath(r1.Folder)); err != nil {
		t.Fatalf("no file list: %v", err)
	}

	writeFiles(t, src, map[string]string{"page.txt": "v2"})
	_, r2, log2 := deploy(func() (Site, Deploy, error) { return en.e.DeploySite(ctx, "shop") })
	if !strings.Contains(log2, "Copied 6 files") || !strings.Contains(log2, "Reused 3 unchanged files (14 bytes) from the last deploy.") {
		t.Fatalf("second deploy:\n%s", log2)
	}
	for _, p := range []string{"public/logo.png", "public/hero.jpg", "fonts/inter.woff2"} {
		if !same(file(r1, p), file(r2, p)) || !ro(file(r2, p)) {
			t.Fatalf("%s not shared read-only", p)
		}
	}
	if same(file(r1, "public/icon.svg"), file(r2, "public/icon.svg")) || same(file(r1, "page.txt"), file(r2, "page.txt")) {
		t.Fatal("a text file was shared")
	}

	// hero.jpg changes: copied; the others stay shared.
	writeFiles(t, src, map[string]string{"page.txt": "v3", "public/hero.jpg": "hero-2!"})
	_, r3, log3 := deploy(func() (Site, Deploy, error) { return en.e.DeploySite(ctx, "shop") })
	if !strings.Contains(log3, "Reused 2 unchanged files") || !same(file(r1, "public/logo.png"), file(r3, "public/logo.png")) || same(file(r2, "public/hero.jpg"), file(r3, "public/hero.jpg")) {
		t.Fatalf("third deploy:\n%s", log3)
	}
	if b, _ := os.ReadFile(file(r2, "public/hero.jpg")); string(b) != "hero-1" {
		t.Fatalf("release 2 hero.jpg %q", b)
	}

	// Rollback to release 1 serves it, files intact.
	_, rb, _ := deploy(func() (Site, Deploy, error) { return en.e.RollbackSite(ctx, "shop", strconv.FormatInt(r1.ID, 10)) })
	if rb.ID != r1.ID {
		t.Fatalf("rolled back to %d", rb.ID)
	}
	if c, body := en.get("shop.localhost", "/"); c != 200 || !strings.HasPrefix(body, "v1|") {
		t.Fatalf("after rollback %d %q", c, body)
	}
	if b, _ := os.ReadFile(file(r1, "public/hero.jpg")); string(b) != "hero-1" {
		t.Fatalf("release 1 hero.jpg %q", b)
	}

	// The next deploy shares with the current release (1 again).
	writeFiles(t, src, map[string]string{"page.txt": "v4"})
	_, r4, log4 := deploy(func() (Site, Deploy, error) { return en.e.DeploySite(ctx, "shop") })
	if !strings.Contains(log4, "Reused 2 unchanged files") || !same(file(r1, "fonts/inter.woff2"), file(r4, "fonts/inter.woff2")) {
		t.Fatalf("deploy after rollback:\n%s", log4)
	}

	// "Copy every file on each deploy".
	s, err := en.e.UpdateSite(ctx, "shop", UpdateSiteRequest{Config: ConfigInput{CopyAllFiles: boolPtr(true)}})
	if err != nil || !s.Config.CopyAllFiles || s.Pending != nil {
		t.Fatalf("switch on: %+v %v", s.Config, err)
	}
	writeFiles(t, src, map[string]string{"page.txt": "v5"})
	_, r5, log5 := deploy(func() (Site, Deploy, error) { return en.e.DeploySite(ctx, "shop") })
	if strings.Contains(log5, "Reused") || same(file(r4, "public/logo.png"), file(r5, "public/logo.png")) || ro(file(r5, "public/logo.png")) {
		t.Fatalf("copy every file:\n%s", log5)
	}
	if c, body := en.get("shop.localhost", "/"); c != 200 || !strings.HasPrefix(body, "v5|") {
		t.Fatalf("serving %d %q", c, body)
	}

	// Prune kept current + 3; pruned releases and their file lists are gone.
	rels, _ := en.st.ListReleases(ctx, siteID(t, en))
	for _, r := range rels {
		_, errDir := os.Stat(r.Folder)
		_, errList := os.Stat(source.ManifestPath(r.Folder))
		if r.Status == store.ReleasePruned && (errDir == nil || errList == nil) {
			t.Errorf("pruned release %d left %v %v", r.ID, errDir, errList)
		}
		if r.Status != store.ReleasePruned && r.Status != store.ReleaseFailed && errDir != nil {
			t.Errorf("kept release %d missing", r.ID)
		}
	}

	// Delete removes everything, read-only shared files included.
	siteDir := en.l.SiteDir("shop")
	if err := en.e.DeleteSite(ctx, "shop", "shop"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(siteDir); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still exists after delete", siteDir)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func siteID(t *testing.T, en *env) int64 {
	s, err := en.st.GetSiteByName(context.Background(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	return s.ID
}

func boolPtr(b bool) *bool { return &b }
