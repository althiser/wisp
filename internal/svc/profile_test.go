//go:build windows

package svc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// fakeProfiles is a ProfileRemover over an in-memory set. failures[sid] is
// how many Delete calls fail (with failErr) before one succeeds; block, if
// set, makes Delete wait until it is closed.
type fakeProfiles struct {
	mu       sync.Mutex
	present  map[string]bool
	failures map[string]int
	failErr  error
	unloads  int
	deletes  int
	block    chan struct{}
}

func newFake(sids ...string) *fakeProfiles {
	f := &fakeProfiles{present: map[string]bool{}, failures: map[string]int{}, failErr: windows.ERROR_SHARING_VIOLATION}
	for _, s := range sids {
		f.present[s] = true
	}
	return f
}

func (f *fakeProfiles) Exists(sid string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.present[sid], nil
}

func (f *fakeProfiles) Delete(sid string) error {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	if f.failures[sid] > 0 {
		f.failures[sid]--
		return f.failErr
	}
	delete(f.present, sid)
	return nil
}

func (f *fakeProfiles) UnloadHives(string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unloads++
	return nil
}

func (f *fakeProfiles) state() (present, deletes, unloads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.present), f.deletes, f.unloads
}

var (
	sidA, _ = SiteSIDString("blog")
	sidB, _ = SiteSIDString("shop")
)

func newCleaner(t *testing.T, f ProfileRemover) (*ProfileCleaner, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data", "pending-profiles.json")
	c := NewProfileCleaner(path, f, nil)
	c.backoff = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}
	return c, path
}

func TestRemoveProfileOnce(t *testing.T) {
	f := newFake(sidA)
	if err := removeProfileOnce(f, sidB); err != nil {
		t.Errorf("absent profile: %v", err)
	}
	f.failures[sidA] = 1 // sharing violation, then unload and succeed
	if err := removeProfileOnce(f, sidA); err != nil {
		t.Errorf("after unload: %v", err)
	}
	if p, d, u := f.state(); p != 0 || d != 2 || u != 1 {
		t.Errorf("present %d deletes %d unloads %d", p, d, u)
	}
	f = newFake(sidA)
	f.failures[sidA] = 2
	if err := removeProfileOnce(f, sidA); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Errorf("still in use: %v", err)
	}
	f = newFake(sidA)
	f.failures[sidA], f.failErr = 5, windows.ERROR_ACCESS_DENIED
	if err := removeProfileOnce(f, sidA); err == nil {
		t.Error("access denied reported as success")
	}
	if _, _, u := f.state(); u != 0 {
		t.Error("hives unloaded for a non-sharing error")
	}
}

func TestRemoveNeverBlocks(t *testing.T) {
	f := newFake(sidA)
	f.block = make(chan struct{})
	c, _ := newCleaner(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { c.Run(ctx); close(stopped) }()
	defer func() { cancel(); close(f.block); <-stopped }()
	time.Sleep(20 * time.Millisecond) // Run is idle
	done := make(chan error, 1)
	go func() { done <- c.Remove(sidA, `NT SERVICE\NextServer-site-blog`) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Remove waited for Windows")
	}
	// A second Remove while an attempt is stuck also returns at once.
	go func() { done <- c.Remove(sidB, "") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Remove blocked behind a running attempt")
	}
	if p, err := c.Pending(); err != nil || len(p) != 2 {
		t.Errorf("Pending = %+v, %v", p, err)
	}
}

func TestPendingPersistsAndRetries(t *testing.T) {
	f := newFake(sidA, sidB)
	f.failures[sidA] = 7 // three runs of (delete, unload, delete) fail, the fourth works
	c, path := newCleaner(t, f)
	for i := 0; i < 2; i++ { // queueing twice keeps one entry
		if err := c.Remove(sidA, "blog"); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Remove("not-a-sid", ""); err == nil {
		t.Error("garbage SID queued")
	}
	// The list survives a restart of the service.
	c2 := NewProfileCleaner(path, f, nil)
	c2.backoff = c.backoff
	p, err := c2.Pending()
	if err != nil || len(p) != 1 || p[0].SID != sidA || p[0].Account != "blog" || p[0].Since.IsZero() {
		t.Fatalf("after restart: %+v, %v", p, err)
	}
	if n := c2.retryPending(); n != 1 {
		t.Errorf("retryPending = %d", n)
	}
	p, _ = c2.Pending()
	if len(p) != 1 || p[0].Attempts != 1 || p[0].LastError == "" {
		t.Errorf("after one failed attempt: %+v", p)
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { c2.Run(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()
	if err := c2.Remove(sidB, "shop"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if present, _, _ := f.state(); present == 0 {
			if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
				break
			}
		}
		if time.Now().After(deadline) {
			p, _ := c2.Pending()
			t.Fatalf("not cleaned: %+v", p)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, d, _ := f.state(); d > 12 {
		t.Errorf("%d delete calls: retries are not backing off", d)
	}
}

func TestBackoffIsHonoured(t *testing.T) {
	f := newFake(sidA)
	f.failures[sidA] = 1 << 30
	c, _ := newCleaner(t, f)
	c.backoff = []time.Duration{100 * time.Millisecond}
	if err := c.Remove(sidA, ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 450*time.Millisecond)
	defer cancel()
	c.Run(ctx) // returns when ctx ends
	// About five rounds of (delete, unload, delete): never a busy loop.
	if _, d, _ := f.state(); d < 4 || d > 14 {
		t.Errorf("%d delete calls in 450 ms with a 100 ms backoff", d)
	}
}

func TestDamagedListIsSetAside(t *testing.T) {
	f := newFake(sidA)
	c, path := newCleaner(t, f)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Pending(); err == nil {
		t.Error("damaged list read without error")
	}
	if err := c.Remove(sidA, ""); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path + ".damaged"); err != nil || string(b) != "{not json" {
		t.Errorf("damaged copy: %q, %v", b, err)
	}
	if p, err := c.Pending(); err != nil || len(p) != 1 {
		t.Errorf("Pending = %+v, %v", p, err)
	}
}

// The real remover reads the registry without elevation and finds no
// profile for an account that never existed.
func TestSystemProfilesExists(t *testing.T) {
	ok, err := SystemProfiles{}.Exists(ServiceSIDString("nextserver-test-never-existed"))
	if err != nil || ok {
		t.Errorf("Exists = %v, %v", ok, err)
	}
	ok, err = SystemProfiles{}.Exists("S-1-5-18") // LocalSystem always has one
	if err != nil || !ok {
		t.Errorf("Exists(SYSTEM) = %v, %v", ok, err)
	}
}

func TestForgetAndRetryNow(t *testing.T) {
	f := newFake(sidA, sidB)
	f.failures[sidA] = 1 << 30
	c, _ := newCleaner(t, f)
	c.Remove(sidA, "blog")
	c.Remove(sidB, "shop")
	if err := c.Forget(sidA); err != nil {
		t.Fatal(err)
	}
	if err := c.Forget(sidA); err != nil { // not pending: no error
		t.Fatal(err)
	}
	if n := c.RetryNow(); n != 0 {
		t.Errorf("RetryNow = %d, want 0 (A forgotten, B removed)", n)
	}
	if present, _, _ := f.state(); present != 1 {
		t.Errorf("present = %d: the forgotten profile must stay", present)
	}
}
