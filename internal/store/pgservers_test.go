package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

// openAt returns a store whose schema stops at version v, after running
// seed against it, then opened normally (so the later migrations run).
func openAt(t *testing.T, v int, seed ...string) *Store {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < v; i++ {
		if _, err := raw.ExecContext(ctx, migrations[i]); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := raw.ExecContext(ctx, "PRAGMA user_version = "+itoa(v)); err != nil {
		t.Fatal(err)
	}
	for _, q := range seed {
		if _, err := raw.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	raw.Close()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// TestMigrationSingleServerBecomesDefault: the "postgres" setting of the
// one-server builds becomes the default server (major 18), and its
// databases are recorded on it.
func TestMigrationSingleServerBecomesDefault(t *testing.T) {
	ctx := context.Background()
	s := openAt(t, 15,
		`INSERT INTO settings(key, value, updated_at) VALUES('postgres', '{"enabled":true,"dataDir":"D:\\pg","port":5444}', 1000)`,
		`INSERT INTO settings(key, value, updated_at) VALUES('postgres.superuser', 'c2VhbGVk', 1000)`,
		`INSERT INTO sites(id, name, type, source_kind, source_location, port_base, port_count, created_at, updated_at) VALUES(1, 'shop', 'node', 'local', 'C:\src', 3100, 4, 1, 1)`,
		`INSERT INTO databases(name, site_id, env_key, password, created_at) VALUES('shop', 1, 'DATABASE_URL', x'01', 1)`,
	)
	srv, err := s.ListPGServers(ctx)
	if err != nil || len(srv) != 1 {
		t.Fatalf("servers %+v %v", srv, err)
	}
	if p := srv[0]; p.Major != 18 || !p.Default || !p.Enabled || p.DataDir != `D:\pg` || p.Port != 5444 || p.Preload != "" {
		t.Fatalf("default server %+v", p)
	}
	d, err := s.GetDatabase(ctx, "shop")
	if err != nil || d.Server != 18 || d.Packs != nil || d.SiteID != 1 {
		t.Fatalf("database %+v %v", d, err)
	}
	if v, _ := s.GetSetting(ctx, "postgres.superuser"); v != "c2VhbGVk" {
		t.Fatalf("superuser setting %q", v)
	}
}

// TestMigrationDisabledAndFresh: a turned-off server stays off; a store
// that never enabled PostgreSQL has no server.
func TestMigrationDisabledAndFresh(t *testing.T) {
	ctx := context.Background()
	s := openAt(t, 15, `INSERT INTO settings(key, value, updated_at) VALUES('postgres', '{"enabled":false,"dataDir":"C:\\NextServer\\pgdata","port":5433}', 1)`)
	srv, _ := s.ListPGServers(ctx)
	if len(srv) != 1 || srv[0].Enabled || srv[0].Port != 5433 {
		t.Fatalf("servers %+v", srv)
	}
	fresh := openAt(t, 15)
	if srv, _ := fresh.ListPGServers(ctx); len(srv) != 0 {
		t.Fatalf("fresh servers %+v", srv)
	}
}

func TestPGServersPacksAndOldDatabases(t *testing.T) {
	ctx := context.Background()
	s := openAt(t, len(migrations))
	if err := s.PutPGServer(ctx, PGServer{Major: 18, Default: true, Enabled: true, DataDir: `C:\pg`, Port: 5433}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutPGServer(ctx, PGServer{Major: 17, Enabled: true, DataDir: `C:\pg17`, Port: 5434, Preload: "timescaledb"}); err != nil {
		t.Fatal(err)
	}
	list, _ := s.ListPGServers(ctx)
	if len(list) != 2 || list[0].Major != 18 || list[1].Preload != "timescaledb" {
		t.Fatalf("list %+v", list)
	}
	s.AddPGServerPack(ctx, 17, "timescaledb-2.32.1-pg17")
	s.AddPGServerPack(ctx, 17, "timescaledb-2.32.1-pg17")
	if p, _ := s.PGServerPacks(ctx, 17); len(p) != 1 {
		t.Fatalf("packs %v", p)
	}
	if err := s.PutDatabase(ctx, Database{Name: "a", EnvKey: "DATABASE_URL", Password: []byte{1}, Server: 17, Packs: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDatabaseServer(ctx, "a", 18, []string{"y", "z"}); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.GetDatabase(ctx, "a"); d.Server != 18 || len(d.Packs) != 2 {
		t.Fatalf("db %+v", d)
	}
	s.PutOldDatabase(ctx, OldDatabase{Server: 17, Name: "a", MovedTo: 18, Site: "shop"})
	if o, _ := s.ListOldDatabases(ctx); len(o) != 1 || o[0].MovedTo != 18 {
		t.Fatalf("old %+v", o)
	}
	if err := s.DeleteOldDatabase(ctx, 17, "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteOldDatabase(ctx, 17, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete %v", err)
	}
	if err := s.DeletePGServer(ctx, 17); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.PGServerPacks(ctx, 17); len(p) != 0 {
		t.Fatalf("packs left %v", p)
	}
}
