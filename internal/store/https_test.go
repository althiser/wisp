package store

import (
	"context"
	"errors"
	"testing"
)

func TestHTTPSDomainsAndRedirect(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	a, err := s.CreateSite(ctx, newSite("shop"), PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetHTTPSDomain(ctx, "shop.example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before: %v", err)
	}
	d := HTTPSDomain{Hostname: "shop.example.com", SiteID: a.ID, Source: "store", Config: `{"thumbprint":"AB"}`}
	if err := s.PutHTTPSDomain(ctx, d); err != nil {
		t.Fatal(err)
	}
	d.Source, d.File = "file", []byte{1, 2}
	if err := s.PutHTTPSDomain(ctx, d); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetHTTPSDomain(ctx, "shop.example.com")
	if err != nil || got.Source != "file" || string(got.File) != "\x01\x02" || got.UpdatedAt.IsZero() {
		t.Fatalf("got %+v %v", got, err)
	}
	if err := s.PutHTTPSDomain(ctx, HTTPSDomain{Hostname: "x.example.com", SiteID: a.ID, Source: "bogus"}); err == nil {
		t.Fatal("a bad source should be refused")
	}
	if on, err := s.HTTPSRedirect(ctx, a.ID); err != nil || !on {
		t.Fatalf("redirect default = %v %v", on, err)
	}
	if err := s.SetHTTPSRedirect(ctx, a.ID, false); err != nil {
		t.Fatal(err)
	}
	if on, _ := s.HTTPSRedirect(ctx, a.ID); on {
		t.Fatal("redirect should be off")
	}
	if m, _ := s.HTTPSRedirects(ctx); len(m) != 1 || m[a.ID] {
		t.Fatalf("redirects = %v", m)
	}
	// Deleting the site removes both.
	if err := s.DeleteSite(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.ListHTTPSDomains(ctx); len(all) != 0 {
		t.Fatalf("left after delete: %+v", all)
	}
	if m, _ := s.HTTPSRedirects(ctx); len(m) != 0 {
		t.Fatalf("redirects left: %v", m)
	}
}
