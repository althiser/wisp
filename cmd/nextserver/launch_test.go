//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	wsvc "golang.org/x/sys/windows/svc"

	"nextserver/internal/svc"
)

// ---- versions ----

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
		ok   bool
	}{
		{"1.2.3", "1.2.3", 0, true},
		{"v1.2.3", "1.2.3", 0, true},
		{"1.2.10", "1.2.9", 1, true},
		{"1.2", "1.2.0", 0, true},
		{"2.0.0", "1.99.99", 1, true},
		{"1.0.0-dev", "1.0.0", -1, true},
		{"1.0.0", "1.0.0-rc.1", 1, true},
		{"1.0.0-rc.2", "1.0.0-rc.10", -1, true},
		{"1.0.0-alpha", "1.0.0-1", 1, true},
		{"1.0.0-rc.1.x", "1.0.0-rc.1", 1, true},
		{"0.1.0-dev+abc", "0.1.0-dev+def", 0, true},
		{"nightly", "nightly", 0, true},
		{"nightly", "1.0.0", 0, false},
		{"1.x", "1.0", 0, false},
	} {
		got, ok := compareVersions(c.a, c.b)
		if got != c.want || ok != c.ok {
			t.Errorf("compareVersions(%q, %q) = %d, %v; want %d, %v", c.a, c.b, got, ok, c.want, c.ok)
		}
	}
}

func TestCompareBuilds(t *testing.T) {
	t1 := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	b := func(v string, at time.Time, c string) buildInfo { return buildInfo{Version: v, Built: at, Commit: c} }
	for name, c := range map[string]struct {
		file, inst buildInfo
		want       int
		known      bool
	}{
		"same build":                 {b("0.1.0-dev", t1, "abc"), b("0.1.0-dev", t1, "abc"), 0, true},
		"dev build later":            {b("0.1.0-dev", t2, "abc"), b("0.1.0-dev", t1, "abc"), 1, true},
		"dev build earlier":          {b("0.1.0-dev", t1, ""), b("0.1.0-dev", t2, ""), -1, true},
		"higher version, older time": {b("0.2.0", t1, ""), b("0.1.0", t2, ""), 1, true},
		"lower version":              {b("0.1.0", t2, ""), b("0.2.0", t1, ""), -1, true},
		"installed unknown":          {b("0.1.0", t1, ""), buildInfo{}, 0, false},
		"same version, no stamp":     {b("0.1.0-dev", t1, ""), b("0.1.0-dev", time.Time{}, ""), 0, false},
		"same version, same commit":  {b("0.1.0-dev", t1, "abc"), b("0.1.0-dev", time.Time{}, "abc"), 0, true},
		"unparsable versions":        {b("x", t1, ""), b("y", t1, ""), 0, false},
	} {
		got, known := compareBuilds(c.file, c.inst)
		if got != c.want || known != c.known {
			t.Errorf("%s: %d, %v; want %d, %v", name, got, known, c.want, c.known)
		}
	}
	if s := makeBuild("0.1.0", "2026-11-14T10:00:00Z", "abc").String(); !strings.HasPrefix(s, "0.1.0 (14 Nov 2026, ") {
		t.Errorf("String = %q", s)
	}
	if s := makeBuild("0.1.0", "garbage", "").String(); s != "0.1.0" {
		t.Errorf("String without a time = %q", s)
	}
	if s := (buildInfo{}).String(); s != "unknown version" {
		t.Errorf("unknown String = %q", s)
	}
}

// ---- what the window says ----

var (
	tOld = time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	tNew = time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
)

func facts(installed bool, state wsvc.State, self, inst buildInfo) launchFacts {
	return launchFacts{
		Status: svc.Status{Installed: installed, State: state},
		Self:   self, Installed: inst, Dir: `C:\NextServer`, AdminURL: "http://127.0.0.1:7080",
	}
}

func acts(cs []choice) string {
	var s []string
	for _, c := range cs {
		s = append(s, string(c.Act))
	}
	return strings.Join(s, ",")
}

func TestHomePages(t *testing.T) {
	v1 := buildInfo{Version: "0.1.0", Built: tOld}
	v2 := buildInfo{Version: "0.2.0", Built: tNew}
	dev1 := buildInfo{Version: "0.1.0-dev", Built: tOld}
	dev2 := buildInfo{Version: "0.1.0-dev", Built: tNew}
	copyFacts := facts(true, wsvc.Running, v1, v1)
	copyFacts.InstalledCopy = true
	elevated := facts(false, 0, v1, buildInfo{})
	elevated.Elevated = true

	for name, c := range map[string]struct {
		f        launchFacts
		kind     launchKind
		heading  string
		links    string
		footer   string
		def      action
		contains []string
		absent   []string
	}{
		"not installed": {facts(false, 0, v1, buildInfo{}), kindNotInstalled,
			"NextServer isn't installed on this PC yet.", "install", "", actInstall,
			[]string{"This file: 0.1.0 (", "Windows will ask for permission.", `C:\NextServer`}, nil},
		"not installed, administrator": {elevated, kindNotInstalled,
			"NextServer isn't installed on this PC yet.", "install", "", actInstall, nil, []string{"permission"}},
		"same, running": {facts(true, wsvc.Running, v1, v1), kindSame,
			"NextServer 0.1.0 is installed and running.", "open,uninstall", "repair", actOpen,
			[]string{`Installed in C:\NextServer.`}, []string{"Repair starts"}},
		"same, stopped": {facts(true, wsvc.Stopped, v1, v1), kindSame,
			"NextServer 0.1.0 is installed but not running (stopped).", "open,uninstall", "repair", actOpen,
			[]string{"Repair starts it again."}, nil},
		"newer": {facts(true, wsvc.Running, v2, v1), kindNewer,
			"This file is a newer version of NextServer.", "update,open,uninstall", "", actUpdate,
			[]string{"Installed: 0.1.0 (", "This file: 0.2.0 ("}, nil},
		"newer dev build": {facts(true, wsvc.Running, dev2, dev1), kindNewer,
			"This file is a newer version of NextServer.", "update,open,uninstall", "", actUpdate, nil, nil},
		"older": {facts(true, wsvc.Running, v1, v2), kindOlder,
			"This file is an older version than the installed NextServer.", "open,uninstall", "downgrade", actOpen,
			[]string{"Installed: 0.2.0 (", "This file: 0.1.0 ("}, nil},
		"installed copy": {copyFacts, kindInstalledCopy,
			"NextServer 0.1.0 is installed and running.", "open,uninstall", "", actOpen,
			[]string{"This is the installed copy."}, []string{"Repair", "Update"}},
		"installed version unknown": {facts(true, wsvc.Running, v1, buildInfo{}), kindUnknown,
			"NextServer is installed, but its version could not be read.", "open,update,uninstall", "", actOpen,
			[]string{"Installed: unknown version"}, nil},
		"same version, no stamp": {facts(true, wsvc.Running, dev1, buildInfo{Version: "0.1.0-dev"}), kindUnknown,
			"This file has the same version number as the installed NextServer, but it may be a different build.", "open,update,uninstall", "", actOpen,
			nil, nil},
		"newer, service stopped": {facts(true, wsvc.Stopped, v2, v1), kindNewer,
			"This file is a newer version of NextServer.", "update,open,uninstall", "", actUpdate,
			[]string{"The NextServer service is stopped"}, nil},
	} {
		if k := c.f.kind(); k != c.kind {
			t.Errorf("%s: kind %d, want %d", name, k, c.kind)
		}
		p := homePage(c.f)
		all := p.Heading + "\n" + p.Content + "\n" + p.Footer
		for _, l := range append(p.Links, p.FooterLinks...) {
			all += "\n" + l.Text + "\n" + l.Note
		}
		if p.Heading != c.heading || acts(p.Links) != c.links || acts(p.FooterLinks) != c.footer || p.Default != c.def || !p.Close {
			t.Errorf("%s: %q links %q footer %q default %q close %v", name, p.Heading, acts(p.Links), acts(p.FooterLinks), p.Default, p.Close)
		}
		for _, s := range c.contains {
			if !strings.Contains(all, s) {
				t.Errorf("%s: %q missing from\n%s", name, s, all)
			}
		}
		for _, s := range c.absent {
			if strings.Contains(all, s) {
				t.Errorf("%s: %q should not be in\n%s", name, s, all)
			}
		}
	}
	// The update button names the version; the date too when the version
	// number is the same.
	if l := homePage(facts(true, wsvc.Running, v2, v1)).Links[0].Text; l != "Update to 0.2.0" {
		t.Errorf("update label %q", l)
	}
	if l := homePage(facts(true, wsvc.Running, dev2, dev1)).Links[0].Text; !strings.HasPrefix(l, "Update to 0.1.0-dev (15 Nov 2026") {
		t.Errorf("dev update label %q", l)
	}
	// Elevation-requiring buttons carry the shield only when not elevated.
	if p := homePage(facts(false, 0, v1, buildInfo{})); !p.Links[0].Shield {
		t.Error("install without a shield")
	}
	if p := homePage(elevated); p.Links[0].Shield {
		t.Error("install with a shield as administrator")
	}
}

func TestConfirmAndResultPages(t *testing.T) {
	f := facts(true, wsvc.Running, buildInfo{Version: "0.1.0"}, buildInfo{Version: "0.2.0"})
	p := confirmUninstallPage(f)
	if p.Heading != "Uninstall NextServer?" || acts(p.Buttons) != "confirm,back" || p.Default != actBack ||
		!strings.Contains(p.Content, `Nothing in C:\NextServer is deleted`) || !strings.Contains(p.Content, "backups") {
		t.Errorf("confirm uninstall: %+v", p)
	}
	p = confirmDowngradePage(f)
	if p.Heading != "Replace NextServer 0.2.0 with the older 0.1.0?" || acts(p.Buttons) != "confirm,back" || p.Default != actBack {
		t.Errorf("confirm downgrade: %+v", p)
	}

	ok := opOutcome{hasResult: true, res: opResult{OK: true, Version: "0.1.0", Dir: `D:\NS`, Note: "Port 80 is in use by IIS. Choose another port on the admin page."}}
	p = resultPage(opUpdate, f, ok)
	if p.Heading != "NextServer 0.1.0 is installed." || acts(p.Buttons) != "open" || !p.Close || p.Default != actOpen ||
		!strings.Contains(p.Content, `D:\NS`) || !strings.Contains(p.Content, "Port 80 is in use by IIS") {
		t.Errorf("update ok: %+v", p)
	}
	p = resultPage(opRepair, f, opOutcome{err: errCancelled})
	if p.Heading != "Nothing was changed." || !strings.Contains(p.Content, "approval to repair it") || acts(p.Buttons) != "retry" {
		t.Errorf("cancelled: %+v", p)
	}
	p = resultPage(opUpdate, f, opOutcome{err: errBlocked})
	if p.Heading != "Windows Security blocked NextServer." || p.Icon != iconError {
		t.Errorf("blocked: %+v", p)
	}
	p = resultPage(opUpdate, f, opOutcome{err: errors.New("the file is gone")})
	if p.Heading != "NextServer could not be updated." || p.Content != "Windows could not start it: the file is gone." {
		t.Errorf("start failure: %+v", p)
	}
	fail := opOutcome{code: 1, hasResult: true, res: opResult{Message: "port 7080 is already in use by another program; choose another one with --admin-port.", Output: "full output"}}
	p = resultPage(opUpdate, f, fail)
	if p.Heading != "NextServer could not be updated." || p.Content != "Port 7080 is already in use by another program; choose another one with --admin-port." || p.Details != "full output" || acts(p.Buttons) != "back" {
		t.Errorf("failure: %+v", p)
	}
	p = resultPage(opInstall, f, opOutcome{code: 0xC0000005})
	if !strings.Contains(p.Content, "stopped before it finished (exit code 3221225477)") || !strings.Contains(p.Content, "Protection history") {
		t.Errorf("no result: %+v", p)
	}
	// Exit code 0 without a result file still counts as done.
	if p := resultPage(opRepair, f, opOutcome{}); p.Heading != "NextServer 0.1.0 is installed." {
		t.Errorf("no result, exit 0: %+v", p)
	}

	un := opOutcome{hasResult: true, res: opResult{OK: true, Dir: `C:\NextServer`}}
	p = resultPage(opUninstall, f, un)
	if p.Heading != "NextServer is uninstalled." || !p.Close || len(p.Buttons) != 0 || !strings.Contains(p.Content, `still in C:\NextServer`) {
		t.Errorf("uninstalled: %+v", p)
	}
	un.res.RestartPending, un.res.Leftovers = true, 2
	p = resultPage(opUninstall, f, un)
	if acts(p.Buttons) != "restart,later" || p.Close || p.Default != actLater || !strings.Contains(p.Content, "2 leftover folders") {
		t.Errorf("restart pending: %+v", p)
	}
	un.res.OK, un.res.Message = false, "could not remove service X\nsomething else"
	p = resultPage(opUninstall, f, un)
	if p.Heading != "NextServer could not be uninstalled completely." || !strings.Contains(p.Content, "Could not remove service X\nsomething else.") || acts(p.Buttons) != "restart,later" {
		t.Errorf("uninstall problems: %+v", p)
	}
	if got := progressPage(opUpdate, f); !got.Progress || got.Heading != "Updating NextServer to 0.1.0…" || !strings.HasPrefix(got.Content, "Approve the Windows prompt") {
		t.Errorf("progress: %+v", got)
	}
}

// ---- the window's sequencing, with a fake machine and a fake window ----

type fakeLaunch struct {
	status     svc.Status
	installed  buildInfo
	exe        string
	admin      bool // already elevated
	ownConsole bool

	elevated [][]string
	hidden   []bool
	here     [][]string
	code     uint32
	err      error
	errs     []error // per call, overriding err
	result   *opResult
	results  []*opResult // per call, overriding result
	calls    int

	opened     []string
	waited     bool
	hid        bool
	restarted  bool
	restartErr error
	resultPath string
	stage      string        // what PeekStage reports
	runDelay   time.Duration // how long RunElevated takes
}

func (f *fakeLaunch) PeekStage(string) string { return f.stage }

func (f *fakeLaunch) ControlStatus() (svc.Status, error) { return f.status, nil }
func (f *fakeLaunch) AdminURL() string                   { return "http://127.0.0.1:17080" }
func (f *fakeLaunch) InstalledBuild(string) buildInfo    { return f.installed }
func (f *fakeLaunch) OpenBrowser(url string) error       { f.opened = append(f.opened, url); return nil }
func (f *fakeLaunch) OwnConsole() bool                   { return f.ownConsole }
func (f *fakeLaunch) HideConsole()                       { f.hid = true }
func (f *fakeLaunch) WaitForEnter()                      { f.waited = true }
func (f *fakeLaunch) Elevated() bool                     { return f.admin }
func (f *fakeLaunch) Restart() error                     { f.restarted = true; return f.restartErr }
func (f *fakeLaunch) ResultFile() (string, error) {
	f.resultPath = `C:\Temp\r.json`
	return f.resultPath, nil
}
func (f *fakeLaunch) Executable() (string, error) {
	if f.exe != "" {
		return f.exe, nil
	}
	return `C:\Users\me\Downloads\nextserver.exe`, nil
}

func (f *fakeLaunch) step() (error, *opResult) {
	i := f.calls
	f.calls++
	err, res := f.err, f.result
	if i < len(f.errs) {
		err = f.errs[i]
	}
	if i < len(f.results) {
		res = f.results[i]
	}
	return err, res
}

var pendingResult *opResult

func (f *fakeLaunch) RunElevated(exe string, args []string, hidden bool) (uint32, error) {
	f.elevated = append(f.elevated, append([]string{exe}, args...))
	f.hidden = append(f.hidden, hidden)
	time.Sleep(f.runDelay)
	err, res := f.step()
	pendingResult = res
	return f.code, err
}

func (f *fakeLaunch) RunHere(args []string, stdout, stderr io.Writer) int {
	f.here = append(f.here, args)
	if len(args) > 0 && args[0] == "install" && len(args) == 1 {
		// The console fallback's in-process install.
		if f.code != 0 {
			fmt.Fprintln(stderr, "nextserver install: it broke")
		}
		return int(f.code)
	}
	_, res := f.step()
	pendingResult = res
	return int(f.code)
}

func (f *fakeLaunch) ReadResult(path string) (opResult, bool) {
	if path != f.resultPath {
		panic("unexpected result path " + path)
	}
	r := pendingResult
	pendingResult = nil
	if r == nil {
		return opResult{}, false
	}
	return *r, true
}

func withLaunch(t *testing.T, f *fakeLaunch) {
	old := launcher
	launcher = f
	t.Cleanup(func() { launcher = old })
}

// fakeUI answers each page with the next scripted choice and records the
// pages.
type fakeUI struct {
	t       *testing.T
	answers []action
	shown   []page
	busy    []page
	stages  []string
	closed  bool
	err     error
}

func (u *fakeUI) Show(p page) action {
	u.shown = append(u.shown, p)
	if len(u.answers) == 0 {
		u.t.Fatalf("no answer scripted for page %q", p.Heading)
	}
	a := u.answers[0]
	u.answers = u.answers[1:]
	return a
}
func (u *fakeUI) Busy(p page, work func(stage func(string))) {
	u.busy = append(u.busy, p)
	work(func(s string) { u.stages = append(u.stages, s) })
}
func (u *fakeUI) Close()     { u.closed = true }
func (u *fakeUI) Err() error { return u.err }

func (u *fakeUI) headings() string {
	var s []string
	for _, p := range u.shown {
		s = append(s, p.Heading)
	}
	return strings.Join(s, " | ")
}

func withUI(t *testing.T, u *fakeUI) {
	old := newLaunchUI
	newLaunchUI = func(onShown func()) (launchUI, error) {
		if u.err == nil {
			onShown()
		}
		return u, nil
	}
	t.Cleanup(func() { newLaunchUI = old })
}

func runLaunch(t *testing.T, f *fakeLaunch, answers ...action) (*fakeUI, int, string) {
	t.Helper()
	withLaunch(t, f)
	u := &fakeUI{t: t, answers: answers}
	withUI(t, u)
	var out, errb bytes.Buffer
	code := launchCommand(context.Background(), &out, &errb)
	return u, code, errb.String()
}

// stamped makes this test binary a dated build.
func stamped(t *testing.T, v string, at time.Time) {
	ov, ob := version, buildTime
	version, buildTime = v, at.Format(time.RFC3339)
	t.Cleanup(func() { version, buildTime = ov, ob })
}

func installedSvc(state wsvc.State) svc.Status {
	return svc.Status{Installed: true, State: state, BinaryPath: `"C:\NextServer\nextserver.exe" service`}
}

func TestLaunchInstall(t *testing.T) {
	stamped(t, "0.2.0", tNew)
	// Not installed: Install runs "install" elevated and hidden, then the
	// admin page opens and the window closes.
	f := &fakeLaunch{ownConsole: true, result: &opResult{OK: true, AdminURL: "http://127.0.0.1:7081"}}
	u, code, _ := runLaunch(t, f, actInstall)
	if code != 0 || len(f.elevated) != 1 || strings.Join(f.elevated[0][1:], " ") != `install --result-file C:\Temp\r.json` || !f.hidden[0] {
		t.Fatalf("install: %d %q %v", code, f.elevated, f.hidden)
	}
	if len(f.opened) != 1 || f.opened[0] != "http://127.0.0.1:7081" || !u.closed || !f.hid || len(u.busy) != 1 || u.busy[0].Heading != "Installing NextServer…" {
		t.Errorf("after install: opened %q closed %v hid %v busy %v", f.opened, u.closed, f.hid, u.busy)
	}
	// From a terminal (not its own console) the console is left alone.
	f = &fakeLaunch{result: &opResult{OK: true}}
	runLaunch(t, f, actInstall)
	if f.hid || len(f.opened) != 1 || f.opened[0] != "http://127.0.0.1:17080" {
		t.Errorf("terminal: hid %v opened %q", f.hid, f.opened)
	}
	// Already administrator: in this process, no prompt.
	f = &fakeLaunch{admin: true, result: &opResult{OK: true}}
	runLaunch(t, f, actInstall)
	if len(f.elevated) != 0 || len(f.here) != 1 || f.here[0][0] != "install" || len(f.opened) != 1 {
		t.Errorf("as administrator: elevated %q here %q opened %q", f.elevated, f.here, f.opened)
	}
	// Declined prompt, Try again, then it works.
	f = &fakeLaunch{errs: []error{errCancelled, nil}, results: []*opResult{nil, {OK: true}}}
	u, code, _ = runLaunch(t, f, actInstall, actRetry)
	if code != 0 || len(f.elevated) != 2 || len(f.opened) != 1 || !strings.Contains(u.headings(), "Nothing was changed.") {
		t.Errorf("retry: %d %q %q %s", code, f.elevated, f.opened, u.headings())
	}
	// Declined and closed: nothing opens, exit code 1.
	f = &fakeLaunch{err: errCancelled}
	u, code, _ = runLaunch(t, f, actInstall, actClose)
	if code != 1 || len(f.opened) != 0 || u.closed {
		t.Errorf("declined: %d %q", code, f.opened)
	}
	// Failed install: the installer's own reason; Back returns home.
	f = &fakeLaunch{code: 1, results: []*opResult{{Message: "C:\\NextServer cannot be used: it is on a network drive.", Output: "..."}}}
	u, code, _ = runLaunch(t, f, actInstall, actBack, actClose)
	if code != 1 || len(f.opened) != 0 || u.headings() != "NextServer isn't installed on this PC yet. | NextServer could not be installed. | NextServer isn't installed on this PC yet." {
		t.Errorf("failed: %d %s", code, u.headings())
	}
	if c := u.shown[1].Content; c != `C:\NextServer cannot be used: it is on a network drive.` {
		t.Errorf("failure message %q", c)
	}
	// Close on the first page does nothing.
	f = &fakeLaunch{}
	if _, code, _ = runLaunch(t, f, actClose); code != 0 || len(f.elevated) != 0 || len(f.opened) != 0 {
		t.Errorf("close: %d", code)
	}
}

func TestLaunchUpdateRepairDowngrade(t *testing.T) {
	stamped(t, "0.2.0", tNew)
	// Newer file: Update, success page, Open.
	f := &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.1.0", Built: tOld}, result: &opResult{OK: true, Version: "0.2.0", AdminURL: "http://127.0.0.1:7080"}}
	u, code, _ := runLaunch(t, f, actUpdate, actOpen)
	if code != 0 || len(f.elevated) != 1 || f.elevated[0][1] != "install" || u.busy[0].Heading != "Updating NextServer to 0.2.0…" ||
		u.headings() != "This file is a newer version of NextServer. | NextServer 0.2.0 is installed." || len(f.opened) != 1 || f.opened[0] != "http://127.0.0.1:7080" || !u.closed {
		t.Errorf("update: %d %q %s %q", code, f.elevated, u.headings(), f.opened)
	}
	// ... or Close after it.
	f = &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.1.0"}, result: &opResult{OK: true}}
	if _, code, _ = runLaunch(t, f, actUpdate, actClose); code != 0 || len(f.opened) != 0 {
		t.Errorf("update then close: %d %q", code, f.opened)
	}
	// Same build: Repair from the footer link.
	f = &fakeLaunch{status: installedSvc(wsvc.Stopped), installed: buildInfo{Version: "0.2.0", Built: tNew}, result: &opResult{OK: true}}
	u, _, _ = runLaunch(t, f, actRepair, actClose)
	if len(f.elevated) != 1 || u.busy[0].Heading != "Repairing NextServer…" || !strings.HasPrefix(u.shown[0].Heading, "NextServer 0.2.0 is installed but not running") {
		t.Errorf("repair: %q %s", f.elevated, u.headings())
	}
	// Older file: Replace needs a confirmation; Cancel goes back home.
	f = &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.3.0", Built: tNew}, result: &opResult{OK: true}}
	u, _, _ = runLaunch(t, f, actDowngrade, actBack, actClose)
	if len(f.elevated) != 0 || u.headings() != "This file is an older version than the installed NextServer. | Replace NextServer 0.3.0 with the older 0.2.0? | This file is an older version than the installed NextServer." {
		t.Errorf("downgrade cancelled: %q %s", f.elevated, u.headings())
	}
	f = &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.3.0", Built: tNew}, result: &opResult{OK: true}}
	u, _, _ = runLaunch(t, f, actDowngrade, actConfirm, actClose)
	if len(f.elevated) != 1 || u.busy[0].Heading != "Replacing NextServer with 0.2.0…" {
		t.Errorf("downgrade: %q %v", f.elevated, u.busy)
	}
	// Open from the home page: the admin page, and the window closes.
	f = &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.2.0", Built: tNew}}
	u, code, _ = runLaunch(t, f, actOpen)
	if code != 0 || len(f.opened) != 1 || !u.closed || len(f.elevated) != 0 {
		t.Errorf("open: %d %q %v", code, f.opened, u.closed)
	}
	// The installed copy itself: no update or repair offered.
	f = &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.1.0"}, exe: `c:\nextserver\NEXTSERVER.exe`}
	u, _, _ = runLaunch(t, f, actClose)
	if p := u.shown[0]; acts(p.Links) != "open,uninstall" || len(p.FooterLinks) != 0 || !strings.Contains(p.Content, "installed copy") {
		t.Errorf("installed copy: %+v", p)
	}
}

// TestLaunchUpdateStagesAndFailure: the progress page follows the stage the
// command writes; a failed replace shows its one-sentence summary as the
// page text and the full output only under details.
func TestLaunchUpdateStagesAndFailure(t *testing.T) {
	stamped(t, "0.2.0", tNew)
	old := stagePoll
	stagePoll = 5 * time.Millisecond
	t.Cleanup(func() { stagePoll = old })
	const summary = "NextServer couldn't replace its program file because it was still in use by process 4321 (the PostgreSQL worker, service NextServer-postgres)."
	output := "Upgrading NextServer in C:\\NextServer: stopping the service and its sites...\n" +
		"nextserver install: could not replace C:\\NextServer\\nextserver.exe: rename ...: Access is denied.; still using it: ...\n" +
		"nextserver install: the previous installation was started again."
	f := &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.1.0", Built: tOld}, code: 1,
		stage: "Replacing the program file…", runDelay: 100 * time.Millisecond,
		result: &opResult{Message: summary, Output: output}}
	u, code, _ := runLaunch(t, f, actUpdate, actClose)
	if code != 1 {
		t.Fatalf("code %d", code)
	}
	if len(u.stages) != 1 || u.stages[0] != "Replacing the program file…" {
		t.Errorf("stages %q", u.stages)
	}
	p := u.shown[1]
	if p.Heading != "NextServer could not be updated." || p.Content != summary || p.Details != output {
		t.Errorf("failure page: %+v", p)
	}
	if strings.Contains(p.Content, "nextserver install:") || strings.Count(p.Content+p.Details, "couldn't replace") != 1 {
		t.Errorf("summary repeated or technical: %q / %q", p.Content, p.Details)
	}
}

func TestLaunchUninstall(t *testing.T) {
	stamped(t, "0.2.0", tNew)
	// Cancel on the confirmation: nothing runs.
	f := &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.2.0", Built: tNew}}
	u, _, _ := runLaunch(t, f, actUninstall, actBack, actClose)
	if len(f.elevated) != 0 || len(u.shown) != 3 || u.shown[1].Heading != "Uninstall NextServer?" {
		t.Errorf("cancelled: %q %s", f.elevated, u.headings())
	}
	// Uninstall with leftovers: "uninstall --no-restart-prompt", then
	// Restart now restarts Windows.
	f = &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.2.0", Built: tNew},
		result: &opResult{OK: true, Dir: `C:\NextServer`, RestartPending: true, Leftovers: 1}}
	u, code, _ := runLaunch(t, f, actUninstall, actConfirm, actRestart)
	if code != 0 || len(f.elevated) != 1 || strings.Join(f.elevated[0][1:], " ") != `uninstall --no-restart-prompt --result-file C:\Temp\r.json` || !f.restarted || !u.closed {
		t.Errorf("uninstall + restart: %d %q %v", code, f.elevated, f.restarted)
	}
	if c := u.shown[2].Content; !strings.Contains(c, "1 leftover folder of the removed services will be deleted when Windows restarts.") {
		t.Errorf("restart page: %q", c)
	}
	// Later: no restart.
	f = &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.2.0", Built: tNew},
		result: &opResult{OK: true, RestartPending: true, Leftovers: 2}}
	if _, code, _ = runLaunch(t, f, actUninstall, actConfirm, actLater); code != 0 || f.restarted {
		t.Errorf("later: %d %v", code, f.restarted)
	}
	// A failed restart says so.
	f = &fakeLaunch{status: installedSvc(wsvc.Running), installed: buildInfo{Version: "0.2.0", Built: tNew},
		result: &opResult{OK: true, RestartPending: true, Leftovers: 2}, restartErr: errors.New("access is denied")}
	u, code, _ = runLaunch(t, f, actUninstall, actConfirm, actRestart, actClose)
	if code != 1 || u.shown[3].Heading != "Windows could not be restarted." || !strings.HasPrefix(u.shown[3].Content, "Access is denied. Restart Windows yourself") {
		t.Errorf("restart failed: %d %s", code, u.headings())
	}
}

func TestLaunchFallbackToConsole(t *testing.T) {
	// Without the window, the console path of before: elevated install with
	// --pause-on-error, then the browser.
	f := &fakeLaunch{}
	withLaunch(t, f)
	old := newLaunchUI
	newLaunchUI = func(func()) (launchUI, error) { return nil, errors.New("no Task Dialog") }
	t.Cleanup(func() { newLaunchUI = old })
	var out, errb bytes.Buffer
	if code := launchCommand(context.Background(), &out, &errb); code != 0 {
		t.Fatalf("%d %s", code, errb.String())
	}
	if len(f.elevated) != 1 || strings.Join(f.elevated[0][1:], " ") != "install --pause-on-error" || f.hidden[0] || len(f.opened) != 1 {
		t.Errorf("fallback: %q %v %q", f.elevated, f.hidden, f.opened)
	}
	// Administrator, failed install: no browser, and the window waits.
	f = &fakeLaunch{admin: true, code: 1, ownConsole: true}
	withLaunch(t, f)
	errb.Reset()
	if code := launchCommand(context.Background(), &out, &errb); code != 1 || len(f.opened) != 0 || !f.waited || !strings.Contains(errb.String(), "it broke") {
		t.Errorf("fallback, failed: %d %q", code, errb.String())
	}
	// Blocked by Windows Security.
	f = &fakeLaunch{err: errBlocked}
	withLaunch(t, f)
	errb.Reset()
	if code := launchCommand(context.Background(), &out, &errb); code != 1 || !strings.Contains(errb.String(), "Windows Security blocked") {
		t.Errorf("fallback, blocked: %d %q", code, errb.String())
	}
	// A window that failed to open also falls back.
	f = &fakeLaunch{status: installedSvc(wsvc.Running)}
	withLaunch(t, f)
	u := &fakeUI{t: t, err: errors.New("TaskDialogIndirect failed"), answers: []action{actClose}}
	withUI(t, u)
	if code := launchCommand(context.Background(), &out, &errb); code != 0 || len(f.opened) != 1 {
		t.Errorf("window failed: %d %q", code, f.opened)
	}
	// dispatch with no arguments goes here.
	called := false
	oldLaunch := launchNoArgs
	launchNoArgs = func(context.Context, io.Writer, io.Writer) int { called = true; return 0 }
	defer func() { launchNoArgs = oldLaunch }()
	if code := dispatch(context.Background(), nil, &out, &errb); code != 0 || !called {
		t.Error("no arguments did not launch")
	}
}

// ---- --result-file ----

func TestResultFile(t *testing.T) {
	path, err := newResultFile()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	// install without administrator rights fails; the result says why.
	withMachine(t, &fakeMachine{})
	code, _, _ := runCmd("install", "--result-file", path)
	res, ok := readResultFile(path)
	if code != 1 || !ok || res.OK || !strings.HasPrefix(res.Message, "this needs administrator rights") || res.Version != version {
		t.Errorf("install not admin: %d %v %+v", code, ok, res)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("the result file was not deleted after reading")
	}
	// A successful install reports the folder, the address and the port note.
	path, _ = newResultFile()
	f := &fakeMachine{admin: true, exe: `C:\Users\me\Downloads\nextserver.exe`, adminPort: 7080, portTaken: map[int]bool{80: true}, proxyHolder: "IIS"}
	withMachine(t, f)
	code, _, _ = runCmd("install", "--result-file", path)
	res, ok = readResultFile(path)
	if code != 0 || !ok || !res.OK || res.Dir == "" || res.AdminURL != "http://127.0.0.1:7080" || res.Note != "Port 80 is in use by IIS. Choose another port on the admin page." || !strings.Contains(res.Output, "Installing NextServer") {
		t.Errorf("install ok: %d %+v", code, res)
	}
	// uninstall with a leftover: restart pending, no prompt.
	path, _ = newResultFile()
	f = &fakeMachine{admin: true, installed: `C:\NextServer`, answer: "y", report: svc.UninstallReport{ControlRemoved: true}, left: []svc.Leftover{{Name: "NextServer-site-a"}}}
	withMachine(t, f)
	code, _, _ = runCmd("uninstall", "--no-restart-prompt", "--result-file", path)
	res, ok = readResultFile(path)
	if code != 0 || !ok || !res.OK || !res.RestartPending || res.Leftovers != 1 || res.Dir != `C:\NextServer` || strings.Contains(strings.Join(f.calls, "|"), "ask") {
		t.Errorf("uninstall: %d %+v %q", code, res, f.calls)
	}
	// uninstall problems are all in the message.
	path, _ = newResultFile()
	withMachine(t, &fakeMachine{admin: true, installed: `C:\NextServer`, report: svc.UninstallReport{ControlRemoved: true, Problems: []error{errors.New("a failed"), errors.New("b failed")}}})
	runCmd("uninstall", "--no-restart-prompt", "--result-file", path)
	if res, _ = readResultFile(path); res.OK || res.Message != "a failed\nb failed" {
		t.Errorf("uninstall problems: %+v", res)
	}
	// Only an existing plain file is written.
	dir := t.TempDir()
	if err := writeResultFile(filepath.Join(dir, "missing.json"), opResult{}); err == nil {
		t.Error("wrote a file that did not exist")
	}
	target := filepath.Join(dir, "target.json")
	os.WriteFile(target, []byte("keep"), 0o644)
	link := filepath.Join(dir, "link.json")
	if err := os.Link(target, link); err == nil {
		if err := writeResultFile(link, opResult{}); err == nil {
			t.Error("wrote through a hard link")
		}
		if b, _ := os.ReadFile(target); string(b) != "keep" {
			t.Errorf("target changed: %q", b)
		}
	}
	if _, ok := readResultFile(filepath.Join(dir, "none.json")); ok {
		t.Error("read a missing result")
	}
}
