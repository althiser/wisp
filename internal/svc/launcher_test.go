//go:build windows

package svc

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/paths"
)

// fakeOps records every service and permission operation.
type fakeOps struct {
	mu       sync.Mutex
	calls    []string
	rules    []Rule
	running  map[string]bool
	startErr error
	stopErr  error
	pid      uint32
	workers  []string
	left     []Leftover
}

func (f *fakeOps) rec(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeOps) PrepareSite(_ paths.Layout, site string, sid *windows.SID) error {
	f.rec("prepare " + site + " " + sid.String())
	return nil
}
func (f *fakeOps) EnsureWorker(site, exe string) (bool, error) {
	f.rec("ensure " + site + " " + filepath.Base(exe))
	return true, nil
}
func (f *fakeOps) StartWorker(site, pipe string, _ time.Duration) (uint32, error) {
	f.rec("start " + site + " " + pipe)
	if f.startErr != nil {
		return 0, f.startErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running[site] {
		return 0, windows.ERROR_SERVICE_ALREADY_RUNNING
	}
	f.running[site] = true
	f.pid++
	return f.pid, nil
}
func (f *fakeOps) StopWorker(site string, _ time.Duration) error {
	f.rec("stop " + site)
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.running, site)
	return f.stopErr
}
func (f *fakeOps) DeleteWorker(site string, _ time.Duration) error {
	f.rec("delete " + site)
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.running, site)
	return nil
}
func (f *fakeOps) ApplyRules(rules []Rule) error {
	f.rec("rules")
	f.mu.Lock()
	f.rules = append(f.rules, rules...)
	f.mu.Unlock()
	return nil
}

func (f *fakeOps) ListWorkers() ([]string, error)     { return f.workers, nil }
func (f *fakeOps) FindLeftovers() ([]Leftover, error) { return f.left, nil }
func (f *fakeOps) RemoveLeftover(lo Leftover) error {
	f.rec("remove folder " + lo.Name)
	return nil
}

func (f *fakeOps) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

type fakeQueue struct {
	mu        sync.Mutex
	queued    map[string]string
	forgotten []string
}

func (q *fakeQueue) Remove(sid, account string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.queued[sid] = account
	return nil
}
func (q *fakeQueue) Forget(sid string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.queued, sid)
	q.forgotten = append(q.forgotten, sid)
	return nil
}

func newTestLauncher(t *testing.T) (*SiteLauncher, *fakeOps, *fakeQueue, paths.Layout) {
	t.Helper()
	l, err := paths.New(`C:\NextServerTest`)
	if err != nil {
		t.Fatal(err)
	}
	ops := &fakeOps{running: map[string]bool{}, pid: 100}
	q := &fakeQueue{queued: map[string]string{}}
	return newSiteLauncher(l, filepath.Join(l.Root(), ExeName), q, nil, ops), ops, q, l
}

func TestSiteLauncherFirstUseThenRelaunch(t *testing.T) {
	s, ops, q, _ := newTestLauncher(t)
	sid, _ := SiteSIDString("blog")
	if got, _ := s.Account("blog"); got.String() != sid {
		t.Errorf("Account = %s, want %s", got, sid)
	}
	pid, err := s.Launch(context.Background(), "blog", `\\.\pipe\p1`)
	if err != nil || pid != 101 {
		t.Fatalf("Launch = %d, %v", pid, err)
	}
	want := []string{"prepare blog " + sid, "ensure blog nextserver.exe", "stop blog", `start blog \\.\pipe\p1`}
	if got := ops.take(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("first launch:\n got %q\nwant %q", got, want)
	}
	if len(q.forgotten) != 1 || q.forgotten[0] != sid {
		t.Errorf("forgotten = %v", q.forgotten)
	}
	// A relaunch (worker lost, or the previous one still registered as
	// running) only stops and starts.
	pid, err = s.Launch(context.Background(), "blog", `\\.\pipe\p2`)
	if err != nil || pid != 102 {
		t.Fatalf("relaunch = %d, %v", pid, err)
	}
	if got := ops.take(); strings.Join(got, "|") != `stop blog|start blog \\.\pipe\p2` {
		t.Errorf("relaunch: %q", got)
	}
	if err := s.Stop("blog"); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop("blog"); err != nil { // idempotent
		t.Fatal(err)
	}
}

func TestSiteLauncherErrors(t *testing.T) {
	s, ops, _, _ := newTestLauncher(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Launch(ctx, "blog", `\\.\pipe\p`); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled launch: %v", err)
	}
	if len(ops.take()) != 0 {
		t.Error("a cancelled launch did something")
	}
	if _, err := s.Launch(context.Background(), "Bad Name", `\\.\pipe\p`); err == nil {
		t.Error("invalid site name launched")
	}
	ops.startErr = errors.New("service NextServer-site-blog stopped while starting")
	if _, err := s.Launch(context.Background(), "blog", `\\.\pipe\p`); err == nil || !strings.Contains(err.Error(), "stopped while starting") {
		t.Errorf("start failure: %v", err)
	}
}

func TestSiteLauncherRemoveSite(t *testing.T) {
	s, ops, q, l := newTestLauncher(t)
	if _, err := s.Launch(context.Background(), "shop", `\\.\pipe\p`); err != nil {
		t.Fatal(err)
	}
	ops.take()
	if err := s.RemoveSite(context.Background(), "shop"); err != nil {
		t.Fatal(err)
	}
	if got := ops.take(); strings.Join(got, "|") != "delete shop|rules" {
		t.Errorf("remove: %q", got)
	}
	sid, _ := SiteSIDString("shop")
	if q.queued[sid] != `NT SERVICE\NextServer-site-shop` {
		t.Errorf("profile not queued: %v", q.queued)
	}
	var paths []string
	for _, r := range ops.rules {
		if !r.Remove || r.SID.String() != sid {
			t.Errorf("rule %s is not a removal for shop", r)
		}
		paths = append(paths, r.Path)
	}
	want := []string{l.Root(), l.SitesDir(), filepath.Join(l.Root(), ExeName)}
	if strings.Join(paths, "|") != strings.Join(want, "|") {
		t.Errorf("removed rules on %q, want %q (not the site folder, which is deleted next)", paths, want)
	}
	// After removal the next launch prepares again (a new site, same name)
	// and takes the account off the pending list.
	if _, err := s.Launch(context.Background(), "shop", `\\.\pipe\p`); err != nil {
		t.Fatal(err)
	}
	if got := ops.take(); len(got) != 4 || !strings.HasPrefix(got[0], "prepare shop") {
		t.Errorf("launch after removal: %q", got)
	}
	if _, still := q.queued[sid]; still {
		t.Error("the re-created site's profile is still queued for removal")
	}
}

func TestNewSiteLauncherNeedsExe(t *testing.T) {
	l, _ := paths.New(t.TempDir())
	c := NewProfileCleaner(l.PendingProfiles(), newFake(), nil)
	if _, err := NewSiteLauncher(l, c, nil); err == nil || !strings.Contains(err.Error(), ExeName) {
		t.Errorf("missing exe: %v", err)
	}
}

func TestSiteLauncherSweep(t *testing.T) {
	s, ops, q, _ := newTestLauncher(t)
	// blog is in the store; old was deleted but its cleanup failed.
	ops.workers = []string{"blog", "old"}
	ops.left = []Leftover{
		{Name: "NextServer-site-blog", Service: "NextServer-site-blog", Site: "blog"},
		{Name: "NextServer-site-gone", Service: "NextServer-site-gone", Site: "gone"},
		{Name: "NextServer-site-gone.000", Service: "NextServer-site-gone"},
		// The PostgreSQL account's folder (its service is gone) has no site.
		{Name: "NextServer-postgres", Service: "NextServer-postgres"},
	}
	stored := func(_ context.Context, site string) (bool, error) { return site == "blog", nil }
	s.Sweep(context.Background(), stored)
	want := []string{"delete old", "rules", "remove folder NextServer-site-gone", "remove folder NextServer-site-gone.000", "remove folder NextServer-postgres"}
	if got := ops.take(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("sweep: got %q, want %q", got, want)
	}
	sid, _ := SiteSIDString("old")
	if _, ok := q.queued[sid]; !ok {
		t.Errorf("the leftover service's profile was not queued: %v", q.queued)
	}
	// A store that cannot be read keeps everything.
	s.Sweep(context.Background(), func(context.Context, string) (bool, error) { return false, errors.New("locked") })
	if got := ops.take(); strings.Join(got, "|") != "remove folder NextServer-site-gone.000|remove folder NextServer-postgres" {
		t.Errorf("sweep with a failing store: %q", got)
	}
}
