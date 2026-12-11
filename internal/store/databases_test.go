package store

import (
	"context"
	"errors"
	"testing"
)

func TestDatabasesOutliveTheirSite(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	site, err := s.CreateSite(ctx, newSite("shop"), PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSiteDatabase(ctx, site.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before create: %v", err)
	}
	if err := s.PutDatabase(ctx, Database{Name: "shop", SiteID: site.ID, EnvKey: "DATABASE_URL", Password: []byte{1, 2}}); err != nil {
		t.Fatal(err)
	}
	// One database per site.
	if err := s.PutDatabase(ctx, Database{Name: "other", SiteID: site.ID, EnvKey: "X", Password: []byte{1}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second database for a site: %v", err)
	}
	d, err := s.GetSiteDatabase(ctx, site.ID)
	if err != nil || d.Name != "shop" || d.EnvKey != "DATABASE_URL" || string(d.Password) != "\x01\x02" || d.CreatedAt.IsZero() {
		t.Fatalf("got %+v %v", d, err)
	}
	// Deleting the site keeps the database, detached.
	if err := s.DeleteSite(ctx, site.ID); err != nil {
		t.Fatal(err)
	}
	d, err = s.GetDatabase(ctx, "shop")
	if err != nil || d.SiteID != 0 {
		t.Fatalf("after site delete: %+v %v", d, err)
	}
	// Reattach to a new site of the same name.
	site2, _ := s.CreateSite(ctx, newSite("shop"), PortRange{})
	d.SiteID, d.Password = site2.ID, []byte{9}
	if err := s.PutDatabase(ctx, d); err != nil {
		t.Fatal(err)
	}
	if d2, err := s.GetSiteDatabase(ctx, site2.ID); err != nil || string(d2.Password) != "\x09" || !d2.CreatedAt.Equal(d.CreatedAt) {
		t.Fatalf("reattached %+v %v", d2, err)
	}
	all, _ := s.ListDatabases(ctx)
	if len(all) != 1 {
		t.Fatalf("list %v", all)
	}
	if err := s.DeleteDatabase(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteDatabase(ctx, "shop"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete %v", err)
	}
}
