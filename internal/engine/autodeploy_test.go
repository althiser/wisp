//go:build windows

package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/github"
	"nextserver/internal/github/githubtest"
	"nextserver/internal/source"
)

// testWatcher polls the fake GitHub with a personal access token.
type testWatcher struct {
	c   *github.Client
	tok string

	mu     sync.Mutex
	ok     bool
	reason string
	probes int
}

func (w *testWatcher) WatchState() (bool, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ok, w.reason
}

func (w *testWatcher) set(ok bool, reason string) {
	w.mu.Lock()
	w.ok, w.reason = ok, reason
	w.mu.Unlock()
}

func (w *testWatcher) BranchHead(ctx context.Context, owner, repo, branch, etag string) (BranchHead, error) {
	w.mu.Lock()
	if !w.ok {
		// Like the real connection: a check already under way when GitHub
		// is disconnected finds no token.
		w.mu.Unlock()
		return BranchHead{}, errors.New("github: not connected")
	}
	w.probes++
	w.mu.Unlock()
	h, err := w.c.BranchHead(ctx, w.tok, owner, repo, branch, etag)
	return BranchHead{SHA: h.SHA, ETag: h.ETag, NotModified: h.NotModified}, err
}

func (w *testWatcher) WatchTags(ctx context.Context, owner, repo, pattern, etag string) (TagList, error) {
	w.mu.Lock()
	if !w.ok {
		w.mu.Unlock()
		return TagList{}, errors.New("github: not connected")
	}
	w.probes++
	w.mu.Unlock()
	l, err := github.ListTags(ctx, w.c, w.tok, owner, repo, pattern, etag)
	return testTags(l), err
}

func (w *testWatcher) ListTags(ctx context.Context, owner, repo, pattern string) (TagList, error) {
	l, err := github.ListTags(ctx, w.c, w.tok, owner, repo, pattern, "")
	return testTags(l), err
}

func testTags(l github.TagList) TagList {
	out := TagList{ETag: l.ETag, NotModified: l.NotModified}
	for _, t := range l.Tags {
		out.Tags = append(out.Tags, Tag{Name: t.Name, SHA: t.SHA, CommittedAt: T(t.CommittedAt)})
	}
	return out
}

type ghEnv struct {
	*env
	gh *githubtest.Server
	w  *testWatcher
}

func siteFiles(page string, broken bool) map[string]string {
	f := map[string]string{
		"package.json":   `{"packageManager":"pnpm@12.18.0","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
		".nvmrc":         "22\n",
		"page.txt":       page,
	}
	if broken {
		f["broken.txt"] = "yes"
	}
	return f
}

func newGHEnv(t *testing.T) *ghEnv {
	t.Helper()
	gh := githubtest.New()
	t.Cleanup(gh.Close)
	gh.AddPAT("github_pat_test", "acme")
	gh.AddRepo("acme", "shop", "main", true, 1, siteFiles("v1", false))
	w := &testWatcher{c: &github.Client{APIBase: gh.API.URL, WebBase: gh.Web.URL}, tok: "github_pat_test", ok: true}
	en := newEnvWith(t, "", func(o *Options) {
		o.Sources = &source.Sources{Folder: &source.Folder{}, GitHub: &source.GitHub{APIBase: gh.API.URL,
			Token: func(context.Context) (string, error) { return "github_pat_test", nil }}}
		o.GitHub = w
		o.PollInterval = 40 * time.Millisecond
	})
	return &ghEnv{env: en, gh: gh, w: w}
}

func (g *ghEnv) createShop() Site {
	g.t.Helper()
	s, d, err := g.e.CreateSite(context.Background(), CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "github", URL: "https://github.com/acme/shop"}})
	if err != nil {
		g.t.Fatal(err)
	}
	if !s.Config.AutoDeploy || s.Source.Branch != "main" {
		g.t.Fatalf("auto-deploy should be on by default for GitHub: %+v", s.Config)
	}
	if d := g.waitDeploy("shop", d.ID); d.Status != "succeeded" {
		g.t.Fatalf("first deploy: %+v", d)
	}
	return g.waitState("shop", StateRunning)
}

// waitFor polls cond for up to 15 s.
func (g *ghEnv) waitFor(what string, cond func(Site) bool) Site {
	g.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		s, err := g.e.GetSite(context.Background(), "shop")
		if err != nil {
			g.t.Fatal(err)
		}
		if cond(s) {
			return s
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("timed out waiting for %s: %+v", what, s)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (g *ghEnv) deploys() []Deploy {
	ds, _, err := g.e.ListDeploys(context.Background(), "shop", 100, 0)
	if err != nil {
		g.t.Fatal(err)
	}
	return ds
}

func (g *ghEnv) serving(want string) {
	g.t.Helper()
	if code, body := g.get("shop.localhost", "/"); code != 200 || !strings.HasPrefix(body, want+"|") {
		g.t.Fatalf("serving %d %q, want %s", code, body, want)
	}
}

// The Phase 3 "done when": a push serves the new version with no manual
// step; a broken build leaves the previous version running and raises an
// alert; the next good push clears it.
func TestAutoDeployPushBrokenBuildAndRecovery(t *testing.T) {
	g := newGHEnv(t)
	s := g.createShop()
	if s.AutoDeploy == nil || s.AutoDeploy.State != AutoDeployOn {
		t.Fatalf("auto-deploy view %+v", s.AutoDeploy)
	}
	g.serving("v1")

	// A push deploys by itself.
	c2 := g.gh.Push("acme", "shop", "main", "Second version", siteFiles("v2", false))
	s = g.waitFor("v2 to serve", func(s Site) bool {
		return s.Release != nil && s.Release.Commit != nil && s.Release.Commit.SHA == c2.SHA && s.ActiveDeploy == nil
	})
	g.serving("v2")
	ds := g.deploys()
	if ds[0].Trigger != "push" || ds[0].Source.Commit == nil || ds[0].Source.Commit.Message != "Second version" || ds[0].Source.Commit.Author != "Ana" {
		t.Fatalf("push deploy %+v %+v", ds[0], ds[0].Source.Commit)
	}

	// An unchanged branch costs nothing and starts nothing.
	n, rate := len(g.deploys()), g.gh.RateRemaining
	time.Sleep(300 * time.Millisecond)
	if len(g.deploys()) != n {
		t.Fatal("a deploy started without a new commit")
	}
	if g.gh.RateRemaining != rate {
		t.Fatalf("polling an unchanged branch cost %d requests", rate-g.gh.RateRemaining)
	}

	// A broken push fails; the previous version keeps serving; alert raised.
	c3 := g.gh.Push("acme", "shop", "main", "Broken change", siteFiles("v3", true))
	s = g.waitFor("the alert", func(s Site) bool { return s.Alert != nil && s.ActiveDeploy == nil })
	if s.Alert.Code != AlertAutoDeployFailed || s.Alert.Step == nil || *s.Alert.Step != "build" || s.Alert.Commit == nil || s.Alert.Commit.SHA != c3.SHA {
		t.Fatalf("alert %+v", s.Alert)
	}
	if !strings.Contains(s.Alert.Message, "previous version is still running") {
		t.Fatalf("alert message %q", s.Alert.Message)
	}
	if s.Release.Commit.SHA != c2.SHA {
		t.Fatal("the release changed after a failed build")
	}
	g.serving("v2")

	// The failed commit is not retried while the branch stays there.
	n = len(g.deploys())
	time.Sleep(400 * time.Millisecond)
	if len(g.deploys()) != n {
		t.Fatal("a failed commit was retried")
	}

	// The next good push deploys and clears the alert.
	c4 := g.gh.Push("acme", "shop", "main", "Fixed", siteFiles("v4", false))
	s = g.waitFor("v4", func(s Site) bool { return s.Release.Commit.SHA == c4.SHA && s.ActiveDeploy == nil })
	if s.Alert != nil {
		t.Fatalf("alert not cleared: %+v", s.Alert)
	}
	g.serving("v4")

	// "Deploy latest" with nothing new and "Redeploy" both work and do not
	// make the poller deploy again.
	if _, d, err := g.e.RedeploySite(context.Background(), "shop"); err != nil {
		t.Fatal(err)
	} else if d := g.waitDeploy("shop", d.ID); d.Status != "succeeded" || d.Source.Commit.SHA != c4.SHA {
		t.Fatalf("redeploy %+v", d)
	}
	n = len(g.deploys())
	time.Sleep(300 * time.Millisecond)
	if len(g.deploys()) != n {
		t.Fatal("the poller deployed after a redeploy")
	}
}

func TestAutoDeployCoalescesCommitsDuringADeploy(t *testing.T) {
	g := newGHEnv(t)
	g.createShop()
	gate := make(chan struct{})
	buildGate.Store(&gate)
	defer buildGate.Store(nil)

	cA := g.gh.Push("acme", "shop", "main", "A", siteFiles("A", false))
	g.waitFor("A to build", func(s Site) bool {
		return s.ActiveDeploy != nil && s.ActiveDeploy.Step != nil && *s.ActiveDeploy.Step == "build"
	})
	g.gh.Push("acme", "shop", "main", "B", siteFiles("B", false))
	g.gh.Push("acme", "shop", "main", "C", siteFiles("C", false))
	cD := g.gh.Push("acme", "shop", "main", "D", siteFiles("D", false))
	time.Sleep(300 * time.Millisecond)
	if ds := g.deploys(); len(ds) != 2 || ds[0].Source.Commit.SHA != cA.SHA {
		t.Fatalf("while A builds: %d deploys", len(ds))
	}
	buildGate.Store(nil)
	close(gate)
	g.waitFor("D", func(s Site) bool { return s.Release.Commit.SHA == cD.SHA && s.ActiveDeploy == nil })
	time.Sleep(200 * time.Millisecond)
	var got []string
	for _, d := range g.deploys() {
		got = append(got, d.Source.Commit.Message)
	}
	if strings.Join(got, ",") != "D,A,Initial commit" {
		t.Fatalf("deploys newest first: %v, want D,A,Initial commit", got)
	}
	g.serving("D")
}

func TestAutoDeployPausesAndResumes(t *testing.T) {
	g := newGHEnv(t)
	g.createShop()
	g.w.set(false, "GitHub is not connected; automatic deploys are paused.")
	g.e.GitHubChanged()
	s := g.waitFor("paused", func(s Site) bool { return s.AutoDeploy != nil && s.AutoDeploy.State == AutoDeployPaused })
	if s.AutoDeploy.Message == nil || !strings.Contains(*s.AutoDeploy.Message, "not connected") {
		t.Fatalf("paused view %+v", s.AutoDeploy)
	}
	g.w.mu.Lock()
	probes := g.w.probes
	g.w.mu.Unlock()
	c := g.gh.Push("acme", "shop", "main", "While paused", siteFiles("p", false))
	time.Sleep(300 * time.Millisecond)
	g.w.mu.Lock()
	if g.w.probes != probes {
		t.Fatal("polled while paused")
	}
	g.w.mu.Unlock()
	if len(g.deploys()) != 1 {
		t.Fatal("deployed while paused")
	}
	// The current release keeps serving.
	g.serving("v1")

	// Resumes: the commit pushed meanwhile deploys.
	g.w.set(true, "")
	g.e.GitHubChanged()
	g.waitFor("resume", func(s Site) bool { return s.Release.Commit.SHA == c.SHA && s.ActiveDeploy == nil })

	// Turned off for the site: no deploys, state off.
	off := false
	s, err := g.e.UpdateSite(context.Background(), "shop", UpdateSiteRequest{Config: ConfigInput{AutoDeploy: &off}})
	if err != nil || s.Config.AutoDeploy || s.AutoDeploy.State != AutoDeployOff {
		t.Fatalf("off: %+v %v", s.AutoDeploy, err)
	}
	g.gh.Push("acme", "shop", "main", "Ignored", siteFiles("x", false))
	time.Sleep(300 * time.Millisecond)
	if len(g.deploys()) != 2 {
		t.Fatal("deployed with auto-deploy off")
	}
	// Folder sites can turn auto-deploy on explicitly.
	on := true
	src := nextApp(t, "f")
	ls, _, err := g.e.CreateSite(context.Background(), CreateSiteRequest{Name: "local", Source: SourceInput{Kind: "folder", Path: src},
		Config: ConfigInput{AutoDeploy: &on}})
	if err != nil || !ls.Config.AutoDeploy || ls.AutoDeploy == nil || ls.AutoDeploy.State != AutoDeployOn {
		t.Fatalf("folder auto-deploy: %+v %v", ls.AutoDeploy, err)
	}
}

func TestAutoDeployBacksOffOnErrors(t *testing.T) {
	g := newGHEnv(t)
	g.createShop()
	g.gh.RemovePAT("github_pat_test") // every probe now fails with 401
	s := g.waitFor("an error", func(s Site) bool { return s.AutoDeploy != nil && s.AutoDeploy.Message != nil })
	if !strings.Contains(*s.AutoDeploy.Message, "tries again at") {
		t.Fatalf("message %q", *s.AutoDeploy.Message)
	}
	g.w.mu.Lock()
	before := g.w.probes
	g.w.mu.Unlock()
	time.Sleep(500 * time.Millisecond) // about 12 intervals
	g.w.mu.Lock()
	after := g.w.probes
	g.w.mu.Unlock()
	if after-before > 3 {
		t.Fatalf("%d probes in 500 ms after a failure: no backoff", after-before)
	}
}

// A GitHub site's second deploy downloads only the changed file; the
// first downloads the whole repo and says why.
func TestGitHubDeployFetchesOnlyChangedFiles(t *testing.T) {
	g := newGHEnv(t)
	g.createShop()
	logOf := func(id string) string {
		lg, err := g.e.DeployLog(context.Background(), "shop", id)
		if err != nil {
			t.Fatal(err)
		}
		if lg.Live != nil {
			lg.Live.Close()
		}
		var text []string
		for _, l := range lg.Lines {
			text = append(text, l.Text)
		}
		return strings.Join(text, "\n")
	}
	first := g.deploys()[0]
	if l := logOf(first.ID); !strings.Contains(l, "Downloading the whole repo, ") || !strings.Contains(l, " (first deploy).") {
		t.Fatalf("first deploy log:\n%s", l)
	}
	blobs := g.gh.Count("GET", "/repos/acme/shop/git/blobs/")
	c2 := g.gh.Push("acme", "shop", "main", "Second version", siteFiles("v2", false))
	g.waitFor("v2 to serve", func(s Site) bool {
		return s.Release != nil && s.Release.Commit != nil && s.Release.Commit.SHA == c2.SHA && s.ActiveDeploy == nil
	})
	g.serving("v2")
	if n := g.gh.Count("GET", "/repos/acme/shop/git/blobs/") - blobs; n != 1 {
		t.Fatalf("the second deploy fetched %d blobs, want 1 (page.txt)", n)
	}
	if l := logOf(g.deploys()[0].ID); !strings.Contains(l, "Fetched 1 changed file (2 bytes); reused 3 unchanged files from the last deploy.") || strings.Contains(l, "Downloading the whole repo") {
		t.Fatalf("second deploy log:\n%s", l)
	}
	for _, r := range g.gh.Reqs() {
		if r.Host == "codeload" && strings.Contains(r.Path, c2.SHA) {
			t.Fatal("the second deploy downloaded the archive")
		}
	}
}
