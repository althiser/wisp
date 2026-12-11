// Package firewall adds and removes NextServer's inbound Windows Firewall
// rules with netsh (SPEC section 17): "NextServer HTTPS" for the HTTPS port
// and "NextServer HTTP" for the sites port, each scoped to nextserver.exe.
// Commands run through a proc.Runner, so tests can fake them.
package firewall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"nextserver/internal/proc"
)

// Rule names.
const (
	RuleHTTPS = "NextServer HTTPS"
	RuleHTTP  = "NextServer HTTP"
)

// Rules lists every rule NextServer may add.
var Rules = []string{RuleHTTPS, RuleHTTP}

// commandTimeout bounds one netsh command.
const commandTimeout = 30 * time.Second

// Rule is one inbound TCP allow rule.
type Rule struct {
	Name string
	Port int
	// LocalIP limits the rule to one local address ("" any).
	LocalIP string
}

// Firewall runs netsh.
type Firewall struct {
	// Runner runs netsh; nil means proc.NewDirect(nil).
	Runner proc.Runner
	// Program is the executable the rules are scoped to (nextserver.exe).
	Program string
	// Netsh overrides the netsh path (tests); default
	// %SystemRoot%\System32\netsh.exe.
	Netsh string
}

// Error is a netsh command that failed, with its output.
type Error struct {
	Args   []string
	Code   int
	Output string
}

func (e *Error) Error() string {
	out := strings.TrimSpace(e.Output)
	if out == "" {
		out = "no output"
	}
	return fmt.Sprintf("netsh %s exited with code %d: %s", strings.Join(e.Args, " "), e.Code, out)
}

// NeedsAdmin reports whether err looks like netsh refused for lack of
// administrator rights.
func NeedsAdmin(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	o := strings.ToLower(e.Output)
	return strings.Contains(o, "elevation") || strings.Contains(o, "administrator") || strings.Contains(o, "access is denied")
}

func systemRoot() string {
	for _, k := range []string{"SystemRoot", "windir"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return `C:\Windows`
}

func (f *Firewall) run(ctx context.Context, args ...string) (string, error) {
	r := f.Runner
	if r == nil {
		r = proc.NewDirect(nil)
	}
	exe := f.Netsh
	root := systemRoot()
	if exe == "" {
		exe = filepath.Join(root, "System32", "netsh.exe")
	}
	env := proc.NewEnv()
	env.Set("SystemRoot", root)
	env.Set("windir", root)
	env.Set("PATH", filepath.Join(root, "System32")+";"+root)
	cctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	var out bytes.Buffer
	w := &lockedBuffer{b: &out}
	st, err := proc.Run(cctx, r, proc.Spec{Path: exe, Args: args, Dir: root, Env: env.Slice(), Stdout: w, Stderr: w})
	if err != nil {
		return w.String(), err
	}
	if st.Code != 0 {
		return w.String(), &Error{Args: args, Code: st.Code, Output: w.String()}
	}
	return w.String(), nil
}

// Ensure replaces the rule: any rule of that name is deleted, then the rule
// is added, inbound TCP on its port, allowed for Program only.
func (f *Firewall) Ensure(ctx context.Context, r Rule) error {
	if r.Name == "" || r.Port <= 0 || r.Port > 65535 {
		return fmt.Errorf("firewall: bad rule %+v", r)
	}
	if f.Program == "" {
		return errors.New("firewall: no program to scope the rule to")
	}
	if err := f.Remove(ctx, r.Name); err != nil {
		return err
	}
	args := []string{"advfirewall", "firewall", "add", "rule", "name=" + r.Name, "dir=in", "action=allow", "protocol=TCP",
		"localport=" + strconv.Itoa(r.Port), "program=" + f.Program, "enable=yes", "profile=any"}
	if r.LocalIP != "" {
		args = append(args, "localip="+r.LocalIP)
	}
	args = append(args, "description=Added by NextServer for its sites. Removed when HTTPS on this server is turned off or NextServer is uninstalled.")
	_, err := f.run(ctx, args...)
	return err
}

// Remove deletes every rule named name. No such rule is not an error.
func (f *Firewall) Remove(ctx context.Context, name string) error {
	out, err := f.run(ctx, "advfirewall", "firewall", "delete", "rule", "name="+name)
	var e *Error
	if errors.As(err, &e) && noRule(out) {
		return nil
	}
	return err
}

// RemoveAll deletes every NextServer rule (uninstall), returning the
// errors of those that could not be deleted.
func (f *Firewall) RemoveAll(ctx context.Context) error {
	var errs []error
	for _, n := range Rules {
		if err := f.Remove(ctx, n); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// noRule recognises netsh's "No rules match the specified criteria." in
// English; in other languages netsh's exit code 1 with no other text in
// the output is taken the same way.
func noRule(out string) bool {
	o := strings.ToLower(strings.TrimSpace(out))
	return strings.Contains(o, "no rules match") || (o != "" && !strings.Contains(o, "elevation") && !strings.Contains(o, "access") && len(strings.Split(o, "\n")) <= 2)
}

type lockedBuffer struct {
	mu sync.Mutex
	b  *bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
