//go:build windows

package deploy

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"nextserver/internal/store"
	"nextserver/internal/supervisor"
)

// Standalone fallback (SPEC section 7, "Next.js specifics"): a Next.js
// site starts with next start unless "Start from the standalone build" is
// on. When next start does not come up in a deploy (the start or health
// step fails) and the release's build made a standalone server, the deploy
// stops it, prepares the standalone server (.next/static and public next
// to server.js) and starts that once, with a full health check. If that
// works, the deploy succeeds and the site's setting is turned on, so later
// deploys and restarts start from the standalone build at once. If it
// fails too, the deploy fails with next start's failure and a note.
//
// Early switch: next start's health wait ends early, so the fallback does
// not double the wait, when the app has been answering for a while but
// only with errors: at least EarlySwitchAfter since the wait began and the
// last EarlySwitchErrors tries in a row answered 500 or more. A process
// that exits ends the wait at once anyway. The app's output is not used
// for the decision (Next's own "next start does not work with output:
// standalone" warning is expected and harmless).

// Early switch thresholds (see above; variables for tests).
var (
	EarlySwitchAfter  = 10 * time.Second
	EarlySwitchErrors = 3
)

// earlySwitch is the stop rule of next start's health wait when the
// standalone fallback is possible.
func earlySwitch(p supervisor.HealthProbe) bool {
	return p.Elapsed >= EarlySwitchAfter && p.Errors >= EarlySwitchErrors
}

// Log and message text of the fallback.
const (
	fallbackStartLine = "The app did not come up with next start (%s). The build also made a standalone server, so NextServer is starting the app from that once."
	fallbackWorked    = `The app started from its standalone build, so NextServer turned on "Start from the standalone build" for this site (site Settings, under Source) and will keep starting it that way.`
	fallbackFailed    = "The standalone server did not start either (%s)."
	fallbackNote      = " NextServer also tried starting it from the standalone build, which did not work either."
)

// standaloneFallback reports whether rel can fall back to its standalone
// server: a Next.js site with the detected start command whose setting is
// off, and a release whose build made one.
func (j *job) standaloneFallback(rel store.Release) bool {
	if j.site.Standalone || !standaloneEligible(j.site) {
		return false
	}
	rm := ParseReleaseMeta(rel.Meta)
	if rm.Standalone == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(rel.Folder, filepath.FromSlash(rm.Standalone)))
	return err == nil && fi.Mode().IsRegular()
}

// launchStandalone prepares rel's standalone server and starts it (the
// fallback's attempt). The override stays until forgetStandaloneTry.
func (j *job) launchStandalone(ctx context.Context, rel store.Release) (*supervisor.Instance, error) {
	rm := ParseReleaseMeta(rel.Meta)
	server := filepath.Join(rel.Folder, filepath.FromSlash(rm.Standalone))
	if err := prepareStandaloneAssets(projectDir(rel, rm.RootDir), server); err != nil {
		return nil, err
	}
	j.d.standaloneTry.Store(rel.ID, true)
	inst, err := j.d.o.Supervisor.Launch(ctx, j.site.Name, rel.ID)
	if err == nil && !inst.Standalone {
		// Launch could not use it after all; this is next start again.
		j.d.o.Supervisor.Discard(inst)
		return nil, errNotStandalone
	}
	return inst, err
}

type notStandaloneError struct{}

func (notStandaloneError) Error() string { return "the standalone server could not be prepared" }

var errNotStandalone error = notStandaloneError{}

func (j *job) forgetStandaloneTry(rel store.Release) { j.d.standaloneTry.Delete(rel.ID) }

// standaloneFromNowOn turns the site's setting on after a deploy that only
// came up from the standalone server.
func (j *job) standaloneFromNowOn(rel store.Release) {
	ctx := context.Background()
	s, err := j.d.o.Store.GetSite(ctx, j.site.ID)
	if err == nil && !s.Standalone {
		s.Standalone = true
		_, err = j.d.o.Store.UpdateSite(ctx, s)
	}
	if err != nil {
		// Keep the override so restarts of this release still use it.
		j.d.log.Warn("turn on start from the standalone build", "site", j.site.Name, "err", err)
	} else {
		j.forgetStandaloneTry(rel)
		j.site.Standalone = true
	}
	j.sys("%s", fallbackWorked)
}

// useStandalone reports whether Launch starts releaseID of site from its
// standalone server: a deploy's fallback decides for its release, else
// the site's setting.
func (d *Deployer) useStandalone(site store.Site, releaseID int64) bool {
	if v, ok := d.standaloneTry.Load(releaseID); ok {
		return v.(bool)
	}
	return site.Standalone
}
