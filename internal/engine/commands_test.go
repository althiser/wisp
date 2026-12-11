//go:build windows

package engine

import (
	"context"
	"strings"
	"testing"
)

// Settings: a release command whose scripts are not where it runs is
// refused with the fix, the check endpoint says where it runs, and "save
// anyway" stores it.
func TestReleaseCommandSettingsCheck(t *testing.T) {
	en, _ := newBgEnv(t)
	ctx := context.Background()
	src := workerSource(t)
	writeFiles(t, src, map[string]string{
		"packages/db/package.json": `{"name":"@m/db","scripts":{"db:migrate":"node migrate.js","db:seed":"node seed.js"}}`,
	})
	_, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "mono", Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	if d := en.waitDeploy("mono", dep.ID); d.Status != "succeeded" {
		t.Fatalf("deploy %+v", d)
	}
	// Automatic folder: the one package defining the scripts.
	rc := "pnpm db:migrate && pnpm db:seed"
	s, err := en.e.UpdateSite(ctx, "mono", UpdateSiteRequest{Config: ConfigInput{ReleaseCommand: &rc}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Config.ReleaseFolder != nil || len(s.CommandChecks) != 1 {
		t.Fatalf("checks %+v folder %v", s.CommandChecks, s.Config.ReleaseFolder)
	}
	c := s.CommandChecks[0]
	if c.Problem != nil || c.Folder != "packages/db" || !c.Auto || c.Note == nil || *c.Note != "Runs in packages/db, where these scripts are defined." {
		t.Fatalf("check %+v", c)
	}
	// An explicit folder without them is refused, naming the fix.
	app := "apps/web"
	_, err = en.e.UpdateSite(ctx, "mono", UpdateSiteRequest{Config: ConfigInput{ReleaseFolder: &app}})
	e := AsError(err)
	if e == nil || e.Code != CodeInvalidInput || !strings.Contains(e.Fields["config.releaseCommand"], "which aren't scripts in apps/web's package.json; they're defined in packages/db.") {
		t.Fatalf("explicit folder: %v %+v", err, e)
	}
	checks, err := en.e.CheckCommands(ctx, "mono", CommandCheckRequest{ReleaseFolder: &app})
	if err != nil || len(checks) != 1 || checks[0].Problem == nil || checks[0].FixFolder == nil || *checks[0].FixFolder != "packages/db" {
		t.Fatalf("check endpoint %+v %v", checks, err)
	}
	// Not found anywhere; saved anyway when asked.
	bad := "pnpm db:wipe"
	if _, err := en.e.UpdateSite(ctx, "mono", UpdateSiteRequest{Config: ConfigInput{ReleaseCommand: &bad}}); code(err) != CodeInvalidInput {
		t.Fatalf("not found: %v", err)
	}
	no := false
	s, err = en.e.UpdateSite(ctx, "mono", UpdateSiteRequest{Config: ConfigInput{ReleaseCommand: &bad, CheckCommands: &no}})
	if err != nil || s.Config.ReleaseCommand == nil || *s.Config.ReleaseCommand != bad || s.CommandChecks[0].Problem == nil {
		t.Fatalf("save anyway: %+v %v", s.CommandChecks, err)
	}
	// The top folder, explicitly.
	top, good := ".", "pnpm db:migrate"
	if _, err := en.e.UpdateSite(ctx, "mono", UpdateSiteRequest{Config: ConfigInput{ReleaseCommand: &good, ReleaseFolder: &top}}); code(err) != CodeInvalidInput {
		t.Fatalf("top folder lacks it: %v", err)
	}
}
