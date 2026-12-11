package source

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLiveGitHub fetches a tiny public repository anonymously (two API
// calls of the 60 per hour GitHub allows without a token). Opt-in with
// NEXTSERVER_LIVE_TESTS=1.
func TestLiveGitHub(t *testing.T) {
	if os.Getenv("NEXTSERVER_LIVE_TESTS") != "1" {
		t.Skip("set NEXTSERVER_LIVE_TESTS=1 to fetch github.com/octocat/Hello-World")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	g := &GitHub{}
	spec, err := ParseGitHubURL("https://github.com/octocat/Hello-World", "")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	rev, err := g.Resolve(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "rel")
	res, err := g.Fetch(ctx, rev, dest, FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ref != rev.Commit.SHA || res.Files == 0 {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(filepath.Join(dest, "README")); err != nil {
		t.Fatal(err)
	}
	t.Logf("branch %s at %s (%q by %s): %d files in %s", rev.Branch, rev.Commit.SHA[:7], rev.Commit.Message, rev.Commit.Author, res.Files, time.Since(t0).Round(time.Millisecond))
}
