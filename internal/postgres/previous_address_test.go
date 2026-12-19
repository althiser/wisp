//go:build windows

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"wisp/internal/store"
)

func TestPreviousDatabaseAddressFollowsSiteIdentity(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	site := h.site("shop")
	const raw = "postgres://app:old-password@db.example.org/shop"
	const envKey = "POSTGRES_URL"
	if err := h.m.savePreviousAddress(ctx, site.ID, envKey, raw); err != nil {
		t.Fatal(err)
	}
	addr, err := h.m.PreviousAddress(ctx, site.Name)
	if err != nil || !addr.HasPrevious || addr.EnvKey != envKey || addr.SavedAt.IsZero() ||
		strings.Contains(addr.MaskedURL, "old-password") || !strings.Contains(addr.MaskedURL, "db.example.org/shop") {
		t.Fatalf("invalid previous address display: %+v, %v", addr, err)
	}
	if err := h.m.SwitchBackPreviousAddress(ctx, site.Name); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := h.env.GetVar(ctx, site.Name, envKey); got != raw {
		t.Fatal("switch back did not restore the original address")
	}
	if err := h.st.DeleteSite(ctx, site.ID); err != nil {
		t.Fatal(err)
	}
	replacement := h.site(site.Name)
	if replacement.ID == site.ID {
		t.Fatal("recreated site reused the original identity")
	}
	if err := h.m.savePreviousAddress(ctx, site.ID, envKey, raw); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("late save for a deleted site: %v", err)
	}
	if err := h.env.SetVar(ctx, replacement.Name, envKey, "replacement-address"); err != nil {
		t.Fatal(err)
	}
	if addr, err := h.m.PreviousAddress(ctx, replacement.Name); err != nil || addr.HasPrevious {
		t.Fatalf("replacement inherited the previous address: %+v, %v", addr, err)
	}
	var e *Error
	if err := h.m.SwitchBackPreviousAddress(ctx, replacement.Name); !errors.As(err, &e) || e.Kind != KindNotFound {
		t.Fatalf("unexpected switch-back result for replacement: %v", err)
	}
	if got, _, _ := h.env.GetVar(ctx, replacement.Name, envKey); got != "replacement-address" {
		t.Fatal("switch back changed the replacement's address")
	}
	if _, err := h.st.GetSitePreviousDatabaseAddress(ctx, site.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted site retained its credential row: %v", err)
	}
	if err := h.m.savePreviousAddress(ctx, replacement.ID, envKey, "postgres://app:new-password@example.org/shop"); err != nil {
		t.Fatal(err)
	}
	if err := h.m.ForgetPreviousAddress(ctx, replacement.Name); err != nil {
		t.Fatal(err)
	}
	if addr, err := h.m.PreviousAddress(ctx, replacement.Name); err != nil || addr.HasPrevious {
		t.Fatalf("forgotten address is still available: %+v, %v", addr, err)
	}
}

func TestOpenMigratedPreviousDatabaseAddress(t *testing.T) {
	h := newHarness(t)
	input := storedPreviousDB{EnvKey: DefaultEnvKey, URL: "postgres://app:password@example.org/shop"}
	plain, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := h.m.o.Secrets.Seal(plain, []byte("postgres/prev_db/legacy-shop"))
	if err != nil {
		t.Fatal(err)
	}
	addr := store.PreviousDatabaseAddress{Ciphertext: sealed, LegacySiteName: "legacy-shop"}
	if got, err := h.m.openPreviousAddress(42, addr); err != nil || got != input {
		t.Fatalf("migrated address did not open: %v", err)
	}
}
