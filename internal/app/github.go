//go:build windows

package app

import (
	"context"
	"errors"
	"net/http"

	"nextserver/internal/api"
	"nextserver/internal/engine"
	"nextserver/internal/github"
	"nextserver/internal/source"
)

// ghWatcher adapts the GitHub connection to the engine's auto-deploy.
type ghWatcher struct{ m *github.Manager }

func (w ghWatcher) WatchState() (bool, string) { return w.m.WatchState() }

func (w ghWatcher) BranchHead(ctx context.Context, owner, repo, branch, etag string) (engine.BranchHead, error) {
	h, err := w.m.BranchHead(ctx, owner, repo, branch, etag)
	if err != nil {
		return engine.BranchHead{}, err
	}
	return engine.BranchHead{SHA: h.SHA, ETag: h.ETag, NotModified: h.NotModified}, nil
}

func (w ghWatcher) WatchTags(ctx context.Context, owner, repo, pattern, etag string) (engine.TagList, error) {
	l, err := w.m.WatchTags(ctx, owner, repo, pattern, etag)
	return tagListOut(l), err
}

func (w ghWatcher) ListTags(ctx context.Context, owner, repo, pattern string) (engine.TagList, error) {
	l, err := w.m.Tags(ctx, owner, repo, pattern, "")
	return tagListOut(l), err
}

func tagListOut(l github.TagList) engine.TagList {
	out := engine.TagList{ETag: l.ETag, NotModified: l.NotModified, Tags: make([]engine.Tag, 0, len(l.Tags))}
	for _, t := range l.Tags {
		out.Tags = append(out.Tags, engine.Tag{Name: t.Name, SHA: t.SHA, CommittedAt: engine.T(t.CommittedAt)})
	}
	return out
}

// GitHubTags implements api.GitHubBackend.
func (b *backend) GitHubTags(ctx context.Context, owner, repo, pattern string) ([]api.GitHubTag, error) {
	l, err := b.a.gh.Tags(ctx, owner, repo, pattern, "")
	if err != nil {
		return nil, ghErr(err)
	}
	out := make([]api.GitHubTag, 0, len(l.Tags))
	for _, t := range l.Tags {
		out = append(out, api.GitHubTag{Name: t.Name, SHA: t.SHA, CommittedAt: api.T(t.CommittedAt)})
	}
	return out, nil
}

// githubSources returns the source fetchers with the GitHub sign-in
// plugged in.
func githubSources(m *github.Manager) *source.Sources {
	s := source.NewSources()
	s.GitHub.Token = m.SourceToken
	s.GitHub.Rejected = m.Rejected
	s.GitHub.NotFoundHint = m.NotFoundHint
	return s
}

// followGitHub tells the engine when the connection changes (auto-deploy
// pauses, resumes, or polls at once after a new sign-in). It returns when
// the subscription ends.
func followGitHub(m *github.Manager, eng *engine.Engine) {
	ch, cancel := m.Subscribe(64)
	defer cancel()
	last := m.Status()
	for ev := range ch {
		st := ev.Status
		if st.State != last.State || st.Rate.Limited != last.Rate.Limited {
			eng.GitHubChanged()
		}
		last = st
	}
}

// ghErr maps the GitHub manager's refusals to API errors.
func ghErr(err error) error {
	var ge *github.Error
	if !errors.As(err, &ge) {
		return errOut(err)
	}
	switch ge.Kind {
	case github.KindInvalidInput:
		return api.ErrInvalidInput(ge.Field, ge.Message)
	case github.KindInvalidState:
		return api.NewError(http.StatusConflict, api.CodeInvalidState, ge.Message)
	case github.KindNotFoundErr:
		return api.ErrNotFound(ge.Message)
	}
	return api.ErrGitHub(ge.Message)
}

func githubOut(s github.Status) api.GitHub {
	out := api.GitHub{State: s.State, Method: strPtr(s.Method), ConnectedAt: api.T(s.ConnectedAt), InstallURL: s.InstallURL,
		ReposCheckedAt: api.T(s.ReposCheckedAt), ReposLoading: s.ReposLoading, Installations: []api.GitHubInstallation{}}
	if s.Account != nil {
		out.Account = &api.GitHubAccount{Login: s.Account.Login, Name: strPtr(s.Account.Name)}
	}
	if si := s.SignIn; si != nil {
		out.SignIn = &api.GitHubSignIn{UserCode: si.UserCode, VerificationURI: si.VerificationURI, StartedAt: api.T(si.StartedAt),
			ExpiresAt: api.T(si.ExpiresAt), IntervalMs: si.Interval.Milliseconds()}
	}
	for _, in := range s.Installations {
		out.Installations = append(out.Installations, api.GitHubInstallation{ID: in.ID, Account: in.Account, AccountType: in.AccountType,
			Selection: in.Selection, ManageURL: in.ManageURL, Suspended: in.Suspended})
	}
	if s.Repos >= 0 {
		n := s.Repos
		out.RepoCount = &n
	}
	out.RateLimit = api.GitHubRateLimit{Limited: s.Rate.Limited, ResetAt: api.T(s.Rate.ResetAt)}
	if s.Rate.Remaining >= 0 {
		r, l := s.Rate.Remaining, s.Rate.Limit
		out.RateLimit.Remaining, out.RateLimit.Limit = &r, &l
	}
	if p := s.Error; p != nil {
		out.Error = &api.GitHubProblem{Code: p.Code, Message: p.Message, URL: strPtr(p.URL)}
	}
	return out
}

// ---- api.GitHubBackend ----

func (b *backend) ghStatus(s github.Status, err error) (api.GitHub, error) {
	if err != nil {
		return api.GitHub{}, ghErr(err)
	}
	return githubOut(s), nil
}

func (b *backend) GitHub(context.Context) (api.GitHub, error) {
	return githubOut(b.a.gh.Status()), nil
}

func (b *backend) ConnectGitHub(ctx context.Context) (api.GitHub, error) {
	return b.ghStatus(b.a.gh.Connect(ctx))
}

func (b *backend) CancelGitHubSignIn(ctx context.Context) (api.GitHub, error) {
	return b.ghStatus(b.a.gh.CancelSignIn(ctx))
}

func (b *backend) GitHubToken(ctx context.Context, token string) (api.GitHub, error) {
	return b.ghStatus(b.a.gh.ConnectToken(ctx, token))
}

func (b *backend) RefreshGitHub(ctx context.Context) (api.GitHub, error) {
	return b.ghStatus(b.a.gh.RefreshRepos(ctx))
}

func (b *backend) DisconnectGitHub(ctx context.Context) (api.GitHub, error) {
	return b.ghStatus(b.a.gh.Disconnect(ctx))
}

func (b *backend) GitHubRepos(ctx context.Context) ([]api.GitHubRepo, error) {
	rs, err := b.a.gh.Repos(ctx)
	if err != nil {
		return nil, ghErr(err)
	}
	out := make([]api.GitHubRepo, 0, len(rs))
	for _, r := range rs {
		out = append(out, api.GitHubRepo{Owner: r.Owner, Name: r.Name, FullName: r.FullName(), URL: "https://github.com/" + r.FullName(),
			Private: r.Private, DefaultBranch: r.DefaultBranch, PushedAt: api.T(r.PushedAt)})
	}
	return out, nil
}

func (b *backend) GitHubBranches(ctx context.Context, owner, repo string) (api.GitHubBranches, error) {
	def, names, err := b.a.gh.Branches(ctx, owner, repo)
	if err != nil {
		return api.GitHubBranches{}, ghErr(err)
	}
	return api.GitHubBranches{DefaultBranch: def, Branches: names}, nil
}
