//go:build windows

package svc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/paths"
)

// Timing of SiteLauncher; tests may shorten them.
const (
	// WorkerStartTimeout bounds how long the SCM has to create a worker
	// process.
	WorkerStartTimeout = 30 * time.Second
	// WorkerStopTimeout bounds a worker's own stop before its process is
	// ended. Its trees are already gone by then (the main process ended
	// them), so this is short.
	WorkerStopTimeout = 15 * time.Second
)

// siteOps is what SiteLauncher needs from this package; tests replace it.
type siteOps interface {
	PrepareSite(l paths.Layout, site string, sid *windows.SID) error
	EnsureWorker(site, exe string) (bool, error)
	StartWorker(site, pipe string, timeout time.Duration) (uint32, error)
	StopWorker(site string, timeout time.Duration) error
	DeleteWorker(site string, timeout time.Duration) error
	ApplyRules(rules []Rule) error
	ListWorkers() ([]string, error)
	FindLeftovers() ([]Leftover, error)
	RemoveLeftover(lo Leftover) error
}

type realOps struct{}

func (realOps) PrepareSite(l paths.Layout, site string, sid *windows.SID) error {
	return PrepareSite(l, site, sid)
}
func (realOps) EnsureWorker(site, exe string) (bool, error) { return EnsureWorker(site, exe) }
func (realOps) StartWorker(site, pipe string, d time.Duration) (uint32, error) {
	return StartWorker(site, pipe, d)
}
func (realOps) StopWorker(site string, d time.Duration) error   { return StopWorker(site, d) }
func (realOps) DeleteWorker(site string, d time.Duration) error { return DeleteWorker(site, d) }
func (realOps) ApplyRules(rules []Rule) error                   { return ApplyRules(rules) }
func (realOps) ListWorkers() ([]string, error)                  { return ListWorkers() }
func (realOps) FindLeftovers() ([]Leftover, error)              { return FindLeftovers() }
func (realOps) RemoveLeftover(lo Leftover) error                { return removeLeftover(SystemProfiles{}, lo) }

// profileQueue is the part of ProfileCleaner SiteLauncher uses.
type profileQueue interface {
	Remove(sid, account string) error
	Forget(sid string) error
}

// SiteLauncher runs each site's worker as the site's own Windows service
// (a worker.Launcher for the control service). On a site's first launch in
// this process it creates the site's folders and applies [SitePlan], takes
// the site's account off the pending profile list (a site created again
// under a deleted site's name has the same account) and creates or repairs
// the site's service ([EnsureWorker]); every launch then stops a stale
// instance and starts the service with the pipe name as a start argument.
// [SiteLauncher.RemoveSite] undoes all of it when a site is deleted.
// It is safe for concurrent use.
type SiteLauncher struct {
	layout  paths.Layout
	exe     string
	cleaner profileQueue
	log     *slog.Logger
	ops     siteOps

	mu       sync.Mutex
	prepared map[string]bool
	locks    map[string]*sync.Mutex // per site: prepare, RemoveSite and Sweep
}

// NewSiteLauncher returns a launcher for the install root l, whose
// executable must be l.Root()\nextserver.exe (the site plan grants the site
// accounts read and execute on that file only). cleaner queues removed
// sites' profiles; log may be nil.
func NewSiteLauncher(l paths.Layout, cleaner *ProfileCleaner, log *slog.Logger) (*SiteLauncher, error) {
	exe := filepath.Join(l.Root(), ExeName)
	if _, err := os.Stat(exe); err != nil {
		return nil, fmt.Errorf("the site services run %s, which is missing: %w", exe, err)
	}
	if cleaner == nil {
		return nil, errors.New("site launcher: no profile cleaner")
	}
	return newSiteLauncher(l, exe, cleaner, log, realOps{}), nil
}

func newSiteLauncher(l paths.Layout, exe string, q profileQueue, log *slog.Logger, ops siteOps) *SiteLauncher {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &SiteLauncher{layout: l, exe: exe, cleaner: q, log: log, ops: ops, prepared: map[string]bool{}, locks: map[string]*sync.Mutex{}}
}

// Account returns the SID of the site's service account.
func (s *SiteLauncher) Account(site string) (*windows.SID, error) { return SiteSID(site) }

// Launch prepares the site on first use, then starts its service with
// "--pipe <pipe>" and returns the worker's process ID.
func (s *SiteLauncher) Launch(ctx context.Context, site, pipe string) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := s.prepare(site); err != nil {
		return 0, err
	}
	// A worker left running (by a previous control service that was ended
	// without stopping it) would make the start fail; it serves nobody.
	if err := s.ops.StopWorker(site, WorkerStopTimeout); err != nil {
		return 0, err
	}
	pid, err := s.ops.StartWorker(site, pipe, WorkerStartTimeout)
	if err != nil {
		if errors.Is(err, ErrNotAdmin) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			s.mu.Lock()
			delete(s.prepared, site)
			s.mu.Unlock()
		}
		return 0, err
	}
	s.log.Debug("site service started", "site", site, "pid", pid)
	return pid, nil
}

// lockSite serialises everything that creates or removes site's service
// and profile.
func (s *SiteLauncher) lockSite(site string) (unlock func()) {
	s.mu.Lock()
	l := s.locks[site]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[site] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (s *SiteLauncher) prepare(site string) error {
	defer s.lockSite(site)()
	s.mu.Lock()
	done := s.prepared[site]
	s.mu.Unlock()
	if done {
		return nil
	}
	sid, err := SiteSID(site)
	if err != nil {
		return err
	}
	if err := s.cleaner.Forget(sid.String()); err != nil {
		return err
	}
	t0 := time.Now()
	if err := s.ops.PrepareSite(s.layout, site, sid); err != nil {
		return fmt.Errorf("preparing the folder permissions of site %s: %w", site, err)
	}
	created, err := s.ops.EnsureWorker(site, s.exe)
	if err != nil {
		return err
	}
	if created {
		account, _ := WorkerAccount(site)
		s.log.Info("created site service", "site", site, "account", account, "ms", time.Since(t0).Milliseconds())
	}
	s.mu.Lock()
	s.prepared[site] = true
	s.mu.Unlock()
	return nil
}

// Stop stops the site's service (ending its process after
// WorkerStopTimeout). A missing or stopped service is a success.
func (s *SiteLauncher) Stop(site string) error {
	return s.ops.StopWorker(site, WorkerStopTimeout)
}

// RemoveSite undoes everything Launch set up for a deleted site: it stops
// and deletes the site's service, revokes the site account's entries on the
// root, sites\ and the executable, and queues the account's Windows profile
// for removal. The entry on the site's own folder is left alone: the caller
// deletes that folder next, and revoking an inherited grant would walk
// every file in it first. It continues past failures and returns them all.
func (s *SiteLauncher) RemoveSite(_ context.Context, site string) error {
	if _, err := WorkerServiceName(site); err != nil {
		return err
	}
	defer s.lockSite(site)()
	return s.removeSite(site)
}

func (s *SiteLauncher) removeSite(site string) error {
	sid, err := SiteSID(site)
	if err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.prepared, site)
	s.mu.Unlock()
	var errs []error
	if err := s.ops.DeleteWorker(site, WorkerStopTimeout); err != nil {
		errs = append(errs, err)
	}
	var rules []Rule
	for _, r := range RemoveSitePlan(s.layout, site, sid) {
		if r.Path != s.layout.SiteDir(site) {
			rules = append(rules, r)
		}
	}
	if err := s.ops.ApplyRules(rules); err != nil {
		errs = append(errs, err)
	}
	account, _ := WorkerAccount(site)
	if err := s.cleaner.Remove(sid.String(), account); err != nil {
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		s.log.Info("removed site service", "site", site, "account", account)
	}
	return errors.Join(errs...)
}

// Sweep removes what earlier runs left behind: the service of a site that
// is no longer in the store (a delete whose cleanup failed), as
// [SiteLauncher.RemoveSite] would, and site account profile folders whose
// service is gone ([FindLeftovers]), with their ProfileList entries. stored
// reports whether a site is in the store; nothing of such a site is touched,
// and a site that cannot be checked is kept. It makes one pass, logs
// failures at info level (the next service start tries again) and is meant
// to run in its own goroutine at service start.
func (s *SiteLauncher) Sweep(ctx context.Context, stored func(ctx context.Context, site string) (bool, error)) {
	keep := func(site string) bool {
		ok, err := stored(ctx, site)
		return ok || err != nil
	}
	workers, err := s.ops.ListWorkers()
	if err != nil {
		s.log.Info("leftover cleanup: could not list site services", "err", err)
	}
	for _, site := range workers {
		if ctx.Err() != nil {
			return
		}
		unlock := s.lockSite(site)
		if !keep(site) {
			if err := s.removeSite(site); err != nil {
				s.log.Info("leftover cleanup: site service not removed yet", "site", site, "err", err)
			}
		}
		unlock()
	}
	left, err := s.ops.FindLeftovers()
	if err != nil {
		s.log.Info("leftover cleanup: could not check every profile folder", "err", err)
	}
	for _, lo := range left {
		if ctx.Err() != nil {
			return
		}
		unlock := func() {}
		if lo.Site != "" {
			unlock = s.lockSite(lo.Site)
		}
		if lo.Site == "" || !keep(lo.Site) {
			if err := s.ops.RemoveLeftover(lo); err != nil {
				s.log.Info("leftover cleanup: profile folder not removed yet", "dir", lo.Dir, "err", err)
			} else {
				s.log.Info("removed leftover profile folder", "dir", lo.Dir, "sid", lo.SID)
			}
		}
		unlock()
	}
}
