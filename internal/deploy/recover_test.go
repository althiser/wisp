//go:build windows

package deploy

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"nextserver/internal/proc"
	"nextserver/internal/store"
)

var copyFileW = syscall.NewLazyDLL("kernel32.dll").NewProc("CopyFileW")

// copyFileWin copies like Node's fs.copyFile: CopyFileW, which carries the
// read-only attribute over to the copy.
func copyFileWin(src, dst string) error {
	s, _ := syscall.UTF16PtrFromString(src)
	d, _ := syscall.UTF16PtrFromString(dst)
	if r, _, err := copyFileW.Call(uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(d)), 0); r == 0 {
		return err
	}
	return nil
}

// assetBuild is the fake build's handling of asset files, chosen by marker
// files in the project:
//   - rewrite-asset.txt: optimise public/a.png in place;
//   - copy-rewrite.txt: copy public/a.png to dist/a.png (as a bundler
//     does, keeping its attributes), then rewrite the copy;
//   - locked.txt: fail with an access error that has nothing to do with
//     asset files.
func (w *world) assetBuild(spec proc.Spec, stderr io.Writer) int {
	has := func(n string) bool { _, err := os.Stat(filepath.Join(spec.Dir, n)); return err == nil }
	pub := filepath.Join(spec.Dir, "public", "a.png")
	switch {
	case has("locked.txt"):
		fmt.Fprintln(stderr, `Error: EPERM: operation not permitted, open 'C:\ProgramData\other\locked.db'`)
		return 1
	case has("rewrite-asset.txt"):
		if err := os.WriteFile(pub, []byte("smaller"), 0o644); err != nil {
			fmt.Fprintln(stderr, "Error:", err)
			return 1
		}
	case has("copy-rewrite.txt"):
		out := filepath.Join(spec.Dir, "dist", "a.png")
		os.MkdirAll(filepath.Dir(out), 0o755)
		if err := copyFileWin(pub, out); err != nil {
			fmt.Fprintln(stderr, "copy:", err)
			return 1
		}
		if err := os.WriteFile(out, []byte("optimised"), 0o644); err != nil {
			fmt.Fprintln(stderr, "Error: EPERM:", err)
			return 1
		}
	}
	return 0
}

func readOnlyFile(t *testing.T, p string) bool {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()&0o200 == 0
}

func sameFileAs(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}

func deployLog(t *testing.T, w *world, id int64) (store.Deploy, string) {
	t.Helper()
	d, err := w.st.GetDeploy(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(d.LogPath)
	return d, string(b)
}

// assetSite deploys a site once (succeeding) and adds marker to its
// folder, so the next deploy shares public/a.png with the live release.
func assetSite(t *testing.T, w *world, name, marker string) (store.Site, store.Release, string) {
	t.Helper()
	files := nextFiles("v1")
	files["public/a.png"] = "large"
	files["fonts/f.woff2"] = "font"
	site, src := w.site(name, store.SiteNext, files)
	d1, m1 := w.deploy(site.ID, store.TriggerCreate)
	if m1.Error != nil {
		t.Fatal(m1.Error)
	}
	d1, _ = w.st.GetDeploy(context.Background(), d1.ID)
	r1, _ := w.st.GetRelease(context.Background(), d1.ReleaseID)
	os.WriteFile(filepath.Join(src, marker), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(src, "page.txt"), []byte("v2"), 0o644)
	return site, r1, src
}

// checkUntouched: the live release's shared files kept their content,
// their read-only attribute, and are not the new release's files.
func checkUntouched(t *testing.T, r1 store.Release, newFolder string) {
	t.Helper()
	for p, want := range map[string]string{"public/a.png": "large", "fonts/f.woff2": "font"} {
		old := filepath.Join(r1.Folder, filepath.FromSlash(p))
		if b, err := os.ReadFile(old); err != nil || string(b) != want || !readOnlyFile(t, old) {
			t.Errorf("live release %s: %q %v read-only=%v", p, b, err, err == nil && readOnlyFile(t, old))
		}
		if newFolder != "" && sameFileAs(old, filepath.Join(newFolder, filepath.FromSlash(p))) {
			t.Errorf("%s still shared after recovery", p)
		}
	}
}

func TestRecoverInPlaceAssetWrite(t *testing.T) {
	w := newWorld(t)
	site, r1, _ := assetSite(t, w, "img", "rewrite-asset.txt")
	d, m := w.deploy(site.ID, store.TriggerManual)
	if m.Error != nil {
		t.Fatalf("deploy failed: %+v", m.Error)
	}
	d, log := deployLog(t, w, d.ID)
	if strings.Count(log, "was refused write access") != 1 || !strings.Contains(log, `"Copy every file on each deploy" is now on`) ||
		strings.Count(log, "Running: pnpm run build") != 2 {
		t.Fatalf("log:\n%s", log)
	}
	rel, _ := w.st.GetRelease(context.Background(), d.ReleaseID)
	if b, _ := os.ReadFile(filepath.Join(rel.Folder, "public", "a.png")); string(b) != "smaller" {
		t.Fatalf("a.png %q", b)
	}
	if readOnlyFile(t, filepath.Join(rel.Folder, "fonts", "f.woff2")) {
		t.Fatal("asset still read-only after recovery")
	}
	checkUntouched(t, r1, rel.Folder)
	if s, _ := w.st.GetSite(context.Background(), site.ID); !s.CopyAllFiles || s.CurrentReleaseID != rel.ID {
		t.Fatalf("site %+v", s)
	}
	// The next deploy copies every file and needs no retry.
	d, m = w.deploy(site.ID, store.TriggerManual)
	if _, log := deployLog(t, w, d.ID); m.Error != nil || strings.Contains(log, "refused") || strings.Contains(log, "Reused") {
		t.Fatalf("next deploy %+v:\n%s", m.Error, log)
	}
}

func TestRecoverCopiedAssetRewrite(t *testing.T) {
	w := newWorld(t)
	site, r1, _ := assetSite(t, w, "copy", "copy-rewrite.txt")
	d, m := w.deploy(site.ID, store.TriggerManual)
	if m.Error != nil {
		t.Fatalf("deploy failed: %+v", m.Error)
	}
	d, log := deployLog(t, w, d.ID)
	if strings.Count(log, "was refused write access") != 1 {
		t.Fatalf("log:\n%s", log)
	}
	rel, _ := w.st.GetRelease(context.Background(), d.ReleaseID)
	if b, _ := os.ReadFile(filepath.Join(rel.Folder, "dist", "a.png")); string(b) != "optimised" {
		t.Fatalf("dist/a.png %q", b)
	}
	checkUntouched(t, r1, rel.Folder)
	if s, _ := w.st.GetSite(context.Background(), site.ID); !s.CopyAllFiles {
		t.Fatal("setting not turned on")
	}
}

// An access error that is not about the release's files: one recovery,
// the same failure, the setting unchanged, the old release serving.
func TestRecoverUnrelatedAccessError(t *testing.T) {
	w := newWorld(t)
	site, r1, _ := assetSite(t, w, "locked", "locked.txt")
	d, m := w.deploy(site.ID, store.TriggerManual)
	if m.Error == nil || m.Error.Step != StepBuild || m.Error.Code != ErrBuildFailed {
		t.Fatalf("want a build failure: %+v", m.Error)
	}
	d, log := deployLog(t, w, d.ID)
	if strings.Count(log, "was refused write access") != 1 || strings.Count(log, "Running: pnpm run build") != 2 || strings.Contains(log, "is now on") {
		t.Fatalf("log:\n%s", log)
	}
	s, _ := w.st.GetSite(context.Background(), site.ID)
	if s.CopyAllFiles || s.CurrentReleaseID != r1.ID {
		t.Fatalf("site %+v", s)
	}
	if _, body := w.get("locked.localhost", "/"); body != fmt.Sprintf("v1|%d", r1.ID) {
		t.Fatalf("serving %q", body)
	}
	checkUntouched(t, r1, "")
	rel, _ := w.st.GetRelease(context.Background(), d.ReleaseID)
	if rel.Folder == r1.Folder {
		t.Fatal("same folder")
	}
	waitGone(t, rel.Folder)
}

func TestRecoverCancelled(t *testing.T) {
	w := newWorld(t)
	site, r1, _ := assetSite(t, w, "cancel", "rewrite-asset.txt")
	var id int64
	recoverHook = func(ctx context.Context) {
		go w.dep.Cancel(context.Background(), id) // waits for the deploy to end
		<-ctx.Done()
	}
	t.Cleanup(func() { recoverHook = nil })
	d, _, err := w.dep.Enqueue(context.Background(), Request{SiteID: site.ID, Trigger: store.TriggerManual})
	if err != nil {
		t.Fatal(err)
	}
	id = d.ID
	w.wait(d.ID)
	d, log := deployLog(t, w, d.ID)
	if d.Status != store.DeployCanceled || strings.Count(log, "Running: pnpm run build") != 1 {
		t.Fatalf("status %s:\n%s", d.Status, log)
	}
	rel, _ := w.st.GetRelease(context.Background(), d.ReleaseID)
	waitGone(t, rel.Folder)
	if _, err := os.Stat(rel.Folder + ".files"); err == nil {
		t.Fatal("file list left behind")
	}
	if s, _ := w.st.GetSite(context.Background(), site.ID); s.CopyAllFiles || s.CurrentReleaseID != r1.ID {
		t.Fatalf("site %+v", s)
	}
	checkUntouched(t, r1, "")
}

// Unsharing a release never changes another release's file.
func TestUnshareLeavesOtherNames(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "r1", "a.png"), filepath.Join(root, "r2", "a.png")
	os.MkdirAll(filepath.Dir(a), 0o755)
	os.MkdirAll(filepath.Join(root, "r2", "node_modules", "x"), 0o755)
	os.WriteFile(a, []byte("old"), 0o644)
	os.Chmod(a, 0o444)
	os.Link(a, b)
	single := filepath.Join(root, "r2", "node_modules", "x", "copy.png")
	os.WriteFile(single, []byte("c"), 0o444)
	before, _ := os.Stat(a)
	n, err := unshare(context.Background(), filepath.Join(root, "r2"))
	if err != nil || n != 2 {
		t.Fatalf("unshare: %d %v", n, err)
	}
	after, _ := os.Stat(a)
	if sameFileAs(a, b) || !readOnlyFile(t, a) || readOnlyFile(t, b) || readOnlyFile(t, single) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("unshare changed the other release or kept the link")
	}
	if x, _ := os.ReadFile(b); string(x) != "old" {
		t.Fatalf("copy %q", x)
	}
	if fi, _ := os.Stat(b); !fi.ModTime().Equal(before.ModTime()) {
		t.Fatal("copy lost its time")
	}
}

func waitGone(t *testing.T, p string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s left behind", p)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Restoring for an install rerun removes node_modules and anything the
// install added; for a build rerun only what the build added.
func TestRestoreBeforeStep(t *testing.T) {
	dir := t.TempDir()
	mk := func(p string) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte("x"), 0o444)
	}
	exists := func(p string) bool { _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(p))); return err == nil }
	mk("package.json")
	mk("public/a.png")
	fetched, _ := snapshot(dir)
	mk("node_modules/next/index.js")
	mk("apps/web/node_modules/x.js")
	mk("prisma/generated/client.js") // written by a postinstall script
	installed, _ := snapshot(dir)
	mk(".next/server/page.js")
	mk("dist/a.png")
	mk("public/new.png")
	if err := restore(context.Background(), dir, installed, false); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{"package.json": true, "public/a.png": true, "node_modules/next/index.js": true, "prisma/generated/client.js": true,
		".next/server/page.js": false, "dist/a.png": false, "public/new.png": false} {
		if exists(p) != want {
			t.Errorf("before build: %s exists=%v", p, !want)
		}
	}
	if err := restore(context.Background(), dir, fetched, true); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{"package.json": true, "public/a.png": true, "node_modules": false, "apps/web/node_modules": false, "prisma": false} {
		if exists(p) != want {
			t.Errorf("before install: %s exists=%v", p, !want)
		}
	}
}
