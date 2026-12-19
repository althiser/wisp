//go:build windows

package engine

import (
	"context"
	"database/sql"
	"testing"

	"wisp/internal/store"
)

func TestEnvPatchAndDatabaseMoveRollback(t *testing.T) {
	ctx := context.Background()
	en := newEnv(t, "")
	_, err := en.e.CreateRestoredSite(ctx, "shop", RestoredSite{
		Type: "node", SourceKind: "local", SourceLocation: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	site, err := en.st.GetSiteByName(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	original := map[string]string{"DB_URL": "original", "KEEP": "present"}
	if _, _, err := en.e.PatchEnv(ctx, site.Name, EnvPatch{Set: original}); err != nil {
		t.Fatal(err)
	}
	d := store.Database{Name: "shop", SiteID: site.ID, EnvKey: "DB_URL", Server: 17, Password: []byte("sealed")}
	if err := en.st.PutDatabase(ctx, d); err != nil {
		t.Fatal(err)
	}
	move := store.DatabaseMove{Source: d, Site: site.Name, From: 17, To: 18}
	// Force the final write to fail after the variable and database writes.
	db, err := sql.Open("sqlite", en.l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER fail_meta BEFORE UPDATE OF meta ON sites
		BEGIN SELECT RAISE(ABORT, 'metadata write failed'); END`); err != nil {
		t.Fatal(err)
	}
	patch := EnvPatch{Set: map[string]string{"DB_URL": "updated", "ADDED": "new"}, Delete: []string{"KEEP"}}
	if _, _, err := en.e.PatchEnv(ctx, site.Name, patch); err == nil {
		t.Fatal("environment update succeeded despite metadata failure")
	}
	if err := en.e.SetDatabaseVar(ctx, site.Name, site.ID, d.EnvKey, "moved", &move); err == nil {
		t.Fatal("move succeeded despite metadata failure")
	}
	got, err := en.e.Variables(ctx, site.Name)
	if err != nil || len(got) != 2 || got["DB_URL"] != "original" || got["KEEP"] != "present" {
		t.Fatalf("failed changes leaked into the environment: %v", err)
	}
	if current, err := en.st.GetDatabase(ctx, d.Name); err != nil || current.Server != 17 {
		t.Fatalf("database server after rollback: %d, %v", current.Server, err)
	}
	if old, err := en.st.ListOldDatabases(ctx); err != nil || len(old) != 0 {
		t.Fatalf("retained copies after rollback: %v, %v", old, err)
	}
	if _, err := db.Exec("DROP TRIGGER fail_meta"); err != nil {
		t.Fatal(err)
	}
	if err := en.e.SetDatabaseVar(ctx, site.Name, site.ID+1, d.EnvKey, "wrong site", nil); code(err) != CodeNotFound {
		t.Fatalf("stale site identity was accepted: %v", err)
	}
	if err := en.e.SetDatabaseVar(ctx, site.Name, site.ID, d.EnvKey, "moved", &move); err != nil {
		t.Fatal(err)
	}
	if v, err := en.e.RevealEnv(ctx, site.Name, d.EnvKey); err != nil || v != "moved" {
		t.Fatalf("new address missing after retry: %v", err)
	}
	if current, err := en.st.GetDatabase(ctx, d.Name); err != nil || current.Server != 18 {
		t.Fatalf("database server after retry: %d, %v", current.Server, err)
	}
	if old, err := en.st.ListOldDatabases(ctx); err != nil || len(old) != 1 || old[0].Server != 17 {
		t.Fatalf("retained copies after retry: %v, %v", old, err)
	}
}
