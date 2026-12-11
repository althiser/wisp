//go:build windows

package deploy

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"nextserver/internal/detect"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func listFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func testCache(t *testing.T) (*buildCache, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "cache", "build")
	os.MkdirAll(dir, 0o755)
	app := filepath.Join(root, "release", "apps", "web")
	return &buildCache{j: &job{}, dir: dir, turbo: filepath.Join(dir, "turbo"), next: filepath.Join(dir, "next"),
		appNext: filepath.Join(app, ".next", "cache"), rootDir: "apps/web", started: time.Now()}, root
}

func TestBuildCacheSaveNextKeepsOnlyBuildWork(t *testing.T) {
	c, _ := testCache(t)
	writeFiles(t, c.next, map[string]string{"turbopack/old.sst": "old"})
	writeFiles(t, c.appNext, map[string]string{
		"turbopack/00001.sst":  "compiled",
		".previewinfo":         "{}",
		"images/abc/x.webp":    "runtime image",
		"fetch-cache/0123abcd": "fetched data",
	})
	c.finish(true)
	if got := listFiles(t, c.next); len(got) != 2 || got[0] != ".previewinfo" || got[1] != "turbopack/00001.sst" {
		t.Fatalf("saved %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(c.dir, "next.app")); string(b) != "apps/web" {
		t.Fatalf("next.app %q", b)
	}
	// The runtime folders stay with the release; the build work moved out.
	if got := listFiles(t, c.appNext); len(got) != 2 || got[0] != "fetch-cache/0123abcd" || got[1] != "images/abc/x.webp" {
		t.Fatalf("left in the release %q", got)
	}
	if _, err := os.Stat(filepath.Join(c.dir, buildMarker)); !os.IsNotExist(err) {
		t.Fatalf("marker left: %v", err)
	}
}

func TestBuildCacheSaveNextWithNothingNewKeepsOld(t *testing.T) {
	c, _ := testCache(t)
	writeFiles(t, c.next, map[string]string{"turbopack/old.sst": "old"})
	writeFiles(t, c.appNext, map[string]string{"images/x": "runtime"})
	c.finish(true)
	if got := listFiles(t, c.next); len(got) != 1 || got[0] != "turbopack/old.sst" {
		t.Fatalf("saved %q", got)
	}
}

func TestBuildCacheFailedBuildDropsItsWork(t *testing.T) {
	c, _ := testCache(t)
	writeFiles(t, c.turbo, map[string]string{"aaa.tar.zst": "old", "aaa-meta.json": "{}"})
	past := time.Now().Add(-time.Hour)
	for _, f := range []string{"aaa.tar.zst", "aaa-meta.json"} {
		os.Chtimes(filepath.Join(c.turbo, f), past, past)
	}
	writeFiles(t, c.next, map[string]string{"turbopack/old.sst": "old"})
	c.started = time.Now()
	writeFiles(t, c.turbo, map[string]string{"bbb.tar.zst": "half written"})
	writeFiles(t, c.appNext, map[string]string{"turbopack/new.sst": "from a failed build"})
	c.finish(false)
	if got := listFiles(t, c.turbo); len(got) != 2 || got[0] != "aaa-meta.json" || got[1] != "aaa.tar.zst" {
		t.Fatalf("turbo %q", got)
	}
	if got := listFiles(t, c.next); len(got) != 1 || got[0] != "turbopack/old.sst" {
		t.Fatalf("next %q", got)
	}
}

func TestBuildCacheMarkerSurvivesCrash(t *testing.T) {
	c, _ := testCache(t)
	started := time.Now().Add(-time.Minute)
	os.WriteFile(filepath.Join(c.dir, buildMarker), []byte(started.UTC().Format(time.RFC3339Nano)), 0o644)
	got, ok := readMarker(c.dir)
	if !ok || got.Sub(started).Abs() > time.Millisecond {
		t.Fatalf("marker %v %v", got, ok)
	}
	writeFiles(t, c.turbo, map[string]string{"half.tar.zst": "x"})
	removeNewer(c.turbo, got)
	if files := listFiles(t, c.turbo); len(files) != 0 {
		t.Fatalf("left %q", files)
	}
}

func TestHoistedNext(t *testing.T) {
	top := t.TempDir()
	app := filepath.Join(top, "apps", "web")
	bin := filepath.Join("node_modules", "next", "dist", "bin", "next")
	writeFiles(t, top, map[string]string{filepath.ToSlash(bin): "", "apps/web/package.json": "{}"})
	inv := detect.Invocation{Program: detect.ProgNode, Args: []string{bin, "start"}, NextStart: true}
	got := hoistedNext(inv, app, top)
	if got.Args[0] != filepath.Join(top, bin) || got.Args[1] != "start" || inv.Args[0] != bin {
		t.Fatalf("hoisted %q", got.Args)
	}
	writeFiles(t, app, map[string]string{filepath.ToSlash(bin): ""})
	if got := hoistedNext(inv, app, top); got.Args[0] != bin {
		t.Fatalf("own next %q", got.Args)
	}
	if got := hoistedNext(inv, top, top); got.Args[0] != bin {
		t.Fatalf("not a workspace %q", got.Args)
	}
}
