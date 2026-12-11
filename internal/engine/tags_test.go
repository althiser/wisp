//go:build windows

package engine

import (
	"context"
	"testing"
	"time"
)

// A site following tags v*: create deploys the newest matching tag, a new
// matching tag deploys by itself, a non-matching one does not, an
// unchanged tag list costs nothing, Deploy latest and a chosen tag work,
// and switching between tags and the branch follows the new choice.
func TestFollowTags(t *testing.T) {
	g := newGHEnv(t)
	ctx := context.Background()
	base := time.Now().Add(-time.Hour).UTC()
	c1 := g.gh.Head("acme", "shop", "main")
	g.gh.SetCommitTime(c1.SHA, base)
	g.gh.Tag("acme", "shop", "v1.0.0", c1.SHA, true)
	// Creating with no matching tag is refused plainly.
	if _, _, err := g.e.CreateSite(ctx, CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "github", URL: "https://github.com/acme/shop", TagPattern: "release-*"}}); code(err) != CodeInvalidState {
		t.Fatalf("no matching tag: %v", err)
	}
	if _, err := g.e.GetSite(ctx, "shop"); err == nil {
		t.Fatal("a site was made")
	}
	s, d, err := g.e.CreateSite(ctx, CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "github", URL: "https://github.com/acme/shop", TagPattern: "v*"}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Source.TagPattern != "v*" {
		t.Fatalf("source %+v", s.Source)
	}
	if d := g.waitDeploy("shop", d.ID); d.Status != "succeeded" || d.Source.Tag != "v1.0.0" || d.Source.Commit.SHA != c1.SHA {
		t.Fatalf("first deploy %+v", d)
	}
	g.serving("v1")

	// A push to the branch alone deploys nothing.
	c2 := g.gh.Push("acme", "shop", "main", "Second", siteFiles("v2", false))
	g.gh.SetCommitTime(c2.SHA, base.Add(time.Minute))
	time.Sleep(300 * time.Millisecond)
	if n := len(g.deploys()); n != 1 {
		t.Fatalf("%d deploys after a push to the branch", n)
	}
	// An unchanged tag list costs nothing.
	rate := g.gh.RateRemaining
	time.Sleep(300 * time.Millisecond)
	if g.gh.RateRemaining != rate {
		t.Fatalf("polling unchanged tags cost %d requests", rate-g.gh.RateRemaining)
	}
	// A non-matching tag deploys nothing.
	g.gh.Tag("acme", "shop", "nightly", c2.SHA, false)
	time.Sleep(300 * time.Millisecond)
	if n := len(g.deploys()); n != 1 {
		t.Fatalf("%d deploys after a non-matching tag", n)
	}
	// A new matching tag deploys.
	g.gh.Tag("acme", "shop", "v1.1.0", c2.SHA, false)
	s = g.waitFor("v1.1.0", func(s Site) bool {
		return s.Release != nil && s.Release.Commit != nil && s.Release.Commit.SHA == c2.SHA && s.ActiveDeploy == nil
	})
	ds := g.deploys()
	if ds[0].Trigger != "push" || ds[0].Source.Tag != "v1.1.0" {
		t.Fatalf("tag deploy %+v", ds[0].Source)
	}
	if s.AutoDeploy == nil || s.AutoDeploy.Tag == nil || *s.AutoDeploy.Tag != "v1.1.0" {
		t.Fatalf("auto-deploy view %+v", s.AutoDeploy)
	}
	g.serving("v2")

	// A chosen tag (an older one), then Deploy latest goes back to the
	// newest.
	_, d, err = g.e.DeployTag(ctx, "shop", "v1.0.0")
	if err != nil {
		for _, d := range g.deploys() {
			t.Logf("deploy %d %s %s %s", d.Number, d.Trigger, d.Status, d.Source.Tag)
		}
		t.Fatal(err)
	}
	if d := g.waitDeploy("shop", d.ID); d.Status != "succeeded" || d.Source.Tag != "v1.0.0" {
		t.Fatalf("chosen tag %+v", d)
	}
	_, d, err = g.e.DeploySite(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if d := g.waitDeploy("shop", d.ID); d.Status != "succeeded" || d.Source.Tag != "v1.1.0" {
		t.Fatalf("deploy latest %+v", d)
	}
	tags, err := g.e.MatchingTags(ctx, "acme/shop", "v*")
	if err != nil || len(tags) != 2 || tags[0].Name != "v1.1.0" {
		t.Fatalf("preview %+v %v", tags, err)
	}

	// Switch to following the branch: the branch head (c2, already
	// serving) is not deployed again; the next push is.
	empty := ""
	src := SourceInput{Kind: "github", URL: "https://github.com/acme/shop", Branch: "main", TagPattern: empty}
	if s, err = g.e.UpdateSite(ctx, "shop", UpdateSiteRequest{Source: &src}); err != nil || s.Source.TagPattern != "" {
		t.Fatalf("switch to branch %+v %v", s.Source, err)
	}
	c3 := g.gh.Push("acme", "shop", "main", "Third", siteFiles("v3", false))
	g.gh.SetCommitTime(c3.SHA, base.Add(2*time.Minute))
	g.waitFor("v3 from the branch", func(s Site) bool {
		return s.Release.Commit.SHA == c3.SHA && s.ActiveDeploy == nil
	})
	if ds := g.deploys(); ds[0].Source.Tag != "" {
		t.Fatalf("branch deploy has a tag %+v", ds[0].Source)
	}
	// And back to tags: the newest matching tag (v1.1.0, c2) differs from
	// what serves, so it deploys.
	src.TagPattern = "v*"
	if _, err := g.e.UpdateSite(ctx, "shop", UpdateSiteRequest{Source: &src}); err != nil {
		t.Fatal(err)
	}
	g.waitFor("back to v1.1.0", func(s Site) bool { return s.Release.Commit.SHA == c2.SHA && s.ActiveDeploy == nil })
	// A bad pattern is refused.
	src.TagPattern = "v ["
	if _, err := g.e.UpdateSite(ctx, "shop", UpdateSiteRequest{Source: &src}); code(err) != CodeInvalidInput {
		t.Fatalf("bad pattern: %v", err)
	}
}
