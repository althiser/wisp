//go:build windows

package engine

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// Safer Switch over (SPEC section 19): names only a wildcard covers get
// NextServer's own record, every name under a connected domain is checked.

func dnsOf(i Import, host string) *ImportDNSChange {
	if i.Switch == nil {
		return nil
	}
	for k := range i.Switch.DNS {
		if i.Switch.DNS[k].Hostname == host {
			return &i.Switch.DNS[k]
		}
	}
	return nil
}

func TestSwitchOverWildcardOnlyName(t *testing.T) {
	w, _ := newWorlds(t, fixtureOpts{}, nil)
	ctx := context.Background()
	w.dns.zones = []string{"example.test"}
	// s9.example.test: a CNAME to another tunnel (repointed, as before).
	// www.s9.example.test: no record of its own; a wildcard sends it to
	// the Docker site's tunnel.
	w.dns.records["s9.example.test"] = "1111-old-tunnel.cfargotunnel.com"
	w.dns.records["*.s9.example.test"] = "2222-docker-tunnel.cfargotunnel.com"
	i := w.start("s9", ImportChoices{})
	i = w.waitImport(i.ID, ImportImported)
	w.waitState("s9", StateRunning)

	if _, err := w.e.CheckImport(ctx, i.ID); code(err) != CodeInvalidState {
		t.Fatalf("check before switching: %v", err)
	}
	if _, err := w.e.SwitchOver(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportSwitched)

	// The foreign CNAME path is unchanged.
	if r := dnsOf(i, "s9.example.test"); w.dns.record("s9.example.test") != ourTunnel || r == nil || !r.Repointed ||
		r.Wildcard != nil || r.OriginalTarget != "1111-old-tunnel.cfargotunnel.com" {
		t.Fatalf("repointed record %+v", r)
	}
	// The wildcard-only name got its own record; the wildcard is untouched.
	r := dnsOf(i, "www.s9.example.test")
	if r == nil || !r.Repointed || r.Wildcard == nil || *r.Wildcard != "*.s9.example.test" ||
		r.OriginalTarget != "2222-docker-tunnel.cfargotunnel.com" || w.dns.record("www.s9.example.test") != ourTunnel {
		t.Fatalf("wildcard-only record %+v", r)
	}
	if w.dns.record("*.s9.example.test") != "2222-docker-tunnel.cfargotunnel.com" {
		t.Fatal("the wildcard changed")
	}
	if len(i.Switch.Hints) != 0 {
		t.Fatalf("hints %v", i.Switch.Hints)
	}
	// Both names were checked and reached NextServer.
	if len(i.Switch.Checks) != 2 || i.Switch.Warning || !i.Switch.Checks[0].OK || !i.Switch.Checks[1].OK {
		t.Fatalf("checks %+v", i.Switch.Checks)
	}
	if st := stepStatus(i); st["reach"] != "done" || st["domains"] != "done" {
		t.Fatalf("steps %v", st)
	}
	if !slices.Contains(i.Actions, ActionCheck) {
		t.Fatalf("actions %v", i.Actions)
	}

	// Switch back deletes NextServer's record for the wildcard-only name
	// (not the wildcard) and puts back the other tunnel's CNAME.
	if _, err := w.e.SwitchBack(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportImported)
	if _, ok := w.dns.records["www.s9.example.test"]; ok {
		t.Fatalf("NextServer's record for www stayed: %v", w.dns.callsNow())
	}
	if w.dns.record("*.s9.example.test") != "2222-docker-tunnel.cfargotunnel.com" ||
		w.dns.record("s9.example.test") != "1111-old-tunnel.cfargotunnel.com" {
		t.Fatalf("records after switch back: %v", w.dns.records)
	}
	calls := w.dns.callsNow()
	if !slices.Contains(calls, "unroute www.s9.example.test") || !slices.Contains(calls, "restore s9.example.test") ||
		slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "*.") }) {
		t.Fatalf("calls %v", calls)
	}
	if i.Switch != nil {
		t.Fatalf("switch record kept: %+v", i.Switch)
	}
}

func TestSwitchOverCheckWarningAndCheckAgain(t *testing.T) {
	w, _ := newWorlds(t, fixtureOpts{}, nil)
	ctx := context.Background()
	w.dns.zones = []string{"example.test"}
	w.dns.records["s9.example.test"] = "1111-old-tunnel.cfargotunnel.com"
	w.dns.setFailing("www.s9.example.test", &NameProblem{Code: "other_server", Message: "This name reaches a different server, not NextServer.", Details: "HTTP 502"})
	// A name outside the connected domains is neither routed nor checked.
	i := w.start("s9", ImportChoices{Domains: []string{"s9.example.test", "www.s9.example.test", "shop.example.org"}})
	w.dns.records["*.example.org"] = "3333-elsewhere.cfargotunnel.com"
	i = w.waitImport(i.ID, ImportImported)
	w.waitState("s9", StateRunning)
	if _, err := w.e.SwitchOver(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportSwitched)

	if !i.Switch.Warning || len(i.Switch.Checks) != 2 {
		t.Fatalf("checks %+v", i.Switch.Checks)
	}
	var bad *ImportNameCheck
	for k := range i.Switch.Checks {
		c := &i.Switch.Checks[k]
		if c.Hostname == "www.s9.example.test" {
			bad = c
		} else if !c.OK || c.Hostname != "s9.example.test" {
			t.Fatalf("check %+v", c)
		}
	}
	if bad == nil || bad.OK || bad.Code == nil || *bad.Code != "other_server" || bad.Message == nil || !strings.Contains(*bad.Message, "different server") {
		t.Fatalf("failed check %+v", bad)
	}
	// The failing name was tried again until CheckWait passed.
	if n := w.dns.checked("www.s9.example.test"); n < 2 {
		t.Fatalf("www checked %d times", n)
	}
	if w.dns.checked("shop.example.org") != 0 || w.dns.record("shop.example.org") != "" {
		t.Fatal("a name outside the connected domains was checked or routed")
	}
	if dnsOf(i, "shop.example.org") != nil || len(i.Switch.Hints) != 2 || !strings.Contains(strings.Join(i.Switch.Hints, " "), "shop.example.org") {
		t.Fatalf("dns %+v hints %v", i.Switch.DNS, i.Switch.Hints)
	}
	var reach *ImportStep
	for k := range i.Steps {
		if i.Steps[k].Name == "reach" {
			reach = &i.Steps[k]
		}
	}
	if reach == nil || reach.Status != "done" || reach.Message == nil || !strings.Contains(*reach.Message, "www.s9.example.test") {
		t.Fatalf("reach step %+v", reach)
	}
	if !slices.Equal(i.Actions, []string{ActionSwitchBack, ActionDone, ActionCheck}) {
		t.Fatalf("actions %v", i.Actions)
	}

	// Check again while it still fails: still a warning, checked once more.
	before := w.dns.checked("www.s9.example.test")
	i, err := w.e.CheckImport(ctx, i.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !i.Switch.Warning || w.dns.checked("www.s9.example.test") != before+1 {
		t.Fatalf("check again while failing: %+v (%d checks)", i.Switch.Checks, w.dns.checked("www.s9.example.test"))
	}
	// Fixed: Check again clears the warning.
	w.dns.setFailing("www.s9.example.test", nil)
	i, err = w.e.CheckImport(ctx, i.ID)
	if err != nil {
		t.Fatal(err)
	}
	if i.Switch.Warning || i.State != ImportSwitched {
		t.Fatalf("after the fix: %+v", i.Switch.Checks)
	}
	for _, c := range i.Switch.Checks {
		if !c.OK || c.Code != nil || c.Message != nil {
			t.Fatalf("check %+v", c)
		}
	}
	got, _ := w.e.GetImport(ctx, i.ID)
	if got.Switch == nil || got.Switch.Warning {
		t.Fatal("the cleared warning wasn't saved")
	}
}

func TestSwitchOverWithoutCloudflareSkipsChecks(t *testing.T) {
	w, _ := newWorlds(t, fixtureOpts{}, nil)
	ctx := context.Background()
	// Not connected: a wildcard means nothing to NextServer, nothing is
	// checked and Check again is not offered.
	w.dns.records["*.s9.example.test"] = "2222-docker-tunnel.cfargotunnel.com"
	i := w.start("s9", ImportChoices{})
	i = w.waitImport(i.ID, ImportImported)
	w.waitState("s9", StateRunning)
	if _, err := w.e.SwitchOver(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportSwitched)
	if len(i.Switch.Checks) != 0 || i.Switch.Warning || len(i.Switch.DNS) != 0 || len(i.Switch.Hints) != 2 {
		t.Fatalf("switch %+v", i.Switch)
	}
	if st := stepStatus(i); st["reach"] != "skipped" {
		t.Fatalf("steps %v", st)
	}
	if slices.Contains(i.Actions, ActionCheck) {
		t.Fatalf("actions %v", i.Actions)
	}
	if _, err := w.e.CheckImport(ctx, i.ID); code(err) != CodeInvalidState {
		t.Fatalf("check again without Cloudflare: %v", err)
	}
	if n := len(w.dns.checks); n != 0 {
		t.Fatalf("checked %v", w.dns.checks)
	}
}
