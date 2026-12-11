//go:build windows

package deploy

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"nextserver/internal/proc"
	"nextserver/internal/store"
)

// migrateFiles is a Next.js app with db:migrate and db:fixed scripts.
func migrateFiles(page string) map[string]string {
	f := nextFiles(page)
	f["package.json"] = `{"packageManager":"pnpm@12.18.0","scripts":{"build":"next build","start":"next start","db:migrate":"node migrate.js","db:fixed":"node migrate.js --fixed"},"dependencies":{"next":"16"}}`
	return f
}

// countBuilds counts the install and build commands run since mark.
func (w *world) countBuilds(mark int) (installs, builds int) {
	specs := w.run.Specs()
	for _, sp := range specs[mark:] {
		a := strings.Join(sp.Args, " ")
		switch {
		case strings.Contains(a, "install"):
			installs++
		case strings.Contains(a, "run build"):
			builds++
		}
	}
	return
}

func (w *world) retry(siteID, deployID int64) (store.Deploy, Meta) {
	w.t.Helper()
	return w.deploy(siteID, store.TriggerRetry, func(r *Request) { r.RetryOf = deployID })
}

func logOf(t *testing.T, st *store.Store, id int64) string {
	d, _ := st.GetDeploy(context.Background(), id)
	b, _ := os.ReadFile(d.LogPath)
	return string(b)
}

func TestRetryResumesAtReleaseWithoutBuilding(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	site, _ := w.site("shop", store.SiteNext, migrateFiles("v1"))
	site.Commands.Release = "pnpm db:migrate"
	site, _ = w.st.UpdateSite(ctx, site)
	var releases atomic.Int32
	w.hook = func(spec proc.Spec, stdout, stderr io.Writer) (int, bool) {
		a := strings.Join(spec.Args, " ")
		if strings.Contains(a, "db:migrate") {
			releases.Add(1)
			fmt.Fprintln(stderr, "migration failed")
			return 1, true
		}
		if strings.Contains(a, "db:fixed") {
			releases.Add(1)
			return 0, true
		}
		return 0, false
	}
	d1, m1 := w.deploy(site.ID, store.TriggerCreate)
	if m1.Error == nil || m1.Error.Step != StepRelease {
		t.Fatalf("first deploy: %+v", m1.Error)
	}
	d1, _ = w.st.GetDeploy(ctx, d1.ID)
	rel1, _ := w.st.GetRelease(ctx, d1.ReleaseID)
	if rel1.Status != store.ReleaseResumable {
		t.Fatalf("release status %s", rel1.Status)
	}
	if _, err := os.Stat(rel1.Folder); err != nil {
		t.Fatalf("the built release was deleted: %v", err)
	}
	if step, id, ok := w.dep.Resumable(ctx, d1, m1); !ok || step != StepRelease || id != rel1.ID {
		t.Fatalf("Resumable = %s %d %v", step, id, ok)
	}
	// Fix the release command (it does not affect the build), try again.
	site.Commands.Release = "pnpm db:fixed"
	site, _ = w.st.UpdateSite(ctx, site)
	mark := len(w.run.Specs())
	d2, m2 := w.retry(site.ID, d1.ID)
	if m2.Error != nil {
		t.Fatalf("retry failed: %+v\n%s", m2.Error, logOf(t, w.st, d2.ID))
	}
	if got := stepSummary(m2); got != "fetch=skipped install=skipped build=skipped release=succeeded start=succeeded health=succeeded swap=succeeded prune=succeeded" {
		t.Fatalf("retry steps: %s", got)
	}
	if i, b := w.countBuilds(mark); i != 0 || b != 0 {
		t.Fatalf("the retry ran %d installs and %d builds", i, b)
	}
	if m2.ResumedFrom == nil || m2.ResumedFrom.DeployID != d1.ID || m2.Steps[0].Detail != "Reused from deploy #1" {
		t.Fatalf("resumedFrom %+v, %+v", m2.ResumedFrom, m2.Steps[0])
	}
	d2, _ = w.st.GetDeploy(ctx, d2.ID)
	if d2.ReleaseID != rel1.ID || d2.Trigger != store.TriggerRetry {
		t.Fatalf("retry used release %d, want %d", d2.ReleaseID, rel1.ID)
	}
	if code, body := w.get("shop.localhost", "/"); code != 200 || body != fmt.Sprintf("v1|%d", rel1.ID) {
		t.Fatalf("serving %d %q", code, body)
	}
	if !strings.Contains(logOf(t, w.st, d2.ID), "Trying deploy #1 again from its release step") {
		t.Errorf("log:\n%s", logOf(t, w.st, d2.ID))
	}
	// Only the latest deploy can be tried again.
	if _, _, err := w.dep.Enqueue(ctx, Request{SiteID: site.ID, Trigger: store.TriggerRetry, RetryOf: d1.ID}); err != ErrNotRetryable {
		t.Errorf("retry of an older deploy: %v", err)
	}
}

func TestRetryBuildsAgainWhenBuildSettingsChanged(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	site, _ := w.site("shop", store.SiteNext, migrateFiles("v1"))
	site.Commands.Release = "pnpm db:migrate"
	site, _ = w.st.UpdateSite(ctx, site)
	fails := atomic.Bool{}
	fails.Store(true)
	w.hook = func(spec proc.Spec, stdout, stderr io.Writer) (int, bool) {
		if strings.Contains(strings.Join(spec.Args, " "), "db:migrate") && fails.Load() {
			return 1, true
		}
		return 0, false
	}
	d1, m1 := w.deploy(site.ID, store.TriggerCreate)
	if m1.Error == nil || m1.Error.Step != StepRelease {
		t.Fatalf("first deploy: %+v", m1.Error)
	}
	d1, _ = w.st.GetDeploy(ctx, d1.ID)
	// A NEXT_PUBLIC_ setting is read by the build.
	w.env.mu.Lock()
	w.env.vars["NEXT_PUBLIC_SITE"] = "https://shop.example"
	w.env.mu.Unlock()
	fails.Store(false)
	mark := len(w.run.Specs())
	d2, m2 := w.retry(site.ID, d1.ID)
	if m2.Error != nil {
		t.Fatalf("retry: %+v", m2.Error)
	}
	if i, b := w.countBuilds(mark); i != 1 || b != 1 {
		t.Fatalf("installs %d builds %d, want a full deploy", i, b)
	}
	if got := stepSummary(m2); strings.Contains(got, "skipped") {
		t.Fatalf("steps %s", got)
	}
	log := logOf(t, w.st, d2.ID)
	if !strings.Contains(log, "Trying deploy #1 again: building again, because the settings the build reads changed since.") {
		t.Errorf("log:\n%s", log)
	}
	// The kept release was superseded: deleted.
	rel1, _ := w.st.GetRelease(ctx, d1.ReleaseID)
	if rel1.Status == store.ReleaseResumable {
		t.Errorf("old release still resumable")
	}
	if _, err := os.Stat(rel1.Folder); err == nil && !strings.EqualFold(rel1.Folder, mustRelease(t, w, d2.ID).Folder) {
		t.Errorf("superseded release folder kept: %s", rel1.Folder)
	}
	// A runtime setting does not count.
	w.env.mu.Lock()
	w.env.vars["SECRET"] = "x"
	w.env.mu.Unlock()
}

func mustRelease(t *testing.T, w *world, deployID int64) store.Release {
	d, _ := w.st.GetDeploy(context.Background(), deployID)
	r, err := w.st.GetRelease(context.Background(), d.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRetryResumesAtStart(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	site, _ := w.site("shop", store.SiteNext, migrateFiles("v1"))
	w.unhealthy.Store(true)
	d1, m1 := w.deploy(site.ID, store.TriggerCreate)
	if m1.Error == nil || m1.Error.Step != StepHealth {
		t.Fatalf("first deploy: %+v", m1.Error)
	}
	d1, _ = w.st.GetDeploy(ctx, d1.ID)
	// A runtime setting changed meanwhile: still resumes.
	w.env.mu.Lock()
	w.env.vars["SECRET"] = "fixed"
	w.env.mu.Unlock()
	w.unhealthy.Store(false)
	mark := len(w.run.Specs())
	_, m2 := w.retry(site.ID, d1.ID)
	if m2.Error != nil {
		t.Fatalf("retry: %+v", m2.Error)
	}
	if got := stepSummary(m2); got != "fetch=skipped install=skipped build=skipped start=succeeded health=succeeded swap=succeeded prune=succeeded" {
		t.Fatalf("steps %s", got)
	}
	if i, b := w.countBuilds(mark); i != 0 || b != 0 {
		t.Fatalf("installs %d builds %d", i, b)
	}
	cur, _ := w.st.GetSite(ctx, site.ID)
	if cur.CurrentReleaseID != d1.ReleaseID {
		t.Errorf("serving release %d, want %d", cur.CurrentReleaseID, d1.ReleaseID)
	}
}

func TestFailedBuildIsNotResumable(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	site, _ := w.site("shop", store.SiteNext, migrateFiles("v1"))
	w.failBuild.Store(true)
	d1, m1 := w.deploy(site.ID, store.TriggerCreate)
	d1, _ = w.st.GetDeploy(ctx, d1.ID)
	if _, _, ok := w.dep.Resumable(ctx, d1, m1); ok {
		t.Fatal("a failed build is resumable")
	}
	w.failBuild.Store(false)
	mark := len(w.run.Specs())
	_, m2 := w.retry(site.ID, d1.ID)
	if m2.Error != nil {
		t.Fatalf("retry: %+v", m2.Error)
	}
	if i, b := w.countBuilds(mark); i != 1 || b != 1 {
		t.Fatalf("installs %d builds %d", i, b)
	}
}
