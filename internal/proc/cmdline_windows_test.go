package proc

import (
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCmdLine(t *testing.T) {
	sysroot, err := WindowsDir()
	if err != nil {
		t.Fatal(err)
	}
	cmdExe := filepath.Join(sysroot, "System32", "cmd.exe")
	line := `echo "a b"&& echo c:d`
	got := CmdLine(cmdExe, []string{"/d", "/s", "/c", line})
	if got != `"`+cmdExe+`" /d /s /c "`+line+`"` && got != cmdExe+` /d /s /c "`+line+`"` {
		t.Fatalf("CmdLine = %s", got)
	}
	if CmdLine(`C:\node\node.exe`, []string{"a"}) != "" || CmdLine(cmdExe, []string{"/c", "x"}) != "" {
		t.Error("only cmd.exe /d /s /c <line> gets its own command line")
	}
	// cmd.exe runs the line as typed: the quotes reach echo unchanged.
	c := exec.Command(cmdExe)
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: got}
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Fields(strings.ReplaceAll(string(out), "\r", "")); strings.Join(lines, " ") != `"a b" c:d` {
		t.Errorf("output %q", out)
	}
	// The usual escaping does not: cmd.exe sees \"a b\".
	c = exec.Command(cmdExe, "/d", "/s", "/c", line)
	out, _ = c.Output()
	if !strings.Contains(string(out), `\"`) {
		t.Logf("usual escaping printed %q", out)
	}
}
