package store

import (
	"context"
	"testing"
)

func TestMetaAndDeployNumbers(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	a, err := s.CreateSite(ctx, newSite("a"), PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateSite(ctx, newSite("b"), PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	must(t, s.SetSiteMeta(ctx, a.ID, `{"x":1}`))
	if got, _ := s.GetSite(ctx, a.ID); got.Meta != `{"x":1}` {
		t.Fatalf("site meta %q", got.Meta)
	}
	a.Meta = `{"x":2}`
	if got, err := s.UpdateSite(ctx, a); err != nil || got.Meta != `{"x":2}` {
		t.Fatalf("update site meta %q %v", got.Meta, err)
	}

	for i, want := range []int64{1, 2, 3} {
		d, err := s.CreateDeploy(ctx, Deploy{SiteID: a.ID, Meta: "m"})
		if err != nil || d.Number != want {
			t.Fatalf("deploy %d: number %d err %v", i, d.Number, err)
		}
	}
	if d, _ := s.CreateDeploy(ctx, Deploy{SiteID: b.ID}); d.Number != 1 {
		t.Fatalf("site b first deploy number %d", d.Number)
	}
	ds, err := s.ListDeploysBefore(ctx, a.ID, 3, 10)
	if err != nil || len(ds) != 2 || ds[0].Number != 2 || ds[0].Meta != "m" {
		t.Fatalf("before 3: %+v %v", ds, err)
	}
	un, err := s.ListUnfinishedDeploys(ctx)
	if err != nil || len(un) != 4 {
		t.Fatalf("unfinished %d %v", len(un), err)
	}
	ds[0].Meta, ds[0].Status = "m2", DeploySucceeded
	must(t, s.UpdateDeploy(ctx, ds[0]))
	if got, _ := s.GetDeploy(ctx, ds[0].ID); got.Meta != "m2" || got.Number != 2 {
		t.Fatalf("updated deploy %+v", got)
	}

	r, err := s.CreateRelease(ctx, Release{SiteID: a.ID, Ref: "x", Folder: `C:\x`, Meta: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	r.Meta, r.NodeVersion = "r2", "v1.2.3"
	must(t, s.UpdateRelease(ctx, r))
	if got, _ := s.GetRelease(ctx, r.ID); got.Meta != "r2" || got.NodeVersion != "v1.2.3" {
		t.Fatalf("release %+v", got)
	}
}
