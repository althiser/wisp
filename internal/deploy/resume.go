//go:build windows

package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"nextserver/internal/detect"
	"nextserver/internal/store"
)

// Trying a failed deploy again without building again (SPEC section 7,
// "Try again"). A deploy that fails after its build (the release command,
// the start, the health check or the swap) keeps its built release
// (status resumable) instead of deleting it. "Try again" deploys the same
// source; when nothing the build depends on changed (BuildInputs), it
// reuses that release and resumes at the step that failed: fetch, install
// and build (and a release command that had already run) are skipped.
// Otherwise it builds again and the log says why. A resumable release is
// deleted once a later deploy of the site starts without resuming it.

// afterBuild reports whether a failure at step leaves a built release.
func afterBuild(step string) bool {
	switch step {
	case StepRelease, StepStart, StepHealth, StepSwap:
		return true
	}
	return false
}

// BuildTimeKey reports whether the setting k is read at build time on a
// site of type t: every setting of a static site, NEXT_PUBLIC_* of a
// Next.js site, none of a Node site (docs/api.md 5.6, the same rule that
// makes a change need a rebuild rather than a restart).
func BuildTimeKey(t store.SiteType, k string) bool {
	switch t {
	case store.SiteStatic:
		return true
	case store.SiteNext:
		return strings.HasPrefix(k, "NEXT_PUBLIC_")
	}
	return false
}

// Build input names (ReleaseMeta.BuildInputs) and how the log names them.
var buildInputLabels = []struct{ key, label string }{
	{"install", "the install command"},
	{"build", "the build command"},
	{"root", "the app folder"},
	{"node", "the Node version"},
	{"packageManager", "the package manager"},
	{"legacyOpenSSL", "Older build tools"},
	{"env", "the settings the build reads"},
}

// buildInputs records what b's build depended on. Settings are hashed.
func (j *job) buildInputs(b *built) map[string]string {
	site := j.site
	env := map[string]string{}
	if b.env != nil {
		for _, kv := range b.env.Slice() {
			k, v, _ := strings.Cut(kv, "=")
			if BuildTimeKey(site.Type, k) && !strings.HasPrefix(strings.ToUpper(k), "NEXTSERVER_") {
				env[k] = v
			}
		}
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s\x00", k, env[k])
	}
	legacy := "off"
	if b.legacy {
		legacy = "on"
	}
	return map[string]string{
		"install":        site.Commands.Install,
		"build":          site.Commands.Build,
		"root":           fmt.Sprintf("%s|workspace=%v", site.RootDir, site.Workspace),
		"node":           b.ts.node.Version,
		"packageManager": b.rel.PackageManager,
		"legacyOpenSSL":  legacy,
		"env":            hex.EncodeToString(h.Sum(nil))[:16],
	}
}

// changedInputs names what differs between two BuildInputs ("" none).
func changedInputs(was, now map[string]string) string {
	var out []string
	for _, l := range buildInputLabels {
		if was[l.key] != now[l.key] {
			out = append(out, l.label)
		}
	}
	return strings.Join(out, ", ")
}

// retryOf checks that deployID is site's latest deploy and failed (or was
// cancelled), and returns what a retry needs: the deploy, its kept
// release and failed step when it is resumable, and its source (the same
// commit).
func (d *Deployer) retryOf(ctx context.Context, site store.Site, deployID int64) (*ResumeRef, SourceInfo, error) {
	dep, err := d.o.Store.GetDeploy(ctx, deployID)
	if err != nil || dep.SiteID != site.ID {
		return nil, SourceInfo{}, ErrNotRetryable
	}
	latest, err := d.o.Store.ListDeploys(ctx, site.ID, 1)
	if err != nil || len(latest) == 0 || latest[0].ID != dep.ID || dep.Trigger == store.TriggerRollback ||
		(dep.Status != store.DeployFailed && dep.Status != store.DeployCanceled) {
		return nil, SourceInfo{}, ErrNotRetryable
	}
	m := ParseMeta(dep.Meta)
	ref := &ResumeRef{DeployID: dep.ID, Number: dep.Number}
	if step, rel, ok := d.Resumable(ctx, dep, m); ok {
		ref.Step, ref.ReleaseID = step, rel
	}
	src := m.Source
	if src.Kind == "" {
		src = SourceInfoFor(site)
	}
	return ref, src, nil
}

// Resumable reports whether the finished deploy dep (with meta m) kept a
// built release a retry can resume from, and at which step.
func (d *Deployer) Resumable(ctx context.Context, dep store.Deploy, m Meta) (step string, releaseID int64, ok bool) {
	if dep.Status != store.DeployFailed || m.Error == nil || !afterBuild(m.Error.Step) || dep.ReleaseID == 0 {
		return "", 0, false
	}
	rel, err := d.o.Store.GetRelease(ctx, dep.ReleaseID)
	if err != nil || rel.Status != store.ReleaseResumable {
		return "", 0, false
	}
	if _, err := os.Stat(rel.Folder); err != nil {
		return "", 0, false
	}
	return m.Error.Step, rel.ID, true
}

// dropResumable deletes the site's resumable releases other than keep:
// a new deploy supersedes them.
func (j *job) dropResumable(keep int64) {
	ctx := context.Background()
	rels, err := j.d.o.Store.ListReleases(ctx, j.site.ID)
	if err != nil {
		return
	}
	for _, r := range rels {
		if r.Status != store.ReleaseResumable || r.ID == keep {
			continue
		}
		j.d.o.Store.SetReleaseStatus(ctx, r.ID, store.ReleaseFailed)
		if inUse(rels, r) {
			continue
		}
		if err := removeRelease(r.Folder); err == nil {
			j.sys("Removed the release kept for trying deploy #%d again.", ParseReleaseMeta(r.Meta).Number)
		}
	}
}

// inUse reports whether another kept release uses r's folder.
func inUse(rels []store.Release, r store.Release) bool {
	for _, o := range rels {
		if o.ID != r.ID && strings.EqualFold(o.Folder, r.Folder) && o.Status != store.ReleasePruned && o.Status != store.ReleaseFailed {
			return true
		}
	}
	return false
}

// tryResume prepares b from the retried deploy's kept release. It returns
// the step to resume at, or "" to build again (the log says why). An
// error is a check that failed (the release command can't find its
// scripts, ...): the deploy fails with it.
func (j *job) tryResume(ctx context.Context, b *built) (string, error) {
	d := j.d
	j.mu.Lock()
	ref := j.meta.RetryOf
	j.mu.Unlock()
	if ref == nil {
		return "", nil
	}
	if ref.ReleaseID == 0 || j.static {
		j.sys("Trying deploy #%d again: building again (it failed before its build finished).", ref.Number)
		return "", nil
	}
	again := func(why string, args ...any) (string, error) {
		j.sys("Trying deploy #%d again: building again, because "+why+".", append([]any{ref.Number}, args...)...)
		return "", nil
	}
	rel, err := d.o.Store.GetRelease(ctx, ref.ReleaseID)
	if err != nil || rel.Status != store.ReleaseResumable {
		return again("its built version is no longer kept")
	}
	if _, err := os.Stat(rel.Folder); err != nil {
		return again("its built version is no longer kept")
	}
	rm := ParseReleaseMeta(rel.Meta)
	if rm.BuildInputs == nil {
		return again("it recorded nothing about its build")
	}
	b.rel, b.rm = rel, rm
	b.project = projectDir(rel, rm.RootDir)
	b.top = b.project
	if rm.Workspace {
		b.top = rel.Folder
	}
	if err := j.prepareTools(ctx, b); err != nil {
		b.rel = store.Release{}
		var se *stepError
		if errors.As(err, &se) || ctx.Err() != nil {
			return "", err
		}
		return again("its tools could not be prepared (%v)", err)
	}
	if diff := changedInputs(rm.BuildInputs, j.buildInputs(b)); diff != "" {
		b.rel = store.Release{}
		return again("%s changed since", diff)
	}
	// The release's status stays building while this deploy uses it.
	if err := d.o.Store.SetReleaseStatus(ctx, rel.ID, store.ReleaseBuilding); err != nil {
		b.rel = store.Release{}
		return "", err
	}
	b.rel.Status = store.ReleaseBuilding
	b.built = true
	j.mu.Lock()
	j.meta.Source = rm.Source
	j.dep.ReleaseID = rel.ID
	if rm.Source.Commit != nil {
		j.dep.CommitSHA = rm.Source.Commit.SHA
	}
	r := *ref
	j.meta.ResumedFrom = &r
	j.mu.Unlock()
	// A failed health check or swap starts the new version again.
	step := ref.Step
	if step != StepRelease || strings.TrimSpace(j.site.Commands.Release) == "" || j.meta.Step(StepRelease) == nil {
		step = StepStart
	}
	j.sys("Trying deploy #%d again from its %s step: nothing the build depends on changed, so its built version is used again (%s).",
		ref.Number, step, rel.Ref)
	// The checks a fresh deploy makes before its build; the release
	// command only when it runs again.
	if err := j.placeCommandsFor(b, detect.Result{}, step == StepRelease); err != nil {
		return step, err
	}
	if err := j.checkTypeScriptFor(b, step == StepRelease); err != nil {
		return step, err
	}
	return step, nil
}

// skipSteps marks the steps before from as reused.
func (j *job) skipSteps(from string, number int64) {
	j.mu.Lock()
	for i := range j.meta.Steps {
		s := &j.meta.Steps[i]
		if s.Name == from {
			break
		}
		switch s.Name {
		case StepFetch, StepInstall, StepBuild, StepRelease:
			s.Status, s.Detail = StepSkipped, fmt.Sprintf("Reused from deploy #%d", number)
		}
	}
	j.mu.Unlock()
	j.publish()
}

// prepareTools resolves Node (and pnpm) and the build environment for b,
// as the install step does before running the install command.
func (j *job) prepareTools(ctx context.Context, b *built) error {
	d := j.d
	res, err := d.o.Tools.ResolveNodeVersion(ctx, b.project, j.site.NodeVersion)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fail(ErrToolDownloadFailed, "NextServer could not find a Node version matching the site's setting.", err)
	}
	ts, err := d.toolsFor(ctx, j.site.Name, res.Version, b.rm.PnpmVersion, d.o.OnToolProgress, func(s string) { j.sys("%s", s) })
	if err != nil {
		return err
	}
	b.ts = ts
	env, _, err := d.env(ctx, j.site, b.rel, ts)
	if err != nil {
		return err
	}
	b.env = env
	b.legacy = hasLegacyOpenSSL(env)
	return nil
}
