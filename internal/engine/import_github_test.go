//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nextserver/internal/github"
	"nextserver/internal/github/githubtest"
	"nextserver/internal/secrets"
	"nextserver/internal/source"
	"nextserver/internal/store"
)

// Imports whose build folder is a clone of a GitHub repo, against the fake
// GitHub of Phase 3 and the real GitHub connection (github.Manager): the
// access check at review and at the job's check step, importing from the
// folder with the repo kept as a suggested link, and linking it later.

// managerGitHub is the app's adapter (internal/app importGitHub), here to
// avoid importing package app.
type managerGitHub struct{ m *github.Manager }

func (g managerGitHub) RepoAccess(ctx context.Context, repo, branch, local string) GitHubAccess {
	owner, name, _ := strings.Cut(repo, "/")
	r := g.m.RepoAccess(ctx, owner, name, branch, local)
	return GitHubAccess{State: r.State, Message: r.Message, InstallURL: r.InstallURL, CanDeploy: r.CanDeploy, BranchHead: r.BranchHead,
		Relation: r.Relation, DefaultBranch: r.DefaultBranch}
}

type ghImportWorld struct {
	*importWorld
	gh     *githubtest.Server
	m      *github.Manager
	appDir string
	// local is the commit the Docker site's clone is on; v1 and v2 are
	// the branch's commits on GitHub (v2 the head).
	local, v1, v2 string
}

// s9Repo is the fixture's code as the GitHub repo acme/s9 holds it.
func s9Repo(page string) map[string]string {
	return map[string]string{
		"package.json":   `{"packageManager":"pnpm@12.18.0","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
		".nvmrc":         "22\n",
		"page.txt":       page,
		"worker.js":      "// worker\n",
		"migrate.js":     "// migrate\n",
	}
}

// newGHImportWorld makes the S9 fixture's build folder a clone of
// acme/s9 (on main, at the branch's first commit, so the branch is one
// commit ahead) and connects nothing yet. installation is the fake repo's
// installation (0: not chosen for the app).
func newGHImportWorld(t *testing.T, installation int64) *ghImportWorld {
	t.Helper()
	gh := githubtest.New()
	t.Cleanup(gh.Close)
	gh.Installations[1] = "acme"
	v1 := gh.AddRepo("acme", "s9", "main", true, installation, s9Repo("v1"))
	v2 := gh.Push("acme", "s9", "main", "Second", s9Repo("v2"))

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "gh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, _ := secrets.NewBox(make([]byte, 32))
	m, err := github.New(github.Options{Store: st, Secrets: box, Logger: slog.New(slog.DiscardHandler),
		Client:        &github.Client{APIBase: gh.API.URL, WebBase: gh.Web.URL},
		ScaleInterval: func(d time.Duration) time.Duration { return d / 100 }})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	dk := newDK()
	_, appDir := s9Fixture(t, dk, fixtureOpts{})
	writeFiles(t, appDir, map[string]string{
		".git/HEAD":            "ref: refs/heads/main\n",
		".git/config":          "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = https://github.com/acme/s9.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n",
		".git/refs/heads/main": v1.SHA + "\n",
	})
	db := &dbFake{running: true, dbs: map[string]bool{}, restored: map[string]string{}}
	dns := &dnsFake{records: map[string]string{}}
	w := newImportWorld(t, "", dk, db, dns, func(o *Options) {
		o.Sources = &source.Sources{Folder: &source.Folder{}, GitHub: &source.GitHub{APIBase: gh.API.URL,
			Token: m.SourceToken, Rejected: m.Rejected, NotFoundHint: m.NotFoundHint}}
		o.Imports.GitHub = managerGitHub{m}
	})
	return &ghImportWorld{importWorld: w, gh: gh, m: m, appDir: appDir, local: v1.SHA, v1: v1.SHA, v2: v2.SHA}
}

func (w *ghImportWorld) connect() {
	w.t.Helper()
	w.gh.DeviceAnswers = []string{"ok"}
	if _, err := w.m.Connect(context.Background()); err != nil {
		w.t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if s := w.m.Status(); s.State == github.StateConnected && !s.ReposLoading {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("GitHub not connected: %+v", w.m.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (w *ghImportWorld) planGitHub() (DockerPlan, *GitHubAccess) {
	w.t.Helper()
	p := w.plan()
	if p.Plan.Source.Kind != "github" || p.Plan.Source.Repo != "acme/s9" || p.Plan.Source.Branch != "main" || p.Plan.Source.Commit != w.local {
		b, _ := json.MarshalIndent(p.Plan.Source, "", " ")
		w.t.Fatalf("source:\n%s", b)
	}
	if p.GitHub == nil {
		w.t.Fatal("no GitHub check in the plan")
	}
	return p, p.GitHub
}

func TestImportGitHubAccessStates(t *testing.T) {
	ctx := context.Background()

	// Not signed in: a private repo can't be read; no default source.
	w := newGHImportWorld(t, 1)
	p, a := w.planGitHub()
	if a.State != AccessNotSignedIn || a.CanDeploy || a.Message == "" || a.Repo != "acme/s9" || a.Branch != "main" ||
		a.LocalCommit != w.local || a.Relation != RelationUnknown || a.BranchHead != "" {
		t.Fatalf("not signed in: %+v", a)
	}
	_, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "s9"}})
	if e := AsError(err); e == nil || e.Code != CodeInvalidInput || e.Fields["source"] == "" {
		t.Fatalf("no source chosen: %v", err)
	}
	if _, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "s9", Source: "docker"}}); code(err) != CodeInvalidInput {
		t.Fatalf("unknown source: %v", err)
	}

	// Signed in: ok, and the clone is one commit behind the branch.
	w.connect()
	_, a = w.planGitHub()
	if a.State != AccessOK || !a.CanDeploy || a.BranchHead != w.v2 || a.Relation != RelationLocalBehind || a.Message != "" {
		t.Fatalf("ok: %+v", a)
	}
	// The repo's size comes along, from its file list; small: no warning.
	if a.RepoSize == nil || a.RepoSize.Bytes == 0 || a.RepoSize.Files == 0 || a.RepoSize.Warning != nil {
		t.Fatalf("repo size: %+v", a.RepoSize)
	}
	defer func(old int64) { source.LargeRepoBytes = old }(source.LargeRepoBytes)
	source.LargeRepoBytes = 10
	if a, err := w.e.CheckImportGitHub(ctx, "acme/s9", "main", w.v2); err != nil || a.RepoSize == nil || a.RepoSize.Warning == nil ||
		!strings.HasPrefix(*a.RepoSize.Warning, "This repo is ") || !strings.Contains(*a.RepoSize.Warning, "later deploys download only the files that changed") {
		t.Fatalf("large repo: %+v %v", a.RepoSize, err)
	}
	source.LargeRepoBytes = 1 << 30
	// The same commit; a commit GitHub doesn't have (never pushed).
	if a, err := w.e.CheckImportGitHub(ctx, "acme/s9", "main", w.v2); err != nil || a.Relation != RelationSame {
		t.Fatalf("same: %+v %v", a, err)
	}
	if a, err := w.e.CheckImportGitHub(ctx, "https://github.com/acme/s9", "main", strings.Repeat("cd", 20)); err != nil || a.Relation != RelationLocalAhead {
		t.Fatalf("unpushed: %+v %v", a, err)
	}
	if _, err := w.e.CheckImportGitHub(ctx, "not a repo", "-x", "abc"); code(err) != CodeInvalidInput {
		t.Fatalf("bad check: %v", err)
	}
	// A branch that is gone.
	if a, _ := w.e.CheckImportGitHub(ctx, "acme/s9", "gone", ""); a.State != AccessBranchMissing || a.CanDeploy || a.DefaultBranch != "main" ||
		a.Message != "The branch gone no longer exists on GitHub." {
		t.Fatalf("branch gone: %+v", a)
	}
	// A repo in an account whose installation has every repo: gone.
	w.gh.Installations[2] = "zeta"
	w.gh.AllRepos[2] = true
	if _, err := w.m.RefreshRepos(ctx); err != nil {
		t.Fatal(err)
	}
	if a, _ := w.e.CheckImportGitHub(ctx, "zeta/old", "main", ""); a.State != AccessNotFound || a.CanDeploy || a.Message == "" {
		t.Fatalf("repo gone: %+v", a)
	}
	// GitHub's request limit: error, with its sentence.
	w.gh.RateRemaining = 0
	if a, _ := w.e.CheckImportGitHub(ctx, "acme/s9", "main", ""); a.State != AccessError || a.CanDeploy || a.Message == "" {
		t.Fatalf("rate limited: %+v", a)
	}

	// A private repo the app wasn't given: no_access with where to choose.
	w2 := newGHImportWorld(t, 0)
	w2.connect()
	_, a = w2.planGitHub()
	if a.State != AccessNoAccess || a.CanDeploy || a.InstallURL == "" || a.Message == "" {
		t.Fatalf("no access: %+v", a)
	}
}

// The review saw the repo, but GitHub was disconnected before the job ran:
// the job stops at check with GitHub's sentence and makes nothing; after
// connecting again, Try again imports from GitHub (the branch head).
func TestImportStopsAtCheckWhenGitHubAccessLost(t *testing.T) {
	ctx := context.Background()
	w := newGHImportWorld(t, 1)
	w.connect()
	p, a := w.planGitHub()
	if !a.CanDeploy {
		t.Fatalf("access %+v", a)
	}
	if _, err := w.m.Disconnect(ctx); err != nil {
		t.Fatal(err)
	}
	i, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "s9", Source: ImportFromGitHub}})
	if err != nil {
		t.Fatal(err)
	}
	if i.Choices.Source != ImportFromGitHub {
		t.Fatalf("choices %+v", i.Choices)
	}
	i = w.waitImport(i.ID, ImportFailed)
	if i.Error == nil || i.Error.Code != ImportErrGitHub || i.Error.Step != "check" || !strings.Contains(i.Error.Message, "signed in") ||
		!strings.Contains(i.Error.Message, "from the folder") {
		t.Fatalf("error %+v", i.Error)
	}
	if st := stepStatus(i); st["check"] != "failed" || st["site"] != "pending" {
		t.Fatalf("steps %+v", i.Steps)
	}
	if _, err := w.e.GetSite(ctx, "s9"); code(err) != CodeNotFound {
		t.Fatalf("a site was made: %v", err)
	}
	if len(i.Actions) != 2 || i.Actions[0] != ActionRetry {
		t.Fatalf("actions %v", i.Actions)
	}

	w.connect()
	if _, err := w.e.RetryImport(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	w.waitImport(i.ID, ImportImported)
	s := w.waitState("s9", StateRunning)
	if s.Source.Kind != "github" || s.Source.URL != "https://github.com/acme/s9" || s.Source.Branch != "main" || !s.Config.AutoDeploy ||
		s.SuggestedRepo != nil || s.Release == nil || s.Release.Commit == nil || s.Release.Commit.SHA != w.v2 {
		b, _ := json.MarshalIndent(s, "", " ")
		t.Fatalf("site:\n%s", b)
	}
}

// Not signed in: import from the folder for now. The site is a folder site
// with the repo as a suggested link; linking it later (changing the
// source) deploys from GitHub and turns on automatic deploys.
func TestImportFromFolderThenLinkGitHub(t *testing.T) {
	ctx := context.Background()
	w := newGHImportWorld(t, 1)
	p, a := w.planGitHub()
	if a.CanDeploy {
		t.Fatalf("access %+v", a)
	}
	i, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "s9", Source: ImportFromFolder}})
	if err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportImported)
	if i.Choices.Source != ImportFromFolder {
		t.Fatalf("choices %+v", i.Choices)
	}
	s := w.waitState("s9", StateRunning)
	if s.Source.Kind != "folder" || s.Source.Path != w.appDir || s.Config.AutoDeploy || s.SuggestedRepo == nil ||
		s.SuggestedRepo.Repo != "acme/s9" || s.SuggestedRepo.Branch == nil || *s.SuggestedRepo.Branch != "main" {
		b, _ := json.MarshalIndent(s, "", " ")
		t.Fatalf("site:\n%s", b)
	}
	if code, body := w.get("s9.localhost", "/"); code != 200 || !strings.HasPrefix(body, "imported|") {
		t.Fatalf("serving %d %q", code, body)
	}

	// Link it: the source becomes the repo; the next deploy fetches the
	// branch head from GitHub; automatic deploys turn on.
	w.connect()
	s, err = w.e.UpdateSite(ctx, "s9", UpdateSiteRequest{Source: &SourceInput{Kind: "github", URL: "https://github.com/" + s.SuggestedRepo.Repo, Branch: *s.SuggestedRepo.Branch}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Source.Kind != "github" || !s.Config.AutoDeploy || s.SuggestedRepo != nil || s.Pending == nil {
		b, _ := json.MarshalIndent(s, "", " ")
		t.Fatalf("linked:\n%s", b)
	}
	_, d, err := w.e.DeploySite(ctx, "s9")
	if err != nil {
		t.Fatal(err)
	}
	if d = w.waitDeploy("s9", d.ID); d.Status != "succeeded" || d.Source.Commit == nil || d.Source.Commit.SHA != w.v2 {
		b, _ := json.MarshalIndent(d, "", " ")
		t.Fatalf("deploy:\n%s", b)
	}
	if code, body := w.get("s9.localhost", "/"); code != 200 || !strings.HasPrefix(body, "v2|") {
		t.Fatalf("serving %d %q", code, body)
	}
}

// onDeletedBranch puts the Docker site's clone on a branch that was deleted
// from GitHub (the repo itself is still there, default branch main).
func (w *ghImportWorld) onDeletedBranch() {
	w.t.Helper()
	writeFiles(w.t, w.appDir, map[string]string{
		".git/HEAD": "ref: refs/heads/codex/complete-edition-art\n",
		".git/refs/heads/codex/complete-edition-art": w.v1 + "\n",
	})
}

// The clone's branch no longer exists on GitHub: the check says so as
// branch_missing with the repo's default branch; the import needs another
// branch (the request's branch wins over the plan's) or the folder.
func TestImportBranchMissingOnGitHub(t *testing.T) {
	ctx := context.Background()
	w := newGHImportWorld(t, 1)
	w.onDeletedBranch()
	w.connect()
	p := w.plan()
	a := p.GitHub
	if p.Plan.Source.Branch != "codex/complete-edition-art" || a == nil || a.State != AccessBranchMissing || a.CanDeploy ||
		a.DefaultBranch != "main" || a.Message != "The branch codex/complete-edition-art no longer exists on GitHub." || a.BranchHead != "" {
		t.Fatalf("source %+v access %+v", p.Plan.Source, a)
	}
	// No source and no branch chosen, or GitHub without a branch: the
	// branch is asked for.
	for _, src := range []string{"", ImportFromGitHub} {
		_, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "s9", Source: src}})
		if e := AsError(err); e == nil || e.Code != CodeInvalidInput || !strings.Contains(e.Fields["branch"], "no longer exists") {
			t.Fatalf("source %q: %v", src, err)
		}
	}
	// The branch chosen on the review overrides the plan's.
	i, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint,
		Choices: ImportChoices{Name: "s9", Source: ImportFromGitHub, Branch: "main"}})
	if err != nil {
		t.Fatal(err)
	}
	if i.Choices.Branch != "main" {
		t.Fatalf("choices %+v", i.Choices)
	}
	w.waitImport(i.ID, ImportImported)
	s := w.waitState("s9", StateRunning)
	if s.Source.Kind != "github" || s.Source.Branch != "main" || s.Release == nil || s.Release.Commit == nil || s.Release.Commit.SHA != w.v2 {
		b, _ := json.MarshalIndent(s, "", " ")
		t.Fatalf("site:\n%s", b)
	}
}

// From the folder, the suggested link uses the chosen branch, else the
// repo's default branch, never the branch known to be missing.
func TestImportFromFolderWhenBranchMissing(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ name, branch, want string }{
		{"default branch", "", "main"},
		{"chosen branch", "release", "release"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newGHImportWorld(t, 1)
			w.onDeletedBranch()
			w.connect()
			p := w.plan()
			i, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint,
				Choices: ImportChoices{Name: "s9", Source: ImportFromFolder, Branch: c.branch}})
			if err != nil {
				t.Fatal(err)
			}
			w.waitImport(i.ID, ImportImported)
			s := w.waitState("s9", StateRunning)
			if s.Source.Kind != "folder" || s.SuggestedRepo == nil || s.SuggestedRepo.Repo != "acme/s9" || s.SuggestedRepo.Branch == nil ||
				*s.SuggestedRepo.Branch != c.want {
				b, _ := json.MarshalIndent(s, "", " ")
				t.Fatalf("site:\n%s", b)
			}
		})
	}
}
