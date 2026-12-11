//go:build windows

package worker

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/proc"
)

// removingLauncher is a ProcessLauncher that is also a SiteRemover.
type removingLauncher struct {
	*ProcessLauncher
	mu      sync.Mutex
	removed []string
	running []bool // was the site's worker still up when RemoveSite ran?
	r       *Runner
	err     error
}

func (l *removingLauncher) RemoveSite(_ context.Context, site string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.removed = append(l.removed, site)
	l.running = append(l.running, workerPID(l.r, site) != 0)
	return l.err
}

func TestRunnerRemoveSite(t *testing.T) {
	pl, err := NewProcessLauncher("")
	if err != nil {
		t.Fatal(err)
	}
	l := &removingLauncher{ProcessLauncher: pl, err: errors.New("service marked for deletion")}
	r, err := NewRunner(Config{Launcher: l, ConnectTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	l.r = r
	defer pl.Close()
	defer r.Close()
	if _, err := proc.Run(context.Background(), r, helperSpec(t, "blog", &lockedBuf{}, nil, "echo", "0")); err != nil {
		t.Fatal(err)
	}
	wpid := workerPID(r, "blog")
	if wpid == 0 {
		t.Fatal("no worker")
	}
	me, _ := currentUserSID()
	if sid, err := r.Account("blog"); err != nil || !sid.Equals(me) {
		t.Errorf("Account = %v, %v", sid, err)
	}
	err = r.RemoveSite(context.Background(), "blog")
	if err == nil || !strings.Contains(err.Error(), "marked for deletion") {
		t.Errorf("RemoveSite error = %v", err)
	}
	if len(l.removed) != 1 || l.removed[0] != "blog" || l.running[0] {
		t.Errorf("removed %v, worker running at removal %v", l.removed, l.running)
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, wpid)
	if err == nil {
		ev, _ := windows.WaitForSingleObject(h, 10000)
		windows.CloseHandle(h)
		if ev != windows.WAIT_OBJECT_0 {
			t.Error("the worker still runs after RemoveSite")
		}
	}
	// The site can be used again (a new site with the same name).
	if _, err := proc.Run(context.Background(), r, helperSpec(t, "blog", &lockedBuf{}, nil, "echo", "0")); err != nil {
		t.Fatalf("start after removal: %v", err)
	}
}
