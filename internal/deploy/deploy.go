//go:build windows

package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nextserver/internal/detect"
	"nextserver/internal/logs"
	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/source"
	"nextserver/internal/store"
	"nextserver/internal/supervisor"
	"nextserver/internal/tools"
)

// Errors returned by Enqueue and Cancel.
var (
	ErrInProgress    = errors.New("deploy: a deploy for this site is already queued or running")
	ErrNotCancelable = errors.New("deploy: the deploy can no longer be cancelled")
	ErrNoRelease     = errors.New("deploy: the release is not available")
	ErrClosed        = errors.New("deploy: the deployer is closed")
	// ErrNotRetryable: the deploy is not the site's latest, or it did not
	// fail.
	ErrNotRetryable = errors.New("deploy: only the latest deploy, when it failed or was cancelled, can be tried again")
)

// errShutdown is the cancel cause when the deployer closes.
var errShutdown = errors.New("NextServer is shutting down")

// errUserCancel is the cancel cause of Cancel.
var errUserCancel = errors.New("cancelled by the user")

// Options configure a Deployer.
type Options struct {
	Layout     paths.Layout
	Store      *store.Store
	Runner     proc.Runner
	Tools      Toolchain
	Sources    source.Fetcher
	Supervisor *supervisor.Supervisor
	Env        EnvSource
	Logger     *slog.Logger
	// OnDeploy is called after every change of a deploy (creation, queue
	// position, step, status). It must not block.
	OnDeploy func(d store.Deploy, m Meta)
	// OnFinished is called once when a deploy ends (any status).
	OnFinished func(d store.Deploy, m Meta)
	// OnToolProgress receives Node and pnpm download progress. It must not
	// block.
	OnToolProgress tools.ProgressFunc
	// OnFetched, if set, is called once a deploy's code is fetched and
	// detected, with the release folder (SPEC section 21: what the app
	// needs is re-read from each release). first is true on the site's
	// first deploy. The lines it returns go to the deploy log.
	OnFetched func(ctx context.Context, site store.Site, releaseDir string, det detect.Result, first bool) []string
	// DockerBuildCommand, if set, returns the build command the site's
	// Dockerfile used ("" when unknown), for the "Use Docker's command"
	// suggestion (SPEC section 21).
	DockerBuildCommand func(ctx context.Context, site store.Site) string
	// KeepReleases is how many recent releases prune keeps besides the
	// current one (default 3).
	KeepReleases int
	// HealthTimeout (60 s) and DrainTimeout (30 s, enforced by the
	// supervisor) bound those steps.
	HealthTimeout time.Duration
	// BackgroundSettle (10 s) is how long after starting new background
	// processes a deploy watches for one that exits at once.
	BackgroundSettle time.Duration
}

// Request asks for a deploy.
type Request struct {
	SiteID  int64
	Trigger store.DeployTrigger
	// RollbackTo, for TriggerRollback, is the release to re-activate.
	RollbackTo int64
	// FromRelease, for TriggerRedeploy, is the release whose source is
	// rebuilt (normally the current one).
	FromRelease int64
	// CommitSHA, for a GitHub site, pins the commit to deploy (auto-deploy:
	// the branch head the poller saw) instead of the branch head at fetch
	// time.
	CommitSHA string
	// Tag is the tag CommitSHA was taken from (a site following tags),
	// recorded with the deploy's source.
	Tag string
	// RetryOf tries the failed (or cancelled) deploy with this ID again:
	// the same source (the same commit), resuming after the build with its
	// kept release when nothing the build depends on changed (resume.go).
	// It must be the site's latest deploy.
	RetryOf int64
}

type job struct {
	d      *Deployer
	mu     sync.Mutex
	dep    store.Deploy
	meta   Meta
	site   store.Site
	static bool
	ctx    context.Context
	cancel context.CancelCauseFunc
	ready  chan struct{} // closed when the build slot is granted
	queued bool
	swap   atomic.Bool // swap started: no more cancelling
	done   chan struct{}
	log    *logs.Log
}

// Deployer runs deploys.
type Deployer struct {
	o   Options
	log *slog.Logger

	mu     sync.Mutex
	closed bool
	jobs   map[int64]*job // by deploy ID, live jobs
	bySite map[int64]*job
	queue  []*job // waiting for the build slot, in order
	busy   *job   // holds the build slot
	wg     sync.WaitGroup

	pnpmOK sync.Map // site + "\x00" + pnpm version -> true once pnpm --version passed
	// standaloneTry maps a release ID to whether Launch starts it from the
	// standalone server, overriding the site's setting (a deploy's
	// fallback; fallback.go).
	standaloneTry sync.Map
}

// New returns a Deployer.
func New(o Options) *Deployer {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.OnDeploy == nil {
		o.OnDeploy = func(store.Deploy, Meta) {}
	}
	if o.OnFinished == nil {
		o.OnFinished = func(store.Deploy, Meta) {}
	}
	if o.KeepReleases <= 0 {
		o.KeepReleases = 3
	}
	if o.HealthTimeout <= 0 {
		o.HealthTimeout = 60 * time.Second
	}
	if o.BackgroundSettle <= 0 {
		o.BackgroundSettle = 10 * time.Second
	}
	return &Deployer{o: o, log: o.Logger, jobs: map[int64]*job{}, bySite: map[int64]*job{}}
}

// StepsFor returns the step names a deploy of site with trigger runs.
// hadRelease says whether a release was serving at creation (for drain).
func StepsFor(site store.Site, trigger store.DeployTrigger, hadRelease bool) []string {
	static := site.Type == store.SiteStatic
	if trigger == store.TriggerRollback {
		if static {
			return []string{StepSwap}
		}
		s := []string{StepStart, StepHealth, StepSwap}
		if len(site.Background) > 0 {
			s = append(s, StepBackground)
		}
		if hadRelease {
			s = append(s, StepDrain)
		}
		return s
	}
	if site.ServesLive() {
		// Nothing is copied or built: the swap points the site at its
		// source folder (live.go).
		return []string{StepSwap}
	}
	s := []string{StepFetch, StepInstall}
	if site.Commands.Build != "" {
		s = append(s, StepBuild)
	}
	if static {
		return append(s, StepSwap, StepPrune)
	}
	if site.Commands.Release != "" {
		s = append(s, StepRelease)
	}
	s = append(s, StepStart, StepHealth, StepSwap)
	if len(site.Background) > 0 {
		s = append(s, StepBackground)
	}
	if hadRelease {
		s = append(s, StepDrain)
	}
	return append(s, StepPrune)
}

// SourceInfoFor describes a site's configured source.
func SourceInfoFor(site store.Site) SourceInfo {
	switch site.SourceKind {
	case store.SourceLocal:
		return SourceInfo{Kind: source.KindFolder, Path: site.SourceLocation}
	default:
		owner, repo, _ := strings.Cut(site.SourceLocation, "/")
		return SourceInfo{Kind: source.KindGitHub, Owner: owner, Repo: repo, URL: "https://github.com/" + site.SourceLocation, Branch: site.SourceBranch}
	}
}

// Enqueue creates a deploy (status queued, every step pending) and starts
// it. Rollbacks skip the build queue.
func (d *Deployer) Enqueue(ctx context.Context, req Request) (store.Deploy, Meta, error) {
	site, err := d.o.Store.GetSite(ctx, req.SiteID)
	if err != nil {
		return store.Deploy{}, Meta{}, err
	}
	meta := Meta{Source: SourceInfoFor(site)}
	switch req.Trigger {
	case store.TriggerRollback:
		if site.ServesLive() {
			// A live-folder site has no copies to go back to.
			return store.Deploy{}, Meta{}, ErrNoRelease
		}
		rel, err := d.o.Store.GetRelease(ctx, req.RollbackTo)
		if err != nil || rel.SiteID != site.ID || !Rollbackable(rel) {
			return store.Deploy{}, Meta{}, ErrNoRelease
		}
		rm := ParseReleaseMeta(rel.Meta)
		meta.RollbackOf = &RollbackRef{ReleaseID: rel.ID, Number: rm.Number}
		meta.Source = rm.Source
	case store.TriggerRedeploy:
		rel, err := d.o.Store.GetRelease(ctx, req.FromRelease)
		if err != nil || rel.SiteID != site.ID || rel.Status == store.ReleasePruned || rel.Status == store.ReleaseFailed {
			return store.Deploy{}, Meta{}, ErrNoRelease
		}
		// A live release has no files of its own (its folder is a
		// placeholder): rebuilding it is a fresh deploy of the source.
		if rm := ParseReleaseMeta(rel.Meta); rm.Live == "" {
			meta.FromRelease = rel.ID
			meta.Source = rm.Source
		}
	default:
		if req.CommitSHA != "" && meta.Source.Kind == source.KindGitHub {
			meta.Source.Commit = &source.Commit{SHA: req.CommitSHA}
			meta.Source.Tag = req.Tag
		}
	}
	if req.RetryOf != 0 && req.Trigger != store.TriggerRollback {
		ref, src, err := d.retryOf(ctx, site, req.RetryOf)
		if err != nil {
			return store.Deploy{}, Meta{}, err
		}
		meta.RetryOf, meta.Source = ref, src
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return store.Deploy{}, Meta{}, ErrClosed
	}
	if _, busy := d.bySite[site.ID]; busy {
		return store.Deploy{}, Meta{}, ErrInProgress
	}
	for _, name := range StepsFor(site, req.Trigger, site.CurrentReleaseID != 0) {
		meta.Steps = append(meta.Steps, Step{Name: name, Status: StepPending})
	}
	dep := store.Deploy{SiteID: site.ID, Trigger: req.Trigger, Status: store.DeployQueued, Meta: meta.encode()}
	if meta.RollbackOf != nil {
		dep.ReleaseID = meta.RollbackOf.ReleaseID
	}
	if meta.Source.Commit != nil {
		dep.CommitSHA = meta.Source.Commit.SHA
	}
	dep, err = d.o.Store.CreateDeploy(ctx, dep)
	if err != nil {
		return store.Deploy{}, Meta{}, err
	}
	dep.LogPath = d.o.Layout.DeployLog(site.Name, dep.ID)
	if err := d.o.Store.UpdateDeploy(ctx, dep); err != nil {
		return store.Deploy{}, Meta{}, err
	}
	jctx, cancel := context.WithCancelCause(context.Background())
	j := &job{d: d, dep: dep, meta: meta, site: site, static: site.Type == store.SiteStatic,
		ctx: jctx, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{})}
	// Open the log before the job is visible, so a follower that finds the
	// deploy live always finds its log.
	if l, lerr := logs.OpenDeploy(dep.LogPath); lerr == nil {
		j.log = l
	} else {
		d.log.Warn("open deploy log", "path", dep.LogPath, "err", lerr)
	}
	d.jobs[dep.ID] = j
	d.bySite[site.ID] = j
	if req.Trigger != store.TriggerRollback && !site.ServesLive() {
		// Rollbacks and live-folder deploys build nothing: they skip the
		// build queue.
		j.queued = true
		d.queue = append(d.queue, j)
	} else {
		close(j.ready)
	}
	d.wg.Add(1)
	go j.run()
	d.dispatchLocked()
	d.o.OnDeploy(dep, meta.Clone())
	return dep, meta.Clone(), nil
}

// Rollbackable reports whether rel can be re-activated by a rollback.
func Rollbackable(rel store.Release) bool {
	if ParseReleaseMeta(rel.Meta).Live != "" {
		// Served live from the source folder: there is no copy to restore.
		return false
	}
	switch rel.Status {
	case store.ReleaseReady, store.ReleaseRetired, store.ReleaseActive:
		_, err := os.Stat(rel.Folder)
		return err == nil
	}
	return false
}

// dispatchLocked hands the build slot to the first queued job. d.mu held.
func (d *Deployer) dispatchLocked() {
	if d.busy != nil || len(d.queue) == 0 {
		return
	}
	j := d.queue[0]
	d.queue = d.queue[1:]
	d.busy = j
	close(j.ready)
	// Everyone behind moved up one place.
	for _, q := range d.queue {
		go q.publish()
	}
}

// releaseSlot gives the build slot back. Safe to call more than once.
func (d *Deployer) releaseSlot(j *job) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.busy == j {
		d.busy = nil
		d.dispatchLocked()
	}
}

// QueuePosition is the 1-based place of a queued deploy waiting for the
// build slot, or 0.
func (d *Deployer) QueuePosition(deployID int64) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, j := range d.queue {
		if j.dep.ID == deployID {
			return i + 1
		}
	}
	return 0
}

// Active returns the live deploy of a site (queued or running).
func (d *Deployer) Active(siteID int64) (store.Deploy, Meta, bool) {
	d.mu.Lock()
	j := d.bySite[siteID]
	d.mu.Unlock()
	if j == nil {
		return store.Deploy{}, Meta{}, false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.dep, j.meta.Clone(), true
}

// Live returns a live deploy by ID.
func (d *Deployer) Live(deployID int64) (store.Deploy, Meta, bool) {
	d.mu.Lock()
	j := d.jobs[deployID]
	d.mu.Unlock()
	if j == nil {
		return store.Deploy{}, Meta{}, false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.dep, j.meta.Clone(), true
}

// Log returns the open log of a live deploy (nil if it is not live). It is
// closed when the deploy ends, which also closes its subscriptions.
func (d *Deployer) Log(deployID int64) *logs.Log {
	d.mu.Lock()
	j := d.jobs[deployID]
	d.mu.Unlock()
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.log
}

// Done returns a channel closed when the live deploy ends (nil if it is not
// live).
func (d *Deployer) Done(deployID int64) <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if j := d.jobs[deployID]; j != nil {
		return j.done
	}
	return nil
}

// Cancel cancels a queued deploy, or a running one before its swap, and
// waits (up to ctx) for it to end.
func (d *Deployer) Cancel(ctx context.Context, deployID int64) error {
	d.mu.Lock()
	j := d.jobs[deployID]
	if j == nil {
		d.mu.Unlock()
		return ErrNotCancelable
	}
	j.mu.Lock()
	if j.swap.Load() {
		j.mu.Unlock()
		d.mu.Unlock()
		return ErrNotCancelable
	}
	j.cancel(errUserCancel)
	j.mu.Unlock()
	for i, q := range d.queue {
		if q == j {
			d.queue = append(d.queue[:i:i], d.queue[i+1:]...)
			for _, rest := range d.queue[i:] {
				go rest.publish()
			}
			break
		}
	}
	d.mu.Unlock()
	select {
	case <-j.done:
	case <-ctx.Done():
	}
	return nil
}

// Close cancels every live deploy (they end failed with code interrupted)
// and waits for them, up to ctx.
func (d *Deployer) Close(ctx context.Context) error {
	d.mu.Lock()
	d.closed = true
	for _, j := range d.jobs {
		j.cancel(errShutdown)
	}
	d.mu.Unlock()
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Recover finishes deploys that a previous run left unfinished: their
// running step fails with code interrupted, half-built releases are marked
// failed and their folders and staging folders removed. Call it once at
// startup before Enqueue. It returns how many deploys it fixed.
func (d *Deployer) Recover(ctx context.Context) (int, error) {
	sites, err := d.o.Store.ListSites(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, site := range sites {
		deps, err := d.o.Store.ListDeploys(ctx, site.ID, 20)
		if err != nil {
			return n, err
		}
		for _, dep := range deps {
			m := ParseMeta(dep.Meta)
			unfinished := dep.Status == store.DeployQueued || dep.Status == store.DeployRunning || (dep.Meta != "" && !m.Finished)
			if !unfinished {
				continue
			}
			step := m.Running()
			for i := range m.Steps {
				if m.Steps[i].Status == StepRunning {
					m.Steps[i].Status, m.Steps[i].FinishedAt = StepFailed, time.Now().UTC()
				}
			}
			msg := "NextServer restarted during this deploy."
			if site.CurrentReleaseID != 0 {
				msg += " The previous version is still running."
			}
			m.Error = &ErrorInfo{Code: ErrInterrupted, Step: step, Message: msg}
			m.Finished = true
			dep.Status, dep.Error, dep.Meta = store.DeployFailed, msg, m.encode()
			if dep.FinishedAt.IsZero() {
				dep.FinishedAt = time.Now()
			}
			if err := d.o.Store.UpdateDeploy(ctx, dep); err != nil {
				return n, err
			}
			n++
		}
		rels, err := d.o.Store.ListReleases(ctx, site.ID)
		if err != nil {
			return n, err
		}
		for _, r := range rels {
			if r.Status == store.ReleaseBuilding {
				d.o.Store.SetReleaseStatus(ctx, r.ID, store.ReleaseFailed)
				if d.removableRelease(site.Name, r) {
					removeRelease(r.Folder)
				}
			}
		}
		if entries, err := os.ReadDir(d.o.Layout.ReleasesDir(site.Name)); err == nil {
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".tmp-") {
					removeAll(filepath.Join(d.o.Layout.ReleasesDir(site.Name), e.Name()))
				}
			}
		}
	}
	return n, nil
}

// removeRelease deletes a release folder and its file lists. os.RemoveAll
// deletes read-only files (shared assets) without clearing the read-only
// attribute, which the other releases' names of the same file keep.
func removeRelease(dir string) error {
	if dir == "" {
		return nil
	}
	err := removeAll(dir)
	os.Remove(source.ManifestPath(dir))
	os.Remove(source.TreeManifestPath(dir))
	return err
}

// removeAll deletes a folder, retrying briefly (a just-stopped process may
// still hold files open).
func removeAll(dir string) error {
	if dir == "" {
		return nil
	}
	var err error
	for i := 0; i < 10; i++ {
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}
		time.Sleep(time.Duration(100*(i+1)) * time.Millisecond)
	}
	return fmt.Errorf("remove %s: %w", dir, err)
}
