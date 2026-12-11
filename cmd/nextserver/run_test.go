//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/app"
)

func TestServeHealthAndCleanShutdown(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	var stderr bytes.Buffer
	go func() {
		done <- serve(ctx, runConfig{Root: root, AdminAddr: "127.0.0.1:0", ProxyHost: "127.0.0.1", ProxyPort: freePort(t), Stderr: &stderr, Ready: func(i app.Info) { ready <- i.AdminAddr }})
	}()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("serve exited early: %v\n%s", err, stderr.String())
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not become ready")
	}
	resp, err := http.Get("http://" + addr + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if resp.StatusCode != 200 || body["status"] != "ok" || body["mode"] != "console" {
		t.Fatalf("health %d %v", resp.StatusCode, body)
	}
	if r, _ := http.Post("http://"+addr+"/api/health", "text/plain", nil); r == nil || r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST health should be 405")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not stop")
	}
	for _, p := range []string{"data/state.db", "data/secrets.key", "tools/shim/nextserver-shim.cjs", "logs/service.log", "sites", "backups"} {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Errorf("%s missing: %v", p, err)
		}
	}
	log, _ := os.ReadFile(filepath.Join(root, "logs", "service.log"))
	if !strings.Contains(string(log), "admin listener ready") || !strings.Contains(string(log), "msg=stopped") {
		t.Errorf("service log incomplete:\n%s", log)
	}
}

func TestRunErrorMessage(t *testing.T) {
	if m := runErrorMessage(&app.PortError{Listener: "admin", Port: 7080}); !strings.Contains(m, "--admin") {
		t.Errorf("admin: %q", m)
	}
}

func TestDispatch(t *testing.T) {
	var out, errb bytes.Buffer
	if code := dispatch(context.Background(), []string{"version"}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "nextserver ") {
		t.Fatalf("version: %d %q", code, out.String())
	}
	if code := dispatch(context.Background(), []string{"service"}, &out, &errb); code != 2 {
		t.Fatalf("service stub returned %d", code)
	}
	if code := dispatch(context.Background(), []string{"bogus"}, &out, &errb); code != 2 {
		t.Fatalf("unknown command returned %d", code)
	}
}

// TestBinaryRunEndToEnd builds nextserver.exe, runs "run --root <temp>",
// checks /api/health, then stops it with CTRL_BREAK (what Ctrl+C does) and
// expects a clean exit.
func TestBinaryRunEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not on PATH")
	}
	exe := filepath.Join(t.TempDir(), "nextserver.exe")
	if out, err := exec.Command(goExe, "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	root := t.TempDir()
	cmd := exec.Command(exe, "run", "--root", root, "--admin", "127.0.0.1:0", "--proxy-host", "127.0.0.1", "--proxy-port", fmt.Sprint(freePort(t)), "--log-level", "debug")
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	// Find the address in the log.
	var addr string
	deadline := time.Now().Add(30 * time.Second)
	for addr == "" && time.Now().Before(deadline) {
		b, _ := os.ReadFile(filepath.Join(root, "logs", "service.log"))
		const marker = `msg="admin listener ready" addr=`
		if i := strings.Index(string(b), marker); i >= 0 {
			addr = strings.Fields(string(b)[i+len(marker):])[0]
		}
		time.Sleep(50 * time.Millisecond)
	}
	if addr == "" {
		t.Fatalf("no ready line; stderr:\n%s", stderr.String())
	}

	// A second instance on the same admin address fails with exit code 1
	// and one sentence naming the flag (the kill-on-close job once turned
	// every exit into code 0).
	second := exec.Command(exe, "run", "--root", t.TempDir(), "--admin", addr, "--proxy-host", "127.0.0.1", "--proxy-port", fmt.Sprint(freePort(t)))
	out, err := second.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(string(out), "--admin") {
		t.Fatalf("second instance: %v\n%s", err, out)
	}
	resp, err := http.Get("http://" + addr + "/api/health")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("health: %v %v", resp, err)
	}
	resp.Body.Close()

	gen := windows.NewLazySystemDLL("kernel32.dll").NewProc("GenerateConsoleCtrlEvent")
	if r, _, e := gen.Call(windows.CTRL_BREAK_EVENT, uintptr(cmd.Process.Pid)); r == 0 {
		t.Skipf("cannot send CTRL_BREAK here (no shared console?): %v", e)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("exit: %v\n%s", err, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("did not exit after CTRL_BREAK\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "msg=stopped") {
		t.Fatalf("no clean stop logged:\n%s", stderr.String())
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestServeWithTakenSitesPort: console mode keeps running and serves the
// admin UI when the sites port is taken, and says so in one line.
func TestServeWithTakenSitesPort(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	taken := blocker.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan app.Info, 1)
	done := make(chan error, 1)
	var stderr bytes.Buffer
	go func() {
		done <- serve(ctx, runConfig{Root: t.TempDir(), AdminAddr: "127.0.0.1:0", ProxyHost: "127.0.0.1", ProxyPort: taken, Stderr: &stderr, Ready: func(i app.Info) { ready <- i }})
	}()
	var info app.Info
	select {
	case info = <-ready:
	case err := <-done:
		t.Fatalf("serve exited: %v\n%s", err, stderr.String())
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not become ready")
	}
	if info.Proxy.Listening || info.Proxy.Port != taken || info.Proxy.Reason != "in_use" {
		t.Fatalf("proxy state %+v", info.Proxy)
	}
	if line := proxyNotice(info.Proxy); !strings.HasPrefix(line, fmt.Sprintf("Port %d is in use by ", taken)) {
		t.Fatalf("notice %q", line)
	}
	resp, err := http.Get("http://" + info.AdminAddr + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("health %d", resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
