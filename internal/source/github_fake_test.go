package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"nextserver/internal/github/githubtest"
)

func TestGitHubPrivateArchiveStripsAuthOnRedirect(t *testing.T) {
	gh := githubtest.New()
	defer gh.Close()
	gh.AddPAT("github_pat_x", "octo")
	c := gh.AddRepo("octo", "shop", "main", true, 1, map[string]string{"package.json": `{"name":"shop"}`, "src/index.js": "x"})
	g := &GitHub{APIBase: gh.API.URL, Token: func(context.Context) (string, error) { return "github_pat_x", nil }}
	spec, _ := ParseGitHubURL("https://github.com/octo/shop", "")
	rev, err := g.Resolve(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if rev.Branch != "main" || rev.Commit.SHA != c.SHA || rev.Commit.Message != "Initial commit" || rev.Commit.Author != "Ana" {
		t.Fatalf("rev %+v %+v", rev, rev.Commit)
	}
	dest := filepath.Join(t.TempDir(), "rel")
	res, err := g.Fetch(context.Background(), rev, dest, FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ref != c.SHA || res.Files != 2 {
		t.Fatalf("res %+v", res)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "src", "index.js")); string(b) != "x" {
		t.Fatalf("file %q", b)
	}
	sawCodeload := false
	for _, r := range gh.Reqs() {
		switch r.Host {
		case "codeload":
			sawCodeload = true
			if r.Auth != "" {
				t.Fatal("the Authorization header reached the archive host")
			}
		case "api":
			if r.Auth != "Bearer github_pat_x" || r.UserAgent != "NextServer" {
				t.Fatalf("api request %+v", r)
			}
		}
	}
	if !sawCodeload {
		t.Fatal("the redirect was not followed")
	}
	// Without the token the private repo is not found, with a hint.
	anon := &GitHub{APIBase: gh.API.URL, NotFoundHint: func() string { return "Connect GitHub in Settings to use private repos." }}
	_, err = anon.Resolve(context.Background(), spec)
	if e, ok := AsError(err); !ok || e.Code != CodeNotFound || !strings.Contains(e.Message, "Connect GitHub") {
		t.Fatalf("anonymous: %v", err)
	}
}

func TestGitHubResolveCommitPinsTheSHA(t *testing.T) {
	gh := githubtest.New()
	defer gh.Close()
	first := gh.AddRepo("octo", "site", "main", false, 0, map[string]string{"a": "1"})
	gh.Push("octo", "site", "main", "Second", map[string]string{"a": "2"})
	g := &GitHub{APIBase: gh.API.URL}
	spec, _ := ParseGitHubURL("https://github.com/octo/site", "main")
	rev, err := (&Sources{GitHub: g}).ResolveCommit(context.Background(), spec, first.SHA)
	if err != nil || rev.Commit.SHA != first.SHA || rev.Branch != "main" || rev.Commit.Message != "Initial commit" {
		t.Fatalf("%+v %v", rev, err)
	}
	dest := filepath.Join(t.TempDir(), "rel")
	if _, err := g.Fetch(context.Background(), rev, dest, FetchOptions{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "a")); string(b) != "1" {
		t.Fatalf("fetched %q, want the pinned commit", b)
	}
}

func TestGitHubRenewsOnceAfter401(t *testing.T) {
	gh := githubtest.New()
	defer gh.Close()
	gh.AddRepo("octo", "shop", "main", true, 1, map[string]string{"a": "1"})
	gh.AddPAT("new", "octo")
	var mu sync.Mutex
	tok := "old"
	var rejected []string
	g := &GitHub{APIBase: gh.API.URL,
		Token:    func(context.Context) (string, error) { mu.Lock(); defer mu.Unlock(); return tok, nil },
		Rejected: func(t string) { mu.Lock(); defer mu.Unlock(); rejected = append(rejected, t); tok = "new" }}
	spec, _ := ParseGitHubURL("https://github.com/octo/shop", "main")
	if _, err := g.Resolve(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if len(rejected) != 1 || rejected[0] != "old" {
		t.Fatalf("rejected %v", rejected)
	}
}

func TestGitHubFakeArchiveRefusals(t *testing.T) {
	for _, tc := range []struct {
		files map[string]string
		code  string
	}{
		{map[string]string{".gitmodules": "[submodule \"x\"]", "package.json": "{}"}, CodeSubmodules},
		{map[string]string{".gitattributes": "*.psd filter=lfs diff=lfs merge=lfs -text", "package.json": "{}"}, CodeLFS},
		{map[string]string{"big.bin": "version https://git-lfs.github.com/spec/v1\noid sha256:abc\nsize 12\n"}, CodeLFS},
	} {
		gh := githubtest.New()
		gh.AddRepo("o", "r", "main", false, 0, tc.files)
		g := &GitHub{APIBase: gh.API.URL}
		spec, _ := ParseGitHubURL("https://github.com/o/r", "")
		rev, err := g.Resolve(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		_, err = g.Fetch(context.Background(), rev, filepath.Join(t.TempDir(), "rel"), FetchOptions{})
		if e, ok := AsError(err); !ok || e.Code != tc.code {
			t.Fatalf("%v: %v", tc.files, err)
		}
		gh.Close()
	}
}
