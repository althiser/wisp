//go:build windows

package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"nextserver/internal/exeproc"
	"nextserver/internal/paths"
)

func copyExe(t *testing.T, src, dst string) {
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

// TestReplaceProgramReal runs the replace with the real steps (no
// administrator rights needed): a copy of this test binary runs from the
// install folder as "worker --postgres" and does not exit, as a lingering
// worker did on the affected PC. The plain rename fails with "Access is
// denied"; replaceProgram finds the process by its full path, waits, ends
// it, names it, and the new file ends up in place with no .new left.
func TestReplaceProgramReal(t *testing.T) {
	old := ops
	ops = realOps{}
	t.Cleanup(func() { ops = old })
	ow, or := stragglerWait, renameRetries
	stragglerWait, renameRetries = time.Second, []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}
	t.Cleanup(func() { stragglerWait, renameRetries = ow, or })

	self, _ := os.Executable()
	root := t.TempDir()
	l, err := paths.New(root)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "nextserver.exe")
	copyExe(t, self, target)
	held := exec.Command(target, "worker", "--postgres")
	held.Env = append(os.Environ(), "NEXTSERVER_TEST_HOLD=1")
	if err := held.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { held.Process.Kill(); held.Wait() })
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if ps, _ := exeproc.List(target); len(ps) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the held copy never showed up")
		}
	}
	// The new program: a different file.
	src := filepath.Join(t.TempDir(), "new.exe")
	if err := os.WriteFile(src, []byte("MZ new build"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if err := replaceProgram(src, target, l, "nextserver install: ", &out, &errb); err != nil {
		t.Fatalf("%v\n%s\n%s", err, out.String(), errb.String())
	}
	t.Logf("output:\n%s%s", out.String(), errb.String())
	if b, _ := os.ReadFile(target); string(b) != "MZ new build" {
		t.Error("the new program is not in place")
	}
	if _, err := os.Stat(target + ".new"); !os.IsNotExist(err) {
		t.Errorf(".new left behind: %v", err)
	}
	want := "Ended process " + strconv.Itoa(held.Process.Pid) + ": the PostgreSQL worker, service NextServer-postgres"
	if !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q", want)
	}
}
