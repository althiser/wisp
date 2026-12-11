//go:build windows

package svc

import (
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	wsvc "golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const testExe = `C:\NextServer\nextserver.exe`

// asNonAdmin makes every machine-changing function believe the caller is not
// elevated, so these tests never reach the SCM even in an elevated shell.
func asNonAdmin(t *testing.T) {
	t.Helper()
	old := isAdmin
	isAdmin = func() bool { return false }
	t.Cleanup(func() { isAdmin = old })
}

func checkAdminErr(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrNotAdmin) {
		t.Errorf("%s: err = %v, want ErrNotAdmin", what, err)
		return
	}
	msg := err.Error()
	if !strings.Contains(msg, "administrator") || strings.Contains(msg, ". ") || strings.Contains(msg, "\n") {
		t.Errorf("%s: not a one-sentence administrator error: %q", what, msg)
	}
}

func TestChangesNeedAdmin(t *testing.T) {
	asNonAdmin(t)
	checkAdminErr(t, "InstallControl", InstallControl(testExe, "service"))
	_, err := StartControl(time.Second)
	checkAdminErr(t, "StartControl", err)
	checkAdminErr(t, "StopControl", StopControl(time.Second))
	_, err = EnsureWorker("blog", testExe)
	checkAdminErr(t, "EnsureWorker", err)
	_, err = StartWorker("blog", `\\.\pipe\x`, time.Second)
	checkAdminErr(t, "StartWorker", err)
	checkAdminErr(t, "StopWorker", StopWorker("blog", time.Second))
	checkAdminErr(t, "DeleteWorker", DeleteWorker("blog", time.Second))
	r := Uninstall(time.Second)
	if r.ControlRemoved || len(r.WorkersRemoved) != 0 || len(r.Problems) != 1 {
		t.Fatalf("Uninstall = %+v", r)
	}
	checkAdminErr(t, "Uninstall", r.Problems[0])
}

func TestArgumentErrorsComeFirst(t *testing.T) {
	asNonAdmin(t)
	if err := InstallControl(`nextserver.exe`); err == nil || errors.Is(err, ErrNotAdmin) || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative exe: %v", err)
	}
	if _, err := EnsureWorker("blog", `bin\nextserver.exe`); err == nil || errors.Is(err, ErrNotAdmin) {
		t.Errorf("relative worker exe: %v", err)
	}
	for _, f := range []func() error{
		func() error { _, err := EnsureWorker("Bad Name", testExe); return err },
		func() error { _, err := StartWorker("a--b", "p", time.Second); return err },
		func() error { return StopWorker("", time.Second) },
		func() error { return DeleteWorker("con", time.Second) },
		func() error { _, err := WorkerStatus("x y"); return err },
	} {
		if err := f(); err == nil || errors.Is(err, ErrNotAdmin) {
			t.Errorf("invalid site accepted or reported as admin problem: %v", err)
		}
	}
	if _, err := StartWorker("blog", "", time.Second); err == nil || errors.Is(err, ErrNotAdmin) {
		t.Errorf("empty pipe: %v", err)
	}
}

func TestWrapErr(t *testing.T) {
	err := wrapErr("registering the NextServer service", windows.ERROR_ACCESS_DENIED)
	checkAdminErr(t, "wrapErr", err)
	if got := err.Error(); got != "registering the NextServer service needs administrator rights, so run NextServer as administrator" {
		t.Errorf("message = %q", got)
	}
	err = wrapErr("x", windows.ERROR_SERVICE_DISABLED)
	if errors.Is(err, ErrNotAdmin) || !errors.Is(err, windows.ERROR_SERVICE_DISABLED) {
		t.Errorf("wrapErr lost the cause: %v", err)
	}
	if markedErr("s", windows.ERROR_SERVICE_MARKED_FOR_DELETE) == nil || markedErr("s", windows.ERROR_ACCESS_DENIED) != nil {
		t.Error("markedErr")
	}
}

func TestCommandLine(t *testing.T) {
	got := commandLine(`C:\Program Files\NextServer\nextserver.exe`, workerArgs("blog"))
	if want := `"C:\Program Files\NextServer\nextserver.exe" worker --site blog`; got != want {
		t.Errorf("commandLine = %s, want %s", got, want)
	}
	if got := commandLine(`C:\NextServer\nextserver.exe`, []string{"service", "a b", `x"y`}); got != `C:\NextServer\nextserver.exe service "a b" x\"y` {
		t.Errorf("commandLine = %s", got)
	}
}

func TestWorkerConfig(t *testing.T) {
	name, _ := WorkerServiceName("blog")
	c := workerConfig("blog", name)
	if c.ServiceStartName != `NT SERVICE\NextServer-site-blog` || c.StartType != mgr.StartManual ||
		c.SidType != windows.SERVICE_SID_TYPE_UNRESTRICTED || c.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS || c.Password != "" {
		t.Errorf("workerConfig = %+v", c)
	}
	acct, _ := WorkerAccount("blog")
	if c.ServiceStartName != acct {
		t.Error("worker config and WorkerAccount disagree")
	}
	want := commandLine(testExe, workerArgs("blog"))
	cur := c
	cur.BinaryPathName = want
	cur.ServiceStartName = strings.ToLower(cur.ServiceStartName)
	if workerNeedsUpdate(cur, c, strings.ToUpper(want)) {
		t.Error("an identical config (case aside) needs an update")
	}
	for _, mut := range []func(*mgr.Config){
		func(x *mgr.Config) { x.ServiceStartName = "LocalSystem" },
		func(x *mgr.Config) { x.BinaryPathName = `C:\Other\nextserver.exe worker --site blog` },
		func(x *mgr.Config) { x.StartType = mgr.StartAutomatic },
		func(x *mgr.Config) { x.SidType = windows.SERVICE_SID_TYPE_NONE },
		func(x *mgr.Config) { x.DelayedAutoStart = true },
		func(x *mgr.Config) { x.Description = "changed" },
	} {
		x := cur
		mut(&x)
		if !workerNeedsUpdate(x, c, want) {
			t.Errorf("drift not detected: %+v", x)
		}
	}
	cc := controlConfig()
	if cc.ServiceStartName != "LocalSystem" || cc.StartType != mgr.StartAutomatic || cc.DelayedAutoStart {
		t.Errorf("controlConfig = %+v", cc)
	}
	if len(recoveryActions) != 3 || recoveryActions[0].Type != mgr.ServiceRestart || recoveryActions[2].Delay != 2*time.Minute {
		t.Errorf("recoveryActions = %+v", recoveryActions)
	}
}

func TestPrivilegeBlock(t *testing.T) {
	b, err := privilegeBlock([]string{"SeChangeNotifyPrivilege", "SeX"})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(windowsUTF16ToRunes(b)); got != "SeChangeNotifyPrivilege\x00SeX\x00\x00" {
		t.Errorf("block = %q", got)
	}
	b, _ = privilegeBlock(workerPrivileges)
	if len(b) != len("SeChangeNotifyPrivilege")+2 {
		t.Errorf("worker block has %d units", len(b))
	}
}

func windowsUTF16ToRunes(u []uint16) []rune {
	r := make([]rune, len(u))
	for i, c := range u {
		r[i] = rune(c)
	}
	return r
}

func TestStatusString(t *testing.T) {
	cases := map[string]Status{
		"not installed":    {},
		"running (pid 42)": {Installed: true, State: wsvc.Running, PID: 42},
		"stopped":          {Installed: true, State: wsvc.Stopped},
		"stopped (last exit 1066, service code 1)": {Installed: true, State: wsvc.Stopped, ExitCode: 1066, Specific: 1},
		"stopping (pid 7)":                         {Installed: true, State: wsvc.StopPending, PID: 7},
		"starting":                                 {Installed: true, State: wsvc.StartPending},
	}
	for want, s := range cases {
		if got := s.String(); got != want {
			t.Errorf("%+v: %q, want %q", s, got, want)
		}
	}
}

// Reading service state is allowed for everyone and changes nothing.
func TestReadOnlyQueriesWorkUnelevated(t *testing.T) {
	st, err := query("NextServer-site-test-does-not-exist-" + time.Now().Format("150405"))
	if err != nil || st.Installed {
		t.Errorf("missing service: %+v, %v", st, err)
	}
	st, err = query("EventLog") // always present and running
	if err != nil || !st.Installed || st.State != wsvc.Running || st.PID == 0 || st.BinaryPath == "" {
		t.Errorf("EventLog: %+v, %v", st, err)
	}
	if _, err := ControlStatus(); err != nil {
		t.Error(err)
	}
	if _, err := ListWorkers(); err != nil {
		t.Error(err)
	}
}
