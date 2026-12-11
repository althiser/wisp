//go:build windows

package shim

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
)

const systemNode = `C:\Program Files\nodejs\node.exe`

func TestInstallAndNodeOptions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "with space", "shim")
	p, err := Install(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if !bytes.Equal(got, Script()) || len(got) == 0 {
		t.Fatal("installed script differs from embedded copy")
	}
	os.WriteFile(p, []byte("tampered"), 0o644)
	if _, err := Install(dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); !bytes.Equal(got, Script()) {
		t.Fatal("stale copy was not replaced")
	}
	opt := NodeOptionsRequire(p)
	if strings.Contains(opt, `\`) || !strings.HasPrefix(opt, `--require "`) || !strings.HasSuffix(opt, `nextserver-shim.cjs"`) {
		t.Fatalf("NODE_OPTIONS fragment %q", opt)
	}
	env := proc.NewEnv()
	env.Set("NODE_OPTIONS", "--max-old-space-size=256")
	pp, err := Listen("blog", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer pp.Close()
	pp.Apply(env, p)
	if v, _ := env.Get("NODE_OPTIONS"); v != "--max-old-space-size=256 "+opt {
		t.Fatalf("NODE_OPTIONS %q", v)
	}
	if v, _ := env.Get(EnvPipe); v != pp.Name() || !strings.HasPrefix(v, `\\.\pipe\nextserver-blog-`) {
		t.Fatalf("pipe var %q", v)
	}
}

// dial connects to the pipe as a client from this process.
func dial(t *testing.T, name string) *os.File {
	t.Helper()
	n, _ := windows.UTF16PtrFromString(name)
	h, err := windows.CreateFile(n, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatalf("dial %s: %v", name, err)
	}
	return os.NewFile(uintptr(h), name)
}

func TestPipeProtocolWithGoClient(t *testing.T) {
	p, err := Listen("t", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err := p.Shutdown(context.Background()); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("want ErrNotConnected, got %v", err)
	}
	f := dial(t, p.Name())
	defer f.Close()
	pid := os.Getpid()
	f.WriteString("hello " + strconv.Itoa(pid) + "\n")
	p.SetRootPID(pid) // after the client connected: must still be accepted
	select {
	case <-p.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("root never became ready")
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		line, err := bufio.NewReader(f).ReadString('\n')
		if err != nil || line != "shutdown\n" {
			t.Errorf("client read %q %v", line, err)
			return
		}
		f.WriteString("ack SIGTERM\n")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := p.Shutdown(ctx)
	wg.Wait()
	if err != nil || !res.Delivered || !res.Acknowledged || res.Mode != "SIGTERM" {
		t.Fatalf("%+v %v", res, err)
	}
	if p.Connections() != 1 {
		t.Fatalf("connections %d", p.Connections())
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPipeRejectsNonRootAndLiars(t *testing.T) {
	p, err := Listen("t", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.SetRootPID(4) // not us
	f := dial(t, p.Name())
	defer f.Close()
	f.WriteString("hello " + strconv.Itoa(os.Getpid()) + "\n")
	// The server drops us: reads end.
	done := make(chan error, 1)
	go func() { _, err := f.Read(make([]byte, 16)); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("non-root client was not dropped")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("non-root client was not dropped")
	}
	if _, err := p.Shutdown(context.Background()); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("want ErrNotConnected, got %v", err)
	}

	// A client whose hello claims another PID is dropped too.
	p2, _ := Listen("t", Options{})
	defer p2.Close()
	p2.SetRootPID(os.Getpid())
	g := dial(t, p2.Name())
	defer g.Close()
	g.WriteString("hello 4\n")
	go func() { _, err := g.Read(make([]byte, 16)); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("lying client was not dropped")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("lying client was not dropped")
	}
	select {
	case <-p2.Ready():
		t.Fatal("lying client became root")
	default:
	}
}

func TestPipeDACLAndExtraSID(t *testing.T) {
	users, _ := windows.StringToSid("S-1-5-32-545")
	p, err := Listen("t", Options{ExtraSIDs: []*windows.SID{users}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	f := dial(t, p.Name()) // we are the running account: allowed
	f.Close()
	if _, err := Listen("t", Options{ExtraSIDs: []*windows.SID{nil}}); err == nil {
		t.Fatal("nil SID accepted")
	}
	sa, _ := pipeSecurity(nil)
	if s := sa.SecurityDescriptor.String(); !strings.Contains(s, "D:P") || strings.Contains(s, "WD") || strings.Contains(s, ";BU)") {
		t.Fatalf("pipe SDDL not restrictive: %s", s)
	}
}

func TestCloseWhileIdleDoesNotHang(t *testing.T) {
	for i := 0; i < 50; i++ {
		p, err := Listen("t", Options{})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { p.Close(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Close hung")
		}
	}
}

// ---- with real Node ----

func nodeOrSkip(t *testing.T) string {
	if _, err := os.Stat(systemNode); err != nil {
		t.Skip("system Node not installed at " + systemNode)
	}
	return systemNode
}

func runNodeApp(t *testing.T, app string) (proc.ExitStatus, Result, string, *Pipe) {
	t.Helper()
	node := nodeOrSkip(t)
	root := t.TempDir()
	l, _ := paths.New(root)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	if err := l.EnsureSite("app"); err != nil {
		t.Fatal(err)
	}
	shimPath, err := Install(l.ShimDir())
	if err != nil {
		t.Fatal(err)
	}
	appFile := filepath.Join(root, "app.js")
	os.WriteFile(appFile, []byte(app), 0o644)
	env, _, err := proc.BuildEnv(proc.SiteBaseEnv(l, "app", filepath.Dir(node), ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := Listen("app", Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pipe.Close() })
	pipe.Apply(env, shimPath)
	var out bytes.Buffer
	var mu sync.Mutex
	w := writerFunc(func(b []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return out.Write(b) })
	p, err := proc.NewDirect(nil).Start(context.Background(), proc.Spec{
		Site: "app", Path: node, Args: []string{appFile}, Dir: root, Env: env.Slice(), Stdout: w, Stderr: w,
	})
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
	// Let the app (and its grandchild, if any) finish starting.
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return strings.Contains(out.String(), "ready") })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := pipe.Shutdown(ctx)
	if err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	st, err := p.Wait(ctx)
	if err != nil {
		t.Fatalf("app did not exit after shutdown: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return st, res, out.String(), pipe
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNodeGracefulSIGTERM(t *testing.T) {
	st, res, out, pipe := runNodeApp(t, `
const { spawn } = require('child_process');
// A grandchild node inherits NODE_OPTIONS (shim loads) but not the pipe name.
const child = spawn(process.execPath, ['-e', 'setTimeout(()=>{}, 60000)'], { stdio: 'inherit' });
process.on('SIGTERM', (sig) => {
  console.log('graceful ' + sig + ' pipe-var=' + (process.env.NEXTSERVER_SHUTDOWN_PIPE === undefined ? 'stripped' : 'present'));
  child.kill();
  setTimeout(() => process.exit(0), 50);
});
setInterval(() => {}, 1000);
setTimeout(() => console.log('ready'), 300);
`)
	if !res.Delivered || !res.Acknowledged || res.Mode != "SIGTERM" {
		t.Fatalf("result %+v; output %s", res, out)
	}
	if st.Code != 0 || st.Terminated || !proc.CleanStopExitCode(st.Code) {
		t.Fatalf("status %+v; output %s", st, out)
	}
	if !strings.Contains(out, "graceful SIGTERM pipe-var=stripped") {
		t.Fatalf("handler did not run as expected: %s", out)
	}
	if n := pipe.Connections(); n != 1 {
		t.Fatalf("%d pipe clients, want only the root", n)
	}
}

func TestNodeNoHandlerExits143(t *testing.T) {
	st, res, out, _ := runNodeApp(t, `
setInterval(() => {}, 1000);
console.log('ready');
`)
	if !res.Delivered {
		t.Fatalf("result %+v; output %s", res, out)
	}
	if res.Acknowledged && res.Mode != "exit" {
		t.Fatalf("mode %q", res.Mode)
	}
	if st.Code != 143 || st.Terminated {
		t.Fatalf("status %+v; output %s", st, out)
	}
}
