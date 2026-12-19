//go:build windows

package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wisp/internal/store"
)

// A restore keeps deploys out; a deploy keeps a restore out; Redis data is
// snapshotted and restored through the site's server; a site made from a
// backup is stopped and not deployed.
func TestEngineBackupSupport(t *testing.T) {
	en, w, _ := newRedisEnv(t)
	ctx := context.Background()
	_, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "queue", Source: SourceInput{Kind: "folder", Path: redisApp(t, "v1")}, Redis: true})
	if err != nil {
		t.Fatal(err)
	}
	// While the first deploy runs, a restore is refused.
	if _, err := en.e.BeginRestore(ctx, "queue"); code(err) != CodeInvalidState || !strings.Contains(err.Error(), "deployed") {
		t.Logf("deploy may have finished already: %v", err)
	}
	en.waitDeploy("queue", dep.ID)
	en.waitRedis("queue", func(r Redis) bool { return r.State == RedisRunning })

	end, err := en.e.BeginRestore(ctx, "queue")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := en.e.DeploySite(ctx, "queue"); code(err) != CodeInvalidState || !strings.Contains(err.Error(), "restored") {
		t.Fatalf("deploy during a restore: %v", err)
	}
	if _, err := en.e.BeginRestore(ctx, "queue"); code(err) != CodeInvalidState {
		t.Fatalf("second restore: %v", err)
	}
	end()
	_, d2, err := en.e.DeploySite(ctx, "queue")
	if err != nil {
		t.Fatalf("deploy after the restore: %v", err)
	}
	if _, err := en.e.BeginRestore(ctx, "queue"); code(err) != CodeInvalidState {
		t.Fatalf("restore during a deploy: %v", err)
	}
	en.waitDeploy("queue", d2.ID)

	// Snapshot and restore.
	dst := filepath.Join(t.TempDir(), "redis.rdb")
	ok, err := en.e.SnapshotRedis(ctx, "queue", dst)
	if b, _ := os.ReadFile(dst); err != nil || !ok || string(b) != "REDIS0012 queue" {
		t.Fatalf("snapshot %v %v %q", ok, err, b)
	}
	src := filepath.Join(t.TempDir(), "in.rdb")
	os.WriteFile(src, []byte("REDIS0012 restored"), 0o600)
	if err := en.e.RestoreRedis(ctx, "queue", src, 0); err != nil {
		t.Fatal(err)
	}
	en.waitRedis("queue", func(r Redis) bool { return r.State == RedisRunning })
	if b, _ := os.ReadFile(filepath.Join(en.l.SiteRedisDir("queue"), "data", "dump.rdb")); string(b) != "REDIS0012 restored" {
		t.Fatalf("data after restore %q", b)
	}
	w.mu.Lock()
	events := strings.Join(w.events, ",")
	w.mu.Unlock()
	if !strings.Contains(events, "redis stop queue,redis restore queue,redis start queue,redis stop queue,redis start queue") {
		t.Fatalf("events %s", events)
	}

	// A site from a backup: stopped, no deploy, a taken domain left out.
	en.e.UpdateSite(ctx, "queue", UpdateSiteRequest{Domains: &[]string{"queue.example.com"}})
	warn, err := en.e.CreateRestoredSite(ctx, "copy", RestoredSite{Type: "node", SourceKind: "github", SourceLocation: "acme/shop",
		SourceBranch: "main", TagPattern: "release-*",
		Install: "pnpm install", Start: "pnpm start", Domains: []string{"queue.example.com", "copy.example.com"},
		Background: []store.BackgroundProcess{{Name: "worker", Command: "node worker.js"}}})
	if err != nil || len(warn) != 1 || !strings.Contains(warn[0], "queue.example.com") {
		t.Fatalf("create %v %v", warn, err)
	}
	s, err := en.e.GetSite(ctx, "copy")
	if err != nil || s.State != StateStopped || s.ActiveDeploy != nil || len(s.Domains) != 1 {
		t.Fatalf("site %+v %v", s, err)
	}
	if s.Source.Branch != "main" || s.Source.TagPattern != "release-*" {
		t.Fatalf("restored source %+v", s.Source)
	}
	if _, err := en.e.CreateRestoredSite(ctx, "copy", RestoredSite{Type: "node", SourceKind: "local"}); code(err) != CodeNameTaken {
		t.Fatalf("taken: %v", err)
	}
}
