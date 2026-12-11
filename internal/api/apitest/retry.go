package apitest

import (
	"context"
	"crypto/sha1"
	"fmt"
	"path"
	"sort"
	"time"

	"nextserver/internal/api"
)

// RetryDeploy implements api.Backend: "Try again" of the site's latest
// deploy when it failed or was cancelled (a new deploy, trigger retry).
func (f *Fake) RetryDeploy(ctx context.Context, name, id string) (api.Site, api.Deploy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.deploy(name, id)
	if err != nil {
		return api.Site{}, api.Deploy{}, err
	}
	s, err := f.site(name)
	if err != nil {
		return api.Site{}, api.Deploy{}, err
	}
	if s.site.State == api.StateDeploying {
		return api.Site{}, api.Deploy{}, api.ErrDeployInProgress()
	}
	if d.d.Status != api.DeployFailed && d.d.Status != api.DeployCancelled {
		return api.Site{}, api.Deploy{}, api.ErrInvalidState("Only the latest deploy, when it failed or was cancelled, can be tried again.")
	}
	s.deployCount++
	nd := f.newDeployLocked(s, api.TriggerRetry, d.d.Source.Commit)
	if d.d.Retry != nil && d.d.Retry.ResumeStep != nil {
		nd.d.ResumedFrom = &api.DeployRef{ID: d.d.ID, Number: d.d.Number}
	}
	f.startDeployLocked(s, nd)
	return cloneSite(s.site), cloneDeploy(nd.d), nil
}

// CheckCommands implements api.Backend: every command is fine in the fake.
func (f *Fake) CheckCommands(ctx context.Context, name string, req api.CommandCheckRequest) ([]api.CommandCheck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return nil, err
	}
	return append([]api.CommandCheck{}, s.site.CommandChecks...), nil
}

// GitHubTags implements api.GitHubBackend: v1.0.0 to v1.2.0 and a
// nightly tag, filtered by pattern.
func (f *Fake) GitHubTags(ctx context.Context, owner, repo, pattern string) ([]api.GitHubTag, error) {
	now := time.Now().UTC()
	all := []api.GitHubTag{}
	for i, n := range []string{"v1.2.0", "v1.1.0", "v1.0.0", "nightly"} {
		sum := sha1.Sum([]byte(owner + repo + n))
		all = append(all, api.GitHubTag{Name: n, SHA: fmt.Sprintf("%x", sum), CommittedAt: api.T(now.Add(-time.Duration(i+1) * 24 * time.Hour))})
	}
	out := []api.GitHubTag{}
	for _, t := range all {
		if ok, _ := matchGlob(pattern, t.Name); ok {
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CommittedAt.After(out[j].CommittedAt.Time) })
	return out, nil
}

func matchGlob(pattern, name string) (bool, error) { return path.Match(pattern, name) }
