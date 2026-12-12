package apitest

import (
	"context"
	"strings"
	"time"

	"nextserver/internal/api"
)

// fgh is the fake GitHub connection. A device sign-in shows a code and is
// approved by ApproveGitHubSignIn (or, with Options.GitHubApproveAfter, by
// itself after that long); a token "github_pat_good…" connects at once.
type fgh struct {
	g     api.GitHub
	repos []api.GitHubRepo
	gen   int
}

const fakeInstallURL = "https://github.com/apps/windows-easy-next-server/installations/new"

func (f *Fake) ghLocked() *fgh {
	if f.gh == nil {
		f.gh = &fgh{g: api.GitHub{State: "off", InstallURL: fakeInstallURL, Installations: []api.GitHubInstallation{}}}
	}
	return f.gh
}

func (f *Fake) ghViewLocked() api.GitHub {
	g := f.ghLocked().g
	g.Installations = append([]api.GitHubInstallation{}, g.Installations...)
	return g
}

func (f *Fake) emitGitHubLocked() { f.emitLocked(api.EventGitHub, f.ghViewLocked()) }

func fakeRepos() []api.GitHubRepo {
	now := time.Now()
	mk := func(owner, name, branch string, private bool, ago time.Duration) api.GitHubRepo {
		return api.GitHubRepo{Owner: owner, Name: name, FullName: owner + "/" + name, URL: "https://github.com/" + owner + "/" + name,
			Private: private, DefaultBranch: branch, PushedAt: api.T(now.Add(-ago))}
	}
	return []api.GitHubRepo{
		mk("acme", "api", "main", true, 5*24*time.Hour),
		mk("acme", "docs", "main", false, time.Hour),
		mk("acme", "shop", "main", true, 24*time.Hour),
		mk("octo", "portfolio", "master", false, 30*24*time.Hour),
	}
}

func (f *Fake) ghConnectLocked(method string, login string) {
	gh := f.ghLocked()
	now := time.Now()
	m := method
	n := 4
	rem, lim := 4987, 5000
	gh.g = api.GitHub{State: "connected", Method: &m, Account: &api.GitHubAccount{Login: login, Name: ptr("Ana Lima")},
		ConnectedAt: api.T(now), InstallURL: fakeInstallURL, ReposCheckedAt: api.T(now), RepoCount: &n,
		RateLimit: api.GitHubRateLimit{Remaining: &rem, Limit: &lim}, Installations: []api.GitHubInstallation{}}
	if method == "app" {
		gh.g.Installations = []api.GitHubInstallation{
			{ID: 182003660, Account: login, AccountType: "User", Selection: "selected", ManageURL: "https://github.com/settings/installations/182003660"},
			{ID: 182003661, Account: "acme", AccountType: "Organization", Selection: "all", ManageURL: "https://github.com/organizations/acme/settings/installations/182003661"},
		}
	}
	gh.repos = fakeRepos()
}

// ApproveGitHubSignIn completes a fake device sign-in (tests, dev UI).
func (f *Fake) ApproveGitHubSignIn() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ghLocked().g.State != "signing_in" {
		return
	}
	f.ghConnectLocked("app", "ana")
	f.emitGitHubLocked()
	f.githubChangedLocked()
}

// SetGitHub replaces the fake connection (dev UI scenarios); repos nil
// keeps the list.
func (f *Fake) SetGitHub(g api.GitHub, repos []api.GitHubRepo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gh := f.ghLocked()
	if g.InstallURL == "" {
		g.InstallURL = fakeInstallURL
	}
	gh.g = g
	if repos != nil {
		gh.repos = repos
	}
	f.emitGitHubLocked()
	f.githubChangedLocked()
}

// githubChangedLocked refreshes every GitHub site's auto-deploy view.
func (f *Fake) githubChangedLocked() {
	for _, s := range f.sites {
		if s.site.Source.Kind != api.KindGitHub {
			continue
		}
		f.syncAutoLocked(s)
		f.emitSiteLocked(s)
	}
}

// syncAutoLocked sets a site's auto-deploy view from its config and the
// connection.
func (f *Fake) syncAutoLocked(s *fsite) {
	syncAutoDeploy(&s.site)
	if s.site.Source.Kind == api.KindGitHub && s.site.AutoDeploy != nil && s.site.AutoDeploy.State == "on" && f.ghLocked().g.State != "connected" {
		msg := "GitHub is not connected; automatic deploys are paused."
		if f.ghLocked().g.State == "needs_signin" {
			msg = "GitHub needs you to sign in again; automatic deploys are paused."
		}
		s.site.AutoDeploy = &api.AutoDeploy{State: "paused", Message: &msg}
	}
}

// GitHub implements api.Backend.
func (f *Fake) GitHub(context.Context) (api.GitHub, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ghViewLocked(), nil
}

// ConnectGitHub implements api.Backend.
func (f *Fake) ConnectGitHub(context.Context) (api.GitHub, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gh := f.ghLocked()
	if gh.g.State == "connected" {
		return api.GitHub{}, api.ErrInvalidState("GitHub is already connected; disconnect it first.")
	}
	now := time.Now()
	gh.gen++
	code := []string{"WDJB-MJHT", "K4PQ-7ZRX", "M2TB-9WCE"}[gh.gen%3]
	gh.g.State = "signing_in"
	gh.g.Error = nil
	gh.g.SignIn = &api.GitHubSignIn{UserCode: code, VerificationURI: "https://github.com/login/device", StartedAt: api.T(now),
		ExpiresAt: api.T(now.Add(15 * time.Minute)), IntervalMs: 5000}
	f.emitGitHubLocked()
	if d := f.opts.GitHubApproveAfter; d > 0 {
		gen := gh.gen
		time.AfterFunc(d, func() {
			f.mu.Lock()
			still := f.gh != nil && f.gh.gen == gen && f.gh.g.State == "signing_in"
			f.mu.Unlock()
			if still {
				f.ApproveGitHubSignIn()
			}
		})
	}
	return f.ghViewLocked(), nil
}

// CancelGitHubSignIn implements api.Backend.
func (f *Fake) CancelGitHubSignIn(context.Context) (api.GitHub, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gh := f.ghLocked()
	if gh.g.State == "signing_in" {
		gh.gen++
		gh.g.State, gh.g.SignIn = "off", nil
		f.emitGitHubLocked()
	}
	return f.ghViewLocked(), nil
}

// GitHubToken implements api.Backend.
func (f *Fake) GitHubToken(_ context.Context, token string) (api.GitHub, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ghLocked().g.State == "connected" {
		return api.GitHub{}, api.ErrInvalidState("GitHub is already connected; disconnect it first.")
	}
	if !strings.HasPrefix(strings.TrimSpace(token), "github_pat_good") {
		return api.GitHub{}, api.ErrInvalidInput("token", "GitHub does not accept this token.")
	}
	f.ghConnectLocked("token", "ana")
	f.emitGitHubLocked()
	f.githubChangedLocked()
	return f.ghViewLocked(), nil
}

// RefreshGitHub implements api.Backend.
func (f *Fake) RefreshGitHub(context.Context) (api.GitHub, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gh := f.ghLocked()
	if gh.g.State != "connected" {
		return api.GitHub{}, api.ErrInvalidState("GitHub is not connected.")
	}
	gh.g.ReposCheckedAt = api.T(time.Now())
	n := len(gh.repos)
	gh.g.RepoCount = &n
	f.emitGitHubLocked()
	return f.ghViewLocked(), nil
}

// DisconnectGitHub implements api.Backend.
func (f *Fake) DisconnectGitHub(context.Context) (api.GitHub, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gh := f.ghLocked()
	if gh.g.State == "off" {
		return api.GitHub{}, api.ErrInvalidState("GitHub is not connected.")
	}
	gh.gen++
	gh.g = api.GitHub{State: "off", InstallURL: fakeInstallURL, Installations: []api.GitHubInstallation{}}
	gh.repos = nil
	f.emitGitHubLocked()
	f.githubChangedLocked()
	return f.ghViewLocked(), nil
}

// GitHubRepos implements api.Backend.
func (f *Fake) GitHubRepos(context.Context) ([]api.GitHubRepo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gh := f.ghLocked()
	if gh.g.State != "connected" {
		return nil, api.ErrInvalidState("GitHub is not connected.")
	}
	return append([]api.GitHubRepo{}, gh.repos...), nil
}

// GitHubBranches implements api.Backend.
func (f *Fake) GitHubBranches(_ context.Context, owner, repo string) (api.GitHubBranches, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.ghLocked().repos {
		if strings.EqualFold(r.Owner, owner) && strings.EqualFold(r.Name, repo) {
			return api.GitHubBranches{DefaultBranch: r.DefaultBranch, Branches: []string{r.DefaultBranch, "develop", "feature/new-header", "staging"}}, nil
		}
	}
	return api.GitHubBranches{}, api.ErrNotFound("This repo does not exist, or NextServer may not read it.")
}
