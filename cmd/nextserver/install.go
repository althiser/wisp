//go:build windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	wsvc "golang.org/x/sys/windows/svc"

	"nextserver/internal/app"
	"nextserver/internal/engine"
	"nextserver/internal/exeproc"
	"nextserver/internal/paths"
	"nextserver/internal/proxy"
	"nextserver/internal/store"
	"nextserver/internal/svc"
)

// Timeouts of install and uninstall.
const (
	controlStopTimeout  = 3 * time.Minute // sites get 30 s each to stop, in parallel
	controlStartTimeout = time.Minute
	healthTimeout       = 2 * time.Minute
	uninstallTimeout    = 2 * time.Minute
)

const notAdminMessage = "this needs administrator rights: run it from an administrator prompt (right-click Terminal or PowerShell and choose \"Run as administrator\"), or double-click nextserver.exe and approve the Windows prompt."

// installOps is every machine-changing step install and uninstall take;
// tests record them with a fake.
type installOps interface {
	IsAdmin() bool
	Executable() (string, error)
	InstalledRoot() (root string, installed bool, err error)
	ControlStatus() (svc.Status, error)
	CheckInstallRoot(dir string) error
	StopControl(timeout time.Duration) error
	StopWorkers(timeout time.Duration) error
	// AdminPortFree binds port the way the admin listener does (127.0.0.1).
	AdminPortFree(port int) error
	// ProxyPortBusy makes the proxy's own bind (proxy.CheckPort) and says
	// whether the port is taken, and by which program if known.
	ProxyPortBusy(port int) (holder string, busy bool)
	// ProxyPort is the saved sites port, else 80.
	ProxyPort(l paths.Layout) int
	// StageExe copies src beside dst (dst + ".new") and returns that path;
	// SwapExe renames it over dst; DiscardStaged deletes it.
	StageExe(src, dst string) (string, error)
	SwapExe(staged, dst string) error
	DiscardStaged(staged string)
	// ExeProcesses lists the processes running exe (by full path), except
	// this one and the ones that started it.
	ExeProcesses(exe string) ([]exeproc.Process, error)
	// WaitExit waits up to d and returns the processes still running.
	WaitExit(ps []exeproc.Process, d time.Duration) []exeproc.Process
	EndProcess(p exeproc.Process) error
	// FileHolders asks the Restart Manager which programs use path.
	FileHolders(path string) ([]exeproc.Holder, error)
	// StopPostgresCleanly stops a PostgreSQL server still running from the
	// data folder with a fast shutdown (it saves its data); note says what
	// it did, "" when nothing was running.
	StopPostgresCleanly(l paths.Layout) (note string, err error)
	Pause(d time.Duration)
	SecureRoot(l paths.Layout) error
	SaveSettings(l paths.Layout, adminPort, proxyPort int) error
	AdminPort(l paths.Layout) int
	InstallControl(exe string) error
	StartControl(timeout time.Duration) error
	WaitHealthy(url string, timeout time.Duration) error
	LogTail(l paths.Layout, lines int) string
	Uninstall(timeout time.Duration) svc.UninstallReport
	// RemovePostgres deletes the PostgreSQL service and revokes its
	// account's folder permissions (data folder kept); root may be "".
	RemovePostgres(root string, timeout time.Duration) error
	// RemoveTunnel deletes the Cloudflare Tunnel service and revokes its
	// account's folder permissions; root may be "".
	RemoveTunnel(root string, timeout time.Duration) error
	DeleteInstallInfo() error
	// CleanLeftovers removes the site, PostgreSQL and tunnel account folders Windows let go of
	// and returns those it still holds.
	CleanLeftovers() ([]svc.Leftover, error)
	ScheduleCleanup(left []svc.Leftover) error
	RemoveCleanupTask() error
	Interactive() bool // stdin is a console a person can answer in
	ReadLine() string
	Restart() error
}

var ops installOps = realOps{}

type installFlags struct {
	dir          string
	adminPort    int
	proxyPort    int
	pauseOnError bool
	resultFile   string
	result       *opResult    // filled in by install when --result-file is given
	stage        func(string) // reports progress to the NextServer window; may be nil
}

func installCommand(_ context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f installFlags
	fs.StringVar(&f.dir, "dir", "", "install folder (default: where NextServer is installed, else "+svc.ProposedInstallRoot()+")")
	fs.IntVar(&f.adminPort, "admin-port", 0, "admin UI port on 127.0.0.1, saved as a setting (default: the saved setting, else 7080)")
	fs.IntVar(&f.proxyPort, "proxy-port", 0, "port the sites are served on, saved as a setting (default: the saved setting, else 80)")
	fs.BoolVar(&f.pauseOnError, "pause-on-error", false, "wait for Enter before exiting after a failure (used when NextServer installs itself)")
	fs.StringVar(&f.resultFile, "result-file", "", "write the outcome as JSON to this existing file (used by the NextServer window)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "nextserver install: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	for _, p := range []struct {
		name string
		v    int
	}{{"--admin-port", f.adminPort}, {"--proxy-port", f.proxyPort}} {
		if p.v < 0 || p.v > 65535 {
			fmt.Fprintf(stderr, "nextserver install: %s must be from 1 to 65535\n", p.name)
			return 2
		}
	}
	if f.adminPort != 0 && f.adminPort == f.proxyPort {
		fmt.Fprintln(stderr, "nextserver install: --admin-port and --proxy-port must differ")
		return 2
	}
	var rec *resultRecorder
	if f.resultFile != "" {
		rec, stdout, stderr = newResultRecorder(stdout, stderr)
		f.result = &rec.res
		f.stage = func(s string) { rec.writeStage(f.resultFile, s) }
	}
	code := install(f, stdout, stderr)
	if rec != nil {
		rec.finish(f.resultFile, code, "nextserver install: ", false, stderr)
	}
	if code != 0 && f.pauseOnError {
		fmt.Fprint(stderr, "\nPress Enter to close this window.")
		bufio.NewReader(os.Stdin).ReadString('\n')
	}
	return code
}

// install performs the installation or in-place upgrade.
func install(f installFlags, stdout, stderr io.Writer) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "nextserver install: "+format+"\n", a...)
		return 1
	}
	if !ops.IsAdmin() {
		return fail("%s", notAdminMessage)
	}
	installedRoot, installed, err := ops.InstalledRoot()
	if err != nil {
		return fail("%v", err)
	}
	dir := svc.ProposedInstallRoot()
	switch {
	case f.dir != "":
		if dir, err = filepath.Abs(f.dir); err != nil {
			return fail("--dir %q: %v", f.dir, err)
		}
		dir = filepath.Clean(dir)
		if installed && !strings.EqualFold(dir, installedRoot) {
			return fail("NextServer is already installed in %s; run \"nextserver uninstall\" first to move it, or leave out --dir to upgrade it there.", installedRoot)
		}
		if installed {
			dir = installedRoot // keep the registered spelling
		}
	case installed:
		dir = installedRoot
	}
	if err := ops.CheckInstallRoot(dir); err != nil {
		return fail("%s cannot be used: %v.", dir, strings.TrimSuffix(err.Error(), "."))
	}
	self, err := ops.Executable()
	if err != nil {
		return fail("find this program's path: %v", err)
	}
	layout, err := paths.New(dir)
	if err != nil {
		return fail("%v", err)
	}
	target := filepath.Join(dir, svc.ExeName)

	stage := func(s string) {
		if f.stage != nil {
			f.stage(s)
		}
	}
	t0 := time.Now()
	wasRunning := false
	// From here a failure leaves the service stopped; put a working one
	// back if there was one. Starting the control service starts everything
	// it runs: the sites, their Redis, PostgreSQL and the tunnel.
	failRestore := func(format string, a ...any) int {
		code := fail(format, a...)
		if wasRunning {
			stage("Starting the previous version again…")
			if err := ops.StartControl(controlStartTimeout); err == nil {
				fmt.Fprintln(stderr, "nextserver install: the previous installation was started again.")
			} else {
				fmt.Fprintf(stderr, "nextserver install: the previous installation could not be started again: %v\n", err)
			}
		}
		return code
	}
	if installed {
		if st, err := ops.ControlStatus(); err == nil && st.State != wsvc.Stopped {
			wasRunning = true
		}
		fmt.Fprintf(stdout, "Upgrading NextServer in %s: stopping the service and its sites...\n", dir)
		stage("Stopping NextServer and your sites…")
		if err := ops.StopControl(controlStopTimeout); err != nil {
			return failRestore("%v", err)
		}
		fmt.Fprintf(stdout, "The NextServer service stopped (%s).\n", since(t0))
		// The control service stops PostgreSQL itself; if it is still
		// running (an older build that did not get to it), ask it to stop
		// cleanly before its service is stopped, which would end it hard.
		stage("Stopping the database and the other NextServer services…")
		if note, err := ops.StopPostgresCleanly(layout); err != nil {
			fmt.Fprintf(stderr, "nextserver install: warning: %v\n", err)
		} else if note != "" {
			fmt.Fprintln(stdout, note)
		}
		if err := ops.StopWorkers(uninstallTimeout); err != nil {
			fmt.Fprintf(stderr, "nextserver install: warning: %v\n", err)
		}
		fmt.Fprintf(stdout, "Every NextServer service is stopped (%s).\n", since(t0))
	} else {
		fmt.Fprintf(stdout, "Installing NextServer in %s...\n", dir)
	}
	// A taken admin port would stop the service; a taken sites port does
	// not (the admin page offers another one), so it is only reported.
	if f.adminPort != 0 {
		if err := ops.AdminPortFree(f.adminPort); err != nil {
			return failRestore("port %d is already in use by another program; choose another one with --admin-port.", f.adminPort)
		}
	}
	if !strings.EqualFold(filepath.Clean(self), target) {
		stage("Replacing the program file…")
		if err := replaceProgram(self, target, layout, "nextserver install: ", stdout, stderr); err != nil {
			var re *replaceError
			if errors.As(err, &re) && f.result != nil {
				f.result.Message = re.summary
			}
			return failRestore("%v", err)
		}
		fmt.Fprintf(stdout, "Replaced %s (%s).\n", target, since(t0))
	}
	if err := ops.SecureRoot(layout); err != nil {
		return failRestore("%v", err)
	}
	if f.adminPort != 0 || f.proxyPort != 0 {
		if err := ops.SaveSettings(layout, f.adminPort, f.proxyPort); err != nil {
			return failRestore("save the port settings: %v", err)
		}
	}
	// A cleanup left by an earlier uninstall must not run at the next
	// restart once sites exist again; the service's own sweep takes over.
	if err := ops.RemoveCleanupTask(); err != nil {
		fmt.Fprintf(stderr, "nextserver install: warning: %v\n", err)
	}
	if err := ops.InstallControl(target); err != nil {
		return failRestore("%v", err)
	}
	// Checked once the old service is stopped and before the new one binds
	// the port itself.
	proxyPort := f.proxyPort
	if proxyPort == 0 {
		proxyPort = ops.ProxyPort(layout)
	}
	proxyNote := ""
	if holder, busy := ops.ProxyPortBusy(proxyPort); busy {
		if holder == "" {
			holder = "another program"
		}
		proxyNote = fmt.Sprintf("Port %d is in use by %s. Choose another port on the admin page.\n", proxyPort, holder)
	}
	stage("Starting NextServer…")
	if err := ops.StartControl(controlStartTimeout); err != nil {
		fmt.Fprintf(stderr, "nextserver install: the service did not start: %v\n", err)
		printTail(stderr, ops.LogTail(layout, 40), layout)
		return 1
	}
	port := f.adminPort
	if port == 0 {
		port = ops.AdminPort(layout)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	fmt.Fprintf(stdout, "Service started (%s); waiting for the admin page at %s...\n", since(t0), url)
	// The admin page answers once the database server is up and the sites
	// have been started, so this is most of the start time.
	stage("Starting the database and your sites…")
	if err := ops.WaitHealthy(url+"/api/health", healthTimeout); err != nil {
		fmt.Fprintf(stderr, "nextserver install: the admin page did not answer: %v\n", err)
		printTail(stderr, ops.LogTail(layout, 40), layout)
		return 1
	}
	fmt.Fprintf(stdout, "The admin page answers (%s in all).\n", since(t0))
	fmt.Fprintf(stdout, "NextServer is installed in %s and running as a Windows service.\nOpen %s in your browser.\n", dir, url)
	fmt.Fprint(stdout, proxyNote)
	if f.result != nil {
		f.result.Dir, f.result.AdminURL, f.result.Note = dir, url, strings.TrimSpace(proxyNote)
	}
	return 0
}

func printTail(w io.Writer, tail string, l paths.Layout) {
	if tail == "" {
		fmt.Fprintf(w, "(%s is empty or missing)\n", l.ServiceLog())
		return
	}
	fmt.Fprintf(w, "Last lines of %s:\n%s\n", l.ServiceLog(), tail)
}

func uninstallCommand(_ context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f uninstallFlags
	fs.BoolVar(&f.restart, "restart", false, "restart Windows without asking if folders are left to remove at restart")
	fs.BoolVar(&f.noPrompt, "no-restart-prompt", false, "never ask to restart Windows")
	fs.StringVar(&f.resultFile, "result-file", "", "write the outcome as JSON to this existing file (used by the NextServer window)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "nextserver uninstall: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	var rec *resultRecorder
	if f.resultFile != "" {
		rec, stdout, stderr = newResultRecorder(stdout, stderr)
		f.result = &rec.res
		f.stage = func(s string) { rec.writeStage(f.resultFile, s) }
	}
	code := uninstall(f, stdout, stderr)
	if rec != nil {
		rec.finish(f.resultFile, code, "nextserver uninstall: ", true, stderr)
	}
	return code
}

type uninstallFlags struct {
	restart    bool
	noPrompt   bool
	resultFile string
	result     *opResult    // filled in by uninstall when --result-file is given
	stage      func(string) // reports progress to the NextServer window; may be nil
}

func uninstall(f uninstallFlags, stdout, stderr io.Writer) int {
	if !ops.IsAdmin() {
		fmt.Fprintf(stderr, "nextserver uninstall: %s\n", notAdminMessage)
		return 1
	}
	root, installed, err := ops.InstalledRoot()
	if err != nil {
		fmt.Fprintf(stderr, "nextserver uninstall: %v\n", err)
	}
	if !installed {
		// Site services may outlive a removed control service; the data
		// folder is then the one this program runs from.
		if self, err := ops.Executable(); err == nil {
			if _, err := os.Stat(filepath.Join(filepath.Dir(self), "data")); err == nil {
				root = filepath.Dir(self)
			}
		}
	}
	stage := func(s string) {
		if f.stage != nil {
			f.stage(s)
		}
	}
	fmt.Fprintln(stdout, "Stopping NextServer and its sites, then removing the services...")
	stage("Stopping NextServer and your sites…")
	rep := ops.Uninstall(uninstallTimeout)
	code := 0
	var problems []string
	stage("Removing the database and tunnel services…")
	if root != "" {
		// Normally already stopped by the NextServer service.
		if l, err := paths.New(root); err == nil {
			if note, err := ops.StopPostgresCleanly(l); err != nil {
				fmt.Fprintf(stderr, "nextserver uninstall: warning: %v\n", err)
			} else if note != "" {
				fmt.Fprintln(stdout, note)
			}
		}
	}
	if err := ops.RemovePostgres(root, uninstallTimeout); err != nil && !strings.Contains(err.Error(), "Windows profile") {
		problems = append(problems, err.Error())
		code = 1
	}
	if err := ops.RemoveTunnel(root, uninstallTimeout); err != nil && !strings.Contains(err.Error(), "Windows profile") {
		problems = append(problems, err.Error())
		code = 1
	}
	// A process still running from the install folder keeps its account's
	// Windows profile in use and the program file locked.
	if root != "" {
		if l, err := paths.New(root); err == nil {
			settleProcesses(filepath.Join(root, svc.ExeName), l, stragglerWait, "nextserver uninstall: ", stdout, stderr)
		}
	}
	stage("Cleaning up…")
	for _, p := range rep.Problems {
		// Profiles still in use are expected; they are queued below.
		if !strings.Contains(p.Error(), "Windows profile") {
			problems = append(problems, p.Error())
			code = 1
		}
	}
	switch {
	case rep.ControlRemoved:
		fmt.Fprintf(stdout, "Removed the NextServer service and %d site service(s)%s.\n", len(rep.WorkersRemoved), siteList(rep.WorkersRemoved))
	case !installed:
		fmt.Fprintf(stdout, "The NextServer service was not installed; removed %d site service(s)%s.\n", len(rep.WorkersRemoved), siteList(rep.WorkersRemoved))
	}
	if err := ops.DeleteInstallInfo(); err != nil {
		problems = append(problems, err.Error())
		code = 1
	}
	// Windows often keeps a removed site account's folder until it
	// restarts; a one-time task removes what is left then.
	left, err := ops.CleanLeftovers()
	if err != nil {
		problems = append(problems, err.Error())
		code = 1
	}
	pending := false
	if len(left) > 0 {
		if err := ops.ScheduleCleanup(left); err != nil {
			problems = append(problems, fmt.Sprintf("could not set up the cleanup at restart (%v); after a restart, delete %s\\ServiceProfiles\\%s*, %s and %s yourself", err, windowsDir(), svc.WorkerPrefix, svc.PostgresServiceName, svc.TunnelServiceName))
			code = 1
		} else {
			pending = true
			fmt.Fprintf(stdout, "%s will be removed at the next restart.\n", plural(len(left), "leftover folder"))
		}
	}
	if root != "" {
		if _, err := paths.New(root); err == nil {
			fmt.Fprintf(stdout, "Your sites, settings and logs are still in %s. Delete that folder to remove NextServer completely.\n", root)
		}
	}
	for _, p := range problems {
		fmt.Fprintf(stderr, "nextserver uninstall: %s\n", p)
	}
	if f.result != nil {
		f.result.Dir, f.result.RestartPending, f.result.Leftovers = root, pending, len(left)
	}
	if pending {
		restart := f.restart
		if !restart && !f.noPrompt && ops.Interactive() {
			fmt.Fprint(stdout, "Restart now? [y/N] ")
			a := strings.ToLower(strings.TrimSpace(ops.ReadLine()))
			restart = a == "y" || a == "yes"
		}
		if restart {
			if err := ops.Restart(); err != nil {
				fmt.Fprintf(stderr, "nextserver uninstall: could not restart Windows: %v\n", err)
				code = 1
			} else {
				fmt.Fprintln(stdout, "Windows will restart in a few seconds.")
				if f.result != nil {
					f.result.RestartPending = false
				}
			}
		}
	}
	return code
}

// plural is "1 thing" or "n things".
func plural(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

func siteList(sites []string) string {
	if len(sites) == 0 {
		return ""
	}
	return " (" + strings.Join(sites, ", ") + ")"
}

func windowsDir() string {
	if d := os.Getenv("SystemRoot"); d != "" {
		return d
	}
	return `C:\Windows`
}

// ---- the real steps ----

type realOps struct{}

func (realOps) IsAdmin() bool { return svc.IsAdmin() }

func (realOps) Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}

func (realOps) InstalledRoot() (string, bool, error) { return svc.InstalledRoot() }
func (realOps) ControlStatus() (svc.Status, error)   { return svc.ControlStatus() }
func (realOps) CheckInstallRoot(dir string) error    { return svc.CheckInstallRoot(dir) }
func (realOps) StopControl(d time.Duration) error    { withDebug(); return svc.StopControl(d) }

func (realOps) StopWorkers(d time.Duration) error {
	withDebug()
	sites, err := svc.ListWorkers()
	if err != nil {
		return err
	}
	var errs []error
	for _, s := range sites {
		errs = append(errs, svc.StopWorker(s, d))
	}
	errs = append(errs, svc.StopPostgresWorker(d), svc.StopPostgresVersionWorkers(d), svc.StopTunnelWorker(d))
	return errors.Join(errs...)
}

func (realOps) AdminPortFree(port int) error {
	ln, err := net.Listen("tcp", net.JoinHostPort(app.DefaultAdminHost, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return ln.Close()
}

// ProxyPortBusy checks the bind the service makes: all interfaces (the
// service has no --proxy-host).
func (realOps) ProxyPortBusy(port int) (string, bool) {
	if err := proxy.CheckPort("", port); err != nil {
		return proxy.PortHolder(port), true
	}
	return "", false
}

func (realOps) ProxyPort(l paths.Layout) int {
	ctx := context.Background()
	if _, err := os.Stat(l.StateDB()); err != nil {
		return engine.DefaultProxyPort
	}
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		return engine.DefaultProxyPort
	}
	defer st.Close()
	if v, err := st.GetSetting(ctx, engine.SettingProxyPort); err == nil {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p < 65536 {
			return p
		}
	}
	return engine.DefaultProxyPort
}

func (realOps) SecureRoot(l paths.Layout) error { return svc.SecureInstallRoot(l) }

func (realOps) SaveSettings(l paths.Layout, adminPort, proxyPort int) error {
	ctx := context.Background()
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		return err
	}
	defer st.Close()
	if adminPort != 0 {
		if err := st.SetSetting(ctx, app.SettingAdminPort, strconv.Itoa(adminPort)); err != nil {
			return err
		}
	}
	if proxyPort != 0 {
		if err := st.SetSetting(ctx, engine.SettingProxyPort, strconv.Itoa(proxyPort)); err != nil {
			return err
		}
	}
	return nil
}

func (realOps) AdminPort(l paths.Layout) int {
	ctx := context.Background()
	if _, err := os.Stat(l.StateDB()); err != nil {
		return app.DefaultAdminPort
	}
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		return app.DefaultAdminPort
	}
	defer st.Close()
	if v, err := st.GetSetting(ctx, app.SettingAdminPort); err == nil {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p < 65536 {
			return p
		}
	}
	return app.DefaultAdminPort
}

// InstallControl registers the service and publishes the build it runs
// (this program's, which install has just copied to exe), so a
// double-clicked nextserver.exe can compare itself with it without
// administrator rights. The service publishes the same values each time it
// starts; a failed write here is not fatal.
func (realOps) InstallControl(exe string) error {
	if err := svc.InstallControl(exe, "service"); err != nil {
		return err
	}
	svc.SaveInstallInfo(svc.InstallInfo{Dir: filepath.Dir(exe), Version: version, BuildTime: buildTime, Commit: commit})
	return nil
}

func (realOps) StartControl(d time.Duration) error {
	_, err := svc.StartControl(d)
	return err
}

// WaitHealthy polls the health endpoint until it reports service mode.
func (realOps) WaitHealthy(url string, timeout time.Duration) error {
	c := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(timeout)
	var last error
	for {
		resp, err := c.Get(url)
		if err == nil {
			var h struct{ Status, Mode string }
			json.NewDecoder(resp.Body).Decode(&h)
			resp.Body.Close()
			switch {
			case resp.StatusCode == 200 && h.Mode == "service":
				return nil
			case resp.StatusCode == 200:
				last = fmt.Errorf("%s answers, but in %q mode: another NextServer (console mode?) has the port", url, h.Mode)
			default:
				last = fmt.Errorf("%s answered %d (%s)", url, resp.StatusCode, h.Status)
			}
		} else {
			last = err
		}
		if st, err := svc.ControlStatus(); err == nil && st.Installed && st.State == wsvc.Stopped {
			return fmt.Errorf("the service stopped (%s)", st)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no answer within %s: %v", timeout, last)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// LogTail returns the last n lines of the service log.
func (realOps) LogTail(l paths.Layout, n int) string { return tailFile(l.ServiceLog(), n) }

func tailFile(path string, n int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(b), "\r\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func (realOps) Uninstall(d time.Duration) svc.UninstallReport {
	withDebug()
	return svc.Uninstall(d)
}

// RemovePostgres reads the data folder from the stopped service's state
// database, so its permission for the PostgreSQL account is revoked too.
func (realOps) RemovePostgres(root string, d time.Duration) error {
	l, err := paths.New(root)
	if err != nil {
		return svc.DeletePostgresWorker(d)
	}
	dataDir := savedPostgresDataDir(l)
	if dataDir != "" {
		if _, err := os.Stat(dataDir); err != nil {
			dataDir = ""
		}
	}
	return errors.Join(svc.RemovePostgres(l, dataDir, d), svc.RemovePostgresVersions(l, d))
}

// savedPostgresDataDir is the data folder saved in the state database, ""
// when none is saved or it cannot be read.
func savedPostgresDataDir(l paths.Layout) string {
	if _, err := os.Stat(l.StateDB()); err != nil {
		return ""
	}
	st, err := store.Open(context.Background(), l.StateDB())
	if err != nil {
		return ""
	}
	defer st.Close()
	if servers, err := st.ListPGServers(context.Background()); err == nil {
		for _, sv := range servers {
			if sv.Default {
				return sv.DataDir
			}
		}
	}
	v, err := st.GetSetting(context.Background(), "postgres")
	if err != nil {
		return ""
	}
	var c struct {
		DataDir string `json:"dataDir"`
	}
	if json.Unmarshal([]byte(v), &c) != nil {
		return ""
	}
	return c.DataDir
}

// RemoveTunnel deletes the tunnel service and revokes its account's
// entries. The tunnel's files go with the install folder.
func (realOps) RemoveTunnel(root string, d time.Duration) error {
	l, err := paths.New(root)
	if err != nil {
		return svc.DeleteTunnelWorker(d)
	}
	return svc.RemoveTunnel(l, d)
}

// CleanLeftovers retries for a short while, since Windows often lets go of
// a folder seconds after its service stopped.
func (realOps) CleanLeftovers() ([]svc.Leftover, error) {
	var left []svc.Leftover
	var err error
	for i := 0; i < 4; i++ {
		if i > 0 {
			time.Sleep(5 * time.Second)
		}
		left, err = svc.FindLeftovers()
		if left = svc.RemoveLeftovers(left); len(left) == 0 {
			break
		}
	}
	return left, err
}

func (realOps) ScheduleCleanup(left []svc.Leftover) error { return svc.ScheduleCleanup(left) }
func (realOps) RemoveCleanupTask() error                  { return svc.RemoveCleanupTask() }

func (realOps) Interactive() bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode) == nil
}

func (realOps) ReadLine() string {
	s, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return s
}

func (realOps) Restart() error {
	shutdown := filepath.Join(windowsDir(), "System32", "shutdown.exe")
	out, err := exec.Command(shutdown, "/r", "/t", "5", "/c", "Restarting to finish removing NextServer.").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (realOps) DeleteInstallInfo() error { return svc.DeleteInstallInfo() }
