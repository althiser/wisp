package store

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestMigrationSitePreviousDatabaseAddresses(t *testing.T) {
	ctx := context.Background()
	s := openAt(t, 20,
		`INSERT INTO sites(id, name, type, source_kind, source_location, port_base, port_count, created_at, updated_at) VALUES
		 (1, 'current', 'node', 'local', 'C:\src', 3100, 4, 100, 100),
		 (2, 'recreated', 'node', 'local', 'C:\src', 3110, 4, 300, 300),
		 (3, 'ambiguous', 'node', 'local', 'C:\src', 3120, 4, 200, 200)`,
		`INSERT INTO settings(key, value, updated_at) VALUES
		 ('site.prev_db.current', CAST(x'00ff80ab' AS TEXT), 200),
		 ('site.prev_db.recreated', 'previous instance', 200),
		 ('site.prev_db.ambiguous', 'same millisecond', 200),
		 ('site.prev_db.deleted', 'deleted site', 200),
		 ('site.prevXdb.current', 'unrelated', 200)`,
	)
	got, err := s.GetSitePreviousDatabaseAddress(ctx, 1)
	if err != nil || got.LegacySiteName != "current" || !bytes.Equal(got.Ciphertext, []byte{0, 0xff, 0x80, 0xab}) {
		t.Fatalf("current site's ciphertext was not preserved: %+v, %v", got, err)
	}
	for _, siteID := range []int64{2, 3} {
		if _, err := s.GetSitePreviousDatabaseAddress(ctx, siteID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unexpected address for site %d: %v", siteID, err)
		}
	}
	settings, err := s.ListSettings(ctx)
	if err != nil || len(settings) != 1 || settings["site.prevXdb.current"] != "unrelated" {
		t.Fatalf("legacy settings were not cleaned up: %v, %v", settings, err)
	}
	if err := s.DeleteSite(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSitePreviousDatabaseAddress(ctx, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("migrated address survived site deletion: %v", err)
	}
}
