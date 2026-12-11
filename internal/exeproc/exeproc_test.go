//go:build windows

package exeproc

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"nextserver/internal/testhelper"
)

func TestMain(m *testing.M) { testhelper.Main(m.Run, nil) }

func TestRoles(t *testing.T) {
	cases := map[string]string{
		`C:\NextServer\nextserver.exe`:                             "the NextServer window",
		`"C:\NextServer\nextserver.exe" service`:                   "the NextServer service",
		`C:\NextServer\nextserver.exe worker --postgres`:           "the PostgreSQL worker, service NextServer-postgres",
		`C:\NextServer\nextserver.exe worker --tunnel`:             "the Cloudflare Tunnel worker, service NextServer-tunnel",
		`C:\NextServer\nextserver.exe worker --site blog`:          "the worker of site blog, service NextServer-site-blog",
		`C:\NextServer\nextserver.exe worker --site blog --pipe x`: "the worker of site blog, console mode",
		`C:\NextServer\nextserver.exe run`:                         "NextServer running in a console window",
		`C:\NextServer\nextserver.exe uninstall --result-file x`:   "another NextServer uninstall",
		``: "a NextServer process",
	}
	for cmd, want := range cases {
		if got := (Process{CommandLine: cmd}).Role(); got != want {
			t.Errorf("%q: %q, want %q", cmd, got, want)
		}
	}
	if !(Process{CommandLine: `x.exe worker --postgres`}).IsPostgresWorker() || (Process{CommandLine: `x.exe service`}).IsPostgresWorker() {
		t.Error("IsPostgresWorker")
	}
	if d := (Process{PID: 7, CommandLine: `x service`}).Describe(); d != "process 7: the NextServer service" {
		t.Error(d)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestHeldProgram is the real (unelevated) reproduction of the failed
// upgrade: a program runs from the file to be replaced, so replacing it is
// "Access is denied"; List finds the process by its full path, the Restart
// Manager names it, End stops it, and the replace then works.
func TestHeldProgram(t *testing.T) {
	self, _ := testhelper.Command()
	dir := t.TempDir()
	held := filepath.Join(dir, "nextserver.exe")
	copyFile(t, self, held)
	cmd := exec.Command(held, "--", "sleep", "60")
	cmd.Env = append(os.Environ(), testhelper.EnvMode+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := uint32(cmd.Process.Pid)

	// A copy elsewhere with the same name is not a match.
	other := filepath.Join(t.TempDir(), "nextserver.exe")
	copyFile(t, self, other)
	ps, err := List(other)
	if err != nil || len(ps) != 0 {
		t.Fatalf("other copy: %v %v", ps, err)
	}

	var found []Process
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if found, err = List(held); err != nil {
			t.Fatal(err)
		}
		if len(found) > 0 {
			break
		}
	}
	if len(found) != 1 || found[0].PID != pid || !strings.Contains(found[0].CommandLine, "sleep 60") {
		t.Fatalf("List: %+v", found)
	}

	staged := held + ".new"
	copyFile(t, self, staged)
	err = os.Rename(staged, held)
	if err == nil || !IsInUse(err) {
		t.Fatalf("replacing a running program: %v", err)
	}
	t.Logf("replace while running: %v", err)

	hs, err := Holders(held)
	if err != nil {
		t.Fatalf("Holders: %v", err)
	}
	if !slices.ContainsFunc(hs, func(h Holder) bool { return h.PID == pid }) {
		t.Errorf("Restart Manager did not name process %d: %+v", pid, hs)
	}
	t.Logf("holders: %v", hs)

	if still := WaitExit(found, 300*time.Millisecond); len(still) != 1 {
		t.Errorf("WaitExit on a running process: %v", still)
	}
	if err := End(found[0], 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if still := WaitExit(found, time.Second); len(still) != 0 {
		t.Errorf("still running after End: %v", still)
	}
	if err := End(found[0], time.Second); err != nil {
		t.Errorf("End of an exited process: %v", err)
	}
	if err := os.Rename(staged, held); err != nil {
		t.Fatalf("replace after End: %v", err)
	}
	if ps, _ := List(held); len(ps) != 0 {
		t.Errorf("List after End: %v", ps)
	}
}

// TestListSkipsSelf: the test binary is never listed as its own straggler.
func TestListSkipsSelf(t *testing.T) {
	self, _ := os.Executable()
	ps, err := List(self)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.PID == uint32(os.Getpid()) {
			t.Errorf("listed itself: %+v", p)
		}
	}
}
