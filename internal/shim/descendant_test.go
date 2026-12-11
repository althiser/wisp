//go:build windows

package shim

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
)

func TestIsDescendant(t *testing.T) {
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "ping -n 4 127.0.0.1 >nul")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	self, child := uint32(os.Getpid()), uint32(cmd.Process.Pid)
	if !isDescendant(child, self) {
		t.Fatal("child is not a descendant")
	}
	if isDescendant(self, child) || isDescendant(self, self) || isDescendant(child, 4) {
		t.Fatal("wrong descendant answers")
	}
}

// TestNodeWrapperGracefulStop: a package-manager wrapper (here a script at
// .../npm/bin/npm-cli.js, as npm's own is named) starts the app in a child
// Node process. The shim stays inert in the wrapper; the app connects as a
// descendant and gets the graceful SIGTERM; the wrapper then exits with the
// app's code.
func TestNodeWrapperGracefulStop(t *testing.T) {
	node := nodeOrSkip(t)
	root := t.TempDir()
	l, _ := paths.New(root)
	l.EnsureBase()
	l.EnsureSite("app")
	shimPath, err := Install(l.ShimDir())
	if err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(root, "app.js")
	os.WriteFile(app, []byte(`
process.on('SIGTERM', () => { console.log('app graceful'); setTimeout(() => process.exit(0), 50); });
setInterval(() => {}, 1000);
setTimeout(() => console.log('ready'), 300);
`), 0o644)
	wrapper := filepath.Join(root, "node_modules", "npm", "bin", "npm-cli.js")
	os.MkdirAll(filepath.Dir(wrapper), 0o755)
	os.WriteFile(wrapper, []byte(`
const { spawn } = require('child_process');
const c = spawn(process.execPath, [process.argv[2]], { stdio: 'inherit' });
process.on('SIGTERM', () => console.log('wrapper got SIGTERM'));
c.on('exit', (code) => process.exit(code === null ? 1 : code));
`), 0o644)
	env, _, err := proc.BuildEnv(proc.SiteBaseEnv(l, "app", filepath.Dir(node), ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := Listen("app", Options{AllowDescendants: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	pipe.Apply(env, shimPath)
	var out bytes.Buffer
	var mu sync.Mutex
	w := writerFunc(func(b []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return out.Write(b) })
	p, err := proc.NewDirect(nil).Start(context.Background(), proc.Spec{Site: "app", Path: node, Args: []string{wrapper, app}, Dir: root,
		Env: env.Slice(), Stdout: w, Stderr: w})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Terminate()
	pipe.SetRootPID(p.PID())
	select {
	case <-pipe.Ready():
	case <-time.After(20 * time.Second):
		mu.Lock()
		t.Fatalf("app never connected; output: %s", out.String())
	}
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return strings.Contains(out.String(), "ready") })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := pipe.Shutdown(ctx)
	if err != nil || !res.Acknowledged || res.Mode != "SIGTERM" {
		t.Fatalf("shutdown %+v %v", res, err)
	}
	st, err := p.Wait(ctx)
	mu.Lock()
	defer mu.Unlock()
	if err != nil || st.Code != 0 || st.Terminated {
		t.Fatalf("status %+v %v; output %s", st, err, out.String())
	}
	if !strings.Contains(out.String(), "app graceful") || strings.Contains(out.String(), "wrapper got SIGTERM") {
		t.Fatalf("output: %s", out.String())
	}
}
