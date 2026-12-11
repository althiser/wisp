//go:build windows

package deploy

import (
	"slices"
	"strings"
	"testing"
	"time"

	"nextserver/internal/store"
)

// TestStartStallNoted: a start that prints only spinner frames is noted on
// the deploy while it keeps waiting, and the note stays when the health
// check then fails (SPEC section 21, "A start that says nothing").
func TestStartStallNoted(t *testing.T) {
	old := stallAfter
	stallAfter = 500 * time.Millisecond
	t.Cleanup(func() { stallAfter = old })

	w := newWorld(t)
	files := nextFiles("x")
	files["spinner.txt"] = "1"
	site, _ := w.site("mig", store.SiteNext, files)
	_, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error == nil || m.Error.Step != StepHealth {
		t.Fatalf("error %+v (%s)", m.Error, stepSummary(m))
	}
	st := m.Stall
	if st == nil || !strings.HasPrefix(st.Message, "The start has shown no progress for") ||
		!strings.HasPrefix(st.Spinner, "Applying migrations...") || !slices.Equal(st.Lines, []string{"[migrate] drizzle-kit migrate"}) {
		t.Fatalf("stall %+v", st)
	}
	// It kept waiting until the health timeout (3 s here).
	if hs := m.Step(StepHealth); hs.FinishedAt.Sub(hs.StartedAt) < 2500*time.Millisecond {
		t.Fatalf("health step ended after %s", hs.FinishedAt.Sub(hs.StartedAt))
	}
}

// TestHealthFailureSuggestions: the new version's last lines are read for
// suggestions, matched against the release folder.
func TestHealthFailureSuggestions(t *testing.T) {
	w := newWorld(t)
	files := nextFiles("x")
	files["notbuilt.txt"] = "1"
	site, _ := w.site("nb", store.SiteNext, files)
	_, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error == nil || m.Error.Step != StepHealth {
		t.Fatalf("error %+v (%s)", m.Error, stepSummary(m))
	}
	if len(m.Error.Suggestions) != 1 {
		t.Fatalf("suggestions %+v", m.Error.Suggestions)
	}
	s := m.Error.Suggestions[0]
	if s.Code != SuggestNotBuilt || s.Path != "apps/server/dist/index.js" || s.BuiltWith != "pnpm run build" || !strings.Contains(s.Line, "Cannot find module") {
		t.Fatalf("%+v", s)
	}
	if m.Stall != nil {
		t.Fatalf("stall on a quick exit: %+v", m.Stall)
	}
	// A plain build failure has none.
	w.failBuild.Store(true)
	_, m = w.deploy(site.ID, store.TriggerManual)
	if m.Error == nil || m.Error.Step != StepBuild || m.Error.Suggestions != nil {
		t.Fatalf("build failure %+v", m.Error)
	}
}
