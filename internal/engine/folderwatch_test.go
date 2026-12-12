//go:build windows

package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFolderAutoDeployLifecycle(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for rel, content := range siteFiles("v1", false) {
		writeFile(rel, content)
	}
	writeFile(".gitignore", "ignored.txt\n")

	en := newEnvWith(t, "", func(o *Options) {
		o.FolderPollInterval = 30 * time.Millisecond
		o.FolderSettle = 60 * time.Millisecond
	})

	ctx := context.Background()
	s, d, err := en.e.CreateSite(ctx, CreateSiteRequest{
		Name:   "localapp",
		Source: SourceInput{Kind: "folder", Path: dir},
	})
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	if s.Config.AutoDeploy {
		t.Fatalf("expected folder auto-deploy off by default")
	}
	if s.AutoDeploy == nil || s.AutoDeploy.State != AutoDeployOff {
		t.Fatalf("expected AutoDeploy state off, got %+v", s.AutoDeploy)
	}
	if d := en.waitDeploy("localapp", d.ID); d.Status != "succeeded" {
		t.Fatalf("first deploy: %+v", d)
	}
	en.waitState("localapp", StateRunning)

	waitSite := func(what string, cond func(Site) bool) Site {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			cur, err := en.e.GetSite(ctx, "localapp")
			if err != nil {
				t.Fatal(err)
			}
			if cond(cur) {
				return cur
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s: %+v", what, cur)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	serving := func(want string) {
		t.Helper()
		if code, body := en.get("localapp.localhost", "/"); code != 200 || !strings.HasPrefix(body, want+"|") {
			t.Fatalf("serving %d %q, want %s", code, body, want)
		}
	}
	serving("v1")

	// Turn folder auto-deploy on: baseline is recorded without triggering a deploy.
	on := true
	s, err = en.e.UpdateSite(ctx, "localapp", UpdateSiteRequest{Config: ConfigInput{AutoDeploy: &on}})
	if err != nil {
		t.Fatalf("UpdateSite enable autoDeploy: %v", err)
	}
	if !s.Config.AutoDeploy || s.AutoDeploy == nil || s.AutoDeploy.State != AutoDeployOn {
		t.Fatalf("expected AutoDeploy on, got config=%v view=%+v", s.Config.AutoDeploy, s.AutoDeploy)
	}
	waitSite("first folder check", func(s Site) bool {
		return s.AutoDeploy != nil && !s.AutoDeploy.CheckedAt.IsZero()
	})
	// Ignored files must not trigger a deploy.
	writeFile("node_modules/x/index.js", "ignored")
	writeFile("debug.log", "ignored log")
	writeFile("ignored.txt", "gitignored")
	time.Sleep(200 * time.Millisecond)
	ds, _, err := en.e.ListDeploys(ctx, "localapp", 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 {
		t.Fatalf("expected only initial deploy after enabling + ignored edits, got %d deploys", len(ds))
	}

	// Editing a tracked file triggers an automatic deploy after settle.
	writeFile("page.txt", "v2-updated")
	waitSite("v2 deploy to finish", func(s Site) bool {
		return s.Release != nil && s.Release.Number == 2 && s.ActiveDeploy == nil
	})
	serving("v2-updated")
	ds, _, _ = en.e.ListDeploys(ctx, "localapp", 20, 0)
	if ds[0].Trigger != "push" {
		t.Fatalf("expected automatic deploy trigger 'push', got %q", ds[0].Trigger)
	}

	// A broken edit fails once, raises an alert, leaves v2 running, and does not loop.
	writeFile("broken.txt", "yes")
	s = waitSite("failed auto deploy alert", func(s Site) bool {
		return s.Alert != nil && s.ActiveDeploy == nil
	})
	serving("v2-updated")
	dsBefore, _, _ := en.e.ListDeploys(ctx, "localapp", 20, 0)
	time.Sleep(200 * time.Millisecond)
	dsAfter, _, _ := en.e.ListDeploys(ctx, "localapp", 20, 0)
	if len(dsAfter) != len(dsBefore) {
		t.Fatalf("failed folder deploy retried without new edits: %d -> %d", len(dsBefore), len(dsAfter))
	}

	// Fixing the folder triggers a new auto-deploy and clears the alert.
	if err := os.Remove(filepath.Join(dir, "broken.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile("page.txt", "v3-fixed")
	s = waitSite("v3 recovery deploy", func(s Site) bool {
		return s.Alert == nil && s.Release != nil && s.Release.Number >= 3 && s.ActiveDeploy == nil
	})
	serving("v3-fixed")

	// Turning auto-deploy off stops watching.
	off := false
	s, err = en.e.UpdateSite(ctx, "localapp", UpdateSiteRequest{Config: ConfigInput{AutoDeploy: &off}})
	if err != nil {
		t.Fatalf("UpdateSite disable autoDeploy: %v", err)
	}
	if s.Config.AutoDeploy || s.AutoDeploy == nil || s.AutoDeploy.State != AutoDeployOff {
		t.Fatalf("expected AutoDeploy off, got %+v", s.AutoDeploy)
	}
	writeFile("page.txt", "v4-not-watched")
	time.Sleep(200 * time.Millisecond)
	dsFinal, _, _ := en.e.ListDeploys(ctx, "localapp", 20, 0)
	if len(dsFinal) != len(dsAfter)+1 {
		t.Fatalf("expected no deploy after turning autoDeploy off, got %d", len(dsFinal))
	}
}

func TestLiveFolderRejectsAutoDeploy(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>hi</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	en := newEnvWith(t, "", func(o *Options) {
		o.FolderPollInterval = 30 * time.Millisecond
		o.FolderSettle = 30 * time.Millisecond
	})
	ctx := context.Background()
	on := true
	_, _, err := en.e.CreateSite(ctx, CreateSiteRequest{
		Name:   "livestatic",
		Source: SourceInput{Kind: "folder", Path: dir},
		Config: ConfigInput{LiveFolder: &on, AutoDeploy: &on},
	})
	if err == nil {
		t.Fatal("expected error when enabling both liveFolder and autoDeploy")
	}
}
