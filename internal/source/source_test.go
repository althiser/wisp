package source

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestParseFolder(t *testing.T) {
	for _, ok := range []string{`C:\Sites\blog`, `c:/x/y`, `\\server\share\site`} {
		if s, err := ParseFolder(ok); err != nil || s.Kind != KindFolder {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", `relative\x`, `\x`, `C:x`, `\\?\C:\x`} {
		_, err := ParseFolder(bad)
		if e, ok := AsError(err); !ok || e.Code != CodeInvalid || e.Field != "source.path" {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestParseGitHubURL(t *testing.T) {
	cases := []struct{ in, branch, owner, repo, wantBranch string }{
		{"https://github.com/acme/blog", "", "acme", "blog", ""},
		{"https://github.com/acme/blog.git", "", "acme", "blog", ""},
		{"https://github.com/acme/blog/", "", "acme", "blog", ""},
		{"github.com/acme/blog/tree/feature/x", "", "acme", "blog", "feature/x"},
		{"https://www.github.com/acme/blog/tree/dev", "main", "acme", "blog", "main"},
	}
	for _, c := range cases {
		s, err := ParseGitHubURL(c.in, c.branch)
		if err != nil || s.Owner != c.owner || s.Repo != c.repo || s.Branch != c.wantBranch || s.URL() != "https://github.com/acme/blog" {
			t.Errorf("%q: %+v %v", c.in, s, err)
		}
	}
	for _, bad := range []string{"https://gitlab.com/a/b", "https://github.com/acme", "ftp://github.com/a/b", "https://github.com/a/b/issues/1", "https://github.com/-a/b"} {
		if _, err := ParseGitHubURL(bad, ""); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := ParseGitHubURL("https://github.com/a/b", "bad..name"); err == nil {
		t.Error("bad branch accepted")
	}
}

func TestFolderFetchExcludesAndFingerprint(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"package.json":               `{}`,
		"app/page.js":                "x",
		"node_modules/a/index.js":    "x",
		"packages/ui/node_modules/b": "x",
		".next/cache/x":              "x",
		"dist/out.js":                "x",
		".git/HEAD":                  "x",
		"out/index.html":             "x",
	})
	ctx := context.Background()
	f := &Folder{}
	spec, _ := ParseFolder(src)
	rev, err := f.Resolve(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	dest1 := filepath.Join(t.TempDir(), "r1")
	r1, err := f.Fetch(ctx, rev, dest1, FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// dist is copied: a static site may ship it prebuilt.
	if r1.Files != 4 || !strings.HasPrefix(r1.Ref, "f") || len(r1.Ref) != 16 {
		t.Fatalf("%+v", r1)
	}
	for _, gone := range []string{"node_modules", ".next", ".git", "packages/ui/node_modules"} {
		if _, err := os.Stat(filepath.Join(dest1, gone)); err == nil {
			t.Errorf("%s was copied", gone)
		}
	}
	// Same content, same ref; Exclude drops more.
	r2, _ := f.Fetch(ctx, rev, filepath.Join(t.TempDir(), "r2"), FetchOptions{})
	if r2.Ref != r1.Ref {
		t.Fatalf("fingerprint not stable: %s vs %s", r1.Ref, r2.Ref)
	}
	r3, _ := f.Fetch(ctx, rev, filepath.Join(t.TempDir(), "r3"), FetchOptions{Exclude: []string{"out"}})
	if r3.Files != 3 || r3.Ref == r1.Ref {
		t.Fatalf("exclude: %+v", r3)
	}
	writeTree(t, src, map[string]string{"app/page.js": "y"})
	r4, _ := f.Fetch(ctx, rev, filepath.Join(t.TempDir(), "r4"), FetchOptions{})
	if r4.Ref == r1.Ref {
		t.Fatal("changed content kept the same fingerprint")
	}
	// Existing destination is refused.
	if _, err := f.Fetch(ctx, rev, dest1, FetchOptions{}); err == nil {
		t.Fatal("existing destination accepted")
	}
}

func TestFolderResolveErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	os.WriteFile(file, []byte("x"), 0o644)
	f := &Folder{}
	if _, err := f.Resolve(ctx, Spec{Kind: KindFolder, Path: filepath.Join(dir, "missing")}); !hasCode(err, CodeNotFound) {
		t.Fatal(err)
	}
	if _, err := f.Resolve(ctx, Spec{Kind: KindFolder, Path: file}); !hasCode(err, CodeNotAFolder) {
		t.Fatal(err)
	}
}

func hasCode(err error, code string) bool {
	e, ok := AsError(err)
	return ok && e.Code == code
}

type tarEntry struct {
	name, body, link string
	typ              byte
}

func makeTarGz(t *testing.T, comment string, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if comment != "" {
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": comment}})
	}
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, ModTime: time.Unix(1700000000, 0), Typeflag: e.typ, Linkname: e.link}
		if e.typ == 0 {
			h.Typeflag = tar.TypeReg
			h.Size = int64(len(e.body))
		}
		if e.typ == tar.TypeDir {
			h.Mode = 0o755
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

const sha = "9f2c1e7aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func fakeGitHub(t *testing.T, archive []byte) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/acme/blog", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("anonymous fetch sent Authorization")
		}
		w.Write([]byte(`{"default_branch":"main","private":false}`))
	})
	mux.HandleFunc("GET /repos/acme/blog/commits/{ref...}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("ref") != "main" && r.PathValue("ref") != "feature/x" {
			w.WriteHeader(404)
			w.Write([]byte(`{"message":"No commit found"}`))
			return
		}
		w.Write([]byte(`{"sha":"` + sha + `","commit":{"message":"Fix header\n\nlong body","author":{"name":"Ana","date":"2026-11-13T17:42:00Z"},"committer":{"date":"2026-11-13T17:43:00Z"}}}`))
	})
	mux.HandleFunc("GET /repos/acme/blog/tarball/{sha}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/codeload/acme-blog-"+r.PathValue("sha")+".tar.gz", http.StatusFound)
	})
	mux.HandleFunc("GET /codeload/{file}", func(w http.ResponseWriter, r *http.Request) {
		w.Write(archive)
	})
	mux.HandleFunc("GET /repos/acme/private", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		w.Write([]byte(`{"message":"Not Found"}`))
	})
	mux.HandleFunc("GET /repos/acme/limited", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", "9999999999")
		w.WriteHeader(403)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestGitHubResolveAndFetch(t *testing.T) {
	top := "acme-blog-9f2c1e7/"
	archive := makeTarGz(t, sha, []tarEntry{
		{name: top, typ: tar.TypeDir},
		{name: top + "package.json", body: `{"scripts":{"start":"node a.js"}}`},
		{name: top + "src/", typ: tar.TypeDir},
		{name: top + "src/a.js", body: "console.log(1)"},
		{name: top + "link", typ: tar.TypeSymlink, link: "../../etc/passwd"},
		{name: top + "../evil.txt", body: "x"},
		{name: top + "aux.txt", body: "x"},
		{name: top + "a:b.txt", body: "x"},
	})
	srv := fakeGitHub(t, archive)
	g := &GitHub{APIBase: srv.URL}
	ctx := context.Background()
	spec, _ := ParseGitHubURL("https://github.com/acme/blog", "")
	rev, err := g.Resolve(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if rev.Branch != "main" || rev.Commit.SHA != sha || rev.Commit.Message != "Fix header" || rev.Commit.Author != "Ana" ||
		!rev.Commit.CommittedAt.Equal(time.Date(2026, 11, 13, 17, 43, 0, 0, time.UTC)) {
		t.Fatalf("%+v %+v", rev, rev.Commit)
	}
	dest := filepath.Join(t.TempDir(), "rel")
	res, err := g.Fetch(ctx, rev, dest, FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ref != sha || res.Files != 2 {
		t.Fatalf("%+v", res)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "src", "a.js")); err != nil || string(b) != "console.log(1)" {
		t.Fatalf("a.js %q %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "link")); err == nil {
		t.Fatal("symlink was created")
	}
	joined := strings.Join(res.Skipped, "\n")
	for _, want := range []string{"link -> ../../etc/passwd", "../evil.txt", "aux.txt", "a:b.txt"} {
		if !strings.Contains(joined, want) {
			t.Errorf("skipped list lacks %q: %v", want, res.Skipped)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dest), "evil.txt")); err == nil {
		t.Fatal("traversal wrote outside destination")
	}

	// Branch in the spec.
	spec.Branch = "feature/x"
	if rev, err := g.Resolve(ctx, spec); err != nil || rev.Branch != "feature/x" {
		t.Fatalf("branch: %+v %v", rev, err)
	}
	spec.Branch = "nope"
	if _, err := g.Resolve(ctx, spec); !hasCode(err, CodeNotFound) {
		t.Fatalf("missing branch: %v", err)
	}
	if _, err := g.Resolve(ctx, Spec{Kind: KindGitHub, Owner: "acme", Repo: "private"}); !hasCode(err, CodeNotFound) {
		t.Fatalf("private: %v", err)
	}
	_, err = g.Resolve(ctx, Spec{Kind: KindGitHub, Owner: "acme", Repo: "limited"})
	if e, ok := AsError(err); !ok || e.Code != CodeFetchFailed || !strings.Contains(e.Message, "limit") {
		t.Fatalf("rate limit: %v", err)
	}
}

func TestGitHubRefusesSubmodulesAndLFS(t *testing.T) {
	top := "acme-blog-x/"
	cases := map[string][]tarEntry{
		CodeSubmodules: {{name: top, typ: tar.TypeDir}, {name: top + ".gitmodules", body: "[submodule \"x\"]"}, {name: top + "vendor/", typ: tar.TypeDir}},
		CodeLFS:        {{name: top, typ: tar.TypeDir}, {name: top + "big.bin", body: lfsPointerPrefix + "\noid sha256:abc\nsize 10\n"}},
	}
	for code, entries := range cases {
		srv := fakeGitHub(t, makeTarGz(t, sha, entries))
		g := &GitHub{APIBase: srv.URL}
		rev := Revision{Spec: Spec{Kind: KindGitHub, Owner: "acme", Repo: "blog"}, Commit: &Commit{SHA: sha}}
		_, err := g.Fetch(context.Background(), rev, filepath.Join(t.TempDir(), "d"), FetchOptions{})
		if !hasCode(err, code) {
			t.Errorf("%s: %v", code, err)
		}
	}
	// A wrong commit in the archive is refused.
	srv := fakeGitHub(t, makeTarGz(t, "0000000000000000000000000000000000000000", []tarEntry{{name: top, typ: tar.TypeDir}}))
	g := &GitHub{APIBase: srv.URL}
	_, err := g.Fetch(context.Background(), Revision{Spec: Spec{Kind: KindGitHub, Owner: "acme", Repo: "blog"}, Commit: &Commit{SHA: sha}}, filepath.Join(t.TempDir(), "d"), FetchOptions{})
	if !hasCode(err, CodeFetchFailed) {
		t.Errorf("wrong commit: %v", err)
	}
}

func TestGitHubTokenHookAndUnreachable(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{"sha":"` + sha + `","commit":{"message":"m","author":{"name":"a"}}}`))
	}))
	defer srv.Close()
	g := &GitHub{APIBase: srv.URL, Token: func(context.Context) (string, error) { return "tok", nil }}
	if _, err := g.Resolve(context.Background(), Spec{Kind: KindGitHub, Owner: "a", Repo: "b", Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer tok" {
		t.Fatalf("Authorization %q", gotAuth)
	}
	srv.Close()
	_, err := (&GitHub{APIBase: srv.URL}).Resolve(context.Background(), Spec{Kind: KindGitHub, Owner: "a", Repo: "b", Branch: "main"})
	if e, ok := AsError(err); !ok || e.Code != CodeNotFound || !strings.Contains(e.Message, "could not be reached") {
		t.Fatalf("unreachable: %v", err)
	}
}
