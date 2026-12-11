//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	wsvc "golang.org/x/sys/windows/svc"

	"nextserver/internal/app"
	"nextserver/internal/exeproc"
	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/svc"
	"nextserver/internal/worker"
)

// TestMain makes this test binary a nextserver.exe for the worker command:
// helper processes started by the tests run "<test binary> worker ...",
// which goes through the real dispatch and workerCommand.
func TestMain(m *testing.M) {
	if os.Getenv("NEXTSERVER_TEST_HOLD") == "1" {
		time.Sleep(60 * time.Second) // a NextServer process that does not exit
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "worker" {
		os.Exit(dispatch(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func cmdExe(t *testing.T) string {
	t.Helper()
	win, err := proc.WindowsDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(win, "System32", "cmd.exe")
}

func baseEnv(t *testing.T) []string {
	win, _ := proc.WindowsDir()
	return []string{"SystemRoot=" + win, `PATH=` + win + `\System32`, "TEMP=" + os.TempDir(), "TMP=" + os.TempDir()}
}

// TestWorkerCommandDirect runs a process through "worker --site --pipe"
// started as an ordinary child (the helpers path).
func TestWorkerCommandDirect(t *testing.T) {
	l, err := worker.NewProcessLauncher("")
	if err != nil {
		t.Fatal(err)
	}
	var wout lockedBuffer
	l.Output = &wout
	r, err := worker.NewRunner(worker.Config{Launcher: l, ConnectTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	defer r.Close()
	var out lockedBuffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := proc.Run(ctx, r, proc.Spec{Site: "blog", Path: cmdExe(t), Args: []string{"/c", "echo helper-ok& exit 7"},
		Dir: os.TempDir(), Env: baseEnv(t), Stdout: &out})
	if err != nil {
		t.Fatalf("run: %v\nworker output:\n%s", err, wout.String())
	}
	if st.Code != 7 || !strings.Contains(out.String(), "helper-ok") {
		t.Fatalf("exit %d, output %q", st.Code, out.String())
	}
	if !strings.Contains(wout.String(), "worker connected") {
		t.Errorf("worker log: %q", wout.String())
	}
	// Removing the site stops its worker.
	if err := r.RemoveSite(ctx, "blog"); err != nil {
		t.Fatal(err)
	}
	if trees, _ := r.Processes(ctx, "blog"); len(trees) != 0 {
		t.Errorf("worker still lists %v", trees)
	}
}

func TestWorkerCommandArgs(t *testing.T) {
	for _, args := range [][]string{
		{"worker"},
		{"worker", "--site", "blog"},
		{"worker", "--site", "blog", "--pipe", "not-a-pipe"},
		{"worker", "--site", "blog", "--pipe", `\\.\pipe\x`, "extra"},
		{"worker", "--bogus"},
	} {
		var errb bytes.Buffer
		if code := dispatch(context.Background(), args, &bytes.Buffer{}, &errb); code != 2 || !strings.Contains(errb.String(), "nextserver worker:") {
			t.Errorf("%q: %d %q", args, code, errb.String())
		}
	}
	// A pipe nobody listens on: Serve fails, exit 1.
	var errb bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if code := dispatch(ctx, []string{"worker", "--site", "blog", "--pipe", `\\.\pipe\nextserver-test-nobody-` + fmt.Sprint(os.Getpid())}, &bytes.Buffer{}, &errb); code != 1 {
		t.Errorf("no listener: %d %q", code, errb.String())
	}
}

func TestServiceWorkerArgs(t *testing.T) {
	const p = `\\.\pipe\nextserver-worker-blog-1`
	if got, err := serviceWorkerPipe([]string{"--site", "blog"}, []string{"--pipe", p}); err != nil || got != p {
		t.Errorf("start argument: %q %v", got, err)
	}
	if got, err := serviceWorkerPipe([]string{"--site", "blog", "--pipe", p}, nil); err != nil || got != p {
		t.Errorf("command line: %q %v", got, err)
	}
	if _, err := serviceWorkerPipe([]string{"--site", "blog"}, nil); err == nil || !strings.Contains(err.Error(), "--pipe") {
		t.Errorf("no pipe: %v", err)
	}
	if _, err := serviceWorkerPipe([]string{"--site", "blog"}, []string{"--pipe", `\\server\pipe\x`}); err == nil {
		t.Error("remote pipe accepted")
	}
	if _, err := serviceWorkerSite([]string{"--site", "Bad Name"}); err == nil {
		t.Error("bad site accepted")
	}
	if s, err := serviceWorkerSite([]string{"--site", "my-shop"}); err != nil || s != "my-shop" {
		t.Errorf("site: %q %v", s, err)
	}
}

func TestServiceCommandOutsideServiceManager(t *testing.T) {
	var errb bytes.Buffer
	if code := dispatch(context.Background(), []string{"service"}, &bytes.Buffer{}, &errb); code != 2 || !strings.Contains(errb.String(), "nextserver install") {
		t.Fatalf("%d %q", code, errb.String())
	}
	if code := dispatch(context.Background(), []string{"service", "x"}, &bytes.Buffer{}, &errb); code != 2 {
		t.Fatalf("extra argument: %d", code)
	}
}

func TestInstallAndUninstallNeedAdmin(t *testing.T) {
	if svc.IsAdmin() {
		t.Skip("elevated: would change the machine")
	}
	for _, cmd := range []string{"install", "uninstall"} {
		var out, errb bytes.Buffer
		code := dispatch(context.Background(), []string{cmd}, &out, &errb)
		msg := errb.String()
		if code != 1 || !strings.Contains(msg, "administrator") || strings.Count(strings.TrimSpace(msg), "\n") != 0 {
			t.Errorf("%s: %d %q", cmd, code, msg)
		}
		if out.Len() != 0 {
			t.Errorf("%s printed %q before refusing", cmd, out.String())
		}
	}
}

func TestInstallFlagErrors(t *testing.T) {
	for _, args := range [][]string{
		{"install", "--admin-port", "70000"},
		{"install", "--proxy-port", "-1"},
		{"install", "--admin-port", "8080", "--proxy-port", "8080"},
		{"install", "extra"},
		{"uninstall", "extra"},
	} {
		var errb bytes.Buffer
		if code := dispatch(context.Background(), args, &bytes.Buffer{}, &errb); code != 2 {
			t.Errorf("%q: %d %q", args, code, errb.String())
		}
	}
}

// ---- install and uninstall sequencing with a fake machine ----

type fakeMachine struct {
	mu        sync.Mutex
	calls     []string
	admin     bool
	installed string // installed root, "" = not installed
	running   bool
	exe       string
	badRoot   error
	portTaken map[int]bool
	// proxyHolder is the program holding a taken sites port.
	proxyHolder string
	proxyPort   int // saved sites port (0 = 80)
	startErr    error
	healthErr   error
	adminPort   int
	report      svc.UninstallReport
	left        []svc.Leftover
	// answer is what the person types at a prompt; "" means stdin is not
	// a console.
	answer      string
	scheduleErr error
	// procs run from the install folder; exitAfterWait makes them exit
	// while the installer waits, else they stay until ended.
	procs         []exeproc.Process
	exitAfterWait bool
	endErr        error
	// swapErrs fail the rename attempts in turn; swapAlways fails all.
	swapErrs   []error
	swapAlways error
	holders    []exeproc.Holder
	pgNote     string
}

func (f *fakeMachine) rec(format string, a ...any) {
	f.mu.Lock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
	f.mu.Unlock()
}

func (f *fakeMachine) IsAdmin() bool               { return f.admin }
func (f *fakeMachine) Executable() (string, error) { return f.exe, nil }
func (f *fakeMachine) InstalledRoot() (string, bool, error) {
	return f.installed, f.installed != "", nil
}
func (f *fakeMachine) ControlStatus() (svc.Status, error) {
	st := svc.Status{Installed: f.installed != "", State: wsvc.Stopped}
	if f.running {
		st.State = wsvc.Running
	}
	return st, nil
}
func (f *fakeMachine) CheckInstallRoot(dir string) error { f.rec("check %s", dir); return f.badRoot }
func (f *fakeMachine) StopControl(time.Duration) error {
	f.rec("stop control")
	f.running = false
	return nil
}
func (f *fakeMachine) StopWorkers(time.Duration) error { f.rec("stop workers"); return nil }
func (f *fakeMachine) AdminPortFree(p int) error {
	f.rec("port %d", p)
	if f.portTaken[p] {
		return errors.New("in use")
	}
	return nil
}
func (f *fakeMachine) ProxyPortBusy(p int) (string, bool) {
	f.rec("proxy port %d", p)
	return f.proxyHolder, f.portTaken[p]
}
func (f *fakeMachine) ProxyPort(paths.Layout) int {
	if f.proxyPort == 0 {
		return 80
	}
	return f.proxyPort
}
func (f *fakeMachine) StageExe(src, dst string) (string, error) {
	f.rec("copy %s -> %s", src, dst)
	return dst + ".new", nil
}
func (f *fakeMachine) SwapExe(staged, dst string) error {
	f.rec("swap")
	if len(f.swapErrs) > 0 {
		err := f.swapErrs[0]
		f.swapErrs = f.swapErrs[1:]
		return err
	}
	return f.swapAlways
}
func (f *fakeMachine) DiscardStaged(staged string) { f.rec("discard %s", staged) }
func (f *fakeMachine) ExeProcesses(exe string) ([]exeproc.Process, error) {
	f.rec("processes %s", exe)
	return slices.Clone(f.procs), nil
}
func (f *fakeMachine) WaitExit(ps []exeproc.Process, d time.Duration) []exeproc.Process {
	f.rec("wait %d for %s", len(ps), d)
	if f.exitAfterWait {
		f.procs = nil
		return nil
	}
	return ps
}
func (f *fakeMachine) EndProcess(p exeproc.Process) error {
	f.rec("end %d", p.PID)
	if f.endErr != nil {
		return f.endErr
	}
	f.procs = slices.DeleteFunc(f.procs, func(q exeproc.Process) bool { return q.PID == p.PID })
	return nil
}
func (f *fakeMachine) FileHolders(string) ([]exeproc.Holder, error) {
	f.rec("holders")
	return f.holders, nil
}
func (f *fakeMachine) StopPostgresCleanly(paths.Layout) (string, error) {
	f.rec("stop postgres cleanly")
	return f.pgNote, nil
}
func (f *fakeMachine) Pause(d time.Duration) { f.rec("pause %s", d) }
func (f *fakeMachine) SecureRoot(l paths.Layout) error {
	f.rec("secure %s", l.Root())
	return nil
}
func (f *fakeMachine) SaveSettings(_ paths.Layout, a, p int) error {
	f.rec("settings admin=%d proxy=%d", a, p)
	return nil
}
func (f *fakeMachine) AdminPort(paths.Layout) int { return f.adminPort }
func (f *fakeMachine) InstallControl(exe string) error {
	f.rec("register %s", exe)
	return nil
}
func (f *fakeMachine) StartControl(time.Duration) error {
	f.rec("start control")
	if f.startErr != nil {
		return f.startErr
	}
	f.running = true
	return nil
}
func (f *fakeMachine) WaitHealthy(url string, _ time.Duration) error {
	f.rec("health %s", url)
	return f.healthErr
}
func (f *fakeMachine) LogTail(paths.Layout, int) string { return "level=ERROR msg=boom" }
func (f *fakeMachine) Uninstall(time.Duration) svc.UninstallReport {
	f.rec("uninstall")
	return f.report
}
func (f *fakeMachine) DeleteInstallInfo() error { f.rec("delete info"); return nil }
func (f *fakeMachine) RemoveTunnel(string, time.Duration) error {
	f.rec("remove tunnel")
	return nil
}

func (f *fakeMachine) RemovePostgres(string, time.Duration) error {
	f.rec("remove postgres")
	return nil
}
func (f *fakeMachine) CleanLeftovers() ([]svc.Leftover, error) {
	f.rec("clean leftovers")
	return f.left, nil
}
func (f *fakeMachine) ScheduleCleanup(left []svc.Leftover) error {
	f.rec("schedule cleanup %d", len(left))
	return f.scheduleErr
}
func (f *fakeMachine) RemoveCleanupTask() error { f.rec("remove cleanup task"); return nil }
func (f *fakeMachine) Interactive() bool        { return f.answer != "" }
func (f *fakeMachine) ReadLine() string         { f.rec("ask"); return f.answer }
func (f *fakeMachine) Restart() error           { f.rec("restart"); return nil }

func withMachine(t *testing.T, f *fakeMachine) {
	t.Helper()
	old := ops
	ops = f
	t.Cleanup(func() { ops = old })
}

func runCmd(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := dispatch(context.Background(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestInstallFresh(t *testing.T) {
	f := &fakeMachine{admin: true, exe: `C:\Users\me\Downloads\nextserver.exe`, adminPort: 7080}
	withMachine(t, f)
	code, out, errs := runCmd("install", "--dir", `C:\NextServerTest`, "--admin-port", "17080", "--proxy-port", "18080")
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	want := []string{
		`check C:\NextServerTest`, "port 17080",
		`copy C:\Users\me\Downloads\nextserver.exe -> C:\NextServerTest\nextserver.exe`,
		`processes C:\NextServerTest\nextserver.exe`, "swap",
		`secure C:\NextServerTest`, "settings admin=17080 proxy=18080",
		"remove cleanup task", `register C:\NextServerTest\nextserver.exe`, "proxy port 18080", "start control", "health http://127.0.0.1:17080/api/health",
	}
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("steps:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(out, "http://127.0.0.1:17080") || !strings.Contains(out, `C:\NextServerTest`) || strings.Contains(out, "in use") {
		t.Errorf("output %q", out)
	}
}

func TestInstallDefaultsAndUpgrade(t *testing.T) {
	// Not installed, no flags: the proposed folder, saved admin port.
	f := &fakeMachine{admin: true, exe: `C:\Users\me\Downloads\nextserver.exe`, adminPort: 7081}
	withMachine(t, f)
	if code, out, errs := runCmd("install"); code != 0 || !strings.Contains(out, "http://127.0.0.1:7081") {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	if f.calls[0] != "check "+svc.ProposedInstallRoot() {
		t.Errorf("first step %q", f.calls[0])
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "settings") || strings.HasPrefix(c, "port") || strings.HasPrefix(c, "stop") {
			t.Errorf("unexpected step %q", c)
		}
	}

	// Installed and running, run again from the install folder itself: stop,
	// no copy, start.
	f = &fakeMachine{admin: true, installed: `C:\NextServerTest`, running: true, exe: `C:\NextServerTest\nextserver.exe`, adminPort: 17080}
	withMachine(t, f)
	code, out, errs := runCmd("install")
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	want := []string{`check C:\NextServerTest`, "stop control", "stop postgres cleanly", "stop workers", `secure C:\NextServerTest`,
		"remove cleanup task", `register C:\NextServerTest\nextserver.exe`, "proxy port 80", "start control", "health http://127.0.0.1:17080/api/health"}
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("upgrade steps:\n%s", strings.Join(f.calls, "\n"))
	}
	if !strings.Contains(out, "Upgrading") {
		t.Errorf("output %q", out)
	}
	// A newer exe elsewhere replaces the installed one (same folder implied).
	f.calls = nil
	f.exe = `D:\new\nextserver.exe`
	if code, _, errs := runCmd("install", "--dir", `c:\nextservertest\`); code != 0 {
		t.Fatalf("upgrade with the same --dir: %d %s", code, errs)
	}
	if !strings.Contains(strings.Join(f.calls, "|"), `copy D:\new\nextserver.exe -> C:\NextServerTest\nextserver.exe`) {
		t.Errorf("upgrade did not replace the exe: %q", f.calls)
	}
}

func TestInstallRefusals(t *testing.T) {
	// Elsewhere already.
	f := &fakeMachine{admin: true, installed: `C:\NextServer`, exe: `C:\x\nextserver.exe`}
	withMachine(t, f)
	code, _, errs := runCmd("install", "--dir", `D:\Other`)
	if code != 1 || !strings.Contains(errs, `already installed in C:\NextServer`) || len(f.calls) != 0 {
		t.Errorf("other folder: %d %q %q", code, errs, f.calls)
	}
	// A folder inside a user profile: the reason, nothing changed.
	f = &fakeMachine{admin: true, exe: `C:\x\nextserver.exe`,
		badRoot: errors.New("the install folder is inside a user profile, where site accounts cannot reach it; use C:\\NextServer")}
	withMachine(t, f)
	code, _, errs = runCmd("install", "--dir", `C:\Users\me\Desktop\ns`)
	if code != 1 || !strings.Contains(errs, "inside a user profile") || len(f.calls) != 1 {
		t.Errorf("profile folder: %d %q %q", code, errs, f.calls)
	}
	// Not an administrator.
	f = &fakeMachine{exe: `C:\x\nextserver.exe`}
	withMachine(t, f)
	if code, _, errs := runCmd("install"); code != 1 || !strings.Contains(errs, "administrator") || len(f.calls) != 0 {
		t.Errorf("not admin: %d %q %q", code, errs, f.calls)
	}
}

func TestInstallFailuresRestoreAndExplain(t *testing.T) {
	// Admin port taken during an upgrade: the old service is started again.
	f := &fakeMachine{admin: true, installed: `C:\NextServerTest`, running: true, exe: `C:\NextServerTest\nextserver.exe`,
		portTaken: map[int]bool{17080: true}}
	withMachine(t, f)
	code, _, errs := runCmd("install", "--admin-port", "17080")
	if code != 1 || !strings.Contains(errs, "port 17080 is already in use") || !strings.Contains(errs, "--admin-port") {
		t.Errorf("port: %d %q", code, errs)
	}
	if last := f.calls[len(f.calls)-1]; last != "start control" || !strings.Contains(errs, "started again") {
		t.Errorf("not restored: %q", f.calls)
	}
	// The service does not start: the log tail is shown.
	f = &fakeMachine{admin: true, exe: `C:\x\nextserver.exe`, startErr: errors.New("service NextServer stopped while starting (exit 1066, service code 1)")}
	withMachine(t, f)
	code, _, errs = runCmd("install", "--dir", `C:\NextServerTest`)
	if code != 1 || !strings.Contains(errs, "stopped while starting") || !strings.Contains(errs, "msg=boom") || !strings.Contains(errs, "service.log") {
		t.Errorf("start failure: %d %q", code, errs)
	}
	// The admin page never answers: the log tail is shown.
	f = &fakeMachine{admin: true, exe: `C:\x\nextserver.exe`, adminPort: 7080, healthErr: errors.New("no answer within 2m0s")}
	withMachine(t, f)
	code, _, errs = runCmd("install", "--dir", `C:\NextServerTest`)
	if code != 1 || !strings.Contains(errs, "did not answer") || !strings.Contains(errs, "msg=boom") {
		t.Errorf("health failure: %d %q", code, errs)
	}
}

// ---- replacing the program while something still runs it ----

const nsDir = `C:\NextServerTest`

func nsProc(pid uint32, args string) exeproc.Process {
	exe := nsDir + `\nextserver.exe`
	cmd := `"` + exe + `"`
	if args != "" {
		cmd += " " + args
	}
	return exeproc.Process{PID: pid, Path: exe, CommandLine: cmd}
}

func accessDenied() error {
	return &os.LinkError{Op: "rename", Old: nsDir + `\nextserver.exe.new`, New: nsDir + `\nextserver.exe`, Err: windows.ERROR_ACCESS_DENIED}
}

// upgradeMachine is an installed, running NextServer being upgraded from a
// newer file elsewhere.
func upgradeMachine() *fakeMachine {
	return &fakeMachine{admin: true, installed: nsDir, running: true, exe: `D:\new\nextserver.exe`, adminPort: 17080}
}

func callsFrom(calls []string, first string) string {
	i := slices.Index(calls, first)
	if i < 0 {
		return "(no " + first + ") " + strings.Join(calls, "|")
	}
	return strings.Join(calls[i:], "|")
}

// TestInstallWaitsThenEndsStragglers is the failed upgrade: after every
// service reported stopped, the PostgreSQL worker and the control service
// still run from the install folder. They get a bounded wait, PostgreSQL is
// asked to stop cleanly, they are ended and named, the first rename (still
// denied while they exit) is retried, and the upgrade completes.
func TestInstallWaitsThenEndsStragglers(t *testing.T) {
	f := upgradeMachine()
	f.procs = []exeproc.Process{nsProc(4321, "worker --postgres"), nsProc(99, "service")}
	f.swapErrs = []error{accessDenied()}
	f.pgNote = "PostgreSQL (process 555) was still running; it was stopped cleanly with pg_ctl stop -m fast."
	withMachine(t, f)
	code, out, errs := runCmd("install")
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	want := `copy D:\new\nextserver.exe -> C:\NextServerTest\nextserver.exe|processes C:\NextServerTest\nextserver.exe|wait 2 for 30s|` +
		`stop postgres cleanly|wait 2 for 5s|end 4321|end 99|swap|pause 500ms|processes C:\NextServerTest\nextserver.exe|swap|secure C:\NextServerTest`
	if got := callsFrom(f.calls, `copy D:\new\nextserver.exe -> C:\NextServerTest\nextserver.exe`); !strings.HasPrefix(got, want) {
		t.Errorf("steps:\n%s\nwant prefix:\n%s", got, want)
	}
	for _, s := range []string{
		"Ended process 4321: the PostgreSQL worker, service NextServer-postgres, which was still running from C:\\NextServerTest after 30s.",
		"Ended process 99: the NextServer service",
		"stopped cleanly with pg_ctl",
		"is still in use",
		"Replaced C:\\NextServerTest\\nextserver.exe",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	// The PostgreSQL server is offered a clean stop before its service is.
	if i, j := slices.Index(f.calls, "stop postgres cleanly"), slices.Index(f.calls, "stop workers"); i < 0 || j < i {
		t.Errorf("clean PostgreSQL stop not before the worker services: %q", f.calls)
	}
}

// TestInstallStragglersExitOnTheirOwn: nothing is ended when the processes
// exit within the wait.
func TestInstallStragglersExitOnTheirOwn(t *testing.T) {
	f := upgradeMachine()
	f.procs = []exeproc.Process{nsProc(99, "service")}
	f.exitAfterWait = true
	withMachine(t, f)
	if code, out, errs := runCmd("install"); code != 0 || !strings.Contains(out, "They exited.") {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	if strings.Contains(strings.Join(f.calls, "|"), "end ") {
		t.Errorf("ended a process that exited: %q", f.calls)
	}
}

// TestInstallReplaceFailsNamesHoldersAndRestores: a process that cannot be
// ended and another program keep the file; every retry fails. The new copy
// is removed, the previous installation starts again, and the window's
// summary is one sentence naming both.
func TestInstallReplaceFailsNamesHoldersAndRestores(t *testing.T) {
	f := upgradeMachine()
	f.procs = []exeproc.Process{nsProc(99, "service")}
	f.endErr = errors.New("Access is denied.")
	f.swapAlways = accessDenied()
	f.holders = []exeproc.Holder{{PID: 99, App: "NextServer"}, {PID: 777, App: "Windows Explorer"}}
	withMachine(t, f)
	var res opResult
	var out, errb bytes.Buffer
	if code := install(installFlags{result: &res}, &out, &errb); code != 1 {
		t.Fatalf("code %d: %s %s", code, out.String(), errb.String())
	}
	calls := strings.Join(f.calls, "|")
	if n := strings.Count(calls, "swap"); n != len(renameRetries)+1 {
		t.Errorf("%d rename attempts: %s", n, calls)
	}
	if !strings.HasSuffix(calls, `swap|discard C:\NextServerTest\nextserver.exe.new|processes C:\NextServerTest\nextserver.exe|holders|start control`) || strings.Contains(calls, "register") {
		t.Errorf("not cleaned up and restored: %s", calls)
	}
	const summary = "NextServer couldn't replace its program file because it was still in use by process 99 (the NextServer service) and Windows Explorer (process 777)."
	if res.Message != summary {
		t.Errorf("summary %q", res.Message)
	}
	errs := errb.String()
	for _, s := range []string{"could not end process 99: the NextServer service", "Access is denied", "still using it:", "the previous installation was started again"} {
		if !strings.Contains(errs, s) {
			t.Errorf("stderr lacks %q:\n%s", s, errs)
		}
	}
	if !f.running {
		t.Error("the previous installation is not running again")
	}
}

// TestInstallReplaceOtherFailures: an error that is not "in use" is not
// retried; one nobody can be found for says so plainly.
func TestInstallReplaceOtherFailures(t *testing.T) {
	f := upgradeMachine()
	f.swapAlways = errors.New("There is not enough space on the disk.")
	withMachine(t, f)
	var res opResult
	if code := install(installFlags{result: &res}, &bytes.Buffer{}, &bytes.Buffer{}); code != 1 {
		t.Fatal(code)
	}
	if n := strings.Count(strings.Join(f.calls, "|"), "swap"); n != 1 || !strings.Contains(res.Message, "not enough space") {
		t.Errorf("%d attempts, summary %q", n, res.Message)
	}
	f = upgradeMachine()
	f.swapAlways = accessDenied()
	withMachine(t, f)
	res = opResult{}
	install(installFlags{result: &res}, &bytes.Buffer{}, &bytes.Buffer{})
	if !strings.Contains(res.Message, "no program using it was found") || strings.Count(res.Message, ".") != 1 {
		t.Errorf("summary %q", res.Message)
	}
}

// TestUninstallEndsStragglers: processes left after the services are
// removed are ended before the leftover folders are cleaned.
func TestUninstallEndsStragglers(t *testing.T) {
	f := &fakeMachine{admin: true, installed: nsDir, exe: `C:\x\nextserver.exe`, report: svc.UninstallReport{ControlRemoved: true},
		procs: []exeproc.Process{nsProc(4321, "worker --tunnel")}}
	withMachine(t, f)
	code, out, errs := runCmd("uninstall")
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	if got := callsFrom(f.calls, `processes C:\NextServerTest\nextserver.exe`); !strings.HasPrefix(got, `processes C:\NextServerTest\nextserver.exe|wait 1 for 30s|end 4321|delete info|clean leftovers`) {
		t.Errorf("steps %s", got)
	}
	if !strings.Contains(out, "Ended process 4321: the Cloudflare Tunnel worker, service NextServer-tunnel") {
		t.Errorf("output:\n%s", out)
	}
}

// TestResultKeepsSummary: a summary the command set is the window's
// message; the output keeps every line. Stage lines are progress only.
func TestResultKeepsSummary(t *testing.T) {
	path, err := newResultFile()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	rec, _, stderr := newResultRecorder(&bytes.Buffer{}, &bytes.Buffer{})
	rec.writeStage(path, "Replacing the program file…")
	if s := peekStage(path); s != "Replacing the program file…" {
		t.Errorf("stage %q", s)
	}
	fmt.Fprintln(stderr, "nextserver install: could not replace X: Access is denied.")
	rec.res.Message = "NextServer couldn't replace its program file because it was still in use by Y."
	rec.finish(path, 1, "nextserver install: ", false, &bytes.Buffer{})
	res, ok := readResultFile(path)
	if !ok || res.Message != "NextServer couldn't replace its program file because it was still in use by Y." || res.Stage != "" ||
		!strings.Contains(res.Output, "Access is denied") {
		t.Errorf("%+v", res)
	}
}

// TestInstallSitesPortTaken: a taken sites port does not fail the install;
// one plain line says so, with or without --proxy-port.
func TestInstallSitesPortTaken(t *testing.T) {
	f := &fakeMachine{admin: true, exe: `C:\x\nextserver.exe`, adminPort: 7080, portTaken: map[int]bool{80: true},
		proxyHolder: "Windows (IIS or another system service)"}
	withMachine(t, f)
	code, out, errs := runCmd("install", "--dir", `C:\NextServerTest`)
	if code != 0 || errs != "" {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	const line = "Port 80 is in use by Windows (IIS or another system service). Choose another port on the admin page.\n"
	if !strings.HasSuffix(out, line) || !strings.Contains(out, "http://127.0.0.1:7080") {
		t.Errorf("output %q", out)
	}
	if !strings.Contains(strings.Join(f.calls, "|"), "proxy port 80|start control|health") {
		t.Errorf("steps %q", f.calls)
	}
	// --proxy-port on a taken port: saved anyway; holder unknown.
	f = &fakeMachine{admin: true, exe: `C:\x\nextserver.exe`, adminPort: 7080, portTaken: map[int]bool{18080: true}}
	withMachine(t, f)
	code, out, errs = runCmd("install", "--dir", `C:\NextServerTest`, "--proxy-port", "18080")
	if code != 0 || !strings.HasSuffix(out, "Port 18080 is in use by another program. Choose another port on the admin page.\n") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if !strings.Contains(strings.Join(f.calls, "|"), "settings admin=0 proxy=18080") {
		t.Errorf("steps %q", f.calls)
	}
}

func TestUninstallSequence(t *testing.T) {
	f := &fakeMachine{admin: true, installed: `C:\NextServerTest`, exe: `C:\x\nextserver.exe`,
		report: svc.UninstallReport{ControlRemoved: true, WorkersRemoved: []string{"blog", "shop"}, ProfilesLeft: []string{"S-1-5-80-1"},
			Problems: []error{errors.New("the Windows profile of site shop's account could not be removed yet: in use")}}}
	withMachine(t, f)
	code, out, errs := runCmd("uninstall")
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	want := []string{"uninstall", "stop postgres cleanly", "remove postgres", "remove tunnel", `processes C:\NextServerTest\nextserver.exe`, "delete info", "clean leftovers"}
	if strings.Join(f.calls, "|") != strings.Join(want, "|") {
		t.Errorf("steps %q", f.calls)
	}
	for _, s := range []string{"2 site service(s) (blog, shop)", `C:\NextServerTest`, "Delete that folder"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "restart") {
		t.Errorf("nothing left, yet a restart is mentioned:\n%s", out)
	}
	// A real failure is reported and fails the command.
	f.report.Problems = []error{errors.New("service NextServer did not stop within 2m0s")}
	f.calls = nil
	if code, _, errs := runCmd("uninstall"); code != 1 || !strings.Contains(errs, "did not stop") {
		t.Errorf("failure: %d %q", code, errs)
	}
}

func TestUninstallLeftovers(t *testing.T) {
	two := []svc.Leftover{{Name: "NextServer-site-a"}, {Name: "NextServer-site-b"}}
	cases := []struct {
		name   string
		args   []string
		answer string // "" means stdin is not a console
		steps  string
	}{
		{"not a console: no prompt, no restart", nil, "", "clean leftovers|schedule cleanup 2"},
		{"console, no", nil, "n\r\n", "clean leftovers|schedule cleanup 2|ask"},
		{"console, yes", nil, "Y\r\n", "clean leftovers|schedule cleanup 2|ask|restart"},
		{"--no-restart-prompt", []string{"--no-restart-prompt"}, "y\r\n", "clean leftovers|schedule cleanup 2"},
		{"--restart", []string{"--restart"}, "", "clean leftovers|schedule cleanup 2|restart"},
	}
	for _, c := range cases {
		f := &fakeMachine{admin: true, installed: `C:\NextServerTest`, exe: `C:\x\nextserver.exe`,
			report: svc.UninstallReport{ControlRemoved: true}, left: two, answer: c.answer}
		withMachine(t, f)
		code, out, errs := runCmd(append([]string{"uninstall"}, c.args...)...)
		if code != 0 {
			t.Errorf("%s: %d %s %s", c.name, code, out, errs)
		}
		if got := strings.Join(f.calls[6:], "|"); got != c.steps {
			t.Errorf("%s: steps %q, want %q", c.name, got, c.steps)
		}
		if !strings.Contains(out, "2 leftover folders will be removed at the next restart.\n") {
			t.Errorf("%s: output:\n%s", c.name, out)
		}
		if asked := strings.Contains(out, "Restart now? [y/N]"); asked != strings.Contains(c.steps, "ask") {
			t.Errorf("%s: prompt shown %v:\n%s", c.name, asked, out)
		}
	}
	// The task cannot be registered: say what to do, fail, never restart.
	f := &fakeMachine{admin: true, installed: `C:\NextServerTest`, exe: `C:\x\nextserver.exe`, answer: "y\n",
		report: svc.UninstallReport{ControlRemoved: true}, left: two[:1], scheduleErr: errors.New("access denied")}
	withMachine(t, f)
	code, out, errs := runCmd("uninstall", "--restart")
	if code != 1 || !strings.Contains(errs, "could not set up the cleanup at restart") || strings.Contains(out, "Restart now") {
		t.Errorf("schedule failure: %d %q %q", code, out, errs)
	}
	if strings.Contains(strings.Join(f.calls, "|"), "|restart") {
		t.Errorf("restarted although nothing was scheduled: %q", f.calls)
	}
	if plural(1, "leftover folder") != "1 leftover folder" {
		t.Error(plural(1, "leftover folder"))
	}
}

// ---- the service body, with helper processes instead of services ----

type noProfiles struct {
	mu   sync.Mutex
	gone map[string]bool
}

func (p *noProfiles) Exists(sid string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.gone[sid], nil
}
func (p *noProfiles) Delete(sid string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gone[sid] = true
	return nil
}
func (p *noProfiles) UnloadHives(string) error { return nil }

// TestRunServiceOrder runs the service body with the launcher replaced by
// helper processes: health says service mode, the admin address is
// published, the profile-cleanup loop works through the pending list, and
// a stop request ends everything cleanly.
func TestRunServiceOrder(t *testing.T) {
	root := t.TempDir()
	l, _ := paths.New(root)
	l.EnsureBase()
	// A profile queued by an earlier run is removed at start.
	sid := "S-1-5-80-1-2-3-4-5"
	if err := svc.NewProfileCleaner(l.PendingProfiles(), &noProfiles{gone: map[string]bool{}}, nil).Remove(sid, "old"); err != nil {
		t.Fatal(err)
	}
	profiles := &noProfiles{gone: map[string]bool{}}
	var launchers []*worker.ProcessLauncher
	var published []app.Info
	var mu sync.Mutex
	ready := make(chan app.Info, 1)
	cfg := serviceConfig{Root: root, LogLevel: slog.LevelDebug, Profiles: profiles, ProxyHost: "127.0.0.1",
		NewLauncher: func(paths.Layout, *svc.ProfileCleaner, *slog.Logger) (worker.Launcher, error) {
			pl, err := worker.NewProcessLauncher("")
			mu.Lock()
			launchers = append(launchers, pl)
			mu.Unlock()
			return pl, err
		},
		OnAdmin: func(_ *slog.Logger, i app.Info) { mu.Lock(); published = append(published, i); mu.Unlock() },
		Ready:   func(i app.Info) { ready <- i },
	}
	// Let the app choose free ports: the service reads them from settings.
	saveTestPorts(t, l)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runService(ctx, cfg) }()
	var info app.Info
	select {
	case info = <-ready:
	case err := <-done:
		t.Fatalf("runService: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("not ready")
	}
	resp, err := http.Get("http://" + info.AdminAddr + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	var h struct{ Mode string }
	json.NewDecoder(resp.Body).Decode(&h)
	resp.Body.Close()
	if h.Mode != "service" {
		t.Errorf("mode %q", h.Mode)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		profiles.mu.Lock()
		gone := profiles.gone[sid]
		profiles.mu.Unlock()
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the cleanup loop did not remove the queued profile")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("runService did not stop")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(published) != 1 || published[0].AdminAddr != info.AdminAddr || len(launchers) != 1 {
		t.Errorf("published %v, launchers %d", published, len(launchers))
	}
	log, _ := os.ReadFile(l.ServiceLog())
	if !strings.Contains(string(log), "mode=service") || !strings.Contains(string(log), "removed site account profile") || !strings.Contains(string(log), "msg=stopped") {
		t.Errorf("service log:\n%s", log)
	}
	if _, err := os.Stat(l.PendingProfiles()); !os.IsNotExist(err) {
		t.Errorf("pending list still there: %v", err)
	}
}

// saveTestPorts stores free admin and proxy ports as settings, the way
// install does.
func saveTestPorts(t *testing.T, l paths.Layout) {
	t.Helper()
	if err := (realOps{}).SaveSettings(l, freePort(t), freePort(t)); err != nil {
		t.Fatal(err)
	}
}

func TestServeWithHelpers(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	var stderr lockedBuffer
	go func() {
		done <- serve(ctx, runConfig{Root: root, AdminAddr: "127.0.0.1:0", ProxyHost: "127.0.0.1", ProxyPort: freePort(t),
			Helpers: true, Stderr: &stderr, Ready: func(i app.Info) { ready <- i.AdminAddr }})
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serve: %v\n%s", err, stderr.String())
	case <-time.After(30 * time.Second):
		t.Fatal("not ready")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAppendServiceLog(t *testing.T) {
	root := t.TempDir()
	appendServiceLog(root, errors.New("layout: access is denied"))
	appendServiceLog(root, context.Canceled) // not a failure
	b, _ := os.ReadFile(filepath.Join(root, "logs", "service.log"))
	if strings.Count(string(b), "service failed") != 1 || !strings.Contains(string(b), "access is denied") {
		t.Errorf("log %q", b)
	}
}
