//go:build windows

package proc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/paths"
	"nextserver/internal/testhelper"
	"nextserver/internal/winjob"
)

func TestMain(m *testing.M) { testhelper.Main(m.Run, nil) }

// testEnv builds a from-scratch environment rooted in a temp dir, plus the
// helper switch.
func testEnv(t *testing.T, vars map[string]string) *Env {
	t.Helper()
	root := t.TempDir()
	l, _ := paths.New(root)
	if err := l.EnsureSite("t"); err != nil {
		t.Fatal(err)
	}
	e, _, err := BuildEnv(SiteBaseEnv(l, "t", filepath.Join(root, "node"), ""), vars)
	if err != nil {
		t.Fatal(err)
	}
	e.Set(testhelper.EnvMode, "1") // NEXTSERVER_* is reserved for site vars, so set it directly
	return e
}

func helperSpec(t *testing.T, env *Env, stdout, stderr io.Writer, args ...string) Spec {
	path, argv := testhelper.Command(args...)
	return Spec{Site: "t", Path: path, Args: argv, Dir: t.TempDir(), Env: env.Slice(), Stdout: stdout, Stderr: stderr}
}

// lockedBuf is a concurrency-safe buffer.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func TestBuildEnvFromScratch(t *testing.T) {
	root := t.TempDir()
	l, _ := paths.New(root)
	e, ignored, err := BuildEnv(SiteBaseEnv(l, "blog", `C:\ns\tools\node\v26`, `C:\ns\tools\pnpm\12`),
		map[string]string{"API_URL": "https://x", "Path": "evil", "NEXTSERVER_SHUTDOWN_PIPE": "x", "nextserver_storage": `C:\elsewhere`, "NODE_OPTIONS": "--max-old-space-size=512"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, kv := range e.Slice() {
		k, v, _ := strings.Cut(kv, "=")
		got[strings.ToUpper(k)] = v
	}
	sysroot, _ := WindowsDir()
	checks := map[string]string{
		"SYSTEMROOT":              sysroot,
		"USERPROFILE":             l.SiteHome("blog"),
		"TEMP":                    l.SiteTemp("blog"),
		"TMP":                     l.SiteTemp("blog"),
		"LOCALAPPDATA":            l.SiteLocalAppData("blog"),
		"PNPM_CONFIG_STORE_DIR":   l.SiteStore("blog"),
		"NEXTSERVER_STORAGE":      l.SiteStorage("blog"),
		"NEXT_TELEMETRY_DISABLED": "1",
		"API_URL":                 "https://x",
		"NODE_OPTIONS":            "--max-old-space-size=512",
	}
	for k, want := range checks {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	if !strings.HasPrefix(got["PATH"], `C:\ns\tools\node\v26;C:\ns\tools\pnpm\12;`) {
		t.Errorf("PATH = %q", got["PATH"])
	}
	if strings.Join(ignored, ",") != "NEXTSERVER_SHUTDOWN_PIPE,Path,nextserver_storage" {
		t.Errorf("ignored = %v", ignored)
	}
	// Nothing from our own environment leaks in.
	for k := range got {
		if k == "USERNAME" || k == "COMPUTERNAME" || k == "PROCESSOR_ARCHITECTURE" || k == "GOROOT" {
			t.Errorf("inherited variable %s", k)
		}
	}
	e.AppendSpaced("NODE_OPTIONS", `--require "C:/x/shim.cjs"`)
	if v, _ := e.Get("node_options"); v != `--max-old-space-size=512 --require "C:/x/shim.cjs"` {
		t.Errorf("AppendSpaced: %q", v)
	}
	if _, _, err := BuildEnv(BaseEnv{}, nil); err == nil {
		t.Error("empty base accepted")
	}
}

func TestChildSeesOnlyConstructedEnv(t *testing.T) {
	env := testEnv(t, map[string]string{"SITE_VAR": "hello"})
	var out lockedBuf
	st, err := Run(context.Background(), NewDirect(nil), helperSpec(t, env, &out, nil, "env"))
	if err != nil || st.Code != 0 {
		t.Fatalf("%+v %v", st, err)
	}
	want := map[string]bool{}
	for _, kv := range env.Slice() {
		want[strings.ToUpper(kv)] = true
	}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "=") { // per-drive cwd entries Windows adds
			continue
		}
		if !want[strings.ToUpper(line)] {
			t.Errorf("child has unexpected variable %q", line)
		}
	}
	if !strings.Contains(out.String(), "SITE_VAR=hello") {
		t.Error("site variable missing in child")
	}
}

func TestCaptureAndExitCode(t *testing.T) {
	var out, errb lockedBuf
	st, err := Run(context.Background(), NewDirect(nil), helperSpec(t, testEnv(t, nil), &out, &errb, "echo", "7"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Code != 7 || st.Terminated {
		t.Fatalf("status %+v", st)
	}
	if strings.TrimSpace(out.String()) != "out-line" || strings.TrimSpace(errb.String()) != "err-line" {
		t.Fatalf("stdout %q stderr %q", out.String(), errb.String())
	}
	// nil writers discard.
	if st, err := Run(context.Background(), NewDirect(nil), helperSpec(t, testEnv(t, nil), nil, nil, "echo", "0")); err != nil || st.Code != 0 {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestSpecValidation(t *testing.T) {
	d := NewDirect(nil)
	ctx := context.Background()
	if _, err := d.Start(ctx, Spec{Path: "node.exe", Env: []string{"SystemRoot=C:\\Windows"}}); err == nil {
		t.Error("relative path accepted")
	}
	if _, err := d.Start(ctx, Spec{Path: `C:\Windows\System32\cmd.exe`}); err == nil {
		t.Error("empty env accepted")
	}
	if _, err := d.Start(ctx, Spec{Path: `C:\Windows\System32\cmd.exe`, Env: []string{"A=B"}}); err == nil {
		t.Error("env without SystemRoot accepted")
	}
	if _, err := d.Start(ctx, Spec{Path: `C:\does\not\exist.exe`, Env: []string{`SystemRoot=C:\Windows`}}); err == nil {
		t.Error("missing exe accepted")
	}
}

// startTreeErr starts a tree helper and returns the process plus handles to
// every node it reported itself (independently of the job), after checking
// that each one is in the process's job. Safe to call from any goroutine.
func startTreeErr(r Runner, spec Spec, depth, fanout int) (Process, []windows.Handle, error) {
	pr, pw := io.Pipe()
	spec.Stdout = pw
	spec.Args = append(spec.Args, "tree", strconv.Itoa(depth), strconv.Itoa(fanout), "60")
	p, err := r.Start(context.Background(), spec)
	if err != nil {
		return nil, nil, err
	}
	go func() { <-p.Done(); pw.Close() }() // output is complete once Done closes
	want := 0
	for i, n := 0, 1; i <= depth; i, n = i+1, n*fanout {
		want += n
	}
	sc := bufio.NewScanner(pr)
	var handles []windows.Handle
	fail := func(err error) (Process, []windows.Handle, error) {
		go io.Copy(io.Discard, pr)
		p.Terminate()
		for _, h := range handles {
			windows.CloseHandle(h)
		}
		return nil, nil, err
	}
	job := p.(*directProcess).job
	for len(handles) < want && sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 || f[0] != "up" {
			continue
		}
		pid, _ := strconv.Atoi(f[1])
		h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
		if err != nil {
			return fail(fmt.Errorf("open pid %d: %v", pid, err))
		}
		handles = append(handles, h)
		in, err := job.Contains(h)
		if err != nil || !in {
			return fail(fmt.Errorf("pid %d is not in the job (%v): leaked", pid, err))
		}
	}
	go io.Copy(io.Discard, pr) // keep draining so the tree never blocks on output
	if len(handles) != want {
		return fail(fmt.Errorf("got %d nodes up, want %d", len(handles), want))
	}
	return p, handles, nil
}

func startTree(t *testing.T, r Runner, env *Env, depth, fanout int) (Process, []windows.Handle) {
	t.Helper()
	path, argv := testhelper.Command()
	p, hs, err := startTreeErr(r, Spec{Site: "t", Path: path, Args: argv, Dir: t.TempDir(), Env: env.Slice()}, depth, fanout)
	if err != nil {
		t.Fatal(err)
	}
	return p, hs
}

func assertAllDead(t *testing.T, handles []windows.Handle) {
	t.Helper()
	for _, h := range handles {
		ev, err := windows.WaitForSingleObject(h, 5000)
		windows.CloseHandle(h)
		if err != nil || ev != windows.WAIT_OBJECT_0 {
			t.Fatalf("a process survived (wait=%d err=%v)", ev, err)
		}
	}
}

func TestGrandchildrenDieOnTerminate(t *testing.T) {
	p, handles := startTree(t, NewDirect(nil), testEnv(t, nil), 2, 3) // 13 processes, spawned immediately
	st, err := p.Stats()
	if err != nil || st.Processes < 13 || st.CommitBytes == 0 || st.WorkingSetBytes == 0 {
		t.Fatalf("stats %+v %v", st, err)
	}
	if err := p.Terminate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	es, err := p.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !es.Terminated || uint32(es.Code) != winjob.TerminatedExitCode {
		t.Fatalf("status %+v", es)
	}
	assertAllDead(t, handles)
	if err := p.Terminate(); err != nil {
		t.Fatalf("Terminate after exit: %v", err)
	}
	if fs, err := p.Stats(); err != nil || fs.Processes != 0 {
		t.Fatalf("final stats %+v %v", fs, err)
	}
}

func TestRootExitKillsOrphansAndReleasesPipes(t *testing.T) {
	var out lockedBuf
	p, err := NewDirect(nil).Start(context.Background(), helperSpec(t, testEnv(t, nil), &out, &out, "orphan", "3"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	es, err := p.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait hung on orphan-held pipes: %v", err)
	}
	if es.Code != 3 || es.Terminated {
		t.Fatalf("status %+v", es)
	}
	var child int
	fmt.Sscanf(strings.TrimSpace(out.String()), "child %d", &child)
	if child == 0 {
		t.Fatalf("no child reported: %q", out.String())
	}
	if h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(child)); err == nil {
		ev, _ := windows.WaitForSingleObject(h, 5000)
		windows.CloseHandle(h)
		if ev != windows.WAIT_OBJECT_0 {
			t.Fatal("orphan survived its root's exit")
		}
	}
}

func TestRunCancelKillsTree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	st, err := Run(ctx, NewDirect(nil), helperSpec(t, testEnv(t, nil), nil, nil, "sleep", "60"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline error, got %v", err)
	}
	if !st.Terminated || time.Since(start) > 10*time.Second {
		t.Fatalf("status %+v after %v", st, time.Since(start))
	}
}

func handleCount(t *testing.T) uint32 {
	var n uint32
	r, _, e := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount").Call(uintptr(windows.CurrentProcess()), uintptrOf(&n))
	if r == 0 {
		t.Fatal(e)
	}
	return n
}

func TestNoLeakAcross200Iterations(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	r := NewDirect(nil)
	env := testEnv(t, nil)
	path, argv := testhelper.Command()
	dir := t.TempDir()
	const parallel = 8

	batch := func(iterations int) []string {
		sem := make(chan struct{}, parallel)
		var wg sync.WaitGroup
		var mu sync.Mutex
		var failures []string
		for i := 0; i < iterations; i++ {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int) {
				defer wg.Done()
				defer func() { <-sem }()
				// 1 root + 3 children that spawn as their first action; every
				// node reports its own PID, which must be in the job.
				p, hs, err := startTreeErr(r, Spec{Site: "t", Path: path, Args: argv, Dir: dir, Env: env.Slice()}, 1, 3)
				if err != nil {
					mu.Lock()
					failures = append(failures, fmt.Sprintf("iteration %d: %v", i, err))
					mu.Unlock()
					return
				}
				p.Terminate()
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_, werr := p.Wait(ctx)
				cancel()
				alive := 0
				for _, h := range hs {
					if ev, _ := windows.WaitForSingleObject(h, 5000); ev != windows.WAIT_OBJECT_0 {
						alive++
					}
					windows.CloseHandle(h)
				}
				if werr != nil || alive > 0 {
					mu.Lock()
					failures = append(failures, fmt.Sprintf("iteration %d: wait=%v alive=%d", i, werr, alive))
					mu.Unlock()
				}
			}(i)
		}
		wg.Wait()
		return failures
	}
	settle := func() {
		time.Sleep(200 * time.Millisecond)
		runtime.GC()
	}

	// Warm-up at the same parallelism: the Go runtime keeps the OS threads
	// (and their handles) it creates for blocking syscalls, which is not a leak.
	if f := batch(40); len(f) > 0 {
		t.Fatalf("warm-up: %d failures, first: %s", len(f), f[0])
	}
	settle()
	baseHandles, baseGoroutines := handleCount(t), runtime.NumGoroutine()

	const iterations = 200
	if f := batch(iterations); len(f) > 0 {
		t.Fatalf("%d of %d iterations failed, first: %s", len(f), iterations, f[0])
	}
	settle()
	if g := runtime.NumGoroutine(); g > baseGoroutines+2 {
		t.Errorf("goroutines grew from %d to %d", baseGoroutines, g)
	}
	// A real leak would be at least one handle per iteration (job, process,
	// pipe); allow a little slack for runtime threads.
	if h := handleCount(t); h > baseHandles+40 {
		t.Errorf("handles grew from %d to %d over %d iterations", baseHandles, h, iterations)
	}
}

func TestMain_helperBinaryExists(t *testing.T) {
	p, _ := testhelper.Command()
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
}
