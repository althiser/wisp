package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"nextserver/internal/github/githubtest"
)

// incrementalRepo is commit A of the incremental tests: plain files, a
// binary-ish asset, export-ignore rules at the top and in a subfolder, a
// name Windows can't use, an empty file and a symlink.
func incrementalRepoA() (map[string]string, map[string]string) {
	files := map[string]string{
		"package.json":         `{"name":"shop","scripts":{"build":"next build"}}`,
		"src/a.js":             "export const a = 1\n",
		"src/b.js":             "export const b = 2\n",
		"src/keep.js":          "export const keep = true\n",
		"assets/logo.png":      "\x89PNG\r\n\x1a\n" + strings.Repeat("\x00\x01\x02", 700),
		"docs/readme.md":       "# Shop\n" + strings.Repeat("docs ", 400),
		"gen/out.js":           "// generated, committed\nexport default 1\n",
		"tools/keep.txt":       "kept\n",
		"tools/big/x.bin":      strings.Repeat("x", 5000),
		"tools/big/deep/y.bin": strings.Repeat("y", 5000),
		"notes/n.txt":          "left out by notes/\n",
		"a.secret":             "left out by *.secret\n",
		"sub/.gitattributes":   "*.tmp export-ignore\n",
		"sub/x.tmp":            "left out by sub/.gitattributes\n",
		"sub/y.js":             "kept\n",
		"bad:name.txt":         "Windows can't name this\n",
		"empty.txt":            "",
		".gitattributes":       "# leave the big tools out\ntools/big/** export-ignore\n*.secret export-ignore\nnotes/ export-ignore\n*.png binary\n",
	}
	links := map[string]string{"link-to-src": "src"}
	return files, links
}

// incrementalRepoB changes A: a modified file, a deleted file, an added
// file, a rename, a file whose content another path already had, a
// changed symlink and a new export-ignored file.
func incrementalRepoB() (map[string]string, map[string]string) {
	files, _ := incrementalRepoA()
	files["src/a.js"] = "export const a = 100\n"
	delete(files, "src/b.js")
	files["src/c.js"] = "export const c = 3\n"
	files["docs/README2.md"] = files["docs/readme.md"]
	delete(files, "docs/readme.md")
	files["src/dup.json"] = files["package.json"]
	files["tools/big/new.bin"] = strings.Repeat("n", 3000)
	return files, map[string]string{"link-to-src": "src/a.js"}
}

// treeState is a folder's files (with SHA-256) and folders.
func treeState(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			out[rel+"/"] = "dir"
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		out[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameTree(t *testing.T, got, want string) {
	t.Helper()
	g, w := treeState(t, got), treeState(t, want)
	if !reflect.DeepEqual(g, w) {
		var diff []string
		for k, v := range w {
			if g[k] != v {
				diff = append(diff, "want "+k)
			}
		}
		for k, v := range g {
			if w[k] != v {
				diff = append(diff, "got "+k)
			}
		}
		sort.Strings(diff)
		t.Fatalf("trees differ:\n%s", strings.Join(diff, "\n"))
	}
}

type incFixture struct {
	gh         *githubtest.Server
	spec       Spec
	a, b       *githubtest.Commit
	relA, full string
	treeA      *TreeManifest
}

// newIncFixture pushes A and B, fetches A (the whole archive) into relA
// as the first deploy does, keeps its file list as a deploy does, and
// downloads B's archive with a separate fetcher for comparison.
func newIncFixture(t *testing.T) *incFixture {
	t.Helper()
	gh := githubtest.New()
	t.Cleanup(gh.Close)
	fa, la := incrementalRepoA()
	gh.AddRepo("octo", "shop", "main", true, 1, map[string]string{"package.json": "{}"})
	gh.AddPAT("pat", "octo")
	f := &incFixture{gh: gh}
	f.a = gh.PushWithLinks("octo", "shop", "main", "A", fa, la)
	f.spec, _ = ParseGitHubURL("https://github.com/octo/shop", "")
	ctx := context.Background()
	g := f.fetcher()
	rev, err := g.ResolveCommit(ctx, f.spec, f.a.SHA)
	if err != nil {
		t.Fatal(err)
	}
	f.relA = filepath.Join(t.TempDir(), "relA")
	var logged []string
	res, err := g.Fetch(ctx, rev, f.relA, FetchOptions{Log: func(s string) { logged = append(logged, s) }})
	if err != nil {
		t.Fatal(err)
	}
	if res.Incremental || res.FullReason != "first deploy" || res.Tree == nil || len(logged) != 1 || !strings.HasPrefix(logged[0], "Downloading the whole repo, ") {
		t.Fatalf("A: %+v, log %q", res, logged)
	}
	for _, gone := range []string{"tools/big", "notes", "a.secret", "sub/x.tmp"} {
		if _, err := os.Lstat(filepath.Join(f.relA, filepath.FromSlash(gone))); err == nil {
			t.Fatalf("A holds %s, which export-ignore leaves out", gone)
		}
	}
	// Kept and read back as a deploy does.
	mp := TreeManifestPath(f.relA)
	if err := WriteTreeManifest(mp, res.Tree); err != nil {
		t.Fatal(err)
	}
	if f.treeA, err = ReadTreeManifest(mp); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.treeA, res.Tree) || f.treeA.Files["link-to-src"].Target != "src" {
		t.Fatalf("file list did not survive saving: %+v", f.treeA)
	}
	// The build of A changed a committed file in place and wrote output.
	os.WriteFile(filepath.Join(f.relA, "gen", "out.js"), []byte("// rewritten by the build\n"), 0o644)
	os.WriteFile(filepath.Join(f.relA, "src", "keep.js"), []byte("export const keep = false\n"), 0o644) // same size? no matter
	os.MkdirAll(filepath.Join(f.relA, ".next"), 0o755)
	os.WriteFile(filepath.Join(f.relA, ".next", "BUILD_ID"), []byte("x"), 0o644)
	os.Remove(filepath.Join(f.relA, "docs", "readme.md")) // gone from the release; README2.md has its content

	fb, lb := incrementalRepoB()
	f.b = gh.PushWithLinks("octo", "shop", "main", "B", fb, lb)
	revB, err := g.ResolveCommit(ctx, f.spec, f.b.SHA)
	if err != nil {
		t.Fatal(err)
	}
	f.full = filepath.Join(t.TempDir(), "fullB")
	if _, err := f.fetcher().Fetch(ctx, revB, f.full, FetchOptions{}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *incFixture) fetcher() *GitHub {
	return &GitHub{APIBase: f.gh.API.URL, Token: func(context.Context) (string, error) { return "pat", nil }}
}

func (f *incFixture) fetchB(t *testing.T, g *GitHub, dest string) (Result, []string) {
	t.Helper()
	ctx := context.Background()
	rev, err := g.ResolveCommit(ctx, f.spec, f.b.SHA)
	if err != nil {
		t.Fatal(err)
	}
	var logged []string
	res, err := g.Fetch(ctx, rev, dest, FetchOptions{Previous: f.relA, PreviousTree: f.treeA, Log: func(s string) { logged = append(logged, s) }})
	if err != nil {
		t.Fatal(err)
	}
	return res, logged
}

func TestIncrementalFetchMatchesArchive(t *testing.T) {
	f := newIncFixture(t)
	g := f.fetcher()
	before := len(f.gh.Reqs())
	dest := filepath.Join(t.TempDir(), "relB")
	var progress []Progress
	rev, _ := g.ResolveCommit(context.Background(), f.spec, f.b.SHA)
	before = len(f.gh.Reqs())
	res, err := g.Fetch(context.Background(), rev, dest, FetchOptions{Previous: f.relA, PreviousTree: f.treeA,
		Log:      func(s string) { t.Errorf("unexpected log line %q", s) },
		Progress: func(p Progress) { progress = append(progress, p) }})
	if err != nil {
		t.Fatal(err)
	}
	sameTree(t, dest, f.full)

	// Only the changed blobs were downloaded: the new and modified files,
	// the files the last build changed or removed (from GitHub, never from
	// the build's copy), and the changed symlink's target.
	fb, lb := incrementalRepoB()
	want := map[string]bool{}
	for _, p := range []string{"src/a.js", "src/c.js", "gen/out.js", "src/keep.js", "docs/README2.md"} {
		want["/repos/octo/shop/git/blobs/"+githubtest.BlobSHA(fb[p])] = true
	}
	want["/repos/octo/shop/git/blobs/"+githubtest.BlobSHA(lb["link-to-src"])] = true
	got := map[string]bool{}
	trees := 0
	for _, r := range f.gh.Reqs()[before:] {
		switch {
		case r.Host == "codeload" || strings.Contains(r.Path, "/tarball/"):
			t.Fatalf("incremental fetch downloaded the archive: %+v", r)
		case strings.Contains(r.Path, "/git/blobs/"):
			if got[r.Path] {
				t.Errorf("blob fetched twice: %s", r.Path)
			}
			got[r.Path] = true
		case strings.Contains(r.Path, "/git/trees/"):
			trees++
		}
	}
	if !reflect.DeepEqual(got, want) || trees != 1 {
		t.Fatalf("blob requests %v, want %v (trees %d)", got, want, trees)
	}
	if !res.Incremental || res.Changed != 5 || res.Reused != res.Files-5 || res.FullReason != "" {
		t.Fatalf("result %+v", res)
	}
	if res.Ref != f.b.SHA || res.Tree == nil || res.Tree.Commit != f.b.SHA || res.Tree.Files["link-to-src"].Target != "src/a.js" {
		t.Fatalf("result tree %+v", res.Tree)
	}
	var skipped []string
	for _, s := range res.Skipped {
		skipped = append(skipped, s)
	}
	sort.Strings(skipped)
	if strings.Join(skipped, "|") != "bad:name.txt (character not allowed on Windows)|link-to-src -> src/a.js (symlink, not created)" {
		t.Fatalf("skipped %q", skipped)
	}
	if len(progress) == 0 || progress[len(progress)-1].Files != 5 || progress[len(progress)-1].Of != 5 {
		t.Fatalf("progress %+v", progress)
	}
	t.Logf("fetched %d changed files (%d bytes), reused %d of %d", res.Changed, res.ChangedBytes, res.Reused, res.Files)

	// The archive's own result matches too (files, bytes, skipped).
	full, err := f.fetcher().Fetch(context.Background(), rev, filepath.Join(t.TempDir(), "again"), FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(full.Skipped)
	if full.Files != res.Files || full.Bytes != res.Bytes || strings.Join(full.Skipped, "|") != strings.Join(skipped, "|") {
		t.Fatalf("archive %d files %d bytes %q; incremental %d %d %q", full.Files, full.Bytes, full.Skipped, res.Files, res.Bytes, skipped)
	}
}

func TestIncrementalFetchFallsBack(t *testing.T) {
	f := newIncFixture(t)
	fb, _ := incrementalRepoB()
	cases := []struct {
		name   string
		setup  func(g *GitHub)
		undo   func()
		reason string
	}{
		{"truncated tree", func(*GitHub) { f.gh.TruncateTrees = true }, func() { f.gh.TruncateTrees = false },
			"GitHub's file list of this commit is too long to read in one request"},
		{"too many changes", func(*GitHub) { IncrementalMaxFiles = 2 }, func() { IncrementalMaxFiles = 2000 }, "3 files changed"},
		{"too many bytes", func(*GitHub) { IncrementalMaxBytes = 100 }, func() { IncrementalMaxBytes = 200 << 20 }, "2.1 KB of files changed"},
		{"blob fails", func(*GitHub) { f.gh.FailBlobs = map[string]int{githubtest.BlobSHA(fb["src/c.js"]): 502} }, func() { f.gh.FailBlobs = nil },
			"a changed file could not be downloaded"},
		{"request limit", func(*GitHub) { f.gh.RateRemaining = 60 }, func() { f.gh.RateRemaining = 5000 }, "GitHub's request limit is nearly used up"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := f.fetcher()
			c.setup(g)
			defer c.undo()
			dest := filepath.Join(t.TempDir(), "relB")
			res, logged := f.fetchB(t, g, dest)
			if res.Incremental || res.FullReason != c.reason || len(logged) != 1 || !strings.Contains(logged[0], "("+c.reason+").") {
				t.Fatalf("result %+v, log %q, want reason %q", res, logged, c.reason)
			}
			sameTree(t, dest, f.full)
		})
	}
}

func TestIncrementalFetchNeedsMatchingList(t *testing.T) {
	f := newIncFixture(t)
	other := *f.treeA
	other.Repo = "octo/other"
	attrs := *f.treeA
	attrs.Attrs = "changed"
	for _, c := range []struct {
		name   string
		opt    FetchOptions
		reason string
	}{
		{"no list", FetchOptions{Previous: f.relA}, "the last deploy kept no file list"},
		{"other repo", FetchOptions{Previous: f.relA, PreviousTree: &other}, "the last deploy came from another repo"},
		{"attributes changed", FetchOptions{Previous: f.relA, PreviousTree: &attrs}, "the repo's .gitattributes changed"},
		{"folder gone", FetchOptions{Previous: filepath.Join(t.TempDir(), "gone"), PreviousTree: f.treeA}, "the last deploy's folder is gone"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := f.fetcher()
			rev, _ := g.ResolveCommit(context.Background(), f.spec, f.b.SHA)
			dest := filepath.Join(t.TempDir(), "relB")
			res, err := g.Fetch(context.Background(), rev, dest, c.opt)
			if err != nil {
				t.Fatal(err)
			}
			if res.Incremental || res.FullReason != c.reason {
				t.Fatalf("reason %q, want %q", res.FullReason, c.reason)
			}
			sameTree(t, dest, f.full)
		})
	}
}

func TestFetchChecksFreeSpace(t *testing.T) {
	f := newIncFixture(t)
	defer func(old func(string) (int64, error)) { diskFree = old }(diskFree)
	diskFree = func(string) (int64, error) { return 10 << 20, nil }
	g := f.fetcher()
	rev, _ := g.ResolveCommit(context.Background(), f.spec, f.b.SHA)
	_, err := g.Fetch(context.Background(), rev, filepath.Join(t.TempDir(), "relB"), FetchOptions{})
	e, ok := AsError(err)
	if !ok || !strings.Contains(e.Message, "it needs about 64.0 MB and the drive has 10.0 MB free.") {
		t.Fatalf("err %v", err)
	}
}

func TestRepoSizeWarning(t *testing.T) {
	const mb = 1 << 20
	tail := " The first deploy downloads all of it; later deploys download only the files that changed."
	cases := []struct {
		name    string
		files   map[string]int64
		folders []string
		warning string
	}{
		{"one nested folder holds most", map[string]int64{"assets/video/a.mp4": 1800 * mb, "assets/img/b.png": 100 * mb, "src/index.js": 50 * mb, "README.md": mb},
			[]string{"assets/video"},
			"This repo is 1.9 GB on GitHub, mostly assets/video/ (1.8 GB)." + tail + ` To leave a folder out of downloads, add "assets/video/** export-ignore" to the repo's .gitattributes.`},
		{"one top folder holds most", map[string]int64{"tools/a/x.bin": 1000 * mb, "tools/b/y.bin": 950 * mb, "src/index.js": 500 * mb},
			[]string{"tools"},
			"This repo is 2.4 GB on GitHub, mostly tools/ (1.9 GB)." + tail + ` To leave a folder out of downloads, add "tools/** export-ignore" to the repo's .gitattributes.`},
		{"spread over two folders", map[string]int64{"media/a": 900 * mb, "data/b": 700 * mb, "fixtures/c": 500 * mb, "src/d": 100 * mb},
			[]string{"media", "data"},
			"This repo is 2.1 GB on GitHub, mostly in media/ (900.0 MB) and data/ (700.0 MB)." + tail + ` To leave a folder out of downloads, add "media/** export-ignore" to the repo's .gitattributes.`},
		{"spread over three folders", map[string]int64{"a/1": 500 * mb, "b/1": 450 * mb, "c/1": 400 * mb, "d/1": 350 * mb, "e/1": 300 * mb},
			[]string{"a", "b", "c"},
			"This repo is 2.0 GB on GitHub, mostly in a/ (500.0 MB), b/ (450.0 MB) and c/ (400.0 MB)." + tail + ` To leave a folder out of downloads, add "a/** export-ignore" to the repo's .gitattributes.`},
		{"mostly loose files at the top", map[string]int64{"big1.bin": 800 * mb, "big2.bin": 700 * mb, "src/index.js": 50 * mb},
			nil,
			"This repo is 1.5 GB on GitHub." + tail + " To leave files out of downloads, mark them export-ignore in the repo's .gitattributes."},
		{"spread too thin", map[string]int64{"a/1": 300 * mb, "b/1": 300 * mb, "c/1": 300 * mb, "d/1": 300 * mb, "e/1": 300 * mb},
			nil,
			"This repo is 1.5 GB on GitHub." + tail + " To leave files out of downloads, mark them export-ignore in the repo's .gitattributes."},
		{"small", map[string]int64{"tools/x": 900 * mb, "src/y": 10 * mb}, []string{"tools"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var entries []treeEntry
			for p, n := range c.files {
				entries = append(entries, treeEntry{Path: p, Mode: "100644", Type: "blob", SHA: strings.Repeat("a", 40), Size: n})
			}
			p, err := planTree(entries, nil, ExtractLimits{})
			if err != nil {
				t.Fatal(err)
			}
			rs := p.size()
			var names []string
			for _, d := range rs.Folders {
				names = append(names, d.Name)
			}
			if rs.Warning != c.warning || !reflect.DeepEqual(names, c.folders) {
				t.Fatalf("folders %q warning\n%s\nwant %q\n%s", names, rs.Warning, c.folders, c.warning)
			}
		})
	}
}

func TestExportIgnoreAttributes(t *testing.T) {
	attrs := map[string][]byte{
		".gitattributes":     []byte("tools/** export-ignore\n*.log export-ignore\nbuild/ export-ignore\n/top-only.txt export-ignore\n\"with space.txt\" export-ignore\n!neg export-ignore\n[attr]x export-ignore\ntools/keep.txt -export-ignore\n"),
		"pkg/.gitattributes": []byte("*.txt export-ignore\nimportant.log !export-ignore\n"),
	}
	keep := []string{"src/a.js", "pkg/a.js", "sub/top-only.txt", "pkg/important.log", "neg", "tools/keep.txt", "sub/build"}
	drop := []string{"tools/a/b.bin", "x.log", "deep/y.log", "build/out.js", "top-only.txt", "with space.txt", "pkg/a.txt", "pkg/deep/b.txt"}
	var entries []treeEntry
	for _, p := range append(append([]string{}, keep...), drop...) {
		entries = append(entries, treeEntry{Path: p, Mode: "100644", Type: "blob", SHA: strings.Repeat("b", 40), Size: 1})
	}
	// Folders listed after what they hold: the order does not matter.
	entries = append(entries, treeEntry{Path: "build", Mode: "040000", Type: "tree"}, treeEntry{Path: "tools", Mode: "040000", Type: "tree"})
	p, err := planTree(entries, attrs, ExtractLimits{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range p.files {
		got[f.path] = true
	}
	for _, k := range keep {
		if !got[k] {
			t.Errorf("%s left out", k)
		}
	}
	for _, d := range drop {
		if got[d] {
			t.Errorf("%s kept", d)
		}
	}
}
