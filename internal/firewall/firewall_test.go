package firewall

import (
	"context"
	"strings"
	"testing"

	"nextserver/internal/proc"
	"nextserver/internal/proc/proctest"
)

func TestEnsureAndRemove(t *testing.T) {
	r := &proctest.Runner{Handle: func(spec proc.Spec) proctest.Result {
		if spec.Args[2] == "delete" {
			return proctest.Result{Stdout: "\r\nNo rules match the specified criteria.\r\n\r\n", Code: 1}
		}
		return proctest.Result{Stdout: "Ok.\r\n"}
	}}
	f := &Firewall{Runner: r, Program: `C:\NextServer\nextserver.exe`, Netsh: `C:\Windows\System32\netsh.exe`}
	if err := f.Ensure(context.Background(), Rule{Name: RuleHTTPS, Port: 443, LocalIP: "10.0.0.5"}); err != nil {
		t.Fatal(err)
	}
	calls := r.Calls()
	if len(calls) != 2 {
		t.Fatalf("calls = %q", calls)
	}
	if calls[0] != "netsh advfirewall firewall delete rule name=NextServer HTTPS" {
		t.Errorf("delete = %q", calls[0])
	}
	for _, want := range []string{"add rule", "name=NextServer HTTPS", "dir=in", "action=allow", "protocol=TCP", "localport=443",
		`program=C:\NextServer\nextserver.exe`, "localip=10.0.0.5"} {
		if !strings.Contains(calls[1], want) {
			t.Errorf("add %q lacks %q", calls[1], want)
		}
	}
	r.Reset()
	if err := f.RemoveAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.Calls(); len(got) != 2 || !strings.Contains(got[1], "name=NextServer HTTP") {
		t.Errorf("remove all = %q", got)
	}
}

func TestEnsureNeedsAdmin(t *testing.T) {
	r := &proctest.Runner{Handle: func(spec proc.Spec) proctest.Result {
		return proctest.Result{Stdout: "The requested operation requires elevation (Run as administrator).\r\n", Code: 1}
	}}
	f := &Firewall{Runner: r, Program: `C:\x\nextserver.exe`}
	err := f.Ensure(context.Background(), Rule{Name: RuleHTTP, Port: 80})
	if err == nil || !NeedsAdmin(err) {
		t.Fatalf("err = %v, want one that needs admin", err)
	}
}
