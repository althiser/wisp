//go:build windows

package winjob

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/testhelper"
)

func TestMain(m *testing.M) {
	testhelper.Main(m.Run, func() error {
		_, err := PlaceSelfInJob() // handle deliberately kept open until exit
		return err
	})
}

func helperCmd(args ...string) *exec.Cmd {
	path, argv := testhelper.Command(args...)
	c := exec.Command(path, argv...)
	c.Env = append(os.Environ(), testhelper.EnvMode+"=1")
	return c
}

func waitSignaled(t *testing.T, h windows.Handle, d time.Duration) bool {
	t.Helper()
	ev, err := windows.WaitForSingleObject(h, uint32(d/time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	return ev == windows.WAIT_OBJECT_0
}

func TestStartInJobTerminateAndStats(t *testing.T) {
	j, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	c := helperCmd("tree", "1", "3", "60")
	out, _ := c.StdoutPipe()
	if err := StartInJob(c, j); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(out)
	var pids []uint32
	for len(pids) < 4 && sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 2 && f[0] == "up" {
			n, _ := strconv.Atoi(f[1])
			pids = append(pids, uint32(n))
		}
	}
	if len(pids) != 4 {
		t.Fatalf("expected 4 processes up, got %v", pids)
	}
	var handles []windows.Handle
	for _, pid := range pids {
		h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			t.Fatalf("open %d: %v", pid, err)
		}
		defer windows.CloseHandle(h)
		in, err := j.Contains(h)
		if err != nil || !in {
			t.Fatalf("pid %d not in job (%v)", pid, err)
		}
		handles = append(handles, h)
	}
	st, err := j.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveProcesses < 4 || st.TotalProcesses < 4 || st.CommitBytes == 0 {
		t.Fatalf("unexpected stats %+v", st)
	}
	jp, err := j.PIDs()
	if err != nil || len(jp) < 4 {
		t.Fatalf("PIDs %v %v", jp, err)
	}
	ws, err := j.WorkingSet()
	if err != nil || ws == 0 {
		t.Fatalf("working set %d %v", ws, err)
	}
	if err := j.Terminate(0); err != nil {
		t.Fatal(err)
	}
	for i, h := range handles {
		if !waitSignaled(t, h, 5*time.Second) {
			t.Fatalf("pid %d survived Terminate", pids[i])
		}
	}
	c.Wait()
	if code := c.ProcessState.ExitCode(); uint32(code) != TerminatedExitCode {
		t.Fatalf("exit code %#x, want %#x", code, TerminatedExitCode)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
	if err := j.Terminate(0); err != ErrClosed {
		t.Fatalf("Terminate after Close: %v", err)
	}
}

func TestCloseKillsTree(t *testing.T) {
	j, err := New()
	if err != nil {
		t.Fatal(err)
	}
	c := helperCmd("sleep", "60")
	if err := StartInJob(c, j); err != nil {
		t.Fatal(err)
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(c.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	j.Close()
	if !waitSignaled(t, h, 5*time.Second) {
		t.Fatal("process survived closing its kill-on-close job")
	}
	c.Wait()
}

func TestBreakawayRefused(t *testing.T) {
	j, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	c := helperCmd("breakaway")
	var sb strings.Builder
	c.Stdout, c.Stderr = &sb, &sb
	if err := StartInJob(c, j); err != nil {
		t.Fatal(err)
	}
	c.Wait()
	if !strings.Contains(sb.String(), "breakaway refused") {
		t.Fatalf("breakaway not refused: %q", sb.String())
	}
}

func TestPlaceSelfInJobKillsChildrenOnExit(t *testing.T) {
	c := helperCmd("selfjob")
	out, _ := c.StdoutPipe()
	in, _ := c.StdinPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(out)
	var child int
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 2 && f[0] == "child" {
			child, _ = strconv.Atoi(f[1])
			break
		}
	}
	if child == 0 {
		c.Wait()
		t.Fatal("helper did not report a child")
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(child))
	if err != nil {
		t.Fatalf("open child: %v", err)
	}
	defer windows.CloseHandle(h)
	in.Write([]byte("x"))
	c.Wait()
	if !waitSignaled(t, h, 5*time.Second) {
		windows.TerminateProcess(h, 1)
		t.Fatal("child survived the death of a process that placed itself in a kill-on-close job")
	}
}
