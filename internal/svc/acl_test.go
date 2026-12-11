//go:build windows

package svc

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/windows"

	"nextserver/internal/paths"
)

// testRoot builds an install root in a temporary folder, locks it down with
// the unelevated test user added to the full-control list (so cleanup still
// works), and returns it with that user's SID.
func testRoot(t *testing.T) (paths.Layout, *windows.SID) {
	t.Helper()
	l, err := paths.New(filepath.Join(t.TempDir(), "NextServer"))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.Root(), ExeName), []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	me, err := u.User.Sid.Copy()
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyProtections(BasePlan(l, me)); err != nil {
		t.Fatal(err)
	}
	return l, me
}

// countWrites records DACL writes for the duration of the test.
func countWrites(t *testing.T) *[]string {
	t.Helper()
	var w []string
	old := aclWritten
	aclWritten = func(p string, local bool) {
		if local {
			p += " (local)"
		}
		w = append(w, p)
	}
	t.Cleanup(func() { aclWritten = old })
	return &w
}

type gotACE struct {
	mask      uint32
	inherit   uint32
	inherited bool
}

// entries returns the allow entries of sid on path.
func entries(t *testing.T, path string, sid *windows.SID) []gotACE {
	t.Helper()
	_, _, aces, err := readDACL(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []gotACE
	for _, a := range aces {
		if a.sid != nil && a.sid.Equals(sid) {
			if a.typ != windows.ACCESS_ALLOWED_ACE_TYPE {
				t.Errorf("%s: non-allow entry for %s", path, sid)
			}
			out = append(out, gotACE{a.mask, uint32(a.flags & 0x0F), a.flags&aceInherited != 0})
		}
	}
	return out
}

func protected(t *testing.T, path string) bool {
	t.Helper()
	sd, _, _, err := readDACL(path)
	if err != nil {
		t.Fatal(err)
	}
	ctl, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	return ctl&windows.SE_DACL_PROTECTED != 0
}

func TestBasePlan(t *testing.T) {
	l, me := testRoot(t)
	sys, admins := mustSID(sidSystem), mustSID(sidAdmins)
	for _, p := range []string{l.Root(), l.DataDir()} {
		if !protected(t, p) {
			t.Errorf("%s is not protected from inheritance", p)
		}
		_, _, aces, _ := readDACL(p)
		if len(aces) != 3 {
			d, _ := DescribeDACL(p)
			t.Errorf("%s: %d entries, want SYSTEM, Administrators, test user: %s", p, len(aces), d)
		}
		for _, s := range []*windows.SID{sys, admins, me} {
			if e := entries(t, p, s); len(e) != 1 || e[0] != (gotACE{MaskFull, InheritAll, false}) {
				t.Errorf("%s: %s = %+v", p, s, e)
			}
		}
	}
	// Everything else inherits SYSTEM and Administrators from the root.
	for _, p := range []string{l.SitesDir(), l.ToolsDir(), l.LogsDir()} {
		if protected(t, p) {
			t.Errorf("%s is protected", p)
		}
		if e := entries(t, p, admins); len(e) != 1 || !e[0].inherited || e[0].mask != MaskFull {
			t.Errorf("%s: Administrators = %+v", p, e)
		}
	}
	// Re-applying changes nothing.
	w := countWrites(t)
	if err := ApplyProtections(BasePlan(l, me)); err != nil {
		t.Fatal(err)
	}
	if len(*w) != 0 {
		t.Errorf("re-applying the base plan wrote %v", *w)
	}
}

func TestSitePlanAppliedAndRemoved(t *testing.T) {
	l, me := testRoot(t)
	blog, _ := SiteSID("blog")
	shop, _ := SiteSID("shop")
	if err := PrepareSite(l, "blog", blog); err != nil {
		t.Fatal(err)
	}
	if err := PrepareSite(l, "shop", shop); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(l.Root(), ExeName)
	want := map[string]gotACE{
		l.Root():          {MaskRX, InheritNone, false},
		l.SitesDir():      {MaskRX, InheritNone, false},
		l.SiteDir("blog"): {MaskModify, InheritAll, false},
		exe:               {MaskRX, InheritNone, false},
		// inherited copies below the grants
		l.ReleasesDir("blog"): {MaskModify, InheritAll, true},
		l.SiteHome("blog"):    {MaskModify, InheritAll, true},
	}
	for p, w := range want {
		if e := entries(t, p, blog); len(e) != 1 || e[0] != w {
			d, _ := DescribeDACL(p)
			t.Errorf("%s: blog = %+v, want %+v (%s)", p, e, w, d)
		}
	}
	// Nothing reaches data, logs, backups, the other site, or tools (which
	// the Users group reads: ToolsPlan).
	for _, p := range []string{l.ToolsDir(), l.ShimDir(), l.DataDir(), l.LogsDir(), l.SiteLogsDir("blog"), l.BackupsDir(), l.SiteDir("shop"), l.ReleasesDir("shop")} {
		if e := entries(t, p, blog); len(e) != 0 {
			t.Errorf("%s: blog has %+v", p, e)
		}
	}
	if e := entries(t, l.SiteDir("shop"), shop); len(e) != 1 || e[0].mask != MaskModify {
		t.Errorf("shop's own folder: %+v", e)
	}
	// The root stays protected and its children keep inheriting from it
	// after the non-propagating writes.
	if !protected(t, l.Root()) || protected(t, l.SitesDir()) {
		t.Error("protection flags changed")
	}
	if e := entries(t, l.SitesDir(), me); len(e) != 1 || !e[0].inherited {
		t.Errorf("sites lost its inherited entries: %+v", e)
	}
	if !strings.HasPrefix(mustDescribe(t, l.Root()), "D:PAI") {
		t.Errorf("root DACL = %s", mustDescribe(t, l.Root()))
	}

	// Re-applying the base keeps the site grants; re-applying the site plan
	// writes nothing.
	w := countWrites(t)
	if err := ApplyProtections(BasePlan(l, me)); err != nil {
		t.Fatal(err)
	}
	if err := PrepareSite(l, "blog", blog); err != nil {
		t.Fatal(err)
	}
	if len(*w) != 0 {
		t.Errorf("re-applying wrote %v", *w)
	}

	// A drifted grant is corrected; the root write does not walk the tree.
	if err := ApplyRules([]Rule{{Path: l.Root(), SID: blog, Mask: MaskReadAttr, Inherit: InheritNone}}); err != nil {
		t.Fatal(err)
	}
	*w = nil
	if err := PrepareSite(l, "blog", blog); err != nil {
		t.Fatal(err)
	}
	if len(*w) != 1 || (*w)[0] != l.Root()+" (local)" {
		t.Errorf("drift repair wrote %v", *w)
	}

	// Removing blog's plan leaves shop alone and is idempotent.
	if err := ApplyRules(RemoveSitePlan(l, "blog", blog)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{l.Root(), l.SitesDir(), l.SiteDir("blog"), l.ReleasesDir("blog"), l.ToolsDir(), l.ShimDir(), exe} {
		if e := entries(t, p, blog); len(e) != 0 {
			t.Errorf("%s: blog still has %+v", p, e)
		}
	}
	for _, p := range []string{l.Root(), l.SiteDir("shop"), exe} {
		if e := entries(t, p, shop); len(e) != 1 {
			t.Errorf("%s: shop = %+v", p, e)
		}
	}
	*w = nil
	if err := ApplyRules(RemoveSitePlan(l, "blog", blog)); err != nil {
		t.Fatal(err)
	}
	if len(*w) != 0 {
		t.Errorf("second removal wrote %v", *w)
	}
	// Removal tolerates a site folder that is already gone.
	if err := os.RemoveAll(l.SiteDir("shop")); err != nil {
		t.Fatal(err)
	}
	if err := ApplyRules(RemoveSitePlan(l, "shop", shop)); err != nil {
		t.Fatal(err)
	}
	if e := entries(t, l.Root(), shop); len(e) != 0 {
		t.Errorf("root: shop still has %+v", e)
	}
}

func TestToolsPlanOnceForAllSites(t *testing.T) {
	l, me := testRoot(t)
	users := UsersSID()
	w := countWrites(t)
	if err := ApplyRules(ToolsPlan(l)); err != nil {
		t.Fatal(err)
	}
	if len(*w) != 1 || (*w)[0] != l.ToolsDir() {
		t.Errorf("tools plan wrote %v", *w)
	}
	if e := entries(t, l.ToolsDir(), users); len(e) != 1 || e[0] != (gotACE{MaskRX, InheritAll, false}) {
		t.Errorf("tools: Users = %+v", e)
	}
	if e := entries(t, l.ShimDir(), users); len(e) != 1 || e[0] != (gotACE{MaskRX, InheritAll, true}) {
		t.Errorf("shim: Users = %+v", e)
	}
	// Users reach nothing else.
	for _, p := range []string{l.Root(), l.DataDir(), l.SitesDir(), l.LogsDir(), l.BackupsDir()} {
		if e := entries(t, p, users); len(e) != 0 {
			t.Errorf("%s: Users = %+v", p, e)
		}
	}
	// Adding sites and re-applying never touches tools again.
	*w = nil
	blog, _ := SiteSID("blog")
	if err := PrepareSite(l, "blog", blog); err != nil {
		t.Fatal(err)
	}
	if err := ApplyRules(ToolsPlan(l)); err != nil {
		t.Fatal(err)
	}
	for _, p := range *w {
		if strings.HasPrefix(p, l.ToolsDir()) {
			t.Errorf("tools written again: %v", *w)
		}
	}
	// Re-applying the base keeps the tools grant (it is on tools, not the root).
	if err := ApplyProtections(BasePlan(l, me)); err != nil {
		t.Fatal(err)
	}
	if e := entries(t, l.ToolsDir(), users); len(e) != 1 {
		t.Errorf("tools grant lost after base re-apply: %+v", e)
	}
}

func TestSetOwnerIdempotent(t *testing.T) {
	dir := t.TempDir()
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	me := u.User.Sid
	var writes []string
	old := ownerWritten
	ownerWritten = func(p string) { writes = append(writes, p) }
	t.Cleanup(func() { ownerWritten = old })
	// Unelevated, the test can only make itself the owner; make sure the
	// owner differs first when possible, then that a second call writes
	// nothing.
	if err := SetOwner(dir, me); err != nil {
		t.Fatal(err)
	}
	writes = nil
	if err := SetOwner(dir, me); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 0 {
		t.Errorf("second SetOwner wrote %v", writes)
	}
	sd, _ := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if o, _, _ := sd.Owner(); o == nil || !o.Equals(me) {
		t.Errorf("owner = %v, want %v", o, me)
	}
	if !isAdmin() {
		if err := SetOwner(dir, AdministratorsSID()); err == nil {
			t.Error("an unelevated caller made Administrators the owner")
		}
		if err := SecureInstallRoot(mustLayout(t, filepath.Join(dir, "root"))); !errors.Is(err, ErrNotAdmin) {
			t.Errorf("SecureInstallRoot unelevated: %v, want ErrNotAdmin", err)
		}
	}
}

func mustLayout(t *testing.T, root string) paths.Layout {
	t.Helper()
	l, err := paths.New(root)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestRuleErrors(t *testing.T) {
	dir := t.TempDir()
	sid, _ := SiteSID("blog")
	if err := ApplyRules([]Rule{{Path: filepath.Join(dir, "missing"), SID: sid, Mask: MaskRX}}); err == nil {
		t.Error("grant on a missing path succeeded")
	}
	if err := ApplyRules([]Rule{{Path: dir, Mask: MaskRX}}); err == nil {
		t.Error("rule without a SID succeeded")
	}
	if err := ApplyProtections([]Protection{{Path: filepath.Join(dir, "missing"), Full: []*windows.SID{sid}}}); err == nil {
		t.Error("protection of a missing path succeeded")
	}
	if s := (Rule{Path: `C:\x`, SID: sid, Mask: MaskModify, Inherit: InheritAll}).String(); !strings.Contains(s, "M (OI)(CI)") {
		t.Errorf("Rule.String = %s", s)
	}
}

func mustDescribe(t *testing.T, p string) string {
	t.Helper()
	d, err := DescribeDACL(p)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestPrepareSiteConcurrent verifies that preparing several sites at the
// same time (as happens right after an upgrade when the service boots) never
// clobbers another site's ACE on shared paths (root, sites\, nextserver.exe).
func TestPrepareSiteConcurrent(t *testing.T) {
	l, _ := testRoot(t)
	sites := []string{"site-a", "site-b", "site-c", "site-d", "site-e", "site-f"}
	var wg sync.WaitGroup
	errs := make(chan error, len(sites))
	for _, name := range sites {
		wg.Add(1)
		go func(site string) {
			defer wg.Done()
			sid, err := SiteSID(site)
			if err != nil {
				errs <- err
				return
			}
			if err := PrepareSite(l, site, sid); err != nil {
				errs <- err
			}
		}(name)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	exe := filepath.Join(l.Root(), ExeName)
	for _, name := range sites {
		sid, _ := SiteSID(name)
		for _, p := range []string{l.Root(), l.SitesDir(), exe} {
			if e := entries(t, p, sid); len(e) != 1 || e[0].mask != MaskRX {
				t.Errorf("%s lost ACE on %s: %+v", name, p, e)
			}
		}
	}
}
