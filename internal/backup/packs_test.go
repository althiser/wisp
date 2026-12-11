package backup

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// packPG adds what several servers and extension packs give (SPEC section
// 22): each database's server state, its version and packs, and installing
// a backup's packs before a restore.
type packPG struct {
	*fakePG
	version   string
	packs     []string
	states    map[string]string
	ensured   [][]string
	ensureErr error
}

func (p *packPG) DatabaseServerState(db string) string {
	if s, ok := p.states[db]; ok {
		return s
	}
	return p.ServerState()
}

func (p *packPG) DatabaseDetails(_ context.Context, db string) (string, []string, error) {
	return p.version, p.packs, nil
}

type userErr struct{ msg string }

func (e userErr) Error() string       { return "pack_missing: " + e.msg }
func (e userErr) UserMessage() string { return e.msg }

func (p *packPG) EnsurePacks(_ context.Context, db string, packs []string) error {
	p.ensured = append(p.ensured, append([]string{db}, packs...))
	return p.ensureErr
}

func TestBackupRecordsPacksAndRestoreInstallsThemFirst(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pg := &packPG{fakePG: h.pg, version: "17.12.0", packs: []string{"timescaledb-2.32.1-pg17"}, states: map[string]string{}}
	h.m.o.Postgres = pg
	r := h.backUp(t)
	mf := readManifest(t, filepath.Join(h.dest, r.File))
	if mf.Postgres != "17.12.0" || !slices.Equal(mf.Packs, pg.packs) {
		t.Fatalf("manifest postgres %q packs %v", mf.Postgres, mf.Packs)
	}

	// A pack that can't be installed stops the restore before anything.
	h.pg.data["shop"] = "v2"
	pg.ensureErr = userErr{"The TimescaleDB pack isn't available for PostgreSQL 16. Nothing was changed."}
	h.set(h.clock().Add(time.Hour))
	if _, err := h.m.Restore(ctx, "shop", r.File, "", []string{PartDatabase}, "", "shop"); err != nil {
		t.Fatal(err)
	}
	h.events = nil
	h.drain(t)
	got := h.lastRestore(t)
	if got.Status != StatusFailed || got.Error == nil || got.Error.Code != CodePackMissing || !strings.Contains(got.Error.Message, "PostgreSQL 16") {
		t.Fatalf("restore %+v %+v", got, got.Error)
	}
	if len(h.events) != 0 || h.pg.data["shop"] != "v2" {
		t.Fatalf("something changed: %v", h.events)
	}

	// Installed: the packs go in first, then the database is restored.
	pg.ensureErr = nil
	pg.ensured = nil
	h.set(h.clock().Add(time.Hour))
	if _, err := h.m.Restore(ctx, "shop", r.File, "", []string{PartDatabase}, "", "shop"); err != nil {
		t.Fatal(err)
	}
	h.drain(t)
	if got := h.lastRestore(t); got.Status != StatusSucceeded {
		t.Fatalf("restore %+v %+v", got, got.Error)
	}
	if len(pg.ensured) == 0 || !slices.Equal(pg.ensured[0], []string{"shop", "timescaledb-2.32.1-pg17"}) || h.pg.data["shop"] != "v1" {
		t.Fatalf("ensured %v data %v", pg.ensured, h.pg.data)
	}
}

func TestBackupChecksTheDatabasesOwnServer(t *testing.T) {
	h := newHarness(t)
	pg := &packPG{fakePG: h.pg, states: map[string]string{"shop": "off"}}
	h.m.o.Postgres = pg
	if p := h.m.serverProblem("shop"); p == nil || p.Code != CodeServerOff {
		t.Fatalf("problem %+v", p)
	}
	pg.states["shop"] = "running"
	h.pg.state = "off" // the default server is off; shop's is not
	if p := h.m.serverProblem("shop"); p != nil {
		t.Fatalf("problem %+v", p)
	}
}
