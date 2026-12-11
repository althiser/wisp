//go:build windows

package svc

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWorkerNameRoundTrip(t *testing.T) {
	for _, site := range []string{
		"a", "0", "blog", "my-site", "a1-b2-c3", "123",
		strings.Repeat("x", 40), "con1", "x-" + strings.Repeat("9", 38),
	} {
		name, err := WorkerServiceName(site)
		if err != nil {
			t.Fatalf("WorkerServiceName(%q): %v", site, err)
		}
		if name != WorkerPrefix+site {
			t.Errorf("WorkerServiceName(%q) = %q", site, name)
		}
		for _, n := range []string{name, strings.ToUpper(name), strings.ToLower(name)} {
			got, ok := SiteFromWorkerServiceName(n)
			if !ok || got != site {
				t.Errorf("SiteFromWorkerServiceName(%q) = %q, %v; want %q", n, got, ok, site)
			}
		}
		acct, err := WorkerAccount(site)
		if err != nil || acct != `NT SERVICE\`+name {
			t.Errorf("WorkerAccount(%q) = %q, %v", site, acct, err)
		}
	}
}

func TestWorkerNameRejectsAwkwardSites(t *testing.T) {
	for _, site := range []string{
		"", "Blog", "my site", "my_site", "-a", "a-", "a--b", "a.b", `a\b`, "a/b",
		"con", "nul", "com1", "lpt9", "café", strings.Repeat("x", 41), "a\x00b",
	} {
		if n, err := WorkerServiceName(site); err == nil {
			t.Errorf("WorkerServiceName(%q) = %q, want error", site, n)
		}
		if _, err := WorkerAccount(site); err == nil {
			t.Errorf("WorkerAccount(%q) accepted", site)
		}
		if _, err := SiteSID(site); err == nil {
			t.Errorf("SiteSID(%q) accepted", site)
		}
	}
}

func TestSiteFromForeignServiceNames(t *testing.T) {
	for _, n := range []string{
		"", "NextServer", WorkerPrefix, WorkerPrefix + "Bad Name", WorkerPrefix + "a--b",
		WorkerPrefix + "con", "NextServer-sitex", "Spooler", "xNextServer-site-blog",
	} {
		if site, ok := SiteFromWorkerServiceName(n); ok {
			t.Errorf("SiteFromWorkerServiceName(%q) = %q, want no match", n, site)
		}
	}
	got := workerSites([]string{"Spooler", WorkerPrefix + "zeta", "nextserver-site-alpha", "NextServer", WorkerPrefix + "Bad Name"})
	if strings.Join(got, ",") != "alpha,zeta" {
		t.Errorf("workerSites = %v", got)
	}
}

func TestServiceSIDKnownPair(t *testing.T) {
	const name = "nextserver-spike-s8-7a3f436a-w"
	const want = "S-1-5-80-2863307126-3200346131-511775098-3911955341-731795104"
	for _, n := range []string{name, strings.ToUpper(name), "NextServer-Spike-S8-7A3F436A-W"} {
		if got := ServiceSIDString(n); got != want {
			t.Errorf("ServiceSIDString(%q) = %s, want %s", n, got, want)
		}
	}
	sid, err := ServiceSID(name)
	if err != nil {
		t.Fatal(err)
	}
	if !sid.IsValid() || sid.String() != want {
		t.Errorf("ServiceSID = %v", sid)
	}
	// Windows' own well-known value for a service everyone has: the
	// TrustedInstaller service SID.
	if got := ServiceSIDString("TrustedInstaller"); got != "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464" {
		t.Errorf("TrustedInstaller SID = %s", got)
	}
}

func TestSiteSID(t *testing.T) {
	s, err := SiteSIDString("blog")
	if err != nil {
		t.Fatal(err)
	}
	if s != ServiceSIDString(WorkerPrefix+"blog") || !strings.HasPrefix(s, "S-1-5-80-") {
		t.Errorf("SiteSIDString(blog) = %s", s)
	}
	sid, err := SiteSID("blog")
	if err != nil || sid.String() != s {
		t.Errorf("SiteSID(blog) = %v, %v", sid, err)
	}
	other, _ := SiteSID("blog2")
	if sid.Equals(other) {
		t.Error("two sites share a SID")
	}
	if _, err := windows.StringToSid(s); err != nil {
		t.Error(err)
	}
}

func TestExeFromCommandLine(t *testing.T) {
	for in, want := range map[string]string{
		`"C:\NextServer\nextserver.exe" service`:       `C:\NextServer\nextserver.exe`,
		`"C:\Program Files\NS\nextserver.exe" service`: `C:\Program Files\NS\nextserver.exe`,
		`C:\NextServer\nextserver.exe service`:         `C:\NextServer\nextserver.exe`,
		`C:\NextServer\nextserver.exe`:                 `C:\NextServer\nextserver.exe`,
		`  "C:\NextServerTest\nextserver.exe"  `:       `C:\NextServerTest\nextserver.exe`,
		``:                                             ``,
		`"C:\unterminated`:                             ``,
	} {
		if got := ExeFromCommandLine(in); got != want {
			t.Errorf("ExeFromCommandLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInstallInfoNeedsAdmin(t *testing.T) {
	if _, err := LoadInstallInfo(); err != nil {
		t.Errorf("LoadInstallInfo: %v", err)
	}
	if isAdmin() {
		t.Skip("elevated: would change the machine")
	}
	if err := SaveInstallInfo(InstallInfo{Dir: `C:\x`}); !errors.Is(err, ErrNotAdmin) {
		t.Errorf("SaveInstallInfo unelevated: %v", err)
	}
}
