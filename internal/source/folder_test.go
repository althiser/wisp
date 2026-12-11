package source

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// copiedFiles lists the files under dir as sorted slash paths.
func copiedFiles(t *testing.T, dir string) []string {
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

func fetchFolder(t *testing.T, src string, opt FetchOptions) (Result, string, error) {
	t.Helper()
	f := &Folder{}
	spec, _ := ParseFolder(src)
	rev, err := f.Resolve(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "rel")
	res, err := f.Fetch(context.Background(), rev, dest, opt)
	return res, dest, err
}

func TestFolderFetchGitignore(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		".gitignore":            "# build output\n/dist\n*.local\n.env*\n!.env.shared\nsecret/\n",
		"package.json":          `{}`,
		".env":                  "A=1",
		".env.local":            "B=1",
		".env.example":          "A=",
		".env.shared":           "C=1",
		"notes.local":           "x",
		"debug.log":             "x",
		"src/app.log":           "x",
		"src/.DS_Store":         "x",
		"Thumbs.db":             "x",
		"src/index.js":          "x",
		"src/dist/keep.js":      "x", // /dist is anchored to the root
		"dist/bundle.js":        "x",
		"secret/key.txt":        "x",
		"pkg/.gitignore":        "*.gen\n!keep.gen\n",
		"pkg/a.gen":             "x",
		"pkg/keep.gen":          "x",
		"pkg/sub/b.gen":         "x",
		"top.gen":               "x", // pkg's rules do not reach up
		"coverage/lcov.info":    "x",
		"apps/web/.turbo/x.log": "x",
		"apps/web/page.js":      "x",
	})
	res, dest, err := fetchFolder(t, src, FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		".env", ".env.local", ".env.shared", ".gitignore", "apps/web/page.js", "package.json",
		"pkg/.gitignore", "pkg/keep.gen", "src/app.log", "src/dist/keep.js", "src/index.js", "top.gen",
	}
	if got := copiedFiles(t, dest); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("copied\n %v\nwant\n %v", got, want)
	}
	// dist, secret, coverage, .turbo; .env.example, notes.local, debug.log,
	// .DS_Store, Thumbs.db, pkg/a.gen, pkg/sub/b.gen.
	if res.LeftOutDirs != 4 || res.LeftOutFiles != 7 {
		t.Fatalf("left out %d folders, %d files", res.LeftOutDirs, res.LeftOutFiles)
	}

	// Keep brings back an ignored output folder; Exclude still wins.
	res, dest, err = fetchFolder(t, src, FetchOptions{Keep: []string{"dist", "secret"}, Exclude: []string{"secret"}})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(copiedFiles(t, dest), " ")
	if !strings.Contains(got, "dist/bundle.js") || strings.Contains(got, "secret/") {
		t.Fatalf("keep/exclude: %s", got)
	}
}

// The real case: a working project folder with huge tool and cache folders
// next to a small app. Those folders must never be opened.
func TestFolderFetchSkipsBigDotFoldersUnopened(t *testing.T) {
	src := t.TempDir()
	files := map[string]string{
		".gitignore":                   "node_modules\n.gate-cache/\n.next\n",
		"package.json":                 `{"name":"mono"}`,
		"pnpm-lock.yaml":               "lockfileVersion: 9",
		"apps/web/package.json":        `{}`,
		"apps/web/app/page.tsx":        "x",
		"packages/ui/index.ts":         "x",
		"tools/gen.js":                 "x",
		"apps/web/.next/cache/a":       "x",
		"apps/web/node_modules/b/i.js": "x",
	}
	for _, big := range []string{".claude", ".tmp", ".git", ".turbo", ".gate-cache", ".vscode", "node_modules"} {
		for i := 0; i < 50; i++ {
			files[big+"/deep/nest/f"+strings.Repeat("x", i%7)+".bin"] = strings.Repeat("z", 1024)
		}
	}
	writeTree(t, src, files)

	var mu sync.Mutex
	var opened []string
	readDir = func(name string) ([]os.DirEntry, error) {
		mu.Lock()
		rel, _ := filepath.Rel(src, name)
		opened = append(opened, filepath.ToSlash(rel))
		mu.Unlock()
		return os.ReadDir(name)
	}
	t.Cleanup(func() { readDir = os.ReadDir })

	res, dest, err := fetchFolder(t, src, FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range opened {
		top, _, _ := strings.Cut(o, "/")
		if strings.HasPrefix(top, ".") && o != "." || strings.Contains(o, "node_modules") || strings.Contains(o, ".next") {
			t.Errorf("opened %s", o)
		}
	}
	want := []string{".gitignore", "apps/web/app/page.tsx", "apps/web/package.json", "package.json", "packages/ui/index.ts", "pnpm-lock.yaml", "tools/gen.js"}
	if got := copiedFiles(t, dest); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("copied %v", got)
	}
	if res.Files != 7 || res.LeftOutDirs != 9 { // 7 big folders, apps/web/.next, apps/web/node_modules
		t.Fatalf("%+v", res)
	}
}

func TestFolderFetchProgressAndLargeWarning(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"big/a.bin":    strings.Repeat("a", 3000),
		"mid/b.bin":    strings.Repeat("b", 2000),
		"small/c.bin":  strings.Repeat("c", 500),
		"tiny/d.bin":   "d",
		"package.json": "{}",
	})
	oldEvery, oldLarge := progressEvery, LargeFolderBytes
	progressEvery, LargeFolderBytes = 0, 5500
	t.Cleanup(func() { progressEvery, LargeFolderBytes = oldEvery, oldLarge })

	var reports []Progress
	res, _, err := fetchFolder(t, src, FetchOptions{Progress: func(p Progress) { reports = append(reports, p) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) == 0 || res.Bytes != 5503 {
		t.Fatalf("%d reports, %+v", len(reports), res)
	}
	warned := 0
	for i, p := range reports {
		if i > 0 && p.Bytes < reports[i-1].Bytes {
			t.Fatal("progress went backwards")
		}
		if p.Biggest != nil {
			warned++
			if len(p.Biggest) != 3 || p.Biggest[0].Name != "big" || p.Biggest[1].Name != "mid" || p.Biggest[2].Name != "small" {
				t.Fatalf("biggest %+v", p.Biggest)
			}
		}
	}
	if warned != 1 {
		t.Fatalf("large warning given %d times", warned)
	}
}

func TestFolderFetchProgressThrottled(t *testing.T) {
	src := t.TempDir()
	files := map[string]string{}
	for i := 0; i < 200; i++ {
		files["f/"+strings.Repeat("a", i%20)+string(rune('a'+i%26))+".txt"] = "x"
	}
	writeTree(t, src, files)
	n := 0
	start := time.Now()
	if _, _, err := fetchFolder(t, src, FetchOptions{Progress: func(Progress) { n++ }}); err != nil {
		t.Fatal(err)
	}
	if limit := int(time.Since(start)/time.Second) + 1; n > limit {
		t.Fatalf("%d reports in %s", n, time.Since(start))
	}
}

func TestFolderFetchCancel(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"a/big.bin": strings.Repeat("x", 4<<20), // several read chunks
		"b/next.js": "x",
	})
	oldEvery := progressEvery
	progressEvery = 0
	t.Cleanup(func() { progressEvery = oldEvery })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &Folder{}
	spec, _ := ParseFolder(src)
	rev, _ := f.Resolve(ctx, spec)
	var reports []Progress
	res, err := f.Fetch(ctx, rev, filepath.Join(t.TempDir(), "rel"), FetchOptions{Progress: func(p Progress) {
		reports = append(reports, p)
		cancel() // stop during the first (large) file
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	if res.Files != 0 || len(reports) != 1 || reports[0].Bytes >= 4<<20 {
		t.Fatalf("copy did not stop inside the file: %+v, %+v", res, reports)
	}
}

func TestFolderFetchLinksNotFollowed(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{"package.json": "{}", "app/x.js": "x"})
	made := 0
	// A junction back to the source folder would loop if followed.
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(src, "app", "loop"), src).CombinedOutput(); err == nil {
		made++
	} else {
		t.Logf("junction not made: %v %s", err, out)
	}
	if err := os.Symlink(src, filepath.Join(src, "dirlink")); err == nil {
		made++
	} else {
		t.Logf("symlink not made: %v", err)
	}
	if made == 0 {
		t.Skip("cannot create links here")
	}
	res, dest, err := fetchFolder(t, src, FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := copiedFiles(t, dest); strings.Join(got, " ") != "app/x.js package.json" {
		t.Fatalf("copied %v", got)
	}
	if len(res.Skipped) != made {
		t.Fatalf("skipped %v", res.Skipped)
	}
}
