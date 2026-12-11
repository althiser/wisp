package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestBackupRuns(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	if _, err := s.LastBackupRun(ctx, "shop"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no runs yet: %v", err)
	}
	t0 := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	a, err := s.AddBackupRun(ctx, BackupRun{Site: "shop", Database: "shop", Kind: "scheduled", Status: BackupRunning, StartedAt: t0})
	if err != nil || a.ID == 0 {
		t.Fatalf("add: %+v %v", a, err)
	}
	a.Status, a.File, a.SizeBytes, a.SHA256, a.FinishedAt = BackupSucceeded, "f.nsbackup", 42, "abc", t0.Add(time.Second)
	if err := s.UpdateBackupRun(ctx, a); err != nil {
		t.Fatal(err)
	}
	b, _ := s.AddBackupRun(ctx, BackupRun{Site: "shop", Kind: "manual", Status: BackupRunning})
	s.AddBackupRun(ctx, BackupRun{Site: "blog", Kind: "manual", Status: BackupRunning})

	last, err := s.LastBackupRun(ctx, "shop", "scheduled")
	if err != nil || last.ID != a.ID || last.File != "f.nsbackup" || last.Database != "shop" || last.SizeBytes != 42 || !last.StartedAt.Equal(t0) || !last.FinishedAt.Equal(t0.Add(time.Second)) {
		t.Fatalf("last scheduled: %+v %v", last, err)
	}
	if last, _ := s.LastBackupRun(ctx, "shop"); last.ID != b.ID {
		t.Fatalf("last of any kind: %+v", last)
	}
	if last, _ := s.LastBackupRun(ctx, "shop", "scheduled", "manual"); last.ID != b.ID {
		t.Fatalf("last of two kinds: %+v", last)
	}
	// Runs left "running" by a stop are closed at the next start.
	n, err := s.FailUnfinishedBackupRuns(ctx, "interrupted", "stopped")
	if err != nil || n != 2 {
		t.Fatalf("fail unfinished: %d %v", n, err)
	}
	runs, _ := s.ListBackupRuns(ctx, "shop", 10)
	if len(runs) != 2 || runs[0].ID != b.ID || runs[0].Status != BackupFailed || runs[0].ErrorCode != "interrupted" || runs[0].FinishedAt.IsZero() || runs[1].Status != BackupSucceeded {
		t.Fatalf("runs %+v", runs)
	}
	for i := 0; i < 5; i++ {
		s.AddBackupRun(ctx, BackupRun{Site: "shop", Kind: "manual", Status: BackupSucceeded})
	}
	if err := s.PruneBackupRuns(ctx, "shop", 3); err != nil {
		t.Fatal(err)
	}
	if runs, _ := s.ListBackupRuns(ctx, "shop", 10); len(runs) != 3 {
		t.Fatalf("after prune: %d", len(runs))
	}
	if runs, _ := s.ListBackupRuns(ctx, "blog", 10); len(runs) != 1 {
		t.Fatalf("prune touched another site: %d", len(runs))
	}
}

func TestSiteBackupSettings(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	if err := s.SetSiteBackup(ctx, 99, `{}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing site: %v", err)
	}
	site, err := s.CreateSite(ctx, Site{Name: "shop", Type: SiteNode, SourceKind: SourceLocal, SourceLocation: `C:\src\shop`, Enabled: true}, PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.GetSiteBackup(ctx, site.ID); err != nil || v != "" {
		t.Fatalf("new site: %q %v", v, err)
	}
	if err := s.SetSiteBackup(ctx, site.ID, `{"keep":3}`); err != nil {
		t.Fatal(err)
	}
	// Saving the site again keeps its backup settings.
	site.HealthPath = "/health"
	if _, err := s.UpdateSite(ctx, site); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.GetSiteBackup(ctx, site.ID); v != `{"keep":3}` {
		t.Fatalf("got %q", v)
	}
}

// TestMigrationMovesDatabaseBackups: a store at version 9 with a database
// that has its own backup settings and history gets both on its site; a
// database kept after its site was deleted is left alone.
func TestMigrationMovesDatabaseBackups(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 9; i++ {
		if _, err := raw.ExecContext(ctx, migrations[i]); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 9`,
		`INSERT INTO sites(id, name, type, source_kind, source_location, port_base, port_count, created_at, updated_at) VALUES(1, 'my-shop', 'node', 'local', 'C:\src', 3100, 4, 1, 1)`,
		`INSERT INTO sites(id, name, type, source_kind, source_location, port_base, port_count, created_at, updated_at) VALUES(2, 'blog', 'node', 'local', 'C:\src2', 3104, 4, 1, 1)`,
		`INSERT INTO databases(name, site_id, env_key, password, created_at, backup) VALUES('my_shop', 1, 'DATABASE_URL', x'01', 1, '{"keep":5}')`,
		`INSERT INTO databases(name, site_id, env_key, password, created_at, backup) VALUES('old', NULL, 'DATABASE_URL', x'01', 1, '{"keep":2}')`,
		`INSERT INTO backup_runs(database, kind, status, started_at) VALUES('my_shop', 'scheduled', 'succeeded', 5)`,
		`INSERT INTO backup_runs(database, kind, status, started_at) VALUES('old', 'manual', 'succeeded', 6)`,
	} {
		if _, err := raw.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	raw.Close()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, _ := s.GetSiteBackup(ctx, 1); v != `{"keep":5}` {
		t.Fatalf("site settings %q", v)
	}
	if v, _ := s.GetSiteBackup(ctx, 2); v != "" {
		t.Fatalf("blog settings %q", v)
	}
	runs, _ := s.ListBackupRuns(ctx, "my-shop", 10)
	if len(runs) != 1 || runs[0].Database != "my_shop" || runs[0].Kind != "scheduled" {
		t.Fatalf("runs %+v", runs)
	}
	if last, err := s.LastBackupRun(ctx, ""); err != nil || last.Database != "old" {
		t.Fatalf("detached database's run %+v %v", last, err)
	}
	if d, _ := s.GetDatabase(ctx, "old"); d.Backup != `{"keep":2}` {
		t.Fatalf("detached database %+v", d)
	}
}
