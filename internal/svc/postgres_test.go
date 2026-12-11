//go:build windows

package svc

import (
	"path/filepath"
	"testing"

	"nextserver/internal/paths"
)

func TestPostgresServiceIdentity(t *testing.T) {
	if _, ok := SiteFromWorkerServiceName(PostgresServiceName); ok {
		t.Fatal("the PostgreSQL service is taken for a site's worker")
	}
	if got := workerSites([]string{PostgresServiceName, "NextServer-site-shop", "NextServer"}); len(got) != 1 || got[0] != "shop" {
		t.Fatalf("workerSites %v", got)
	}
	sid, err := PostgresSID()
	if err != nil || sid.String() != ServiceSIDString(PostgresServiceName) {
		t.Fatalf("sid %v %v", sid, err)
	}
	site, _ := SiteSIDString("postgres")
	if site == sid.String() {
		t.Fatal("a site named postgres shares the PostgreSQL account")
	}
	if c := postgresConfig(); c.ServiceStartName != `NT SERVICE\NextServer-postgres` || c.StartType != 3 {
		t.Fatalf("config %+v", c)
	}
}

func TestPostgresPlan(t *testing.T) {
	l, _ := paths.New(`C:\NextServer`)
	sid, _ := PostgresSID()
	rules := PostgresPlan(l, `D:\pgdata`, sid)
	want := map[string]struct {
		mask    uint32
		inherit uint32
	}{
		`C:\NextServer`:                {MaskReadAttr, InheritNone},
		`C:\NextServer\postgres`:       {MaskModify, InheritAll},
		`D:\pgdata`:                    {MaskModify, InheritAll},
		`C:\NextServer\nextserver.exe`: {MaskRX, InheritNone},
	}
	if len(rules) != len(want) {
		t.Fatalf("rules %v", rules)
	}
	for _, r := range rules {
		w, ok := want[r.Path]
		if !ok || r.Mask != w.mask || r.Inherit != w.inherit || !r.SID.Equals(sid) {
			t.Errorf("rule %s", r)
		}
		for _, closed := range []string{l.DataDir(), l.SitesDir(), l.LogsDir(), l.BackupsDir()} {
			if r.Path == closed {
				t.Errorf("rule on %s", closed)
			}
		}
	}
	if !within(l.Root(), filepath.Join(l.Root(), "pgdata")) || within(l.Root(), `D:\pgdata`) || within(l.Root(), `C:\NextServerX`) {
		t.Fatal("within")
	}
}
