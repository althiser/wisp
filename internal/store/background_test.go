package store

import (
	"context"
	"reflect"
	"testing"
)

func TestSiteBackgroundProcesses(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	// A site without background processes (every site created before them).
	plain, err := s.CreateSite(ctx, newSite("plain"), PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetSite(ctx, plain.ID); got.Background != nil {
		t.Fatalf("plain site background %+v", got.Background)
	}
	st := newSite("mono")
	st.Background = []BackgroundProcess{{Name: "worker", Dir: "apps/worker", Command: "pnpm start"}, {Name: "cron", Command: "node cron.js"}}
	m, err := s.CreateSite(ctx, st, PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetSiteByName(ctx, "mono")
	if !reflect.DeepEqual(got.Background, st.Background) || got.FindBackground("cron") == nil || got.FindBackground("web") != nil {
		t.Fatalf("round trip %+v", got.Background)
	}
	m.Background = nil
	if _, err := s.UpdateSite(ctx, m); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetSite(ctx, m.ID); len(got.Background) != 0 {
		t.Fatalf("after clearing %+v", got.Background)
	}
}
