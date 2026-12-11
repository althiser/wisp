package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func newSite(name string) Site {
	return Site{Name: name, Type: SiteNext, SourceKind: SourceLocal, SourceLocation: `C:\src\` + name, Enabled: true}
}

func TestMigrationsIdempotentAndVersioned(t *testing.T) {
	ctx := context.Background()
	s, path := openTest(t)
	v, err := s.SchemaVersion(ctx)
	if err != nil || v != len(migrations) {
		t.Fatalf("version %d err %v, want %d", v, err, len(migrations))
	}
	s.Close()
	// Re-open: nothing to do, same version.
	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := s2.SchemaVersion(ctx); v != len(migrations) {
		t.Fatalf("reopen version %d", v)
	}
	// Pretend a newer NextServer wrote it: must refuse.
	if _, err := s2.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", len(migrations)+1)); err != nil {
		t.Fatal(err)
	}
	s2.Close()
	if s3, err := Open(ctx, path); err == nil {
		s3.Close()
		t.Fatal("expected refusal of newer schema")
	}
}

func TestSettings(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	if _, err := s.GetSetting(ctx, "proxy.port"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	must(t, s.SetSetting(ctx, "proxy.port", "80"))
	must(t, s.SetSetting(ctx, "proxy.port", "8080"))
	if v, err := s.GetSetting(ctx, "proxy.port"); err != nil || v != "8080" {
		t.Fatalf("got %q %v", v, err)
	}
	all, err := s.ListSettings(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("list %v %v", all, err)
	}
	must(t, s.DeleteSetting(ctx, "proxy.port"))
	must(t, s.DeleteSetting(ctx, "proxy.port"))
}

func TestSitesCRUDAndPorts(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	pr := PortRange{Min: 4000, Max: 4011, Block: 4}

	a, err := s.CreateSite(ctx, newSite("a"), pr)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == 0 || a.PortBase != 4000 || a.PortCount != 4 || a.HealthPath != "/" || a.DesiredState != DesiredStopped {
		t.Fatalf("unexpected site %+v", a)
	}
	b, err := s.CreateSite(ctx, newSite("b"), pr)
	if err != nil || b.PortBase != 4004 {
		t.Fatalf("b %+v %v", b, err)
	}
	if _, err := s.CreateSite(ctx, newSite("a"), pr); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: want ErrConflict, got %v", err)
	}
	// Explicit overlapping block is refused.
	o := newSite("o")
	o.PortBase, o.PortCount = 4002, 4
	if _, err := s.CreateSite(ctx, o, pr); !errors.Is(err, ErrConflict) {
		t.Fatalf("overlap: want ErrConflict, got %v", err)
	}
	c, err := s.CreateSite(ctx, newSite("c"), pr)
	if err != nil || c.PortBase != 4008 {
		t.Fatalf("c %+v %v", c, err)
	}
	if _, err := s.CreateSite(ctx, newSite("d"), pr); !errors.Is(err, ErrConflict) {
		t.Fatalf("range full: want ErrConflict, got %v", err)
	}
	// Freed block is reused.
	must(t, s.DeleteSite(ctx, b.ID))
	d, err := s.CreateSite(ctx, newSite("d"), pr)
	if err != nil || d.PortBase != 4004 {
		t.Fatalf("d %+v %v", d, err)
	}

	a.Commands = Commands{Install: "pnpm install", Build: "pnpm build", Start: "next start", Release: "pnpm db:migrate"}
	a.NodeVersion, a.SourceBranch, a.AutoDeploy, a.Type = "22", "main", true, SiteNode
	got, err := s.UpdateSite(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if got.Commands != a.Commands || got.NodeVersion != "22" || !got.AutoDeploy || got.Type != SiteNode || got.SourceBranch != "main" {
		t.Fatalf("update lost fields: %+v", got)
	}
	a.PortBase = 4004 // d's block
	if _, err := s.UpdateSite(ctx, a); !errors.Is(err, ErrConflict) {
		t.Fatalf("update overlap: want ErrConflict, got %v", err)
	}
	must(t, s.SetSiteDesiredState(ctx, got.ID, DesiredRunning))
	byName, err := s.GetSiteByName(ctx, "a")
	if err != nil || byName.DesiredState != DesiredRunning {
		t.Fatalf("%+v %v", byName, err)
	}
	if err := s.SetSiteDesiredState(ctx, 9999, DesiredRunning); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	list, err := s.ListSites(ctx)
	if err != nil || len(list) != 3 || list[0].Name != "a" {
		t.Fatalf("list %v %v", list, err)
	}
	if _, err := s.GetSite(ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	bad := newSite("bad")
	bad.Type = "php"
	if _, err := s.CreateSite(ctx, bad, pr); err == nil {
		t.Fatal("want error for bad type")
	}
}

func TestDomainsEnvReleasesDeploysEvents(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	site, err := s.CreateSite(ctx, newSite("blog"), PortRange{})
	if err != nil {
		t.Fatal(err)
	}

	// Domains.
	d, err := s.AddDomain(ctx, site.ID, " Blog.Example.COM. ")
	if err != nil || d.Hostname != "blog.example.com" {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := s.AddDomain(ctx, site.ID, "blog.example.com"); !errors.Is(err, ErrConflict) {
		t.Fatalf("want ErrConflict, got %v", err)
	}
	if _, err := s.AddDomain(ctx, 9999, "x.example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FK: want ErrNotFound, got %v", err)
	}
	if _, err := s.AddDomain(ctx, site.ID, "bad host"); err == nil {
		t.Fatal("want invalid hostname")
	}
	if f, err := s.FindDomain(ctx, "BLOG.example.com"); err != nil || f.SiteID != site.ID {
		t.Fatalf("%+v %v", f, err)
	}
	all, _ := s.ListAllDomains(ctx)
	if len(all) != 1 {
		t.Fatalf("domains %v", all)
	}

	// Env vars.
	must(t, s.SetEnvVar(ctx, site.ID, "API_KEY", []byte{1, 2, 3}))
	must(t, s.SetEnvVar(ctx, site.ID, "API_KEY", []byte{4, 5}))
	must(t, s.SetEnvVar(ctx, site.ID, "B", []byte{6}))
	vars, err := s.ListEnvVars(ctx, site.ID)
	if err != nil || len(vars) != 2 || vars[0].Key != "API_KEY" || string(vars[0].Ciphertext) != "\x04\x05" {
		t.Fatalf("%+v %v", vars, err)
	}
	must(t, s.ReplaceEnvVars(ctx, site.ID, map[string][]byte{"X": {9}}))
	vars, _ = s.ListEnvVars(ctx, site.ID)
	if len(vars) != 1 || vars[0].Key != "X" {
		t.Fatalf("replace: %+v", vars)
	}
	if err := s.SetEnvVar(ctx, site.ID, "A=B", nil); err == nil {
		t.Fatal("want invalid key")
	}
	must(t, s.DeleteEnvVar(ctx, site.ID, "X"))

	// Releases.
	r, err := s.CreateRelease(ctx, Release{SiteID: site.ID, Ref: "abc123", Folder: `C:\x\abc123`, NodeVersion: "v26.13.1", PackageManager: "pnpm@12.18.0"})
	if err != nil || r.Status != ReleaseBuilding {
		t.Fatalf("%+v %v", r, err)
	}
	must(t, s.SetReleaseStatus(ctx, r.ID, ReleaseActive))
	r2, _ := s.GetRelease(ctx, r.ID)
	if r2.Status != ReleaseActive || r2.ActivatedAt.IsZero() {
		t.Fatalf("%+v", r2)
	}
	must(t, s.SetSiteCurrentRelease(ctx, site.ID, r.ID))
	if st, _ := s.GetSite(ctx, site.ID); st.CurrentReleaseID != r.ID {
		t.Fatalf("current release %d", st.CurrentReleaseID)
	}

	// Deploys.
	dep, err := s.CreateDeploy(ctx, Deploy{SiteID: site.ID, Trigger: TriggerManual, LogPath: `C:\x\deploy-1.log`})
	if err != nil || dep.Status != DeployQueued {
		t.Fatalf("%+v %v", dep, err)
	}
	dep.Status, dep.Step, dep.ReleaseID, dep.StartedAt = DeployRunning, "build", r.ID, time.Now()
	must(t, s.UpdateDeploy(ctx, dep))
	n, err := s.FailInterruptedDeploys(ctx, "interrupted by restart")
	if err != nil || n != 1 {
		t.Fatalf("interrupted %d %v", n, err)
	}
	got, _ := s.GetDeploy(ctx, dep.ID)
	if got.Status != DeployFailed || got.Error == "" || got.FinishedAt.IsZero() || got.ReleaseID != r.ID || got.Step != "build" {
		t.Fatalf("%+v", got)
	}
	ds, _ := s.ListDeploys(ctx, site.ID, 0)
	if len(ds) != 1 {
		t.Fatalf("%v", ds)
	}

	// Events.
	for i := 0; i < 5; i++ {
		if _, err := s.AddEvent(ctx, Event{SiteID: site.ID, Kind: "site.started", Message: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddEvent(ctx, Event{Kind: "service.started", Level: "info", CreatedAt: time.Now().Add(-48 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	evs, err := s.ListEvents(ctx, EventFilter{SiteID: site.ID, Limit: 3})
	if err != nil || len(evs) != 3 || evs[0].Message != "4" {
		t.Fatalf("%+v %v", evs, err)
	}
	more, _ := s.ListEvents(ctx, EventFilter{SiteID: site.ID, BeforeID: evs[2].ID})
	if len(more) != 2 {
		t.Fatalf("paging: %+v", more)
	}
	pruned, err := s.PruneEvents(ctx, time.Now().Add(-24*time.Hour))
	if err != nil || pruned != 1 {
		t.Fatalf("pruned %d %v", pruned, err)
	}

	// Cascade on site delete; events survive without a site.
	must(t, s.DeleteSite(ctx, site.ID))
	if _, err := s.GetRelease(ctx, r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("release should cascade: %v", err)
	}
	if ds, _ := s.ListAllDomains(ctx); len(ds) != 0 {
		t.Fatalf("domains should cascade: %v", ds)
	}
	evs, _ = s.ListEvents(ctx, EventFilter{})
	if len(evs) != 5 || evs[0].SiteID != 0 {
		t.Fatalf("events after delete: %+v", evs)
	}
}

func TestConcurrentWriters(t *testing.T) {
	ctx := context.Background()
	s, path := openTest(t)
	// A second Store on the same file simulates another process.
	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st := s
			if i%2 == 1 {
				st = s2
			}
			site, err := st.CreateSite(ctx, newSite(fmt.Sprintf("s%d", i)), PortRange{Min: 5000, Max: 5999, Block: 2})
			if err != nil {
				errs <- err
				return
			}
			for j := 0; j < 10; j++ {
				if err := st.SetEnvVar(ctx, site.ID, fmt.Sprintf("K%d", j), []byte{byte(j)}); err != nil {
					errs <- err
					return
				}
				if _, err := st.AddEvent(ctx, Event{SiteID: site.ID, Kind: "x"}); err != nil {
					errs <- err
					return
				}
				if _, err := st.ListSites(ctx); err != nil {
					errs <- err
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	sites, _ := s.ListSites(ctx)
	if len(sites) != 32 {
		t.Fatalf("sites %d", len(sites))
	}
	seen := map[int]bool{}
	for _, st := range sites {
		if seen[st.PortBase] {
			t.Fatalf("duplicate port block %d", st.PortBase)
		}
		seen[st.PortBase] = true
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&n); err != nil || n != 320 {
		t.Fatalf("events %d %v", n, err)
	}
	var fk int
	if err := s.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys pragma %d %v", fk, err)
	}
	var mode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode %q %v", mode, err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
