//go:build windows

package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"wisp/internal/detect"
	"wisp/internal/logs"
	"wisp/internal/proc"
	"wisp/internal/source"
	"wisp/internal/store"
	"wisp/internal/supervisor"
	"wisp/internal/tools"
)

// stepError is a step failure with a deploy error code and a sentence.
type stepError struct {
	code string
	msg  string
	err  error
	// output is what the new version printed last (start and health).
	output []string
	// unreachable is the service output says it could not reach.
	unreachable *Unreachable
	// missingPath is a Linux or Docker path the output says could not be
	// used.
	missingPath *MissingPath
	// nativeBuild says the install could not compile native modules.
	nativeBuild *NativeBuild
	// commandFix is the folder a release command or background process
	// finds its scripts in (preflight.go).
	commandFix *CommandFix
	// suggestions are what the output says (Suggest).
	suggestions []Suggestion
}

func (e *stepError) Error() string {
	if e.err != nil {
		// msg is a sentence; the cause follows in brackets for the log.
		return e.msg + " (" + e.err.Error() + ")"
	}
	return e.msg
}

func fail(code, msg string, err error) error { return &stepError{code: code, msg: msg, err: err} }

// publish saves the deploy and tells the listener.
func (j *job) publish() {
	j.mu.Lock()
	j.dep.Meta = j.meta.encode()
	if s := j.meta.Running(); s != "" {
		j.dep.Step = s
	}
	dep, meta := j.dep, j.meta.Clone()
	j.mu.Unlock()
	if err := j.d.o.Store.UpdateDeploy(context.Background(), dep); err != nil {
		j.d.log.Warn("save deploy", "deploy", dep.ID, "err", err)
	}
	j.d.o.OnDeploy(dep, meta)
}

func (j *job) sys(format string, args ...any) {
	if j.log != nil {
		j.log.WriteLine("sys", fmt.Sprintf(format, args...))
	}
}

func (j *job) setDetail(step, detail string) {
	j.mu.Lock()
	if s := j.meta.Step(step); s != nil {
		s.Detail = detail
	}
	j.mu.Unlock()
	j.publish()
}

// detailThrottle publishes progress at most every 500 ms.
type detailThrottle struct {
	j    *job
	step string
	mu   sync.Mutex
	last time.Time
}

func (t *detailThrottle) set(detail string, force bool) {
	t.mu.Lock()
	now := time.Now()
	if !force && now.Sub(t.last) < 500*time.Millisecond {
		t.mu.Unlock()
		return
	}
	t.last = now
	t.mu.Unlock()
	t.j.setDetail(t.step, detail)
}

// step runs fn as the named step (skipped if the deploy has no such step).
func (j *job) step(name string, fn func(ctx context.Context) error) error {
	j.mu.Lock()
	s := j.meta.Step(name)
	if s == nil {
		j.mu.Unlock()
		return nil
	}
	s.Status, s.StartedAt = StepRunning, time.Now().UTC()
	j.mu.Unlock()
	j.publish()
	title := j.stepTitle(name)
	j.sys("Step %s started.", title)
	err := fn(j.ctx)
	if err == nil && j.ctx.Err() != nil && name != StepSwap && name != StepBackground && name != StepDrain && name != StepPrune {
		err = context.Cause(j.ctx)
	}
	j.mu.Lock()
	s = j.meta.Step(name)
	s.FinishedAt = time.Now().UTC()
	switch {
	case err == nil:
		s.Status = StepSucceeded
	case j.ctx.Err() != nil && errors.Is(context.Cause(j.ctx), errUserCancel):
		s.Status = StepCancelled
	default:
		s.Status = StepFailed
	}
	status := s.Status
	j.mu.Unlock()
	j.publish()
	switch status {
	case StepSucceeded:
		j.sys("Step %s finished in %s.", title, s.FinishedAt.Sub(s.StartedAt).Round(time.Millisecond))
	case StepCancelled:
		j.sys("Step %s cancelled.", title)
	default:
		j.sys("Step %s failed: %v", title, err)
	}
	return err
}

// copiesFolder reports whether the fetch step copies a local folder.
func (j *job) copiesFolder() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.meta.Source.Kind == source.KindFolder
}

// stepTitle names a step in the log: the fetch step of a local-folder
// source is "copy files" (the UI says "Copy files").
func (j *job) stepTitle(name string) string {
	if name == StepFetch && j.copiesFolder() {
		return "copy files"
	}
	return name
}

// run is the job's goroutine.
func (j *job) run() {
	d := j.d
	defer d.wg.Done()
	defer close(j.done)
	defer d.releaseSlot(j)
	// Log closure tells followers the deploy is over. Retire the job
	// first so an immediate follow or redeploy sees the completed state.
	if j.log != nil {
		defer j.log.Close()
	}
	defer func() {
		d.mu.Lock()
		delete(d.jobs, j.dep.ID)
		if d.bySite[j.site.ID] == j {
			delete(d.bySite, j.site.ID)
		}
		d.mu.Unlock()
	}()

	var err error
	j.sys("Deploy #%d of %s (%s).", j.dep.Number, j.site.Name, j.dep.Trigger)

	// Wait for the build slot.
	if j.queued {
		select {
		case <-j.ready:
		case <-j.ctx.Done():
		}
	}
	if j.ctx.Err() != nil {
		j.finish(context.Cause(j.ctx), "")
		return
	}
	j.mu.Lock()
	j.dep.Status, j.dep.StartedAt = store.DeployRunning, time.Now()
	j.meta.BuildStartedAt = time.Now().UTC()
	j.mu.Unlock()
	j.publish()

	if j.dep.Trigger == store.TriggerRollback {
		err = j.rollback()
	} else if j.site.ServesLive() {
		err = j.deployLive()
	} else {
		err = j.deploy()
	}
	j.finish(err, j.lastStep())
}

func (j *job) lastStep() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, s := range j.meta.Steps {
		if s.Status == StepFailed || s.Status == StepCancelled {
			return s.Name
		}
	}
	return ""
}

// finish records the outcome.
func (j *job) finish(err error, step string) {
	d := j.d
	j.mu.Lock()
	j.dep.FinishedAt = time.Now()
	switch {
	case err == nil:
		j.dep.Status, j.dep.Error = store.DeploySucceeded, ""
	case errors.Is(err, errUserCancel) || (j.ctx.Err() != nil && errors.Is(context.Cause(j.ctx), errUserCancel)):
		j.dep.Status, j.dep.Error = store.DeployCanceled, ""
	default:
		code, msg := ErrInterrupted, "WISP stopped during this deploy."
		var se *stepError
		var output []string
		var unreachable *Unreachable
		var missing *MissingPath
		var native *NativeBuild
		var fix *CommandFix
		var suggestions []Suggestion
		if errors.As(err, &se) {
			code, msg, output, unreachable, missing, native, fix = se.code, se.msg, se.output, se.unreachable, se.missingPath, se.nativeBuild, se.commandFix
			suggestions = se.suggestions
		} else if !errors.Is(err, errShutdown) {
			code, msg = stepCode(step), stepMessage(step)
		}
		if j.site.CurrentReleaseID != 0 && step != StepBackground && step != StepDrain && step != StepPrune {
			msg += " The previous version is still running."
		}
		j.meta.Error = &ErrorInfo{Code: code, Step: step, Message: msg, Output: output, Unreachable: unreachable, MissingPath: missing, NativeBuild: native, CommandFix: fix,
			Suggestions: suggestions}
		j.dep.Status, j.dep.Error = store.DeployFailed, msg
		if step != "" {
			j.dep.Step = step
		}
	}
	j.meta.Finished = true
	j.mu.Unlock()
	switch j.dep.Status {
	case store.DeploySucceeded:
		j.sys("Deploy succeeded.")
	case store.DeployCanceled:
		j.sys("Deploy cancelled.")
	default:
		j.sys("Deploy failed: %v", err)
	}
	j.publish()
	j.mu.Lock()
	dep, meta := j.dep, j.meta.Clone()
	j.mu.Unlock()
	d.o.OnFinished(dep, meta)
}

func stepCode(step string) string {
	switch step {
	case StepFetch:
		return ErrFetchFailed
	case StepInstall:
		return ErrInstallFailed
	case StepBuild:
		return ErrBuildFailed
	case StepRelease:
		return ErrReleaseFailed
	case StepStart:
		return ErrStartFailed
	case StepHealth:
		return ErrHealthFailed
	case StepSwap:
		return ErrSwapFailed
	}
	return ErrInterrupted
}

func stepMessage(step string) string {
	switch step {
	case StepFetch:
		return "The code could not be fetched."
	case StepInstall:
		return "Installing the dependencies failed."
	case StepBuild:
		return "The build failed."
	case StepRelease:
		return "The release command failed."
	case StepStart:
		return "The new version could not be started."
	case StepHealth:
		return "The new version did not pass its health check."
	case StepSwap:
		return "Switching to the new version failed."
	}
	return "The deploy failed."
}

// ---- the build pipeline ----

type built struct {
	rel     store.Release
	rm      ReleaseMeta
	project string // the app folder (package.json): start, release and output
	top     string // where install and build run: the release top for a workspace app, else project
	ts      toolset
	env     *proc.Env
	// readOnly counts the release's read-only asset files (local-folder
	// copies share them with other releases).
	readOnly int
	// fetched and installed are the release's state after the fetch and
	// the install step (only kept while readOnly > 0), and recovered is
	// set once the deploy made its files writable (recover.go).
	fetched, installed releaseState
	recovered          bool
	// legacy is set once the build environment has Node's legacy OpenSSL
	// provider (the site's setting, or the retry in recover.go).
	legacy bool
	// ws and look read the release's workspace and package scripts;
	// releaseDir is the folder the release command runs in (releaseRel
	// relative to the release top), chosen by preflight.go.
	ws         *detect.Workspace
	look       detect.ScriptLookup
	releaseDir string
	releaseRel string
	// built is set once the build step succeeded (or a resumed deploy
	// reuses a built release).
	built bool
}

func (j *job) deploy() error {
	d := j.d
	var b built
	// The candidate release is failed and removed unless it went live, or
	// it was built and the deploy failed after the build: then it is kept
	// for "Try again" (resume.go).
	live := false
	defer func() {
		if b.rel.ID == 0 || live {
			return
		}
		cancelled := j.ctx.Err() != nil && errors.Is(context.Cause(j.ctx), errUserCancel)
		if b.built && !cancelled && !j.static && afterBuild(j.lastStep()) {
			d.o.Store.SetReleaseStatus(context.Background(), b.rel.ID, store.ReleaseResumable)
			return
		}
		d.o.Store.SetReleaseStatus(context.Background(), b.rel.ID, store.ReleaseFailed)
		go removeRelease(b.rel.Folder)
	}()
	from, err := j.tryResume(j.ctx, &b)
	j.mu.Lock()
	keep := int64(0)
	if j.meta.ResumedFrom != nil {
		keep = j.meta.ResumedFrom.ReleaseID
	}
	j.mu.Unlock()
	j.dropResumable(keep)
	if err != nil {
		// Resuming failed a check (from is set: the release command or a
		// background process can't find its scripts) or could not prepare
		// the tools: report it on the step it would have run.
		if from == "" {
			from = StepInstall
		}
		j.skipSteps(from, j.meta.RetryOf.Number)
		return j.step(from, func(ctx context.Context) error { return err })
	}
	if from != "" {
		j.skipSteps(from, j.meta.ResumedFrom.Number)
		return j.afterBuild(&b, from, &live)
	}
	if err := j.step(StepFetch, func(ctx context.Context) error { return j.fetch(ctx, &b) }); err != nil {
		return err
	}
	hasBuild := j.site.Commands.Build != ""
	if err := j.step(StepInstall, func(ctx context.Context) error {
		return j.withRecovery(ctx, &b, StepInstall, func(ctx context.Context) error {
			if err := j.install(ctx, &b); err != nil {
				return err
			}
			if !hasBuild {
				return j.checkOutput(&b)
			}
			return nil
		})
	}); err != nil {
		return err
	}
	if b.readOnly > 0 {
		b.installed, _ = snapshot(b.rel.Folder)
	}
	if err := j.step(StepBuild, func(ctx context.Context) error {
		if err := j.withRecovery(ctx, &b, StepBuild, func(ctx context.Context) error { return j.build(ctx, &b) }); err != nil {
			return err
		}
		j.prepareStandalone(&b)
		return nil
	}); err != nil {
		return err
	}
	// Built: record what the build depended on, so a retry after a later
	// failure can resume without building again.
	b.built = true
	b.rm.BuildInputs = j.buildInputs(&b)
	b.rel.Meta = b.rm.encode()
	if err := d.o.Store.UpdateRelease(context.Background(), b.rel); err != nil {
		d.log.Warn("save build inputs", "release", b.rel.ID, "err", err)
	}
	return j.afterBuild(&b, StepRelease, &live)
}

// afterBuild runs the steps from the release command (from: release, or a
// later step a resumed deploy starts at) to the end.
func (j *job) afterBuild(b0 *built, from string, live *bool) error {
	d := j.d
	b := *b0
	defer func() { *b0 = b }()
	if from == StepRelease {
		if err := j.step(StepRelease, func(ctx context.Context) error {
			return j.withRecovery(ctx, &b, StepRelease, func(ctx context.Context) error {
				return j.runCommand(ctx, &b, b.env, b.releaseDir, StepRelease, j.site.Commands.Release, ErrReleaseFailed, "The release command failed.")
			})
		}); err != nil {
			return err
		}
	}
	// Built: free the build slot for the next deploy.
	b.rel.Status = store.ReleaseReady
	d.o.Store.SetReleaseStatus(context.Background(), b.rel.ID, store.ReleaseReady)
	d.releaseSlot(j)

	if j.static {
		out := filepath.Join(b.project, filepath.FromSlash(b.rm.OutputDir))
		if err := j.step(StepSwap, func(ctx context.Context) error { return j.swapStatic(ctx, b.rel, out) }); err != nil {
			return err
		}
		*live = true
		j.step(StepPrune, func(ctx context.Context) error { return j.prune(context.Background()) })
		return nil
	}
	inst, err := j.startAndCheck(b.rel)
	if err != nil {
		return err
	}
	old, err := j.swapProcess(b.rel, inst)
	if err != nil {
		return err
	}
	*live = true
	bgAt := j.background(b.rel)
	j.drain(old)
	j.settle(bgAt)
	j.step(StepPrune, func(ctx context.Context) error { return j.prune(context.Background()) })
	return nil
}

// background runs the background step after a swap: the old background
// processes are stopped and waited for, then the new release's are
// started, so two copies of one never run at once (SPEC section 7). It
// returns when the new ones were started (zero if the step does not apply).
func (j *job) background(rel store.Release) time.Time {
	d := j.d
	j.mu.Lock()
	has := j.meta.Step(StepBackground) != nil
	j.mu.Unlock()
	if !has {
		return time.Time{}
	}
	var startedAt time.Time
	j.step(StepBackground, func(ctx context.Context) error {
		names := backgroundNames(j.site)
		j.setDetail(StepBackground, "Stopping "+strings.Join(names, ", "))
		t0 := time.Now()
		if err := d.o.Supervisor.StopBackground(j.site.Name); err != nil {
			return err
		}
		stopped := time.Now()
		j.setDetail(StepBackground, "Starting "+strings.Join(names, ", "))
		if err := d.o.Supervisor.StartBackground(j.site.Name, rel.ID); err != nil {
			return err
		}
		startedAt = time.Now()
		j.sys("Background processes paused for %s (old ones stopped in %s, new ones started %s later).",
			startedAt.Sub(t0).Round(time.Millisecond), stopped.Sub(t0).Round(time.Millisecond), startedAt.Sub(stopped).Round(time.Millisecond))
		j.setDetail(StepBackground, "")
		return nil
	})
	return startedAt
}

// settle waits until BackgroundSettle has passed since the new background
// processes started (overlapping the drain) and notes any that exited in
// that time. The deploy still succeeds; the site shows a warning.
func (j *job) settle(startedAt time.Time) {
	if startedAt.IsZero() {
		return
	}
	d := j.d
	if wait := time.Until(startedAt.Add(d.o.BackgroundSettle)); wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-j.ctx.Done():
		}
		t.Stop()
	}
	snap, err := d.o.Supervisor.Snapshot(j.site.Name)
	if err != nil {
		return
	}
	for _, p := range snap.Background {
		if p.Crash != nil && !p.Crash.At.Before(startedAt) {
			msg := fmt.Sprintf("Note: %s exited with code %d within %s of starting", p.Name, p.Crash.ExitCode, d.o.BackgroundSettle.Round(time.Second))
			if p.LastError != "" {
				msg += " (" + p.LastError + ")"
			}
			j.sys("%s. The website is live; WISP keeps restarting %s and the site shows a warning.", msg, p.Name)
		}
	}
}

func backgroundNames(s store.Site) []string {
	out := make([]string, 0, len(s.Background))
	for _, b := range s.Background {
		out = append(out, b.Name)
	}
	return out
}

func (j *job) rollback() error {
	d := j.d
	rel, err := d.o.Store.GetRelease(context.Background(), j.meta.RollbackOf.ReleaseID)
	if err != nil || !Rollbackable(rel) {
		j.mu.Lock()
		if len(j.meta.Steps) > 0 {
			j.meta.Steps[0].Status = StepFailed
		}
		j.mu.Unlock()
		return fail(ErrStartFailed, "That version is no longer kept, so it can't be restored.", err)
	}
	if j.static {
		rm := ParseReleaseMeta(rel.Meta)
		out := filepath.Join(projectDir(rel, rm.RootDir), filepath.FromSlash(rm.OutputDir))
		return j.step(StepSwap, func(ctx context.Context) error { return j.swapStatic(ctx, rel, out) })
	}
	inst, err := j.startAndCheck(rel)
	if err != nil {
		return err
	}
	old, err := j.swapProcess(rel, inst)
	if err != nil {
		return err
	}
	bgAt := j.background(rel)
	j.drain(old)
	j.settle(bgAt)
	return nil
}

// checkOutput makes sure a static site's output folder exists.
func (j *job) checkOutput(b *built) error {
	if !j.static {
		return nil
	}
	out := filepath.Join(b.project, filepath.FromSlash(b.rm.OutputDir))
	if fi, err := os.Stat(out); err != nil || !fi.IsDir() {
		return fail(ErrBuildFailed, fmt.Sprintf("The build did not produce the %s folder.", b.rm.OutputDir), err)
	}
	return nil
}

// fetch pins the revision and fills a new release folder.
func (j *job) fetch(ctx context.Context, b *built) error {
	d := j.d
	site := j.site
	if err := d.o.Layout.EnsureSite(site.Name); err != nil {
		return err
	}
	var rev source.Revision
	var opt source.FetchOptions
	switch {
	case j.meta.FromRelease != 0:
		from, err := d.o.Store.GetRelease(ctx, j.meta.FromRelease)
		if err != nil {
			return fail(ErrFetchFailed, "The version to rebuild is no longer kept.", err)
		}
		fm := ParseReleaseMeta(from.Meta)
		switch fm.Source.Kind {
		case source.KindGitHub:
			if fm.Source.Commit == nil {
				return fail(ErrFetchFailed, "The version to rebuild has no recorded commit.", nil)
			}
			rev = source.Revision{Spec: source.Spec{Kind: source.KindGitHub, Owner: fm.Source.Owner, Repo: fm.Source.Repo, Branch: fm.Source.Branch},
				Branch: fm.Source.Branch, Commit: fm.Source.Commit}
		default:
			// Rebuild the snapshot from the release folder, minus build output.
			rev = source.Revision{Spec: source.Spec{Kind: source.KindFolder, Path: from.Folder}}
			if fm.OutputDir != "" && j.site.Commands.Build != "" {
				opt.Exclude = append(opt.Exclude, joinSlash(fm.RootDir, fm.OutputDir))
			}
		}
		j.mu.Lock()
		j.meta.Source = fm.Source
		j.mu.Unlock()
	default:
		spec, err := specFor(site)
		if err != nil {
			return fail(ErrFetchFailed, "The site's source is not valid.", err)
		}
		var r source.Revision
		j.mu.Lock()
		pinned := j.meta.Source.Commit
		j.mu.Unlock()
		if cr, ok := d.o.Sources.(commitResolver); ok && pinned != nil && spec.Kind == source.KindGitHub {
			r, err = cr.ResolveCommit(ctx, spec, pinned.SHA)
		} else {
			r, err = d.o.Sources.Resolve(ctx, spec)
		}
		if err != nil {
			return sourceFail(err)
		}
		rev = r
		j.mu.Lock()
		if rev.Commit != nil {
			c := *rev.Commit
			j.meta.Source.Commit = &c
			j.meta.Source.Branch = rev.Branch
			j.dep.CommitSHA = c.SHA
		}
		j.mu.Unlock()
	}
	folder := rev.Spec.Kind == source.KindFolder
	if rev.Commit != nil {
		j.sys("Fetching %s/%s at %s (%s).", rev.Spec.Owner, rev.Spec.Repo, short(rev.Commit.SHA), rev.Commit.Message)
	} else {
		j.sys("Copying %s.", rev.Spec.Path)
	}
	if folder {
		if j.static && site.Commands.Build == "" {
			// A prebuilt static site: its output folder is the site, even if
			// .gitignore leaves it out.
			if site.OutputDir != "" {
				opt.Keep = append(opt.Keep, joinSlash(site.RootDir, site.OutputDir))
			} else {
				opt.Keep = append(opt.Keep, joinSlash(site.RootDir, "dist"), joinSlash(site.RootDir, "build"))
			}
		}
		opt.CopyAll = site.CopyAllFiles
		opt.Previous, opt.PreviousFiles = j.linkBase(ctx)
		sched := copyLogSchedule{start: time.Now()}
		opt.Progress = func(p source.Progress) {
			line := fmt.Sprintf("Copied %s files (%s)", countText(p.Files), sizeText(p.Bytes))
			if p.Linked > 0 {
				line += fmt.Sprintf(", reused %s unchanged", countText(p.Linked))
			}
			j.setDetail(StepFetch, line)
			if sched.due(time.Now()) {
				j.sys("%s.", line)
			}
			if len(p.Biggest) > 0 {
				j.sys("This folder is unusually large (over %s so far). Biggest folders copied: %s.", sizeText(source.LargeFolderBytes), biggestText(p.Biggest))
			}
		}
	}
	if !folder {
		// Only the files that changed since the current release, when it
		// kept GitHub's file list (source.GitHub.Fetch).
		opt.Previous, opt.PreviousTree = j.treeBase(ctx)
		opt.Log = func(line string) { j.sys("%s", line) }
		opt.Progress = func(p source.Progress) {
			if p.Of > 0 || p.Linked > 0 {
				j.setDetail(StepFetch, fmt.Sprintf("Fetched %s of %s changed files (%s), reused %s unchanged", countText(p.Files), countText(p.Of), sizeText(p.Bytes), countText(p.Linked)))
				return
			}
			j.setDetail(StepFetch, fmt.Sprintf("Downloaded %s", sizeText(p.Bytes)))
		}
	}
	staging := filepath.Join(d.o.Layout.ReleasesDir(site.Name), ".tmp-"+strconv.FormatInt(j.dep.ID, 10))
	removeRelease(staging)
	res, err := d.o.Sources.Fetch(ctx, rev, staging, opt)
	if err != nil {
		removeRelease(staging)
		return sourceFail(err)
	}
	b.readOnly = res.ReadOnly
	if res.Manifest != nil && source.WriteManifest(source.ManifestPath(staging), res.Manifest) != nil {
		os.Remove(source.ManifestPath(staging)) // the next deploy copies everything
	}
	if res.Tree != nil && source.WriteTreeManifest(source.TreeManifestPath(staging), res.Tree) != nil {
		os.Remove(source.TreeManifestPath(staging)) // the next deploy downloads the whole repo
	}
	for _, s := range res.Skipped {
		j.sys("Skipped %s", s)
	}
	switch {
	case folder:
		j.setDetail(StepFetch, "")
		j.sys("%s", copySummary(res))
	case res.Incremental:
		j.setDetail(StepFetch, "")
		j.sys("Fetched %s (%s); reused %s from the last deploy.", plural(res.Changed, "changed file", "changed files"),
			sizeText(res.ChangedBytes), plural(res.Reused, "unchanged file", "unchanged files"))
	default:
		j.setDetail(StepFetch, "")
		j.sys("Fetched %d files (%s).", res.Files, sizeText(res.Bytes))
	}
	ref := res.Ref
	final := d.o.Layout.ReleaseDir(site.Name, ref)
	if _, err := os.Stat(final); err == nil {
		final = d.o.Layout.ReleaseDir(site.Name, ref+"-"+strconv.FormatInt(j.dep.Number, 10))
		removeRelease(final)
	}
	if err := os.Rename(staging, final); err != nil {
		removeRelease(staging)
		return fail(ErrFetchFailed, "The release folder could not be created.", err)
	}
	if err := os.Rename(source.ManifestPath(staging), source.ManifestPath(final)); err != nil {
		os.Remove(source.ManifestPath(staging))
	}
	if err := os.Rename(source.TreeManifestPath(staging), source.TreeManifestPath(final)); err != nil {
		os.Remove(source.TreeManifestPath(staging))
	}

	ov := detect.Overrides{InstallCommand: site.Commands.Install, BuildCommand: site.Commands.Build,
		StartCommand: site.Commands.Start, OutputDir: site.OutputDir, NodeVersion: site.NodeVersion, NoBuild: site.Commands.Build == "",
		NoWorkspace: !site.Workspace}
	det, err := detect.Detect(final, site.RootDir, ov)
	if err != nil {
		removeRelease(final)
		return fail(ErrFetchFailed, "The fetched code could not be read.", err)
	}
	for _, p := range det.Problems {
		if !p.Blocking {
			j.sys("Note: %s", p.Message)
		}
	}
	if p := det.Blocking(); p != nil {
		removeRelease(final)
		return fail(ErrSourceProblem, p.Message, nil)
	}
	j.mu.Lock()
	j.meta.EnvChecked, j.meta.EnvExample, j.meta.EnvNeeded = true, det.EnvExample, append([]string{}, det.EnvNeeded...)
	j.meta.Redis = det.Redis
	if site.SourceKind == store.SourceLocal {
		j.meta.EnvFiles = det.EnvFiles
	}
	j.mu.Unlock()
	inWorkspace := site.Workspace && det.InWorkspace
	switch {
	case inWorkspace:
		j.sys("%s is an app of a workspace: installing and building in the top folder.", det.RootDir)
	case site.Workspace:
		j.sys("Note: %s is no longer part of a workspace, so its commands run in that folder.", det.RootDir)
	}
	for _, bp := range site.Background {
		if fi, err := os.Stat(filepath.Join(final, filepath.FromSlash(bp.Dir))); err != nil || !fi.IsDir() {
			j.sys("Note: the folder %s of the background process %s is not in this code; it will not start.", displayDir(bp.Dir), bp.Name)
		}
	}
	if det.Type != "" && string(det.Type) != string(site.Type) {
		j.sys("Note: the code now looks like a %s site, but the site is set up as %s.", det.Type, site.Type)
	}
	if d.o.OnFetched != nil {
		for _, line := range d.o.OnFetched(ctx, site, final, det, j.dep.Number == 1) {
			j.sys("%s", line)
		}
	}
	pnpmVersion := ""
	if det.PackageManager == "pnpm" || strings.HasPrefix(strings.TrimSpace(site.Commands.Install), "pnpm") {
		pnpmVersion = det.PackageManagerVersion
		if pnpmVersion == "" {
			pnpmVersion = tools.DefaultPnpmVersion
		}
	}
	j.mu.Lock()
	src := j.meta.Source
	j.mu.Unlock()
	b.rm = ReleaseMeta{Number: j.dep.Number, Source: src, Type: string(site.Type), RootDir: det.RootDir, PnpmVersion: pnpmVersion, Workspace: inWorkspace}
	if j.static {
		b.rm.OutputDir = site.OutputDir
		if b.rm.OutputDir == "" {
			b.rm.OutputDir = det.OutputDir
		}
	}
	rel, err := d.o.Store.CreateRelease(ctx, store.Release{SiteID: site.ID, Ref: filepath.Base(final), Folder: final,
		Status: store.ReleaseBuilding, Meta: b.rm.encode()})
	if err != nil {
		removeRelease(final)
		return err
	}
	b.rel = rel
	if b.readOnly > 0 {
		b.fetched, _ = snapshot(final)
	}
	b.project = projectDir(rel, b.rm.RootDir)
	b.top = b.project
	if inWorkspace {
		b.top = rel.Folder
	}
	j.mu.Lock()
	j.dep.ReleaseID = rel.ID
	j.mu.Unlock()
	// Before anything is built: the release command and background
	// processes find their scripts (preflight.go).
	return j.placeCommands(b, det)
}

// linkBase returns the release a local-folder copy may share unchanged
// files with: the current release, if its file list was kept.
func (j *job) linkBase(ctx context.Context) (string, *source.Manifest) {
	if j.site.CurrentReleaseID == 0 {
		return "", nil
	}
	rel, err := j.d.o.Store.GetRelease(ctx, j.site.CurrentReleaseID)
	if err != nil || rel.Folder == "" {
		return "", nil
	}
	m, err := source.ReadManifest(source.ManifestPath(rel.Folder))
	if err != nil {
		return "", nil
	}
	return rel.Folder, m
}

// treeBase returns the release a GitHub fetch may take unchanged files
// from: the current release and the GitHub file list it kept (nil when it
// kept none; "" when the site has no release yet).
func (j *job) treeBase(ctx context.Context) (string, *source.TreeManifest) {
	if j.site.CurrentReleaseID == 0 {
		return "", nil
	}
	rel, err := j.d.o.Store.GetRelease(ctx, j.site.CurrentReleaseID)
	if err != nil || rel.Folder == "" {
		return "", nil
	}
	m, err := source.ReadTreeManifest(source.TreeManifestPath(rel.Folder))
	if err != nil {
		return rel.Folder, nil
	}
	return rel.Folder, m
}

func joinSlash(a, b string) string {
	if a == "" {
		return b
	}
	return strings.TrimSuffix(a, "/") + "/" + b
}

// commitResolver pins an exact commit (source.Sources).
type commitResolver interface {
	ResolveCommit(ctx context.Context, spec source.Spec, sha string) (source.Revision, error)
}

func specFor(site store.Site) (source.Spec, error) {
	switch site.SourceKind {
	case store.SourceLocal:
		return source.ParseFolder(site.SourceLocation)
	case store.SourceGitHub:
		return source.ParseGitHubURL("https://github.com/"+site.SourceLocation, site.SourceBranch)
	}
	return source.Spec{}, fmt.Errorf("source kind %q is not supported", site.SourceKind)
}

func sourceFail(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	if e, ok := source.AsError(err); ok {
		code := ErrFetchFailed
		switch e.Code {
		case source.CodeSubmodules, source.CodeLFS, source.CodeNotAFolder:
			code = ErrSourceProblem
		}
		return fail(code, e.Message, e.Err)
	}
	return fail(ErrFetchFailed, "The code could not be fetched.", err)
}

// install resolves tools and runs the install command.
func (j *job) install(ctx context.Context, b *built) error {
	d := j.d
	thr := &detailThrottle{j: j, step: StepInstall}
	if j.static && strings.TrimSpace(j.site.Commands.Install) == "" && strings.TrimSpace(j.site.Commands.Build) == "" {
		thr.set("No dependencies to install", true)
		b.rel.PackageManager = "none"
		b.rel.NodeVersion = ""
		b.env = proc.NewEnv()
		_ = d.o.Store.UpdateRelease(context.Background(), b.rel)
		return nil
	}
	res, err := d.o.Tools.ResolveNodeVersion(ctx, b.project, j.site.NodeVersion)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fail(ErrToolDownloadFailed, "WISP could not find a Node version matching the site's setting.", err)
	}
	j.sys("Using Node %s (%s).", res.Version, res.Source)
	var logMu sync.Mutex
	logged := map[string]string{}
	progress := func(p tools.Progress) {
		logMu.Lock()
		defer logMu.Unlock()
		if d.o.OnToolProgress != nil {
			d.o.OnToolProgress(p)
		}
		name := map[string]string{"node": "Node", "pnpm": "pnpm"}[p.Tool]
		// One log line when a download starts and one when it is done.
		key := p.Tool + "@" + p.Version
		if logged[key] != p.Phase && (p.Phase == tools.PhaseDownload || p.Phase == tools.PhaseDone) {
			if p.Phase == tools.PhaseDownload {
				size := ""
				if p.Total > 0 {
					size = fmt.Sprintf(" (%d MB)", (p.Total+(1<<19))>>20)
				}
				j.sys("Downloading %s %s%s.", name, strings.TrimPrefix(p.Version, "v"), size)
			} else {
				j.sys("Installed %s %s.", name, strings.TrimPrefix(p.Version, "v"))
			}
			logged[key] = p.Phase
		}
		switch p.Phase {
		case tools.PhaseDownload:
			if p.Total > 0 {
				thr.set(fmt.Sprintf("Downloading %s %s (%d of %d MB)", name, strings.TrimPrefix(p.Version, "v"), p.Done>>20, p.Total>>20), false)
			} else {
				thr.set(fmt.Sprintf("Downloading %s %s (%d MB)", name, strings.TrimPrefix(p.Version, "v"), p.Done>>20), false)
			}
		case tools.PhaseVerify:
			thr.set(fmt.Sprintf("Checking %s %s", name, strings.TrimPrefix(p.Version, "v")), true)
		case tools.PhaseUnpack:
			thr.set(fmt.Sprintf("Unpacking %s %s", name, strings.TrimPrefix(p.Version, "v")), true)
		}
	}
	ts, err := d.toolsFor(ctx, j.site.Name, res.Version, b.rm.PnpmVersion, progress, func(s string) { j.sys("%s", s) })
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var se *stepError
		if errors.As(err, &se) {
			return err
		}
		return fail(ErrToolDownloadFailed, "Node or pnpm could not be downloaded; check the server's internet connection.", err)
	}
	b.ts = ts
	b.rel.NodeVersion = ts.node.Version
	b.rel.PackageManager = "npm"
	if ts.pnpm != nil {
		b.rel.PackageManager = "pnpm@" + ts.pnpm.Version
	}
	if err := d.o.Store.UpdateRelease(context.Background(), b.rel); err != nil {
		return err
	}
	env, ignored, err := d.env(ctx, j.site, b.rel, ts)
	if err != nil {
		return err
	}
	for _, k := range ignored {
		j.sys("Ignored the variable %s: WISP sets it.", k)
	}
	b.env = env
	b.legacy = hasLegacyOpenSSL(env)
	thr.set("", true)
	if err := j.checkTypeScript(b); err != nil {
		return err
	}
	cmd := j.site.Commands.Install
	if cmd == "" {
		cmd = "npm install"
		if ts.pnpm != nil {
			cmd = "pnpm install --frozen-lockfile"
		}
	}
	installEnv := env.Clone()
	if _, ok := installEnv.Get("CI"); !ok {
		installEnv.Set("CI", "1") // no interactive prompts
	}
	return j.runWith(ctx, b, installEnv, b.top, StepInstall, cmd, ErrInstallFailed, "Installing the dependencies failed.")
}

func (j *job) runCommand(ctx context.Context, b *built, env *proc.Env, dir, step, cmd, code, msg string) error {
	if strings.TrimSpace(cmd) == "" {
		return nil
	}
	return j.runWith(ctx, b, env, dir, step, cmd, code, msg)
}

// build runs the build command in b.top with the site's build cache, then
// checks a static site's output. Only a build that succeeded updates the
// cache.
func (j *job) build(ctx context.Context, b *built) error {
	if strings.TrimSpace(j.site.Commands.Build) == "" {
		j.setDetail(StepBuild, "No build step")
		return j.checkOutput(b)
	}
	bc := j.openBuildCache(ctx, b)
	env := b.env
	if bc != nil {
		env = bc.env(b.env)
	}
	err := j.runCommand(ctx, b, env, b.top, StepBuild, j.site.Commands.Build, ErrBuildFailed, "The build failed.")
	if err == nil {
		err = j.checkOutput(b)
	}
	bc.finish(err == nil && ctx.Err() == nil)
	return err
}

// tailBuffer keeps the last bytes written (for error classification).
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 64<<10 {
		t.buf = t.buf[len(t.buf)-32<<10:]
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func (j *job) runWith(ctx context.Context, b *built, env *proc.Env, dir, step, cmd, code, msg string) error {
	d := j.d
	inv, err := detect.PlanCommand(cmd)
	if err != nil {
		return fail(code, msg, err)
	}
	exe, args, err := d.exe(ctx, inv, &b.ts)
	if err != nil {
		return fail(ErrToolDownloadFailed, "A tool the command needs could not be installed.", err)
	}
	j.sys("Running: %s", cmd)
	tail := &tailBuffer{}
	var out, errw io.Writer = tail, tail
	var so, se *logs.StreamWriter
	var noise installNoise
	var no, ne *noiseWriter
	if j.log != nil {
		so, se = j.log.Stream("out"), j.log.Stream("err")
		no, ne = noise.writer(so), noise.writer(se)
		out, errw = io.MultiWriter(no, tail), io.MultiWriter(ne, tail)
	}
	st, err := proc.Run(ctx, d.o.Runner, proc.Spec{Site: j.site.Name, Path: exe, Args: args, Dir: dir, Env: env.Slice(), Stdout: out, Stderr: errw})
	if so != nil {
		no.Flush()
		ne.Flush()
		so.Flush()
		se.Flush()
		for _, line := range noise.summary() {
			j.sys("%s", line)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return fail(code, msg, err)
	}
	if st.Code != 0 {
		text := tail.String()
		if step == StepInstall && (strings.Contains(text, "ERR_PNPM_FROZEN_LOCKFILE_WITH_OUTDATED_LOCKFILE") || strings.Contains(text, "ERR_PNPM_OUTDATED_LOCKFILE") ||
			strings.Contains(text, "ERR_PNPM_LOCKFILE_CONFIG_MISMATCH")) {
			return fail(ErrLockfileMismatch, "pnpm-lock.yaml does not match package.json; run pnpm install and commit the lockfile.", fmt.Errorf("exit code %d", st.Code))
		}
		if step == StepInstall && strings.Contains(text, "`npm ci` can only install packages when your package.json and package-lock.json") {
			return fail(ErrLockfileMismatch, "package-lock.json does not match package.json; run npm install and commit the lockfile.", fmt.Errorf("exit code %d", st.Code))
		}
		lines := strings.Split(text, "\n")
		if step == StepInstall {
			if nb := FindNativeBuild(text, b.ts.node.Version); nb != nil {
				j.sys("%s", nb.Message)
				return &stepError{code: code, msg: msg + " " + nb.Message, err: fmt.Errorf("%s exited with code %d", cmd, st.Code), nativeBuild: nb,
					suggestions: j.suggest(ctx, step, lines, nb)}
			}
		}
		err := &stepError{code: code, msg: msg, err: fmt.Errorf("%s exited with code %d", cmd, st.Code), suggestions: j.suggest(ctx, step, lines, nil)}
		if b.readOnly > 0 && !b.recovered && accessDenied(text) {
			return &readOnlyFailure{err: err}
		}
		if step == StepBuild && legacyOpenSSLError(text) {
			return &legacyOpenSSLFailure{err: err}
		}
		if step == StepBuild || step == StepRelease {
			if mp := j.missingPath(ctx, lines); mp != nil {
				j.sys("%s", mp.Message)
				return &stepError{code: code, msg: msg + " " + mp.Message, err: fmt.Errorf("%s exited with code %d", cmd, st.Code), missingPath: mp,
					suggestions: err.suggestions}
			}
		}
		return err
	}
	return nil
}

// startAndCheck runs the start and health steps for rel. When next start
// does not come up and the build made a standalone server, the standalone
// server is tried once (fallback.go).
func (j *job) startAndCheck(rel store.Release) (*supervisor.Instance, error) {
	d := j.d
	var inst *supervisor.Instance
	fallback := j.standaloneFallback(rel)
	fellBack := false       // inst is the standalone server, started by the fallback
	var startErr *stepError // next start's failure when the fallback started inst
	err := j.step(StepStart, func(ctx context.Context) error {
		var err error
		inst, err = d.o.Supervisor.Launch(ctx, j.site.Name, rel.ID)
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			first := &stepError{code: ErrStartFailed, msg: "The new version could not be started.", err: err}
			if !fallback {
				return first
			}
			j.sys(fallbackStartLine, err)
			inst, err = j.launchStandalone(ctx, rel)
			if err != nil {
				j.forgetStandaloneTry(rel)
				if ctx.Err() != nil {
					return context.Cause(ctx)
				}
				j.sys(fallbackFailed, err)
				first.msg += fallbackNote
				return first
			}
			fellBack, startErr = true, first
		}
		j.setDetail(StepStart, fmt.Sprintf("Started on port %d", inst.Port))
		j.sys("Started process %d on port %d.", inst.PID, inst.Port)
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = j.step(StepHealth, func(ctx context.Context) error {
		path := inst.HealthPath
		reach := j.reachReader(ctx)
		var told string // the cause already written to the deploy log
		wait := func(inst *supervisor.Instance, stop func(supervisor.HealthProbe) bool) error {
			watch := newStallWatch(time.Now(), stallAfter)
			return supervisor.WaitHealthyStop(ctx, inst, j.site.Name+".localhost", path, d.o.HealthTimeout, func(n int, last string) {
				j.watchStall(watch, inst)
				if n%5 != 0 {
					return
				}
				detail := fmt.Sprintf("Waiting for %s to answer (attempt %d, %s)", path, n, last)
				// Apps retry a service they can't reach, so keep waiting, but
				// say what the app printed about it now rather than at the end.
				if u := reach(outputText(inst.Output())); u != nil {
					detail += ". " + u.Message
					if u.Message != told {
						told = u.Message
						j.sys("While waiting: %s", u.Message)
					}
				}
				j.setDetail(StepHealth, detail)
			}, stop)
		}
		var stop func(supervisor.HealthProbe) bool
		tryFallback := fallback && !fellBack && inst.NextStart
		if tryFallback {
			stop = earlySwitch
		}
		herr := wait(inst, stop)
		if herr == nil {
			j.setStall(nil)
			j.setDetail(StepHealth, "")
			if fellBack {
				j.standaloneFromNowOn(rel)
			}
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		first := j.healthFailure(ctx, inst, herr, reach)
		if !tryFallback {
			if fellBack {
				j.forgetStandaloneTry(rel)
			}
			if startErr != nil {
				// Report next start's failure, as when both fail here.
				j.sys(fallbackFailed, healthReason(herr))
				startErr.msg += fallbackNote
				startErr.output, startErr.suggestions = first.output, first.suggestions
				return startErr
			}
			return first
		}
		// next start did not come up: try the standalone server once.
		d.o.Supervisor.Discard(inst)
		inst = nil
		j.sys(fallbackStartLine, healthReason(herr))
		j.setDetail(StepHealth, "Starting the standalone server")
		next, err := j.launchStandalone(ctx, rel)
		if err == nil {
			inst = next
			j.sys("Started process %d on port %d.", inst.PID, inst.Port)
			err = wait(inst, nil)
			if err == nil {
				j.setStall(nil)
				j.setDetail(StepHealth, "")
				j.standaloneFromNowOn(rel)
				return nil
			}
		}
		j.forgetStandaloneTry(rel)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if inst != nil {
			j.logAppOutput(inst)
		}
		j.sys(fallbackFailed, healthReason(err))
		first.msg += fallbackNote
		return first
	})
	if err != nil {
		d.o.Supervisor.Discard(inst)
		return nil, err
	}
	return inst, nil
}

// stallAfter is StallAfter (shortened by tests).
var stallAfter = StallAfter

// watchStall checks inst's output for a stall (stall.go) and records the
// note on the deploy when it appears, changes or goes away.
func (j *job) watchStall(w *stallWatch, inst *supervisor.Instance) {
	note := w.observe(time.Now(), outputText(inst.Output()))
	j.mu.Lock()
	old := j.meta.Stall
	j.mu.Unlock()
	if sameStall(old, note) {
		return
	}
	if old == nil && note != nil {
		j.sys("%s Still waiting for it to answer.", note.Message)
	}
	j.setStall(note)
}

func sameStall(a, b *StallNote) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Since.Equal(b.Since) && a.Spinner == b.Spinner && strings.Join(a.Lines, "\n") == strings.Join(b.Lines, "\n")
}

// setStall records (or with nil clears) the deploy's stall note.
func (j *job) setStall(note *StallNote) {
	j.mu.Lock()
	if j.meta.Stall == nil && note == nil {
		j.mu.Unlock()
		return
	}
	j.meta.Stall = note
	j.mu.Unlock()
	j.publish()
}

// suggest reads a failed step's output or the new version's last lines
// for suggestions (suggest.go), matched against the site's settings.
func (j *job) suggest(ctx context.Context, step string, lines []string, nb *NativeBuild) []Suggestion {
	if len(lines) == 0 && nb == nil {
		return nil
	}
	in := SuggestInput{Output: lines, Step: step, NativeBuild: nb, BuildCommand: j.site.Commands.Build,
		ReleasesDir: j.d.o.Layout.ReleasesDir(j.site.Name), Endpoints: j.siteEndpoints(context.WithoutCancel(ctx))}
	if f := j.d.o.DockerBuildCommand; f != nil {
		in.DockerBuildCommand = f(context.WithoutCancel(ctx), j.site)
	}
	return Suggest(in)
}

// healthReason is the sentence of a health or start failure, for the log.
func healthReason(err error) string {
	var he *supervisor.HealthError
	if errors.As(err, &he) {
		return strings.TrimSuffix(he.Msg, ".")
	}
	return err.Error()
}

// healthFailure is the step error of a failed health check of inst: the
// health sentence plus what the app's output explains.
func (j *job) healthFailure(ctx context.Context, inst *supervisor.Instance, herr error, reach func([]string) *Unreachable) *stepError {
	msg := "The new version did not pass its health check."
	var he *supervisor.HealthError
	if errors.As(herr, &he) {
		msg, herr = he.Msg, nil
	}
	output := j.logAppOutput(inst)
	u := reach(output)
	if u != nil {
		msg += " " + u.Message
		j.sys("%s", u.Message)
	}
	mp := j.missingPath(ctx, output)
	if mp != nil {
		msg += " " + mp.Message
		j.sys("%s", mp.Message)
	}
	if s := j.missingEnvSentence(ctx, output); s != "" {
		msg += " " + s
		j.sys("%s", s)
	}
	return &stepError{code: ErrHealthFailed, msg: msg, err: herr, output: output, unreachable: u, missingPath: mp,
		suggestions: j.suggest(ctx, StepHealth, output, nil)}
}

// swapProcess promotes inst and records rel as current.
func (j *job) swapProcess(rel store.Release, inst *supervisor.Instance) (*supervisor.Instance, error) {
	d := j.d
	var old *supervisor.Instance
	if !j.beginSwap() { // cancelled just before the swap
		d.o.Supervisor.Discard(inst)
		return nil, context.Cause(j.ctx)
	}
	err := j.step(StepSwap, func(ctx context.Context) error {
		var err error
		old, err = d.o.Supervisor.Promote(j.site.Name, inst)
		if err != nil {
			return fail(ErrSwapFailed, "Switching to the new version failed.", err)
		}
		return j.recordCurrent(rel)
	})
	if err != nil {
		d.o.Supervisor.Discard(inst)
		return nil, err
	}
	return old, nil
}

// recordCurrent stores rel as the serving release.
func (j *job) recordCurrent(rel store.Release) error {
	ctx := context.Background()
	st := j.d.o.Store
	prev := j.site.CurrentReleaseID
	if cur, err := st.GetSite(ctx, j.site.ID); err == nil {
		prev = cur.CurrentReleaseID
	}
	if prev != 0 && prev != rel.ID {
		st.SetReleaseStatus(ctx, prev, store.ReleaseRetired)
	}
	if err := st.SetReleaseStatus(ctx, rel.ID, store.ReleaseActive); err != nil {
		return err
	}
	if err := st.SetSiteCurrentRelease(ctx, j.site.ID, rel.ID); err != nil {
		return err
	}
	return st.SetSiteDesiredState(ctx, j.site.ID, store.DesiredRunning)
}

// beginSwap marks the point of no return; false if the deploy was
// cancelled first. Cancel checks the flag under the same lock.
func (j *job) beginSwap() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.ctx.Err() != nil {
		return false
	}
	j.swap.Store(true)
	return true
}

func (j *job) swapStatic(ctx context.Context, rel store.Release, out string) error {
	if !j.beginSwap() {
		return context.Cause(j.ctx)
	}
	if err := j.d.o.Supervisor.ServeStatic(j.site.Name, rel.ID, out); err != nil {
		return fail(ErrSwapFailed, "Switching to the new version failed.", err)
	}
	return j.recordCurrent(rel)
}

// drain retires the old instance (as a step when the deploy has one).
func (j *job) drain(old *supervisor.Instance) {
	d := j.d
	j.mu.Lock()
	has := j.meta.Step(StepDrain) != nil
	j.mu.Unlock()
	if !has {
		if old != nil {
			go d.o.Supervisor.Retire(context.Background(), old)
		}
		return
	}
	j.step(StepDrain, func(ctx context.Context) error {
		if old == nil {
			j.setDetail(StepDrain, "Nothing to stop")
			return nil
		}
		j.setDetail(StepDrain, fmt.Sprintf("Waiting for %d requests to finish", old.Upstream().InFlight()))
		left := d.o.Supervisor.Retire(context.Background(), old)
		if left > 0 {
			j.sys("%d requests were still running on the old version after the drain time; it was stopped anyway.", left)
		}
		j.setDetail(StepDrain, "")
		return nil
	})
}

// prune deletes release folders beyond the newest KeepReleases plus the
// current one.
func (j *job) prune(ctx context.Context) error {
	d := j.d
	site, err := d.o.Store.GetSite(ctx, j.site.ID)
	if err != nil {
		return err
	}
	rels, err := d.o.Store.ListReleases(ctx, site.ID)
	if err != nil {
		return err
	}
	kept := 0
	var errs []error
	var drop []store.Release
	// A folder can belong to more than one release row: a release whose
	// build failed leaves its commit folder name free, and the next deploy
	// of the same commit uses it again. Never delete a folder a kept
	// release still uses.
	inUse := map[string]bool{}
	for _, r := range rels { // newest first
		switch r.Status {
		case store.ReleasePruned:
			continue
		case store.ReleaseBuilding:
			inUse[strings.ToLower(r.Folder)] = true
			continue
		}
		if r.ID == site.CurrentReleaseID {
			inUse[strings.ToLower(r.Folder)] = true
			continue
		}
		if r.Status != store.ReleaseFailed && r.Status != store.ReleaseResumable && kept < d.o.KeepReleases {
			kept++
			inUse[strings.ToLower(r.Folder)] = true
			continue
		}
		drop = append(drop, r)
	}
	for _, r := range drop {
		if inUse[strings.ToLower(r.Folder)] || !d.removableRelease(site.Name, r) {
			// Never delete a folder outside the site's releases folder (a
			// live release serves the user's own folder; live.go).
			d.o.Store.SetReleaseStatus(ctx, r.ID, store.ReleasePruned)
			continue
		}
		if err := removeRelease(r.Folder); err != nil {
			errs = append(errs, err)
			continue
		}
		d.o.Store.SetReleaseStatus(ctx, r.ID, store.ReleasePruned)
		j.sys("Removed old release %s.", filepath.Base(r.Folder))
	}
	return errors.Join(errs...)
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// countText writes n with thousands separators: 12,400.
func countText(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func biggestText(ds []source.DirSize) string {
	parts := make([]string, len(ds))
	for i, d := range ds {
		parts[i] = fmt.Sprintf("%s (%s)", d.Name, sizeText(d.Bytes))
	}
	return strings.Join(parts, ", ")
}

// A folder copy reports progress about once a second. Every report updates
// the step detail; the deploy log gets a progress line only after
// copyLogFirst and then every copyLogEvery, so a long copy does not flood it.
const (
	copyLogFirst = 5 * time.Second
	copyLogEvery = 30 * time.Second
)

// copyLogSchedule says when a copy progress line goes to the deploy log.
type copyLogSchedule struct {
	start time.Time
	next  time.Duration // elapsed time of the next line; 0 means copyLogFirst
}

func (s *copyLogSchedule) due(now time.Time) bool {
	if s.next == 0 {
		s.next = copyLogFirst
	}
	elapsed := now.Sub(s.start)
	if elapsed < s.next {
		return false
	}
	for s.next <= elapsed {
		s.next += copyLogEvery
	}
	return true
}

// accessDenied reports whether command output mentions a refused write.
func accessDenied(text string) bool {
	for _, s := range []string{"EPERM", "EACCES", "Access is denied", "operation not permitted", "permission denied"} {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}

// copySummary is the last line of a folder copy.
func copySummary(res source.Result) string {
	line := fmt.Sprintf("Copied %s files (%s).", countText(res.Files-res.Linked), sizeText(res.Bytes-res.LinkedBytes))
	if res.Linked > 0 {
		line += fmt.Sprintf(" Reused %s unchanged files (%s) from the last deploy.", countText(res.Linked), sizeText(res.LinkedBytes))
	}
	var out []string
	if n := res.LeftOutDirs; n > 0 {
		out = append(out, plural(n, "folder", "folders"))
	}
	if n := res.LeftOutFiles; n > 0 {
		out = append(out, plural(n, "file", "files"))
	}
	if len(out) > 0 {
		line += " Left out " + strings.Join(out, " and ") + " not needed to run the site."
	}
	return line
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return countText(n) + " " + many
}

func sizeText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

// logAppOutput writes the last lines the new version printed to the deploy
// log and returns them, so a failed start shows why without the app log.
func (j *job) logAppOutput(inst *supervisor.Instance) []string {
	lines := inst.Output()
	if len(lines) == 0 {
		j.sys("The new version printed nothing.")
		return nil
	}
	j.sys("The last lines the new version printed:")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		stream := "out"
		if l.Err {
			stream = "err"
		}
		if j.log != nil {
			j.log.WriteLine(stream, l.Text)
		}
		out = append(out, l.Text)
	}
	return out
}

// outputText is the text of the new version's last lines.
func outputText(lines []supervisor.OutputLine) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Text
	}
	return out
}

// reachReader returns a function that finds a could-not-reach error in the
// new version's output and matches it against the site's settings. The
// settings are read once, on first use; only their names, hosts and ports
// are kept.
func (j *job) reachReader(ctx context.Context) func(output []string) *Unreachable {
	var eps []Endpoint
	read := false
	return func(output []string) *Unreachable {
		if len(output) == 0 {
			return nil
		}
		if !read {
			read = true
			eps = j.siteEndpoints(ctx)
		}
		return FindUnreachable(ReachInput{Output: output, Endpoints: eps, ThisPC: thisPC})
	}
}

// siteEndpoints are the URL settings the new version gets: the site's own
// variables, and what WISP supplies where the site has no value.
func (j *job) siteEndpoints(ctx context.Context) []Endpoint {
	vars := map[string]string{}
	if supplied, err := j.d.o.Env.SuppliedEnv(ctx, j.site, false); err == nil {
		for k, v := range supplied {
			vars[k] = v
		}
	}
	if own, err := j.d.o.Env.SiteVars(ctx, j.site); err == nil {
		for k, v := range own {
			vars[k] = v
		}
	}
	return Endpoints(vars)
}

// thisPC reports whether host is this PC's name or one of its addresses
// (loopback is checked by the caller).
var thisPC = func(host string) bool {
	if name, err := os.Hostname(); err == nil && name != "" && strings.EqualFold(strings.SplitN(host, ".", 2)[0], name) {
		return true
	}
	ip := net.ParseIP(strings.SplitN(host, "%", 2)[0])
	if ip == nil {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// missingPath finds a path from a Linux or Docker setup in output that the
// app could not use (FindMissingPath), matched against the site's settings
// and, for names it has no value for, the project's example values.
func (j *job) missingPath(ctx context.Context, output []string) *MissingPath {
	if len(output) == 0 {
		return nil
	}
	vars, err := j.d.o.Env.SiteVars(ctx, j.site)
	if err != nil {
		vars = nil
	}
	j.mu.Lock()
	ex := j.meta.EnvExample
	j.mu.Unlock()
	return FindMissingPath(PathInput{Output: output, Vars: vars, Examples: ExampleValues(ex, vars), Storage: j.d.o.Layout.SiteStorage(j.site.Name)})
}

// missingEnvSentence names the variables the project's example files list
// that the site has no value for, the user has not hidden, and the new
// version's output names, or returns "".
func (j *job) missingEnvSentence(ctx context.Context, output []string) string {
	j.mu.Lock()
	needed := append([]string(nil), j.meta.EnvNeeded...)
	j.mu.Unlock()
	needed = NamesIn(needed, output)
	if len(needed) == 0 {
		return ""
	}
	vars, err := j.d.o.Env.SiteVars(ctx, j.site)
	if err != nil {
		return ""
	}
	have := map[string]bool{}
	for k := range vars {
		have[strings.ToUpper(k)] = true
	}
	if supplied, err := j.d.o.Env.SuppliedEnv(ctx, j.site, false); err == nil {
		for k := range supplied {
			have[strings.ToUpper(k)] = true
		}
	}
	for _, k := range j.d.o.Env.HiddenEnv(ctx, j.site) {
		have[strings.ToUpper(k)] = true
	}
	missing := detect.MissingEnv(needed, func(k string) bool { return have[strings.ToUpper(k)] })
	return MissingEnvSentence(missing)
}

// MissingEnvSentence is the plain sentence about unset settings ("" for
// none).
func MissingEnvSentence(missing []string) string {
	if len(missing) == 0 {
		return ""
	}
	names := missing
	more := ""
	if len(names) > 6 {
		names, more = names[:6], fmt.Sprintf(" and %d more", len(missing)-6)
	}
	what, has, it := "a setting", "has", "it"
	if len(missing) > 1 {
		what, has, it = "settings", "have", "them"
	}
	return fmt.Sprintf("The app's output names %s the project lists that %s no value here yet (%s%s); add %s under Environment variables in the site's settings, then deploy again.",
		what, has, strings.Join(names, ", "), more, it)
}
