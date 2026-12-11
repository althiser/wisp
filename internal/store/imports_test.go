package store

import (
	"context"
	"errors"
	"testing"
)

func TestImports(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	if l, err := s.ListImports(ctx); err != nil || len(l) != 0 {
		t.Fatalf("empty: %v %v", l, err)
	}
	a, err := s.AddImport(ctx, Import{Project: "shop", Site: "shop", State: "importing", Step: "check", Plan: `{"project":"shop"}`, Choices: `{}`})
	if err != nil || a.ID == 0 || a.CreatedAt.IsZero() {
		t.Fatalf("add %+v %v", a, err)
	}
	b, _ := s.AddImport(ctx, Import{Kind: "iis", Project: "Blog", Site: "blog", State: "importing", Plan: `{}`})
	if a.Kind != "docker" || b.Kind != "iis" {
		t.Fatalf("kinds %q %q", a.Kind, b.Kind)
	}
	if got, _ := s.GetImport(ctx, b.ID); got.Kind != "iis" {
		t.Fatalf("stored kind %q", got.Kind)
	}
	a.State, a.Step, a.ErrorCode, a.Error, a.Switch, a.Progress = "switch_failed", "port", "port_busy", "Port 80 is taken.", `{"containers":[]}`, `{"steps":[]}`
	a.Plan = "ignored"
	if _, err := s.UpdateImport(ctx, a); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetImport(ctx, a.ID)
	if err != nil || got.State != "switch_failed" || got.Step != "port" || got.ErrorCode != "port_busy" || got.Switch != `{"containers":[]}` ||
		got.Progress != `{"steps":[]}` || got.Plan != `{"project":"shop"}` || got.UpdatedAt.Before(got.CreatedAt) {
		t.Fatalf("get %+v %v", got, err)
	}
	l, _ := s.ListImports(ctx)
	if len(l) != 2 || l[0].ID != a.ID || l[1].ID != b.ID {
		t.Fatalf("list %+v", l)
	}
	if err := s.DeleteImport(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetImport(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if err := s.DeleteImport(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
	if _, err := s.UpdateImport(ctx, a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update deleted: %v", err)
	}
}
