//go:build windows

package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nextserver/internal/proc"
	"nextserver/internal/proc/proctest"
	"nextserver/internal/requirements"
)

// What an app needs (SPEC section 21), end to end in the engine: found on
// Add site, blocking what can't run on Windows unless marked Not needed,
// kept per site, re-read by the deploy, Install with winget through the
// command seam, and found programs' folders on the site's PATH.
func TestSiteRequirements(t *testing.T) {
	machine := t.TempDir() // the machine PATH: winget "installs" ffmpeg here
	winget := &proctest.Runner{Handle: func(spec proc.Spec) proctest.Result {
		os.WriteFile(filepath.Join(machine, "ffmpeg.exe"), nil, 0o644)
		return proctest.Result{Stdout: "Found FFmpeg [Gyan.FFmpeg]\nSuccessfully installed\n"}
	}}
	en := newEnvWith(t, "", func(o *Options) {
		o.Requirements = RequirementsDeps{
			Postgres:     func() (bool, int, int, []string) { return true, 18, 5432, []string{"pg_trgm", "plpgsql"} },
			MachinePath:  func() string { return machine },
			ProgramFiles: t.TempDir(),
			Winget: func() (string, []string, error) {
				return `C:\Program Files\WindowsApps\winget.exe`, []string{`SystemRoot=C:\Windows`}, nil
			},
			Runner: winget,
			Dial:   func(context.Context, string) bool { return false },
		}
	})
	ctx := context.Background()
	src := nextApp(t, "v1")
	writeFiles(t, src, map[string]string{
		"drizzle/0009_prices.sql": "CREATE EXTENSION IF NOT EXISTS timescaledb CASCADE;\n",
		"src/thumb.js":            "const cp = require('child_process');\ncp.spawn('ffmpeg', ['-i', 'a.mp4']);\n",
		"Dockerfile":              "FROM node:22\nRUN apt-get update && apt-get install -y inotify-tools\nCMD [\"npm\", \"start\"]\n",
	})

	in, err := en.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]requirements.Line{}
	for _, l := range in.Requirements {
		by[l.ID] = l
	}
	if l := by["extension:timescaledb"]; l.State != requirements.StateAnotherServer || l.Action == nil || l.Action.Kind != requirements.ActionUseServer {
		t.Fatalf("timescaledb %+v (have %+v)", l, in.Requirements)
	}
	if l := by["program:ffmpeg"]; l.State != requirements.StateInstall || l.Action.WingetID != "Gyan.FFmpeg" {
		t.Fatalf("ffmpeg %+v", l)
	}
	if l := by["package:inotify-tools"]; !l.Blocking {
		t.Fatalf("inotify-tools %+v", l)
	}

	// What can't run on Windows stops Add site, with the reason.
	req := CreateSiteRequest{Name: "deck", Source: SourceInput{Kind: "folder", Path: src}}
	if _, _, err := en.e.CreateSite(ctx, req); code(err) != CodeSourceProblem || !strings.Contains(AsError(err).Message, "inotify-tools") {
		t.Fatalf("create with a Linux-only package: %v", err)
	}
	req.NotNeeded = []string{"package:inotify-tools"}
	_, dep, err := en.e.CreateSite(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if d := en.waitDeploy("deck", dep.ID); d.Status != "succeeded" {
		t.Fatalf("deploy %+v", d)
	}
	lg, _ := en.e.DeployLog(ctx, "deck", dep.ID)
	var log strings.Builder
	for _, l := range lg.Lines {
		log.WriteString(l.Text + "\n")
	}
	if !strings.Contains(log.String(), "requirements of this app still need something") {
		t.Errorf("first deploy did not warn:\n%s", log.String())
	}

	v, err := en.e.SiteRequirements(ctx, "deck")
	if err != nil {
		t.Fatal(err)
	}
	by = map[string]requirements.Line{}
	for _, l := range v.Requirements {
		by[l.ID] = l
	}
	if by["package:inotify-tools"].State != requirements.StateNotNeeded || v.Blocking != 0 {
		t.Fatalf("acknowledged before the site existed: %+v", by["package:inotify-tools"])
	}
	if v.Open < 2 {
		t.Fatalf("open %d", v.Open)
	}

	// Install with winget: the exact command, through the runner.
	x, err := en.e.InstallRequirement(ctx, "program:ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	if x.Command != "winget install --id Gyan.FFmpeg --exact --silent --accept-package-agreements --accept-source-agreements --scope machine" {
		t.Fatalf("command %q", x.Command)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		xs := en.e.RequirementInstalls()
		if len(xs) == 1 && xs[0].State == "done" {
			if !strings.Contains(xs[0].Output, "Successfully installed") {
				t.Fatalf("output %q", xs[0].Output)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("install did not finish: %+v", xs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if calls := winget.Calls(); len(calls) != 1 || !strings.HasPrefix(calls[0], "winget install --id Gyan.FFmpeg --exact") {
		t.Fatalf("winget calls %q", calls)
	}
	if _, err := en.e.InstallRequirement(ctx, "extension:timescaledb"); code(err) != CodeInvalidState {
		t.Fatalf("install of a non-catalog requirement: %v", err)
	}

	// Check again: ffmpeg is found off the site's PATH, and its folder
	// joins the site's PATH.
	v, err = en.e.CheckSiteRequirements(ctx, "deck")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range v.Requirements {
		if l.ID == "program:ffmpeg" && (l.State != requirements.StateReady || l.Path != machine) {
			t.Fatalf("ffmpeg after install %+v", l)
		}
	}
	s, _ := en.e.getSite(ctx, "deck")
	if p := en.e.siteExtraPath(ctx, s.ID); len(p) != 1 || p[0] != machine {
		t.Fatalf("extra PATH %q", p)
	}

	// Not needed and Undo.
	if _, err := en.e.SetRequirementNotNeeded(ctx, "deck", "extension:timescaledb", true); err != nil {
		t.Fatal(err)
	}
	if _, err := en.e.SetRequirementNotNeeded(ctx, "deck", "program:nope", true); code(err) != CodeNotFound {
		t.Fatalf("unknown requirement: %v", err)
	}
	// Use another server writes the setting; the extension is then the
	// other server's.
	if _, err := en.e.SetRequirementNotNeeded(ctx, "deck", "extension:timescaledb", false); err != nil {
		t.Fatal(err)
	}
	v, err = en.e.UseAnotherServer(ctx, "deck", "extension:timescaledb", "postgres://app:pw@pg.corp.example:5432/deck", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range v.Requirements {
		if l.ID == "extension:timescaledb" && (l.State != requirements.StateReady || !strings.Contains(l.Found, "pg.corp.example:5432")) {
			t.Fatalf("timescaledb on another server %+v", l)
		}
	}

	// A new release with a new requirement: the deploy notes it.
	writeFiles(t, src, map[string]string{"src/convert.js": "const { execFile } = require('child_process');\nexecFile('magick', []);\n"})
	_, dep2, err := en.e.DeploySite(ctx, "deck")
	if err != nil {
		t.Fatal(err)
	}
	if d := en.waitDeploy("deck", dep2.ID); d.Status != "succeeded" {
		t.Fatalf("second deploy %+v", d)
	}
	lg, _ = en.e.DeployLog(ctx, "deck", dep2.ID)
	found := false
	for _, l := range lg.Lines {
		found = found || strings.Contains(l.Text, "newly found requirement: Needs magick.")
	}
	if !found {
		t.Errorf("second deploy did not note magick")
	}
}
