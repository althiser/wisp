//go:build windows

package worker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"nextserver/internal/proc"
	"nextserver/internal/testhelper"
	"nextserver/internal/winjob"
)

// modeEnv selects one of this package's own helper modes (on top of
// testhelper's): the test binary is also the worker and the site process.
const modeEnv = "NEXTSERVER_WORKER_TEST_MODE"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "worker" {
		os.Exit(workerMain(os.Args[2:]))
	}
	if mode := os.Getenv(modeEnv); mode != "" {
		os.Exit(ownHelper(mode))
	}
	testhelper.Main(m.Run, nil)
}

func workerMain(args []string) int {
	_, pipe, err := ParseWorkerArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	level := slog.LevelWarn
	if os.Getenv("NEXTSERVER_WORKER_TEST_DEBUG") != "" {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if err := Serve(context.Background(), pipe, log); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func helperArgs() []string {
	for i, a := range os.Args {
		if a == "--" {
			return os.Args[i+1:]
		}
	}
	return nil
}

func ownHelper(mode string) int {
	args := helperArgs()
	num := func(i, def int) int {
		if i < len(args) {
			if n, err := strconv.Atoi(args[i]); err == nil {
				return n
			}
		}
		return def
	}
	switch mode {
	case "interleave":
		for i := 0; i < 10; i++ {
			fmt.Fprintf(os.Stdout, "o %d\n", i)
			time.Sleep(30 * time.Millisecond)
			fmt.Fprintf(os.Stderr, "e %d\n", i)
			time.Sleep(30 * time.Millisecond)
		}
		for i := 0; i < num(0, 20000); i++ {
			fmt.Fprintf(os.Stdout, "O %d\n", i)
			fmt.Fprintf(os.Stderr, "E %d\n", i)
		}
		return 0
	case "flood":
		total := num(0, 50) << 20
		buf := make([]byte, 64<<10)
		for off := 0; off < total; off += len(buf) {
			for i := range buf {
				buf[i] = byte((off + i) % 251)
			}
			if _, err := os.Stdout.Write(buf); err != nil {
				return 3
			}
		}
		fmt.Fprintln(os.Stderr, "flood done")
		return 0
	case "fakemain":
		return fakeMain()
	}
	fmt.Fprintln(os.Stderr, "unknown mode", mode)
	return 2
}

// fakeMain is a main process in a child: it starts a tree through a Runner,
// prints the worker's and every node's PID, then waits to be killed.
func fakeMain() int {
	l, err := NewProcessLauncher("")
	if err != nil {
		fmt.Println("error", err)
		return 2
	}
	r, _ := NewRunner(Config{Launcher: l})
	path, argv := testhelper.Command()
	p, _, pids, err := startTreeErr(r, proc.Spec{Site: "fake", Path: path, Args: argv, Dir: os.TempDir(), Env: baseEnv()}, 1, 3)
	if err != nil {
		fmt.Println("error", err)
		return 2
	}
	_ = p
	fmt.Println("worker", workerPID(r, "fake"))
	for _, pid := range pids {
		fmt.Println("node", pid)
	}
	fmt.Println("ready")
	os.Stdout.Sync()
	time.Sleep(time.Minute)
	return 0
}

// ---- helpers ----

func baseEnv(extra ...string) []string {
	win, _ := proc.WindowsDir()
	env := []string{"SystemRoot=" + win, `PATH=` + win + `\System32`, "TEMP=" + os.TempDir(), "TMP=" + os.TempDir(),
		testhelper.EnvMode + "=1"}
	return append(env, extra...)
}

func newRunner(t *testing.T) *Runner {
	t.Helper()
	l, err := NewProcessLauncher("")
	if err != nil {
		t.Fatal(err)
	}
	var out lockedBuf
	l.Output = &out
	r, err := NewRunner(Config{Launcher: l, ConnectTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		r.Close()
		l.Close()
		if t.Failed() && out.String() != "" {
			t.Logf("worker output:\n%s", out.String())
		}
	})
	return r
}

func helperSpec(t *testing.T, site string, stdout, stderr io.Writer, args ...string) proc.Spec {
	path, argv := testhelper.Command(args...)
	return proc.Spec{Site: site, Path: path, Args: argv, Dir: t.TempDir(), Env: baseEnv(), Stdout: stdout, Stderr: stderr}
}

func ownSpec(t *testing.T, site, mode string, stdout, stderr io.Writer, args ...string) proc.Spec {
	s := helperSpec(t, site, stdout, stderr, args...)
	s.Env = baseEnv(modeEnv + "=" + mode)
	return s
}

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

func workerPID(r *Runner, site string) uint32 {
	r.mu.Lock()
	slot := r.sites[site]
	r.mu.Unlock()
	if slot == nil {
		return 0
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.w == nil {
		return 0
	}
	return slot.w.pid
}

func wait(t *testing.T, p proc.Process) proc.ExitStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := p.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// startTreeErr starts a testhelper tree and returns the process, handles to
// every node (each confirmed to be in the main side's job) and their PIDs.
func startTreeErr(r proc.Runner, spec proc.Spec, depth, fanout int) (proc.Process, []windows.Handle, []uint32, error) {
	pr, pw := io.Pipe()
	spec.Stdout = pw
	spec.Args = append(append([]string(nil), spec.Args...), "tree", strconv.Itoa(depth), strconv.Itoa(fanout), "60")
	p, err := r.Start(context.Background(), spec)
	if err != nil {
		return nil, nil, nil, err
	}
	go func() { <-p.Done(); pw.Close() }()
	want := 0
	for i, n := 0, 1; i <= depth; i, n = i+1, n*fanout {
		want += n
	}
	sc := bufio.NewScanner(pr)
	var handles []windows.Handle
	var pids []uint32
	fail := func(err error) (proc.Process, []windows.Handle, []uint32, error) {
		go io.Copy(io.Discard, pr)
		p.Terminate()
		for _, h := range handles {
			windows.CloseHandle(h)
		}
		return nil, nil, nil, err
	}
	job := p.(*process).job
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
		pids = append(pids, uint32(pid))
		if in, err := job.Contains(h); err != nil || !in {
			return fail(fmt.Errorf("pid %d is not in the main side's job (%v): leaked", pid, err))
		}
	}
	go io.Copy(io.Discard, pr)
	if len(handles) != want {
		return fail(fmt.Errorf("got %d nodes up, want %d", len(handles), want))
	}
	return p, handles, pids, nil
}

func startTree(t *testing.T, r proc.Runner, site string, depth, fanout int) (proc.Process, []windows.Handle) {
	t.Helper()
	path, argv := testhelper.Command()
	p, hs, _, err := startTreeErr(r, proc.Spec{Site: site, Path: path, Args: argv, Dir: t.TempDir(), Env: baseEnv()}, depth, fanout)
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

func assertAllAlive(t *testing.T, handles []windows.Handle) {
	t.Helper()
	for _, h := range handles {
		if ev, _ := windows.WaitForSingleObject(h, 0); ev != uint32(windows.WAIT_TIMEOUT) {
			t.Fatal("a process of the other tree died")
		}
	}
}

func openPID(t *testing.T, pid uint32) windows.Handle {
	t.Helper()
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		t.Fatalf("open pid %d: %v", pid, err)
	}
	return h
}

// ---- protocol ----

func TestProtocolRoundTrip(t *testing.T) {
	msgs := []message{
		helloMsg{Version: 1, PID: 1234},
		welcomeMsg{Version: 1},
		startMsg{ID: 9, Path: `C:\node\node.exe`, Dir: `C:\s`, Args: []string{"a b", ""}, Env: []string{"SystemRoot=C:\\Windows", "X=ü"}, Stdout: true},
		createdMsg{ID: 9, PID: 77},
		startedMsg{ID: 9},
		startFailedMsg{ID: 9, Err: "nope"},
		dataMsg{ID: 9, Stream: streamStderr, B: []byte("hello\x00")},
		exitedMsg{ID: 9, Code: 0xE0E00001},
		resumeMsg{ID: 9}, abortMsg{ID: 9}, killMsg{ID: 9},
		ackMsg{ID: 9, N: 65536},
		listMsg{Req: 3},
		listReplyMsg{Req: 3, Procs: []WorkerProcess{{PID: 1, Processes: 2, CPUNanos: 3, CommitBytes: 4, PeakCommitBytes: 5}}},
		shutdownMsg{},
	}
	var buf bytes.Buffer
	for _, m := range msgs {
		b, err := encodeFrame(m)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
	}
	for _, want := range msgs {
		got, err := readFrame(&buf)
		if err != nil {
			t.Fatalf("%T: %v", want, err)
		}
		if fmt.Sprintf("%#v", got) != fmt.Sprintf("%#v", want) {
			t.Errorf("round trip:\n got %#v\nwant %#v", got, want)
		}
	}
	if _, err := readFrame(&buf); err != io.EOF {
		t.Errorf("after last frame: %v", err)
	}

	bad := [][]byte{
		{0, 0, 0, 0},                              // empty frame
		{0xff, 0xff, 0xff, 0x7f, 1},               // oversized
		{2, 0, 0, 0, 200, 0},                      // unknown type
		{3, 0, 0, 0, byte(tHello), 1, 0},          // truncated hello
		{4, 0, 0, 0, byte(tStarted), 1, 0, 0},     // trailing bytes
		{5, 0, 0, 0, byte(tData), 1, 3, 1, 'x'},   // bad stream
		{5, 0, 0, 0, byte(tStart), 1, 0x7f, 0, 0}, // string longer than frame
	}
	for i, b := range bad {
		if _, err := readFrame(bytes.NewReader(b)); err == nil {
			t.Errorf("bad frame %d accepted", i)
		}
	}
	if _, err := encodeFrame(dataMsg{ID: 1, Stream: 1, B: make([]byte, maxFrame)}); err == nil {
		t.Error("oversized frame encoded")
	}
	if site, pipe, err := ParseWorkerArgs(WorkerArgs("blog", `\\.\pipe\x`)[1:]); err != nil || site != "blog" || pipe != `\\.\pipe\x` {
		t.Errorf("ParseWorkerArgs: %q %q %v", site, pipe, err)
	}
	if _, _, err := ParseWorkerArgs([]string{"--site", "x", "--pipe", `C:\x`}); err == nil {
		t.Error("non-pipe name accepted")
	}
}

// ---- pipe security ----

func TestPipeSecurity(t *testing.T) {
	me, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	name := `\\.\pipe\nextserver-worker-test-` + strconv.Itoa(os.Getpid())
	srv, err := listenPipe(name, me)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetSecurityInfo(srv.h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	got := sd.String()
	for _, want := range []string{"D:P", ";;;SY)", ";;;BA)"} {
		if !strings.Contains(got, want) {
			t.Errorf("DACL %s lacks %s", got, want)
		}
	}
	meStr := me.String()
	// Windows SDDL abbreviates the built-in Administrator SID (...-500) as "LA".
	if !strings.Contains(got, ";;;"+meStr+")") && !(strings.HasSuffix(meStr, "-500") && strings.Contains(got, ";;;LA)")) {
		t.Errorf("DACL %s lacks ;;;%s)", got, meStr)
	}
	if strings.Count(got, "(A;") != 3 {
		t.Errorf("DACL %s has extra entries", got)
	}
	// A second server instance (pipe squatting) is refused.
	if c, err := listenPipe(name, me); err == nil {
		c.Close()
		t.Error("second instance of the pipe created")
	}
	srv.Close()

	// Without the extra SID, a non-elevated caller cannot connect.
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Log("elevated: skipping the access-denied check")
		return
	}
	srv, err = listenPipe(name, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := dialPipe(ctx, name)
	if err == nil {
		c.Close()
		t.Fatal("unadmitted user connected")
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("want access denied, got %v", err)
	}
}

// ---- behaviour ----

func TestCaptureExitCodeAndKill(t *testing.T) {
	r := newRunner(t)
	var out, errb lockedBuf
	p, err := r.Start(context.Background(), helperSpec(t, "a", &out, &errb, "echo", "7"))
	if err != nil {
		t.Fatal(err)
	}
	if p.PID() == 0 || uint32(p.PID()) == workerPID(r, "a") {
		t.Fatalf("pid %d (worker %d)", p.PID(), workerPID(r, "a"))
	}
	st := wait(t, p)
	if st.Code != 7 || st.Terminated || st.StartedAt.IsZero() || st.ExitedAt.Before(st.StartedAt) {
		t.Fatalf("status %+v", st)
	}
	if strings.TrimSpace(out.String()) != "out-line" || strings.TrimSpace(errb.String()) != "err-line" {
		t.Fatalf("stdout %q stderr %q", out.String(), errb.String())
	}
	// nil writers discard.
	if st, err := proc.Run(context.Background(), r, helperSpec(t, "a", nil, nil, "echo", "0")); err != nil || st.Code != 0 {
		t.Fatalf("%+v %v", st, err)
	}
	// Kill.
	p, err = r.Start(context.Background(), helperSpec(t, "a", nil, nil, "sleep", "60"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Terminate(); err != nil {
		t.Fatal(err)
	}
	st = wait(t, p)
	if !st.Terminated || uint32(st.Code) != winjob.TerminatedExitCode {
		t.Fatalf("status after kill %+v", st)
	}
	if err := p.Terminate(); err != nil {
		t.Fatalf("Terminate after exit: %v", err)
	}
	if fs, err := p.Stats(); err != nil || fs.Processes != 0 {
		t.Fatalf("final stats %+v %v", fs, err)
	}
	// Root exit kills orphans and does not hang on their pipes.
	var ob lockedBuf
	p, err = r.Start(context.Background(), helperSpec(t, "a", &ob, &ob, "orphan", "3"))
	if err != nil {
		t.Fatal(err)
	}
	if st := wait(t, p); st.Code != 3 || st.Terminated {
		t.Fatalf("orphan status %+v", st)
	}
	var child int
	fmt.Sscanf(strings.TrimSpace(ob.String()), "child %d", &child)
	if child == 0 {
		t.Fatalf("no child reported: %q", ob.String())
	}
	if h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(child)); err == nil {
		ev, _ := windows.WaitForSingleObject(h, 5000)
		windows.CloseHandle(h)
		if ev != windows.WAIT_OBJECT_0 {
			t.Fatal("orphan survived its root's exit")
		}
	}
	// Failures are reported, not hung on.
	if _, err := r.Start(context.Background(), proc.Spec{Site: "a", Path: `C:\does\not\exist.exe`, Env: baseEnv()}); err == nil {
		t.Error("missing exe accepted")
	}
	if _, err := r.Start(context.Background(), proc.Spec{Site: "a", Path: `C:\x.exe`, Env: []string{"A=B"}}); err == nil {
		t.Error("env without SystemRoot accepted")
	}
	if _, err := r.Start(context.Background(), proc.Spec{Site: "Bad Name", Path: `C:\x.exe`, Env: baseEnv()}); err == nil {
		t.Error("invalid site accepted")
	}
	if _, err := r.Start(context.Background(), proc.Spec{Path: `C:\x.exe`, Env: baseEnv()}); err == nil {
		t.Error("spec without site accepted with no Unowned runner")
	}
}

func TestOutputOrdering(t *testing.T) {
	r := newRunner(t)
	type chunk struct {
		stream string
		b      string
	}
	var mu sync.Mutex
	var seq []chunk
	tag := func(name string) io.Writer {
		return writerFunc(func(p []byte) (int, error) {
			mu.Lock()
			seq = append(seq, chunk{name, string(p)})
			mu.Unlock()
			return len(p), nil
		})
	}
	const n = 20000
	p, err := r.Start(context.Background(), ownSpec(t, "order", "interleave", tag("o"), tag("e"), strconv.Itoa(n)))
	if err != nil {
		t.Fatal(err)
	}
	if st := wait(t, p); st.Code != 0 {
		t.Fatalf("status %+v", st)
	}
	var merged, outS, errS strings.Builder
	for _, c := range seq {
		merged.WriteString(c.b)
		if c.stream == "o" {
			outS.WriteString(c.b)
		} else {
			errS.WriteString(c.b)
		}
	}
	// Spaced writes keep their order across the two streams.
	lines := strings.Split(strings.ReplaceAll(merged.String(), "\r", ""), "\n")
	for i := 0; i < 10; i++ {
		if lines[2*i] != fmt.Sprintf("o %d", i) || lines[2*i+1] != fmt.Sprintf("e %d", i) {
			t.Fatalf("interleaving broken at %d: %q", i, lines[:20])
		}
	}
	// Each stream is complete and in order.
	check := func(name, text, spaced, fast string) {
		ls := strings.Split(strings.TrimRight(strings.ReplaceAll(text, "\r", ""), "\n"), "\n")
		if len(ls) != 10+n {
			t.Fatalf("%s: %d lines, want %d", name, len(ls), 10+n)
		}
		for i := 0; i < 10; i++ {
			if ls[i] != fmt.Sprintf("%s %d", spaced, i) {
				t.Fatalf("%s line %d = %q", name, i, ls[i])
			}
		}
		for i := 0; i < n; i++ {
			if ls[10+i] != fmt.Sprintf("%s %d", fast, i) {
				t.Fatalf("%s line %d = %q", name, 10+i, ls[10+i])
			}
		}
	}
	check("stdout", outS.String(), "o", "O")
	check("stderr", errS.String(), "e", "E")
	t.Logf("%d chunks delivered", len(seq))
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// patternWriter verifies the flood pattern and is slow at first, so the
// child out-prints the log writer and backpressure has to hold.
type patternWriter struct {
	off      int
	slowTill int
	bad      error
}

func (w *patternWriter) Write(p []byte) (int, error) {
	for i, b := range p {
		if w.bad == nil && b != byte((w.off+i)%251) {
			w.bad = fmt.Errorf("byte %d is %d, want %d", w.off+i, b, byte((w.off+i)%251))
		}
	}
	w.off += len(p)
	if w.off < w.slowTill {
		time.Sleep(2 * time.Millisecond)
	}
	return len(p), nil
}

type memCounters struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

func peakCommit(t *testing.T, pid uint32) uint64 {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	m := memCounters{CB: uint32(unsafe.Sizeof(memCounters{}))}
	r, _, e := windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo").Call(uintptr(h), uintptr(unsafe.Pointer(&m)), uintptr(m.CB))
	if r == 0 {
		t.Fatal(e)
	}
	return uint64(m.PeakPagefileUsage)
}

func TestLargeOutputBounded(t *testing.T) {
	r := newRunner(t)
	const mb = 50
	var errb lockedBuf
	pw := &patternWriter{slowTill: 8 << 20}
	// Launch the worker first so its own baseline commit can be subtracted.
	if st, err := proc.Run(context.Background(), r, helperSpec(t, "flood", nil, nil, "echo", "0")); err != nil || st.Code != 0 {
		t.Fatalf("%+v %v", st, err)
	}
	workerBase := peakCommit(t, workerPID(r, "flood"))

	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	baseHeap := ms.HeapInuse
	var peakHeap uint64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			peakHeap = max(peakHeap, ms.HeapInuse)
		}
	}()
	start := time.Now()
	p, err := r.Start(context.Background(), ownSpec(t, "flood", "flood", pw, &errb, strconv.Itoa(mb)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	st, err := p.Wait(ctx)
	close(stop)
	<-sampled
	if err != nil || st.Code != 0 {
		t.Fatalf("%+v %v", st, err)
	}
	elapsed := time.Since(start)
	if pw.bad != nil {
		t.Fatal(pw.bad)
	}
	if pw.off != mb<<20 {
		t.Fatalf("got %d bytes, want %d", pw.off, mb<<20)
	}
	if !strings.Contains(errb.String(), "flood done") {
		t.Fatalf("stderr %q", errb.String())
	}
	workerPeak := peakCommit(t, workerPID(r, "flood"))
	growth := int64(peakHeap) - int64(baseHeap)
	t.Logf("%d MiB in %v; main heap growth peak %.1f MiB; worker peak commit %.1f MiB (%.1f MiB before)",
		mb, elapsed.Round(time.Millisecond), float64(growth)/(1<<20), float64(workerPeak)/(1<<20), float64(workerBase)/(1<<20))
	if growth > 32<<20 {
		t.Errorf("main heap grew by %d bytes", growth)
	}
	if wg := int64(workerPeak) - int64(workerBase); wg > 24<<20 {
		t.Errorf("worker peak commit grew by %d bytes", wg)
	}
}

func TestTreeStoppedNothingLeft200(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	r := newRunner(t)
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
				// 1 root + 3 children that spawn as their first action.
				p, hs, _, err := startTreeErr(r, proc.Spec{Site: "many", Path: path, Args: argv, Dir: dir, Env: baseEnv()}, 1, 3)
				if err != nil {
					mu.Lock()
					failures = append(failures, fmt.Sprintf("iteration %d: %v", i, err))
					mu.Unlock()
					return
				}
				p.Terminate()
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				st, werr := p.Wait(ctx)
				cancel()
				alive := 0
				for _, h := range hs {
					if ev, _ := windows.WaitForSingleObject(h, 5000); ev != windows.WAIT_OBJECT_0 {
						alive++
					}
					windows.CloseHandle(h)
				}
				if werr != nil || alive > 0 || !st.Terminated {
					mu.Lock()
					failures = append(failures, fmt.Sprintf("iteration %d: wait=%v alive=%d status=%+v", i, werr, alive, st))
					mu.Unlock()
				}
			}(i)
		}
		wg.Wait()
		return failures
	}
	if f := batch(20); len(f) > 0 {
		t.Fatalf("warm-up: %d failures, first: %s", len(f), f[0])
	}
	time.Sleep(200 * time.Millisecond)
	baseG := runtime.NumGoroutine()
	start := time.Now()
	const iterations = 200
	if f := batch(iterations); len(f) > 0 {
		t.Fatalf("%d of %d iterations failed, first: %s", len(f), iterations, f[0])
	}
	t.Logf("%d trees of 4 processes started and stopped in %v", iterations, time.Since(start).Round(time.Millisecond))
	time.Sleep(200 * time.Millisecond)
	if g := runtime.NumGoroutine(); g > baseG+2 {
		t.Errorf("goroutines grew from %d to %d", baseG, g)
	}
	r.mu.Lock()
	w := r.sites["many"].w
	r.mu.Unlock()
	w.mu.Lock()
	left := len(w.procs)
	w.mu.Unlock()
	if left != 0 {
		t.Errorf("%d processes still registered", left)
	}
	if ps, err := r.Processes(context.Background(), "many"); err != nil || len(ps) != 0 {
		t.Errorf("worker still reports %v (%v)", ps, err)
	}
}

func TestOverlappingTreesStopIndependently(t *testing.T) {
	r := newRunner(t)
	a, ha := startTree(t, r, "dep", 2, 3) // 13 processes
	b, hb := startTree(t, r, "dep", 1, 3) // 4 processes
	defer func() {
		b.Terminate()
		for _, h := range hb {
			windows.CloseHandle(h)
		}
	}()
	sa, err := a.Stats()
	if err != nil || sa.Processes < 13 || sa.CommitBytes == 0 || sa.WorkingSetBytes == 0 {
		t.Fatalf("stats A %+v %v", sa, err)
	}
	if sb, err := b.Stats(); err != nil || sb.Processes < 4 {
		t.Fatalf("stats B %+v %v", sb, err)
	}
	ps, err := r.Processes(context.Background(), "dep")
	if err != nil || len(ps) != 2 {
		t.Fatalf("worker list %+v %v", ps, err)
	}
	for _, wp := range ps {
		if wp.PID != uint32(a.PID()) && wp.PID != uint32(b.PID()) || wp.Processes == 0 {
			t.Errorf("unexpected worker entry %+v", wp)
		}
	}
	if err := a.Terminate(); err != nil {
		t.Fatal(err)
	}
	if st := wait(t, a); !st.Terminated {
		t.Fatalf("A status %+v", st)
	}
	assertAllDead(t, ha)
	assertAllAlive(t, hb)
	if sb, err := b.Stats(); err != nil || sb.Processes < 4 {
		t.Fatalf("stats B after A stopped %+v %v", sb, err)
	}
	b.Terminate()
	wait(t, b)
	for _, h := range hb {
		if ev, _ := windows.WaitForSingleObject(h, 5000); ev != windows.WAIT_OBJECT_0 {
			t.Fatal("B survived")
		}
	}
}

func TestSeveralSites(t *testing.T) {
	r := newRunner(t)
	sites := []string{"s1", "s2", "s3", "s4"}
	var wg sync.WaitGroup
	errs := make([]error, len(sites))
	for i, site := range sites {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 3; j++ {
				var out lockedBuf
				st, err := proc.Run(context.Background(), r, helperSpec(t, site, &out, nil, "echo", strconv.Itoa(10+i)))
				if err == nil && (st.Code != 10+i || strings.TrimSpace(out.String()) != "out-line") {
					err = fmt.Errorf("site %s: status %+v out %q", site, st, out.String())
				}
				if err != nil {
					errs[i] = err
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	seen := map[uint32]string{}
	for _, s := range sites {
		pid := workerPID(r, s)
		if pid == 0 {
			t.Fatalf("no worker for %s", s)
		}
		if other, dup := seen[pid]; dup {
			t.Fatalf("sites %s and %s share worker %d", s, other, pid)
		}
		seen[pid] = s
	}
	// StopSite stops one site's worker only.
	h := openPID(t, workerPID(r, "s1"))
	defer windows.CloseHandle(h)
	if err := r.StopSite("s1"); err != nil {
		t.Fatal(err)
	}
	if ev, _ := windows.WaitForSingleObject(h, 5000); ev != windows.WAIT_OBJECT_0 {
		t.Fatal("s1 worker survived StopSite")
	}
	if workerPID(r, "s2") == 0 {
		t.Fatal("s2 worker gone")
	}
	if st, err := proc.Run(context.Background(), r, helperSpec(t, "s1", nil, nil, "echo", "4")); err != nil || st.Code != 4 {
		t.Fatalf("restart after StopSite: %+v %v", st, err)
	}
}

func TestWorkerCrashReportedAndRecovered(t *testing.T) {
	r := newRunner(t)
	p, hs := startTree(t, r, "crash", 1, 3)
	old := workerPID(r, "crash")
	wh := openPID(t, old)
	if err := windows.TerminateProcess(wh, 99); err != nil {
		t.Fatal(err)
	}
	windows.CloseHandle(wh)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, err := p.Wait(ctx)
	if !errors.Is(err, ErrWorkerLost) {
		t.Fatalf("want ErrWorkerLost, got %v (%+v)", err, st)
	}
	if st.Code != -1 || st.Terminated {
		t.Fatalf("status %+v", st)
	}
	t.Logf("reported: %v", err)
	assertAllDead(t, hs)
	var out lockedBuf
	st, err = proc.Run(context.Background(), r, helperSpec(t, "crash", &out, nil, "echo", "5"))
	if err != nil || st.Code != 5 || strings.TrimSpace(out.String()) != "out-line" {
		t.Fatalf("after crash: %+v %v %q", st, err, out.String())
	}
	if n := workerPID(r, "crash"); n == old || n == 0 {
		t.Fatalf("worker pid %d after crash (old %d)", n, old)
	}
}

func TestCloseStopsEverything(t *testing.T) {
	r := newRunner(t)
	_, h1 := startTree(t, r, "c1", 1, 3)
	_, h2 := startTree(t, r, "c2", 2, 2)
	workers := []windows.Handle{openPID(t, workerPID(r, "c1")), openPID(t, workerPID(r, "c2"))}
	start := time.Now()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	t.Logf("Close took %v", time.Since(start).Round(time.Millisecond))
	assertAllDead(t, h1)
	assertAllDead(t, h2)
	assertAllDead(t, workers)
	if _, err := r.Start(context.Background(), helperSpec(t, "c1", nil, nil, "echo", "0")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after Close: %v", err)
	}
}

func TestMainProcessDeathKillsAll(t *testing.T) {
	cmd := exec.Command(os.Args[0], "--")
	cmd.Env = append(os.Environ(), modeEnv+"=fakemain")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	var hs []windows.Handle
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		if f[0] == "ready" {
			break
		}
		if f[0] == "error" {
			t.Fatal(sc.Text())
		}
		if len(f) == 2 && (f[0] == "worker" || f[0] == "node") {
			pid, _ := strconv.Atoi(f[1])
			hs = append(hs, openPID(t, uint32(pid)))
		}
	}
	if len(hs) != 5 {
		t.Fatalf("got %d pids, want 5", len(hs))
	}
	go io.Copy(io.Discard, out)
	cmd.Process.Kill() // TerminateProcess: no cleanup at all
	assertAllDead(t, hs)
}

// fakeLauncher lets the test process itself, or an impostor, play the
// worker.
type fakeLauncher struct {
	launch func(ctx context.Context, site, pipe string) (uint32, error)
}

func (f *fakeLauncher) Account(string) (*windows.SID, error) { return currentUserSID() }
func (f *fakeLauncher) Launch(ctx context.Context, site, pipe string) (uint32, error) {
	return f.launch(ctx, site, pipe)
}
func (f *fakeLauncher) Stop(string) error { return nil }

func TestWrongClientRejected(t *testing.T) {
	// The launcher reports a sleeping helper as the worker, but the test
	// process connects instead (and even claims the helper's PID).
	sleeper := exec.Command(os.Args[0], "--", "sleep", "30")
	sleeper.Env = append(os.Environ(), testhelper.EnvMode+"=1")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { sleeper.Process.Kill(); sleeper.Wait() }()
	impostorDone := make(chan error, 1)
	l := &fakeLauncher{launch: func(ctx context.Context, site, pipe string) (uint32, error) {
		go func() {
			c, err := dialPipe(context.Background(), pipe)
			if err != nil {
				impostorDone <- err
				return
			}
			defer c.Close()
			b, _ := encodeFrame(helloMsg{Version: ProtocolVersion, PID: uint32(sleeper.Process.Pid)})
			c.Write(b)
			_, err = io.Copy(io.Discard, c) // until the main side hangs up
			impostorDone <- err
		}()
		return uint32(sleeper.Process.Pid), nil
	}}
	r, _ := NewRunner(Config{Launcher: l, ConnectTimeout: 10 * time.Second})
	defer r.Close()
	start := time.Now()
	_, err := r.Start(context.Background(), helperSpec(t, "imp", nil, nil, "echo", "0"))
	if !errors.Is(err, ErrUnexpectedClient) {
		t.Fatalf("want ErrUnexpectedClient, got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("rejection took %v", time.Since(start))
	}
	select {
	case err := <-impostorDone:
		if err != nil {
			t.Fatalf("impostor: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("impostor was not disconnected")
	}
	t.Logf("rejected: %v", err)
}

// TestLyingWorker plays a worker in-process (so the PID checks pass) that
// misbehaves: it names a process that is not its child, or speaks another
// protocol version.
func TestLyingWorker(t *testing.T) {
	fake := func(t *testing.T, hello helloMsg, onStart func(c *pipeConn, m startMsg)) error {
		l := &fakeLauncher{launch: func(ctx context.Context, site, pipe string) (uint32, error) {
			go func() {
				c, err := dialPipe(context.Background(), pipe)
				if err != nil {
					return
				}
				defer c.Close()
				b, _ := encodeFrame(hello)
				c.Write(b)
				br := bufio.NewReader(c)
				for {
					m, err := readFrame(br)
					if err != nil {
						return
					}
					if _, ok := m.(shutdownMsg); ok {
						return
					}
					if s, ok := m.(startMsg); ok {
						onStart(c, s)
					}
				}
			}()
			return uint32(os.Getpid()), nil
		}}
		r, _ := NewRunner(Config{Launcher: l, ConnectTimeout: 10 * time.Second})
		defer r.Close()
		_, err := r.Start(context.Background(), helperSpec(t, "liar", nil, nil, "echo", "0"))
		return err
	}
	parent := uint32(os.Getppid())
	err := fake(t, helloMsg{Version: ProtocolVersion, PID: uint32(os.Getpid())}, func(c *pipeConn, m startMsg) {
		b, _ := encodeFrame(createdMsg{ID: m.ID, PID: parent}) // our own parent: not a child, and older
		c.Write(b)
	})
	if err == nil || !strings.Contains(err.Error(), "process") {
		t.Fatalf("foreign process adopted: %v", err)
	}
	t.Logf("foreign PID: %v", err)
	err = fake(t, helloMsg{Version: ProtocolVersion + 1, PID: uint32(os.Getpid())}, nil)
	if err == nil || !strings.Contains(err.Error(), "protocol version") {
		t.Fatalf("version mismatch: %v", err)
	}
	t.Logf("version: %v", err)
}
