//go:build windows

package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/exeproc"
	"nextserver/internal/paths"
)

// Replacing the installed program. Every NextServer service is stopped
// first, but a stopped service's process can still be exiting, and other
// programs can hold the file for a moment (antivirus scanners open a new
// executable right after it is written). So the replace waits for, and then
// ends, what still runs from the install folder, retries the rename, and,
// if it still fails, names what holds the file.

// Timing of the replace; tests shorten them.
var (
	// stragglerWait is how long processes still running from the install
	// folder get to exit on their own before they are ended.
	stragglerWait = 30 * time.Second
	// renameRetries are the pauses between attempts to rename the new
	// program over the old one (about 11 s in all).
	renameRetries = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second, 5 * time.Second}
	// postgresStopWait is pg_ctl's -t for a fast shutdown by the installer.
	postgresStopWait = 60 * time.Second
)

// replaceError is a failed replace: summary is one plain sentence for the
// NextServer window, detail the technical line for the output.
type replaceError struct {
	summary string
	detail  string
}

func (e *replaceError) Error() string { return e.detail }

// since is the time since t0, rounded for people ("12 s").
func since(t0 time.Time) string {
	d := time.Since(t0)
	if d < 10*time.Second {
		return strconv.FormatFloat(d.Seconds(), 'f', 1, 64) + " s"
	}
	return strconv.Itoa(int(d.Round(time.Second).Seconds())) + " s"
}

// replaceProgram puts src in place of target: copy beside it, make sure no
// NextServer process runs from it, rename with retries. On failure the
// copy is removed and the old program is untouched.
func replaceProgram(src, target string, l paths.Layout, prefix string, stdout, stderr io.Writer) error {
	staged, err := ops.StageExe(src, target)
	if err != nil {
		return &replaceError{
			summary: "NextServer couldn't copy its new program file into " + filepath.Dir(target) + ": " + err.Error(),
			detail:  fmt.Sprintf("copy the program to %s: %v", target, err),
		}
	}
	settleProcesses(target, l, stragglerWait, prefix, stdout, stderr)
	var last error
	for i := 0; ; i++ {
		if last = ops.SwapExe(staged, target); last == nil {
			return nil
		}
		if !exeproc.IsInUse(last) || i == len(renameRetries) {
			break
		}
		if i == 0 {
			fmt.Fprintf(stdout, "%s is still in use (%v); trying again for a few seconds...\n", target, last)
		}
		ops.Pause(renameRetries[i])
		settleProcesses(target, l, 2*time.Second, prefix, stdout, stderr)
	}
	ops.DiscardStaged(staged)
	return inUseError(target, last)
}

// inUseError names what still uses target after the last attempt.
func inUseError(target string, err error) *replaceError {
	var names []string
	pids := map[uint32]bool{}
	ps, _ := ops.ExeProcesses(target)
	for _, p := range ps {
		pids[p.PID] = true
		names = append(names, fmt.Sprintf("process %d (%s)", p.PID, p.Role()))
	}
	hs, herr := ops.FileHolders(target)
	for _, h := range hs {
		if !pids[h.PID] && h.PID != uint32(os.Getpid()) {
			names = append(names, h.String())
		}
	}
	e := &replaceError{detail: fmt.Sprintf("could not replace %s: %v", target, err)}
	switch {
	case !exeproc.IsInUse(err):
		e.summary = "NextServer couldn't replace its program file " + target + ": " + err.Error()
	case len(names) > 0:
		e.summary = "NextServer couldn't replace its program file because it was still in use by " + joinAnd(names)
		e.detail += "; still using it: " + strings.Join(names, "; ")
	default:
		e.summary = "NextServer couldn't replace its program file because Windows still reported it in use, though no program using it was found (an antivirus scan can do this); try again in a minute"
		if herr != nil {
			e.detail += fmt.Sprintf(" (the Restart Manager could not be asked: %v)", herr)
		} else {
			e.detail += " (no process runs it, and the Restart Manager names no program using it)"
		}
	}
	e.summary = sentence(e.summary)
	return e
}

// joinAnd is "a", "a and b", "a, b and c".
func joinAnd(s []string) string {
	if len(s) <= 1 {
		return strings.Join(s, "")
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}

// settleProcesses waits up to wait for the processes still running exe to
// exit, then ends the rest, saying in plain words which. A PostgreSQL
// worker among them first gets its server stopped cleanly.
func settleProcesses(exe string, l paths.Layout, wait time.Duration, prefix string, stdout, stderr io.Writer) {
	ps, err := ops.ExeProcesses(exe)
	if err != nil {
		fmt.Fprintf(stderr, "%swarning: could not check for programs still running from %s: %v\n", prefix, filepath.Dir(exe), err)
		return
	}
	if len(ps) == 0 {
		return
	}
	var list []string
	for _, p := range ps {
		list = append(list, p.Describe())
	}
	fmt.Fprintf(stdout, "Waiting up to %s for %s still running %s to exit: %s.\n", wait, plural(len(ps), "NextServer process"), exe, strings.Join(list, "; "))
	still := ops.WaitExit(ps, wait)
	if len(still) == 0 {
		fmt.Fprintln(stdout, "They exited.")
		return
	}
	if slices.ContainsFunc(still, exeproc.Process.IsPostgresWorker) {
		if note, err := ops.StopPostgresCleanly(l); err != nil {
			fmt.Fprintf(stderr, "%swarning: %v\n", prefix, err)
		} else if note != "" {
			fmt.Fprintln(stdout, note)
			still = ops.WaitExit(still, 5*time.Second)
		}
	}
	for _, p := range still {
		if err := ops.EndProcess(p); err != nil {
			fmt.Fprintf(stderr, "%swarning: could not end %s: %v\n", prefix, p.Describe(), err)
			continue
		}
		fmt.Fprintf(stdout, "Ended %s, which was still running from %s after %s.\n", p.Describe(), filepath.Dir(exe), wait)
	}
}

// ---- the real steps ----

var debugOnce sync.Once

// withDebug enables SeDebugPrivilege once, so the elevated installer can
// open the processes of the service accounts.
func withDebug() { debugOnce.Do(func() { exeproc.EnableDebugPrivilege() }) }

// StageExe copies src to dst.new, so a failed copy never leaves a
// half-written program behind.
func (realOps) StageExe(src, dst string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

func (realOps) SwapExe(staged, dst string) error { return os.Rename(staged, dst) }
func (realOps) DiscardStaged(staged string)      { os.Remove(staged) }
func (realOps) Pause(d time.Duration)            { time.Sleep(d) }

func (realOps) ExeProcesses(exe string) ([]exeproc.Process, error) {
	withDebug()
	return exeproc.List(exe)
}

func (realOps) WaitExit(ps []exeproc.Process, d time.Duration) []exeproc.Process {
	withDebug()
	return exeproc.WaitExit(ps, d)
}

func (realOps) EndProcess(p exeproc.Process) error {
	withDebug()
	return exeproc.End(p, 10*time.Second)
}

func (realOps) FileHolders(path string) ([]exeproc.Holder, error) { return exeproc.Holders(path) }

// StopPostgresCleanly finds the server through postmaster.pid in the data
// folder (the saved one, else pgdata) and, when that process is a running
// postgres.exe, runs the pg_ctl beside it: stop -m fast, which writes a
// checkpoint and exits, so the next start needs no crash recovery.
func (realOps) StopPostgresCleanly(l paths.Layout) (string, error) {
	withDebug()
	dataDir := savedPostgresDataDir(l)
	if dataDir == "" {
		dataDir = l.PgData()
	}
	pid, ok := postmasterPID(filepath.Join(dataDir, "postmaster.pid"))
	if !ok {
		return "", nil
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", nil // not running (a stale postmaster.pid)
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) != nil {
		return "", nil
	}
	image := windows.UTF16ToString(buf[:n])
	if !strings.EqualFold(filepath.Base(image), "postgres.exe") {
		return "", nil
	}
	if ev, _ := windows.WaitForSingleObject(h, 0); ev == windows.WAIT_OBJECT_0 {
		return "", nil
	}
	pgctl := filepath.Join(filepath.Dir(image), "pg_ctl.exe")
	ctx, cancel := context.WithTimeout(context.Background(), postgresStopWait+15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, pgctl, "stop", "-D", dataDir, "-m", "fast", "-w", "-t", strconv.Itoa(int(postgresStopWait.Seconds())))
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW, HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("PostgreSQL (process %d) was still running and could not be stopped cleanly with pg_ctl: %v: %s", pid, err, strings.TrimSpace(string(out)))
	}
	windows.WaitForSingleObject(h, 10000)
	return fmt.Sprintf("PostgreSQL (process %d) was still running; it was stopped cleanly with pg_ctl stop -m fast.", pid), nil
}

// postmasterPID reads the first line of postmaster.pid.
func postmasterPID(path string) (uint32, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(sc.Text()), 10, 32)
	if err != nil || n == 0 {
		return 0, false
	}
	return uint32(n), true
}
