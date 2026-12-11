//go:build windows

package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nextserver/internal/github"
)

// Variables for TestLiveGitHubToken (and scripts\test-service.ps1): a
// fine-grained personal access token (Contents: read, Metadata: read), a
// private repository it can read ("owner/name") and the branch to deploy.
const (
	EnvTestGHToken  = "NEXTSERVER_TEST_GH_TOKEN"
	EnvTestGHRepo   = "NEXTSERVER_TEST_GH_REPO"
	EnvTestGHBranch = "NEXTSERVER_TEST_GH_BRANCH"
)

// TestLiveGitHubToken connects with a real token, lists repositories,
// inspects and deploys the private repository in console mode, checks it
// serves, confirms the branch probe answers 304 without spending rate
// limit, and disconnects. The token is never printed, and the service log
// must not contain it.
func TestLiveGitHubToken(t *testing.T) {
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 (and " + EnvTestGHToken + ", " + EnvTestGHRepo + ", " + EnvTestGHBranch + ") to deploy a private GitHub repo")
	}
	token, repo, branch := os.Getenv(EnvTestGHToken), os.Getenv(EnvTestGHRepo), os.Getenv(EnvTestGHBranch)
	if token == "" || repo == "" || branch == "" {
		t.Skip("skipped: set " + EnvTestGHToken + ", " + EnvTestGHRepo + " (owner/name, private) and " + EnvTestGHBranch + " to run the GitHub token test")
	}
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		t.Fatalf("%s must be owner/name", EnvTestGHRepo)
	}
	proj := projectRoot(t)
	root := filepath.Join(proj, ".cache", "live-github")
	for _, d := range []string{"data", "sites", "logs", "backups"} {
		if err := os.RemoveAll(filepath.Join(root, d)); err != nil {
			t.Fatalf("reset %s: %v", d, err)
		}
	}
	// Tools are shared with the other live test's cache.
	os.MkdirAll(filepath.Join(root, "tools"), 0o755)

	adminPort, proxyPort := freePort(t), freePort(t)
	// The test's own log output is not used: the service log is checked
	// for the token instead.
	a, err := New(Config{Root: root, AdminAddr: fmt.Sprintf("127.0.0.1:%d", adminPort), ProxyHost: "127.0.0.1", ProxyPort: proxyPort, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan Info, 1)
	a.cfg.Ready = func(i Info) { ready <- i }
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(90 * time.Second):
			t.Error("app did not stop")
		}
	}
	defer stop()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("app stopped: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("app not ready")
	}
	jar, _ := cookiejar.New(nil)
	c := &apiClient{t: t, base: fmt.Sprintf("http://127.0.0.1:%d", adminPort), c: &http.Client{Jar: jar, Timeout: 120 * time.Second}}
	var sess struct {
		CSRFToken string `json:"csrfToken"`
	}
	c.do("GET", "/api/session", nil, &sess)
	c.csrf = sess.CSRFToken
	c.do("POST", "/api/setup", map[string]string{"password": "live-test-password"}, nil)
	evCtx, evCancel := context.WithCancel(ctx)
	defer evCancel()
	evs := c.events(evCtx)

	// Connect with the token.
	var gh struct {
		State   string                 `json:"state"`
		Method  string                 `json:"method"`
		Account struct{ Login string } `json:"account"`
	}
	c.do("POST", "/api/github/token", map[string]string{"token": token}, &gh)
	if gh.State != "connected" || gh.Method != "token" {
		t.Fatalf("connect: %+v", gh)
	}
	t.Logf("connected as %s with a token", gh.Account.Login)
	var repos struct {
		Repos []struct {
			FullName string `json:"fullName"`
			Private  bool   `json:"private"`
		} `json:"repos"`
	}
	c.do("GET", "/api/github/repos", nil, &repos)
	found := false
	for _, r := range repos.Repos {
		found = found || strings.EqualFold(r.FullName, repo) && r.Private
	}
	if !found {
		t.Fatalf("%s is not among the %d repos listed, or not private", repo, len(repos.Repos))
	}
	var branches struct {
		Branches []string `json:"branches"`
	}
	c.do("GET", "/api/github/repos/"+owner+"/"+name+"/branches", nil, &branches)
	t.Logf("%d repos listed; %s has %d branches", len(repos.Repos), repo, len(branches.Branches))

	src := map[string]any{"kind": "github", "url": "https://github.com/" + repo, "branch": branch}
	var in struct {
		Type     *string `json:"type"`
		Problems []struct {
			Message  string
			Blocking bool
		} `json:"problems"`
		Source struct {
			Commit *struct{ SHA string } `json:"commit"`
		} `json:"source"`
	}
	c.do("POST", "/api/inspect", map[string]any{"source": src}, &in)
	if in.Type == nil || in.Source.Commit == nil {
		t.Fatalf("inspection: %+v", in)
	}
	t.Logf("inspected as %s at %s", *in.Type, in.Source.Commit.SHA[:7])

	// Deploy it (console mode) and request it through the proxy.
	t0 := time.Now()
	var created struct {
		Site struct {
			Config struct{ AutoDeploy bool } `json:"config"`
		} `json:"site"`
		Deploy deployJSON `json:"deploy"`
	}
	c.do("POST", "/api/sites", map[string]any{"name": "private", "source": src}, &created)
	if !created.Site.Config.AutoDeploy {
		t.Fatal("auto-deploy should be on by default")
	}
	waitDeploy(t, evs, created.Deploy.ID, 15*time.Minute)
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/", proxyPort), nil)
	req.Host = fmt.Sprintf("private.localhost:%d", proxyPort)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 500 {
		t.Fatalf("through the proxy: %d", resp.StatusCode)
	}
	t.Logf("deployed from the private repo and answered %d in %.1fs", resp.StatusCode, time.Since(t0).Seconds())

	// The branch probe: one plain request, then 304s that cost nothing.
	cl := &github.Client{}
	pctx, pcancel := context.WithTimeout(ctx, time.Minute)
	defer pcancel()
	h, err := cl.BranchHead(pctx, token, owner, name, branch, "")
	if err != nil {
		t.Fatal(err)
	}
	before := cl.Rate()
	for i := 0; i < 3; i++ {
		h2, err := cl.BranchHead(pctx, token, owner, name, branch, h.ETag)
		if err != nil || !h2.NotModified {
			t.Fatalf("conditional probe %d: %+v %v", i, h2, err)
		}
	}
	after := cl.Rate()
	if after.Remaining < before.Remaining && after.ResetAt.Equal(before.ResetAt) {
		t.Fatalf("304s spent rate limit: %d -> %d", before.Remaining, after.Remaining)
	}
	t.Logf("3 conditional probes answered 304; remaining %d -> %d", before.Remaining, after.Remaining)

	c.do("POST", "/api/github/disconnect", nil, &gh)
	if gh.State != "off" {
		t.Fatalf("disconnect: %+v", gh)
	}
	c.do("DELETE", "/api/sites/private", map[string]string{"confirm": "private"}, nil)
	stop()
	logs, _ := os.ReadFile(filepath.Join(root, "logs", "service.log"))
	if len(logs) == 0 || strings.Contains(string(logs), token) {
		t.Fatal("the service log is missing or contains the token")
	}
}
