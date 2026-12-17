//go:build windows

package svc

import (
	"strings"
	"testing"

	"wisp/internal/paths"
)

func TestTunnelServiceIdentity(t *testing.T) {
	if _, ok := SiteFromWorkerServiceName(TunnelServiceName); ok {
		t.Fatal("the tunnel service is taken for a site's worker")
	}
	if got := workerSites([]string{TunnelServiceName, PostgresServiceName, "WISP-site-shop"}); len(got) != 1 || got[0] != "shop" {
		t.Fatalf("workerSites %v", got)
	}
	sid, err := TunnelSID()
	if err != nil || sid.String() != ServiceSIDString(TunnelServiceName) {
		t.Fatalf("sid %v %v", sid, err)
	}
	site, _ := SiteSIDString("tunnel")
	pg, _ := PostgresSID()
	if site == sid.String() || pg.Equals(sid) {
		t.Fatal("the tunnel account is shared with another account")
	}
	if c := tunnelConfig(); c.ServiceStartName != `NT SERVICE\WISP-tunnel` || c.StartType != 3 {
		t.Fatalf("config %+v", c)
	}
	// Leftover cleanup covers the tunnel account by its exact name only.
	for name, want := range map[string]bool{"WISP-tunnel": true, "wisp-TUNNEL": true, "WISP-tunnels": false, "WISP-tunnel2": false} {
		if got := ownService(name); got != want {
			t.Errorf("ownService(%q) = %v", name, got)
		}
	}
}

func TestTunnelPlan(t *testing.T) {
	l, _ := paths.New(`C:\WISP`)
	sid, _ := TunnelSID()
	rules := TunnelPlan(l, sid)
	want := map[string]struct {
		mask    uint32
		inherit uint32
	}{
		`C:\WISP`:          {MaskReadAttr, InheritNone},
		`C:\WISP\tunnel`:   {MaskModify, InheritAll},
		`C:\WISP\WISP.exe`: {MaskRX, InheritNone},
	}
	if len(rules) != len(want) {
		t.Fatalf("rules %v", rules)
	}
	for _, r := range rules {
		w, ok := want[r.Path]
		if !ok || r.Mask != w.mask || r.Inherit != w.inherit || !r.SID.Equals(sid) {
			t.Errorf("rule %s", r)
		}
		// The sign-in certificates are handled under data\; the tunnel
		// account gets nothing there, nor in logs, sites or backups.
		for _, closed := range []string{l.DataDir(), l.CloudflareDir(), l.SitesDir(), l.LogsDir(), l.BackupsDir()} {
			if strings.EqualFold(r.Path, closed) {
				t.Errorf("rule on %s", closed)
			}
		}
	}
}
