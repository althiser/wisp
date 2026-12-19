//go:build windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"wisp/internal/redis"
	"wisp/internal/store"
	"wisp/internal/tools"
)

// What whole-site backups (package backup, through package app) need from
// the engine: a lock that keeps deploys out during a restore, the site's
// Redis data, and a site made from a backup without a deploy.

// BeginRestore refuses deploys of the site until end is called. It is
// refused while a deploy of the site is queued or running, or another
// restore holds it.
func (e *Engine) BeginRestore(ctx context.Context, name string) (end func(), err error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return nil, err
	}
	if _, _, ok := e.dep.Active(s.ID); ok {
		return nil, errf(CodeInvalidState, "The site is being deployed. Restore when the deploy has finished.")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.restoring[name] {
		return nil, errf(CodeInvalidState, "The site is already being restored.")
	}
	e.restoring[name] = true
	return func() {
		e.mu.Lock()
		delete(e.restoring, name)
		e.mu.Unlock()
		e.notify.siteChanged(name, e.publishSite)
	}, nil
}

// restoringSite reports whether a restore holds the site.
func (e *Engine) restoringSite(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restoring[name]
}

// errRestoring is the refusal of a deploy during a restore.
func errRestoring() error {
	return errf(CodeInvalidState, "The site is being restored from a backup. Deploy when the restore has finished.")
}

// SnapshotRedis copies a fresh snapshot of the site's Redis data to dst.
// A running server saves first (BGSAVE, waited for); a stopped one already
// saved when it shut down. ok is false when the site's Redis is off or has
// never saved anything.
func (e *Engine) SnapshotRedis(ctx context.Context, name, dst string) (ok bool, err error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return false, err
	}
	rec, has, err := e.redisRecord(ctx, s.ID)
	if err != nil || !has || !rec.Enabled {
		return false, err
	}
	e.mu.Lock()
	inst := e.redisInst[name]
	e.mu.Unlock()
	if inst != nil && inst.Running() {
		if err := inst.Snapshot(ctx); err != nil {
			return false, fmt.Errorf("redis snapshot: %w", err)
		}
	}
	src := filepath.Join(redis.Config{Dir: e.layout.SiteRedisDir(name)}.DataDir(), "dump.rdb")
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return true, copyFile(src, dst)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// RestoreRedis replaces the site's Redis data with the snapshot src: Redis
// is stopped, its data replaced and it is started again. Redis is turned on
// for the site first if it is off (maxMemory, if not 0, is its cap).
func (e *Engine) RestoreRedis(ctx context.Context, name, src string, maxMemory int64) error {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return err
	}
	if s.Type == store.SiteStatic {
		return errf(CodeInvalidState, "A static site has no server code, so it can't use Redis.")
	}
	rt := e.redisTools()
	if rt == nil {
		return errf(CodeInvalidState, "Redis isn't available in this WISP.")
	}
	if !e.redisOn(ctx, s.ID) {
		mb := int(maxMemory >> 20)
		if mb != 0 && (mb < RedisMinMemoryMB || mb > RedisMaxMemoryMB) {
			mb = 0
		}
		if err := e.enableRedis(ctx, s, mb); err != nil {
			return err
		}
		e.markRedisPending(ctx, name)
	}
	r := e.redisRunOf(name)
	r.op.Lock()
	defer r.op.Unlock()
	e.stopRedisSession(name, r)
	// Resume supervision after the restore attempt. Instance.Restore rolls
	// back its data swap on failure.
	defer func() {
		r.update(func(r *redisRun) { r.err, r.crash, r.restarts = nil, nil, 0 })
		e.startRedisSession(name, r)
	}()
	build, ok := rt.InstalledRedis()
	if !ok {
		if build, err = rt.EnsureRedis(ctx, func(tools.Progress) {}); err != nil {
			return err
		}
	}
	inst, err := e.newRedisInstance(ctx, name, r, build)
	if err != nil {
		return err
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := inst.Restore(ctx, f); err != nil {
		return err
	}
	// Restore leaves it running; the supervised session takes over.
	if err := inst.Stop(ctx); err != nil && !errors.Is(err, redis.ErrForcedStop) {
		return err
	}
	e.log.Info("redis data restored from a backup", "site", name)
	return nil
}

// RestoredSite is a site's configuration from a backup (no secrets).
type RestoredSite struct {
	Type                                     string
	SourceKind, SourceLocation, SourceBranch string
	TagPattern                               string
	RootDir                                  string
	Workspace                                bool
	OutputDir, NodeVersion, HealthPath       string
	Install, Build, Start, Release           string
	ReleaseDir                               string
	Background                               []store.BackgroundProcess
	Domains                                  []string
	AutoDeploy, CopyAllFiles, LegacyOpenSSL  bool
	Standalone                               bool
	LiveFolder                               bool
}

// CreateRestoredSite makes a site called name from a backup's
// configuration without inspecting its source and without deploying: it is
// left stopped, and the user deploys it (after changing its source if that
// is not on this PC). Domains another site uses are left out (warnings).
func (e *Engine) CreateRestoredSite(ctx context.Context, name string, r RestoredSite) (warnings []string, err error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	if _, err := e.st.GetSiteByName(ctx, name); err == nil {
		return nil, fieldErr(CodeNameTaken, "name", "A site with this name already exists.")
	}
	switch store.SiteType(r.Type) {
	case store.SiteNext, store.SiteNode, store.SiteStatic:
	default:
		return nil, errf(CodeInvalidInput, "The backup's site type isn't known to this WISP.")
	}
	kind := store.SourceKind(r.SourceKind)
	switch kind {
	case store.SourceLocal, store.SourceGitHub, store.SourceGit:
	default:
		return nil, errf(CodeInvalidInput, "The backup's source isn't known to this WISP.")
	}
	tagPattern, err := tagPatternIn(SourceInput{TagPattern: r.TagPattern}, kind)
	if err != nil {
		return nil, err
	}
	s := store.Site{Name: name, Type: store.SiteType(r.Type), SourceKind: kind, SourceLocation: r.SourceLocation, SourceBranch: r.SourceBranch,
		TagPattern: tagPattern, RootDir: r.RootDir, Workspace: r.Workspace, OutputDir: r.OutputDir, NodeVersion: r.NodeVersion, HealthPath: r.HealthPath,
		Commands:   store.Commands{Install: r.Install, Build: r.Build, Start: r.Start, Release: r.Release, ReleaseDir: r.ReleaseDir},
		Background: r.Background, AutoDeploy: r.AutoDeploy && (kind == store.SourceGitHub || (kind == store.SourceLocal && !r.LiveFolder)), CopyAllFiles: r.CopyAllFiles, LegacyOpenSSL: r.LegacyOpenSSL,
		Standalone: r.Standalone && store.SiteType(r.Type) == store.SiteNext,
		// Only applies to a static site from a folder with no build
		// command (store.Site.ServesLive); its deploy checks the folder.
		LiveFolder: r.LiveFolder,
		Enabled:    true, DesiredState: store.DesiredStopped}
	if s.HealthPath == "" || !validHealthPath(s.HealthPath) {
		s.HealthPath = "/"
	}
	s.Meta = siteMeta{}.encode()
	unlock := e.lockSite(s.Name)
	defer unlock()
	if err := e.layout.EnsureSite(s.Name); err != nil {
		return nil, err
	}
	s, err = e.st.CreateSite(ctx, s, e.o.PortRange)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, fieldErr(CodeNameTaken, "name", "A site with this name already exists.")
		}
		return nil, err
	}
	cleanup := func(cause error) ([]string, error) {
		e.st.DeleteSite(context.Background(), s.ID)
		e.sup.Unregister(context.Background(), s.Name)
		return nil, cause
	}
	for _, d := range r.Domains {
		ok, err := e.validateDomains(ctx, s.ID, []string{d})
		if err != nil || len(ok) != 1 {
			warnings = append(warnings, d+" is used by another site, so it was left out.")
			continue
		}
		if _, err := e.st.AddDomain(ctx, s.ID, ok[0]); err != nil {
			warnings = append(warnings, d+" is used by another site, so it was left out.")
		}
	}
	if _, err := e.actionsKey(ctx, s.ID); err != nil {
		return cleanup(err)
	}
	if err := e.register(ctx, s); err != nil {
		return cleanup(err)
	}
	e.log.Info("site made from a backup", "site", name)
	e.notify.siteChanged(name, e.publishSite)
	return warnings, nil
}
