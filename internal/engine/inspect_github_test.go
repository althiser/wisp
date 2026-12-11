//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/source"
)

// A GitHub source is inspected without downloading it: one trees request
// and the few files detection reads.
func TestInspectGitHubWithoutDownloading(t *testing.T) {
	ctx := context.Background()
	w := newGHImportWorld(t, 1)
	w.connect()
	before := len(w.gh.Reqs())
	in, err := w.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "github", URL: "https://github.com/acme/s9"}})
	if err != nil {
		t.Fatal(err)
	}
	if in.Type == nil || *in.Type != "nextjs" || in.PackageManager == nil || *in.PackageManager != "pnpm" || len(in.Problems) != 0 ||
		in.Source.Commit == nil || in.Source.Commit.SHA != w.v2 {
		b, _ := json.MarshalIndent(in, "", " ")
		t.Fatalf("inspection:\n%s", b)
	}
	trees, blobs := 0, 0
	for _, r := range w.gh.Reqs()[before:] {
		switch {
		case r.Host == "codeload" || strings.Contains(r.Path, "/tarball/"):
			t.Fatalf("the archive was downloaded: %+v", r)
		case strings.Contains(r.Path, "/git/trees/"):
			trees++
		case strings.Contains(r.Path, "/git/blobs/"):
			blobs++
		}
	}
	// package.json, pnpm-lock.yaml and .nvmrc; page.txt, worker.js and
	// migrate.js are never read.
	if trees != 1 || blobs != 3 {
		t.Fatalf("trees %d, blobs %d", trees, blobs)
	}
	if in.RepoSize == nil || in.RepoSize.Bytes == 0 || in.RepoSize.Files == 0 || in.RepoSize.Warning != nil {
		t.Fatalf("repo size %+v", in.RepoSize)
	}

	// Over the size worth warning about: a sentence, not a problem.
	defer func(old int64) { source.LargeRepoBytes = old }(source.LargeRepoBytes)
	source.LargeRepoBytes = 10
	in, err = w.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "github", URL: "https://github.com/acme/s9"}})
	if err != nil {
		t.Fatal(err)
	}
	if in.RepoSize == nil || in.RepoSize.Warning == nil || !strings.HasPrefix(*in.RepoSize.Warning, "This repo is ") || len(in.Problems) != 0 {
		b, _ := json.MarshalIndent(in, "", " ")
		t.Fatalf("large repo inspection:\n%s", b)
	}
}

// When GitHub's file list is incomplete the repo is downloaded. On a slow
// connection the form's preview gives up within its time and says the site
// can still be added (a warning, not a blocking problem); creating the
// site and the import job wait for the download, and report progress.
func TestInspectLargeRepoOnASlowConnection(t *testing.T) {
	ctx := context.Background()
	w := newGHImportWorld(t, 1)
	w.connect()
	w.e.o.InspectTimeout = 300 * time.Millisecond
	w.gh.TruncateTrees = true
	w.gh.ArchiveDelay = time.Second

	in, err := w.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "github", URL: "https://github.com/acme/s9"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Problems) != 1 || in.Problems[0].Code != ProblemTooLargeToPreview || in.Problems[0].Blocking ||
		!strings.Contains(in.Problems[0].Message, "can still add the site") || in.Type != nil {
		b, _ := json.MarshalIndent(in, "", " ")
		t.Fatalf("preview:\n%s", b)
	}

	// A background inspection: same repo, same connection.
	var mu sync.Mutex
	var msgs []string
	got, err := w.e.inspect(ctx, SourceInput{Kind: "github", URL: "https://github.com/acme/s9"}, "", inspectOpts{pickApp: true,
		progress: func(m string) { mu.Lock(); msgs = append(msgs, m); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	if !got.ok || got.det.Type != "nextjs" {
		b, _ := json.MarshalIndent(got.view, "", " ")
		t.Fatalf("background inspection:\n%s", b)
	}
	mu.Lock()
	joined := strings.Join(msgs, "|")
	mu.Unlock()
	if !strings.HasPrefix(joined, "Checking the repo on GitHub…") || !strings.Contains(joined, "Downloading the repo to check it (0 MB)…") {
		t.Fatalf("progress %q", joined)
	}

	// The import job's "Create the site" step survives the slow download.
	p, a := w.planGitHub()
	if !a.CanDeploy {
		t.Fatalf("access %+v", a)
	}
	i, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "s9", Source: ImportFromGitHub}})
	if err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportImported)
	s := w.waitState("s9", StateRunning)
	if s.Source.Kind != "github" || s.Type != "nextjs" {
		b, _ := json.MarshalIndent(s, "", " ")
		t.Fatalf("site:\n%s", b)
	}
}

// With access to the repo, the review can still choose the build folder:
// the site is a folder site and the repo stays a suggested link on the
// plan's branch.
func TestImportFromFolderWhenGitHubAccessOK(t *testing.T) {
	ctx := context.Background()
	w := newGHImportWorld(t, 1)
	w.connect()
	p, a := w.planGitHub()
	if !a.CanDeploy {
		t.Fatalf("access %+v", a)
	}
	i, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "s9", Source: ImportFromFolder}})
	if err != nil {
		t.Fatal(err)
	}
	if i.Choices.Source != ImportFromFolder {
		t.Fatalf("choices %+v", i.Choices)
	}
	w.waitImport(i.ID, ImportImported)
	s := w.waitState("s9", StateRunning)
	if s.Source.Kind != "folder" || s.SuggestedRepo == nil || s.SuggestedRepo.Repo != "acme/s9" || s.SuggestedRepo.Branch == nil ||
		*s.SuggestedRepo.Branch != "main" || s.Config.AutoDeploy {
		b, _ := json.MarshalIndent(s, "", " ")
		t.Fatalf("site:\n%s", b)
	}
}
