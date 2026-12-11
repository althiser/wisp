package store

import (
	"context"
	"errors"
	"testing"
)

func TestSiteRedis(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	a, err := s.CreateSite(ctx, newSite("shop"), PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := s.CreateSite(ctx, newSite("blog"), PortRange{})
	if _, err := s.GetSiteRedis(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before: %v", err)
	}
	if err := s.PutSiteRedis(ctx, SiteRedis{SiteID: a.ID, Port: 6380, Password: []byte{1}, MaxMemory: 256 << 20, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// Ports are unique across sites.
	if err := s.PutSiteRedis(ctx, SiteRedis{SiteID: b.ID, Port: 6380, Password: []byte{2}, MaxMemory: 1 << 20, Enabled: true}); !errors.Is(err, ErrConflict) {
		t.Fatalf("same port for two sites: %v", err)
	}
	r, err := s.GetSiteRedis(ctx, a.ID)
	if err != nil || r.Port != 6380 || string(r.Password) != "\x01" || r.MaxMemory != 256<<20 || !r.Enabled || r.CreatedAt.IsZero() {
		t.Fatalf("got %+v %v", r, err)
	}
	created := r.CreatedAt
	r.Port, r.Enabled = 6381, false
	if err := s.PutSiteRedis(ctx, r); err != nil {
		t.Fatal(err)
	}
	if r2, _ := s.GetSiteRedis(ctx, a.ID); r2.Port != 6381 || r2.Enabled || !r2.CreatedAt.Equal(created) {
		t.Fatalf("updated %+v", r2)
	}
	if err := s.PutSiteRedis(ctx, SiteRedis{SiteID: b.ID, Port: 6380, Password: []byte{2}, MaxMemory: 1 << 20, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.ListSiteRedis(ctx); len(all) != 2 || all[0].SiteID != a.ID {
		t.Fatalf("list %+v", all)
	}
	// The row goes with its site.
	if err := s.DeleteSite(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSiteRedis(ctx, b.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after site delete: %v", err)
	}
	if err := s.DeleteSiteRedis(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSiteRedis(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}
