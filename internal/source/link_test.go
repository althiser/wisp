//go:build windows

package source

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// copyRelease copies src into a new folder under root as a deploy does,
// sharing unchanged files with prev (a folder made by copyRelease, or "").
func copyRelease(t *testing.T, root, name, src, prev string, opt FetchOptions) (Result, string) {
	t.Helper()
	if prev != "" {
		m, err := ReadManifest(ManifestPath(prev))
		if err != nil {
			t.Fatal(err)
		}
		opt.Previous, opt.PreviousFiles = prev, m
	}
	f := &Folder{}
	spec, _ := ParseFolder(src)
	rev, err := f.Resolve(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, name)
	res, err := f.Fetch(context.Background(), rev, dest, opt)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(ManifestPath(dest), res.Manifest); err != nil {
		t.Fatal(err)
	}
	return res, dest
}

func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	if err1 != nil || err2 != nil {
		t.Fatalf("stat: %v %v", err1, err2)
	}
	return os.SameFile(fa, fb)
}

func readOnly(t *testing.T, p string) bool {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()&0o200 == 0
}

// touch sets a file's modification time without changing its content.
func touch(t *testing.T, p string, d time.Duration) {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, fi.ModTime().Add(d), fi.ModTime().Add(d)); err != nil {
		t.Fatal(err)
	}
}

func TestLinkable(t *testing.T) {
	for name, want := range map[string]bool{
		"a.png": true, "dir/B.JPG": true, "x.jpeg": true, "f.woff2": true, "m.mp4": true, "d.pdf": true,
		"a.tar.gz": true, "a.zip": true, "icon.ico": true, "p.avif": true,
		"logo.svg": false, "data.json": false, "a.js": false, "next-env.d.ts": false, "pnpm-lock.yaml": false,
		"README": false, "a.png.txt": false, "a.wasm": false, "a.css": false, "a.html": false, "a.map": false,
	} {
		if Linkable(name) != want {
			t.Errorf("Linkable(%q) = %v", name, !want)
		}
	}
}

func TestManifestRoundTrip(t *testing.T) {
	m := &Manifest{Files: map[string]ManifestFile{
		"a.png":             {Size: 3, ModTime: 1700000000123456700, Hash: [32]byte{1, 2, 3}},
		"dir/with space.js": {Size: -1, ModTime: 5, Hash: [32]byte{31: 9}},
		"ünïcode/ß.woff2":   {Size: 1 << 40, ModTime: -7},
	}}
	p := filepath.Join(t.TempDir(), "r.files")
	if err := WriteManifest(p, m); err != nil {
		t.Fatal(err)
	}
	got, err := ReadManifest(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != len(m.Files) {
		t.Fatalf("%d files", len(got.Files))
	}
	for k, v := range m.Files {
		if got.Files[k] != v {
			t.Errorf("%s: %+v, want %+v", k, got.Files[k], v)
		}
	}
	// A damaged or foreign file is an error, never a partial list.
	os.WriteFile(p, []byte("not gzip"), 0o644)
	if _, err := ReadManifest(p); err == nil {
		t.Fatal("read a damaged list")
	}
	if ManifestPath(`C:\x\releases\f123\`) != `C:\x\releases\f123.files` {
		t.Fatal(ManifestPath(`C:\x\releases\f123\`))
	}
}

func TestFolderLinksUnchangedAssets(t *testing.T) {
	src, root := t.TempDir(), t.TempDir()
	writeTree(t, src, map[string]string{
		"package.json":         `{}`,
		"src/app.js":           "console.log(1)",
		"next-env.d.ts":        "// generated",
		"public/logo.svg":      "<svg/>",
		"public/same.png":      "same",
		"public/grow.png":      "grow",
		"public/touched.png":   "touched",
		"public/renamed.png":   "renamed",
		"public/deleted.png":   "deleted",
		"public/Case.png":      "case",
		"art/editions/1.webp":  strings.Repeat("w", 5000),
		"fonts/inter.woff2":    "font",
		"docs/guide.pdf":       "pdf",
		"data/big.json":        `{"a":1}`,
		"public/empty.png":     "",
		"public/sub/deep.jpeg": "deep",
	})
	r1, rel1 := copyRelease(t, root, "r1", src, "", FetchOptions{})
	if r1.Linked != 0 || r1.ReadOnly != 11 || len(r1.Manifest.Files) != 16 {
		t.Fatalf("first copy: %+v", r1)
	}
	if !readOnly(t, filepath.Join(rel1, "public", "same.png")) || readOnly(t, filepath.Join(rel1, "src", "app.js")) || readOnly(t, filepath.Join(rel1, "public", "logo.svg")) {
		t.Fatal("assets must be read-only and everything else writable")
	}

	// Changes: size, time only, rename, delete, a new file, a case change.
	os.WriteFile(filepath.Join(src, "public", "grow.png"), []byte("grown"), 0o644)
	touch(t, filepath.Join(src, "public", "touched.png"), time.Second)
	os.Rename(filepath.Join(src, "public", "renamed.png"), filepath.Join(src, "public", "renamed2.png"))
	os.Remove(filepath.Join(src, "public", "deleted.png"))
	os.WriteFile(filepath.Join(src, "public", "new.png"), []byte("new"), 0o644)
	os.Rename(filepath.Join(src, "public", "Case.png"), filepath.Join(src, "public", "case.png"))

	r2, rel2 := copyRelease(t, root, "r2", src, rel1, FetchOptions{})
	linked := []string{"public/same.png", "art/editions/1.webp", "fonts/inter.woff2", "docs/guide.pdf", "public/empty.png", "public/sub/deep.jpeg"}
	copied := []string{"package.json", "src/app.js", "next-env.d.ts", "public/logo.svg", "data/big.json",
		"public/grow.png", "public/touched.png", "public/renamed2.png", "public/new.png", "public/case.png"}
	if r2.Linked != len(linked) || r2.Files != 16 || r2.LinkedBytes != 4+5000+4+3+0+4 {
		t.Fatalf("second copy: linked %d of %d (%d bytes)", r2.Linked, r2.Files, r2.LinkedBytes)
	}
	for _, p := range linked {
		a, b := filepath.Join(rel1, filepath.FromSlash(p)), filepath.Join(rel2, filepath.FromSlash(p))
		if !sameFile(t, a, b) || !readOnly(t, b) {
			t.Errorf("%s: not linked read-only", p)
		}
	}
	for _, p := range copied {
		b := filepath.Join(rel2, filepath.FromSlash(p))
		if a := filepath.Join(rel1, filepath.FromSlash(p)); fileExists(a) && sameFile(t, a, b) {
			t.Errorf("%s: linked, want copied", p)
		}
	}
	if got := copiedFiles(t, rel2); len(got) != 16 || strings.Contains(strings.Join(got, " "), "deleted.png") {
		t.Fatalf("release 2 files %v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(rel2, "public", "grow.png")); string(b) != "grown" {
		t.Fatalf("grow.png %q", b)
	}

	// The fingerprint and the manifest do not depend on linking.
	full, relFull := copyRelease(t, root, "full", src, "", FetchOptions{CopyAll: true})
	if full.Ref != r2.Ref {
		t.Fatalf("fingerprint %s linked, %s copied", r2.Ref, full.Ref)
	}
	for k, v := range full.Manifest.Files {
		if r2.Manifest.Files[k] != v {
			t.Errorf("manifest %s: %+v vs %+v", k, r2.Manifest.Files[k], v)
		}
	}
	// "Copy every file": nothing linked, nothing read-only.
	if full.Linked != 0 || full.ReadOnly != 0 || readOnly(t, filepath.Join(relFull, "public", "same.png")) {
		t.Fatalf("copy all: %+v", full)
	}
	r3, _ := copyRelease(t, root, "r3", src, relFull, FetchOptions{})
	if r3.Linked != 0 {
		t.Fatalf("linked %d files from a writable release", r3.Linked)
	}
	r4, _ := copyRelease(t, root, "r4", src, relFull, FetchOptions{CopyAll: true})
	if r4.Linked != 0 || r4.Ref != r2.Ref {
		t.Fatalf("copy all again: %+v", r4)
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestFolderLinkedFileIsProtected(t *testing.T) {
	src, root := t.TempDir(), t.TempDir()
	writeTree(t, src, map[string]string{"package.json": "{}", "public/a.png": "old", "public/b.png": "bbb"})
	_, rel1 := copyRelease(t, root, "r1", src, "", FetchOptions{})
	_, rel2 := copyRelease(t, root, "r2", src, rel1, FetchOptions{})
	a1, a2 := filepath.Join(rel1, "public", "a.png"), filepath.Join(rel2, "public", "a.png")
	if !sameFile(t, a1, a2) {
		t.Fatal("not linked")
	}

	// Writing in place through the new release fails; the old one is intact.
	if f, err := os.OpenFile(a2, os.O_WRONLY|os.O_TRUNC, 0); err == nil {
		f.Write([]byte("new"))
		f.Close()
		t.Fatal("opened a linked file for writing")
	}
	if err := os.WriteFile(a2, []byte("new"), 0o644); err == nil {
		t.Fatal("overwrote a linked file")
	}
	// Replacing it (write new, rename over) is refused too: the target is read-only.
	tmp := filepath.Join(rel2, "public", "a.png.tmp")
	os.WriteFile(tmp, []byte("new"), 0o644)
	if err := os.Rename(tmp, a2); err == nil {
		t.Fatal("renamed over a read-only file")
	}
	if b, _ := os.ReadFile(a1); string(b) != "old" {
		t.Fatalf("old release changed: %q", b)
	}

	// Deleting a release leaves the other's names intact, readable and
	// read-only (os.RemoveAll does not clear the shared attribute).
	_, rel3 := copyRelease(t, root, "r3", src, rel2, FetchOptions{})
	if err := os.RemoveAll(rel2); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{a1, filepath.Join(rel3, "public", "a.png")} {
		if b, err := os.ReadFile(p); err != nil || string(b) != "old" || !readOnly(t, p) {
			t.Fatalf("%s after deleting r2: %q %v", p, b, err)
		}
	}
	// Pruning the oldest release (with links) leaves the newest intact.
	if err := os.RemoveAll(rel1); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(rel3, "public", "b.png")); err != nil || string(b) != "bbb" {
		t.Fatalf("after pruning r1: %q %v", b, err)
	}
	// A link from r3 still works with r1 and r2 gone.
	r4, _ := copyRelease(t, root, "r4", src, rel3, FetchOptions{})
	if r4.Linked != 2 {
		t.Fatalf("r4 linked %d", r4.Linked)
	}
}

func TestFolderLinkVerifiesPrevious(t *testing.T) {
	src, root := t.TempDir(), t.TempDir()
	writeTree(t, src, map[string]string{
		"package.json": "{}", "a.png": "aaa", "b.png": "bbb", "c.png": "ccc", "d.png": "ddd", "e.png": "eee",
	})
	_, rel1 := copyRelease(t, root, "r1", src, "", FetchOptions{})
	// In the previous release: a.png is gone, b.png was made writable, c.png
	// was rewritten (same size, new time), d.png replaced by a folder.
	os.Remove(filepath.Join(rel1, "a.png"))
	os.Chmod(filepath.Join(rel1, "b.png"), 0o644)
	cp := filepath.Join(rel1, "c.png")
	os.Chmod(cp, 0o644)
	os.WriteFile(cp, []byte("CCC"), 0o644)
	os.Chmod(cp, 0o444)
	dp := filepath.Join(rel1, "d.png")
	os.Chmod(dp, 0o644)
	os.Remove(dp)
	os.Mkdir(dp, 0o755)

	r2, rel2 := copyRelease(t, root, "r2", src, rel1, FetchOptions{})
	if r2.Linked != 1 || !sameFile(t, filepath.Join(rel1, "e.png"), filepath.Join(rel2, "e.png")) {
		t.Fatalf("linked %d, want only e.png", r2.Linked)
	}
	for _, n := range []string{"a.png", "b.png", "c.png", "d.png"} {
		if b, _ := os.ReadFile(filepath.Join(rel2, n)); string(b) != strings.Repeat(n[:1], 3) {
			t.Errorf("%s = %q", n, b)
		}
	}
}

func TestFolderLinkFailureFallsBack(t *testing.T) {
	src, root := t.TempDir(), t.TempDir()
	files := map[string]string{"package.json": "{}"}
	for i := 0; i < 20; i++ {
		files["img/"+string(rune('a'+i))+".png"] = strings.Repeat("x", i)
	}
	writeTree(t, src, files)
	_, rel1 := copyRelease(t, root, "r1", src, "", FetchOptions{})
	want, _ := copyRelease(t, root, "full", src, "", FetchOptions{CopyAll: true})

	calls := 0
	linkFile = func(oldname, newname string) error {
		calls++
		if calls == 1 {
			return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: errors.New("too many links")}
		}
		if calls == 3 { // one success between failures resets the count
			return os.Link(oldname, newname)
		}
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: errors.New("not the same device")}
	}
	t.Cleanup(func() { linkFile = os.Link })
	r2, rel2 := copyRelease(t, root, "r2", src, rel1, FetchOptions{})
	if r2.Linked != 1 || r2.Ref != want.Ref || r2.Files != 21 {
		t.Fatalf("linked %d, ref %s want %s", r2.Linked, r2.Ref, want.Ref)
	}
	if calls != 3+maxLinkFails {
		t.Fatalf("%d link attempts; linking should stop after %d failures in a row", calls, maxLinkFails)
	}
	for n, body := range files {
		if b, err := os.ReadFile(filepath.Join(rel2, filepath.FromSlash(n))); err != nil || string(b) != body {
			t.Fatalf("%s: %q %v", n, b, err)
		}
	}
}
