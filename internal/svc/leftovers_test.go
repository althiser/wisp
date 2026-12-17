//go:build windows

package svc

import (
	"encoding/xml"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// testLeftoverEnv is a scan over a temporary root: services lists the
// service names that exist, profiles maps lower-case folders to SIDs.
func testLeftoverEnv(t *testing.T, services []string, profiles map[string]string) leftoverEnv {
	t.Helper()
	return leftoverEnv{
		root: t.TempDir(),
		serviceExists: func(name string) (bool, error) {
			if strings.Contains(name, "broken") {
				return false, errors.New("cannot ask")
			}
			for _, s := range services {
				if strings.EqualFold(s, name) {
					return true, nil
				}
			}
			return false, nil
		},
		profiles: func() (map[string]string, error) { return profiles, nil },
	}
}

func TestFindLeftovers(t *testing.T) {
	env := testLeftoverEnv(t, []string{"WISP-site-live"}, nil)
	sid := "S-1-5-80-1-2-3-4-5"
	env.profiles = func() (map[string]string, error) {
		return map[string]string{strings.ToLower(filepath.Join(env.root, "WISP-site-gone")): sid}, nil
	}
	for _, d := range []string{"WISP-site-gone", "wisp-SITE-old.000", "WISP-site-live", "WISP-site-a&b",
		"WISP-site-broken", "Other", "WISP-site-", "WISP-site-target",
		// The PostgreSQL account's folder by its exact name only, never
		// another WISP-* name.
		"WISP-postgres", "WISP-postgresql", "WISP-postgres2", "WISP", "WISP-other"} {
		if err := os.Mkdir(filepath.Join(env.root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(env.root, "WISP-site-file"), []byte("x"), 0o644)
	// A junction is never followed or removed.
	junction := filepath.Join(env.root, "WISP-site-link")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, filepath.Join(env.root, "WISP-site-target")).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
	env.serviceExists = func(old func(string) (bool, error)) func(string) (bool, error) {
		return func(n string) (bool, error) {
			if strings.EqualFold(n, "WISP-site-target") {
				return true, nil
			}
			return old(n)
		}
	}(env.serviceExists)

	got, err := findLeftovers(env)
	if err == nil || !strings.Contains(err.Error(), "cannot ask") {
		t.Errorf("err = %v, want the failed service check", err)
	}
	var names []string
	for _, lo := range got {
		names = append(names, lo.Name)
	}
	if strings.Join(names, "|") != "WISP-postgres|WISP-site-gone|wisp-SITE-old.000" {
		t.Fatalf("leftovers %q", names)
	}
	if got[0].Site != "" || got[0].Service != "WISP-postgres" || got[0].Dir != filepath.Join(env.root, "WISP-postgres") {
		t.Errorf("postgres: %+v", got[0])
	}
	if got[1].SID != sid || got[1].Site != "gone" || got[1].Service != "WISP-site-gone" || got[1].Dir != filepath.Join(env.root, "WISP-site-gone") {
		t.Errorf("first site: %+v", got[1])
	}
	if got[2].SID != "" || got[2].Site != "old" || got[2].Service != "wisp-SITE-old" {
		t.Errorf("second site: %+v", got[2])
	}
	// While the PostgreSQL service exists its folder is not a leftover; a
	// junction by that name is never one either.
	pgEnv := testLeftoverEnv(t, []string{"wisp-POSTGRES"}, nil)
	os.Mkdir(filepath.Join(pgEnv.root, "WISP-postgres"), 0o755)
	os.Mkdir(filepath.Join(pgEnv.root, "target"), 0o755)
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(pgEnv.root, "WISP-postgres.000"), filepath.Join(pgEnv.root, "target")).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
	if got, err := findLeftovers(pgEnv); len(got) != 0 || err != nil {
		t.Errorf("postgres service present: %v %v", got, err)
	}
	pgEnv.serviceExists = func(string) (bool, error) { return false, nil }
	if got, _ := findLeftovers(pgEnv); len(got) != 1 || got[0].Name != "WISP-postgres" {
		t.Errorf("postgres service gone: %+v", got)
	}
	// A missing root is no leftovers.
	env.root = filepath.Join(env.root, "missing")
	if got, err := findLeftovers(env); len(got) != 0 || err != nil {
		t.Errorf("missing root: %v %v", got, err)
	}
}

func TestRemoveLeftover(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "WISP-site-gone")
	os.MkdirAll(filepath.Join(dir, "AppData"), 0o755)
	sid := "S-1-5-80-1-2-3-4-5"
	// The registration cannot be removed yet: the folder stays too.
	f := newFake(sid)
	f.failures[sid] = 2
	if err := removeLeftover(f, Leftover{Dir: dir, SID: sid}); err == nil {
		t.Fatal("no error while the profile is in use")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("folder removed while still registered: %v", err)
	}
	if err := removeLeftover(f, Leftover{Dir: dir, SID: sid}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) || f.present[sid] {
		t.Errorf("not removed: %v %v", err, f.present)
	}
	// No registration: just the folder.
	os.Mkdir(dir, 0o755)
	if err := removeLeftover(newFake(), Leftover{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("folder still there: %v", err)
	}
}

func TestCleanupScript(t *testing.T) {
	left := []Leftover{
		{Name: "WISP-site-alpha", Service: "WISP-site-alpha", Dir: `C:\Windows\ServiceProfiles\WISP-site-alpha`, SID: "S-1-5-80-1-2-3-4-5"},
		{Name: "WISP-site-beta.000", Service: "WISP-site-beta", Dir: `C:\Windows\ServiceProfiles\WISP-site-beta.000`},
		{Name: "WISP-postgres", Service: "WISP-postgres", Dir: `C:\Windows\ServiceProfiles\WISP-postgres`, SID: "S-1-5-80-6-7-8-9-10"},
	}
	dir := `C:\ProgramData\WISP-cleanup`
	s, err := cleanupScript(left, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"@echo off\r\n",
		`call :remove "WISP-site-alpha" "C:\Windows\ServiceProfiles\WISP-site-alpha" "S-1-5-80-1-2-3-4-5"` + "\r\n",
		`call :remove "WISP-site-beta" "C:\Windows\ServiceProfiles\WISP-site-beta.000" ""` + "\r\n",
		`call :remove "WISP-postgres" "C:\Windows\ServiceProfiles\WISP-postgres" "S-1-5-80-6-7-8-9-10"` + "\r\n",
		`schtasks.exe /delete /tn "WISP cleanup" /f`,
		`(goto) 2>nul & rd /s /q "C:\ProgramData\WISP-cleanup"`,
		"sc.exe query %1 >nul 2>&1\r\nif not errorlevel 1060 goto :eof\r\nif errorlevel 1061 goto :eof\r\nrd /s /q %2",
		`reg.exe delete "HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList\%~3" /f`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q:\n%s", want, s)
		}
	}
	// The deletes come after the calls; the task and folder go last.
	if strings.Index(s, "call :remove") > strings.Index(s, "schtasks.exe /delete") || strings.Index(s, "schtasks.exe /delete") > strings.Index(s, ":remove\r\n") {
		t.Errorf("order:\n%s", s)
	}
	t.Log("\n" + s)

	bad := []struct {
		name string
		lo   Leftover
		dir  string
	}{
		{"percent in folder", Leftover{Service: "WISP-site-a", Dir: `C:\Windows\ServiceProfiles\WISP-site-%a%`}, dir},
		{"quote", Leftover{Service: "WISP-site-a", Dir: `C:\Windows\ServiceProfiles\a" & del x "`}, dir},
		{"dotdot", Leftover{Service: "WISP-site-a", Dir: `C:\Windows\ServiceProfiles\..\System32`}, dir},
		{"relative", Leftover{Service: "WISP-site-a", Dir: `ServiceProfiles\WISP-site-a`}, dir},
		{"service name", Leftover{Service: "WISP-site-a&b", Dir: `C:\Windows\ServiceProfiles\WISP-site-a`}, dir},
		{"other service", Leftover{Service: "Spooler", Dir: `C:\Windows\ServiceProfiles\WISP-site-a`}, dir},
		{"other WISP service", Leftover{Service: "WISP-postgresql", Dir: `C:\Windows\ServiceProfiles\WISP-postgresql`}, dir},
		{"control service", Leftover{Service: "WISP", Dir: `C:\Windows\ServiceProfiles\WISP`}, dir},
		{"sid", Leftover{Service: "WISP-site-a", Dir: `C:\Windows\ServiceProfiles\WISP-site-a`, SID: "S-1-5-80-1 & x"}, dir},
		{"helper dir", Leftover{Service: "WISP-site-a", Dir: `C:\Windows\ServiceProfiles\WISP-site-a`}, `C:\Program Data (x86)\x`},
	}
	for _, b := range bad {
		if _, err := cleanupScript([]Leftover{b.lo}, b.dir); err == nil {
			t.Errorf("%s: accepted", b.name)
		}
	}
}

func TestCleanupTaskXML(t *testing.T) {
	x := cleanupTaskXML(`C:\ProgramData\WISP-cleanup\cleanup.cmd`)
	var task struct {
		Triggers struct {
			Boot *struct{ Enabled bool } `xml:"BootTrigger"`
		}
		Principals struct {
			Principal struct{ UserId, RunLevel string }
		}
		Actions struct {
			Exec struct{ Command, Arguments string }
		}
	}
	// encoding/xml does not read a UTF-16 declaration; the content is the same.
	if err := xml.Unmarshal([]byte(strings.Replace(x, `encoding="UTF-16"`, `encoding="UTF-8"`, 1)), &task); err != nil {
		t.Fatal(err)
	}
	if task.Triggers.Boot == nil || !task.Triggers.Boot.Enabled {
		t.Error("no boot trigger")
	}
	if task.Principals.Principal.UserId != "S-1-5-18" || task.Principals.Principal.RunLevel != "HighestAvailable" {
		t.Errorf("principal %+v", task.Principals.Principal)
	}
	if !strings.HasSuffix(strings.ToLower(task.Actions.Exec.Command), `\system32\cmd.exe`) ||
		task.Actions.Exec.Arguments != `/d /c "C:\ProgramData\WISP-cleanup\cleanup.cmd"` {
		t.Errorf("action %+v", task.Actions.Exec)
	}
	t.Log("\n" + x)
}

func TestScheduleCleanupNeedsAdmin(t *testing.T) {
	old := isAdmin
	isAdmin = func() bool { return false }
	defer func() { isAdmin = old }()
	called := false
	oldTasks := schtasks
	schtasks = func(...string) ([]byte, error) { called = true; return nil, nil }
	defer func() { schtasks = oldTasks }()
	if err := ScheduleCleanup([]Leftover{{Service: "WISP-site-a", Dir: `C:\Windows\ServiceProfiles\WISP-site-a`}}); !errors.Is(err, ErrNotAdmin) || called {
		t.Errorf("err %v, schtasks called %v", err, called)
	}
}
