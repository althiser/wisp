package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestSiteRequirements(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	a, err := s.CreateSite(ctx, newSite("shop"), PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	added, err := s.ReplaceSiteRequirements(ctx, a.ID, []SiteRequirement{
		{ID: "extension:timescaledb", Data: `{"v":1}`}, {ID: "program:ffmpeg", Data: `{"v":1}`}, {ID: "package:cron", Data: `{}`, NotNeeded: true}})
	if err != nil || !reflect.DeepEqual(added, []string{"extension:timescaledb", "program:ffmpeg", "package:cron"}) {
		t.Fatalf("added %v %v", added, err)
	}
	if err := s.SetRequirementNotNeeded(ctx, a.ID, "program:ffmpeg", true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRequirementPath(ctx, a.ID, "program:ffmpeg", `C:\Program Files\WinGet\Links`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRequirementNotNeeded(ctx, a.ID, "program:nope", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
	// Re-read on a deploy: ffmpeg keeps its acknowledgement and path,
	// timescaledb is gone, redis is new.
	added, err = s.ReplaceSiteRequirements(ctx, a.ID, []SiteRequirement{
		{ID: "program:ffmpeg", Data: `{"v":2}`}, {ID: "service:redis", Data: `{}`}, {ID: "package:cron", Data: `{}`}})
	if err != nil || !reflect.DeepEqual(added, []string{"service:redis"}) {
		t.Fatalf("second read %v %v", added, err)
	}
	rows, err := s.ListSiteRequirements(ctx, a.ID)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows %+v %v", rows, err)
	}
	by := map[string]SiteRequirement{}
	for _, r := range rows {
		by[r.ID] = r
	}
	ff := by["program:ffmpeg"]
	if ff.Data != `{"v":2}` || !ff.NotNeeded || ff.Path != `C:\Program Files\WinGet\Links` || ff.FoundAt.IsZero() {
		t.Fatalf("ffmpeg %+v", ff)
	}
	if !by["package:cron"].NotNeeded || by["service:redis"].NotNeeded {
		t.Fatalf("acknowledgements %+v", by)
	}
	// They go with their site.
	if err := s.DeleteSite(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if rows, _ := s.ListSiteRequirements(ctx, a.ID); len(rows) != 0 {
		t.Fatalf("after delete %+v", rows)
	}
}
