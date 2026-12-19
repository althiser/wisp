//go:build windows

package redis

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"wisp/internal/proc"
)

type restoreTestRunner func(context.Context, proc.Spec) (proc.Process, error)

func (r restoreTestRunner) Start(ctx context.Context, spec proc.Spec) (proc.Process, error) {
	return r(ctx, spec)
}

type restoreTestProcess struct {
	done chan struct{}
	once sync.Once
}

func (p *restoreTestProcess) PID() int                   { return 1 }
func (p *restoreTestProcess) Done() <-chan struct{}      { return p.done }
func (p *restoreTestProcess) Stats() (proc.Stats, error) { return proc.Stats{}, nil }
func (p *restoreTestProcess) Terminate() error {
	p.once.Do(func() { close(p.done) })
	return nil
}
func (p *restoreTestProcess) Wait(ctx context.Context) (proc.ExitStatus, error) {
	select {
	case <-p.done:
		return proc.ExitStatus{Code: 1}, nil
	case <-ctx.Done():
		return proc.ExitStatus{}, ctx.Err()
	}
}

func TestRestorePreservesDataUntilAOFIsReady(t *testing.T) {
	for _, tc := range []struct {
		name, failAt, wantErr string
		noPrevious            bool
	}{
		{name: "snapshot read fails", failAt: "read", wantErr: "snapshot read failed"},
		{name: "server exits during startup", failAt: "start", wantErr: "exited with code 1 while starting"},
		{name: "first restore cannot start", failAt: "start", wantErr: "exited with code 1 while starting", noPrevious: true},
		{name: "enable AOF fails", failAt: "config", wantErr: "cannot enable AOF"},
		{name: "AOF rewrite fails", failAt: "rewrite", wantErr: "the AOF rewrite failed"},
		{name: "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := 16379
			if tc.failAt != "read" && tc.failAt != "start" {
				addr := fakeServer(t, func(args []string) string {
					switch args[0] {
					case "AUTH":
						return "+OK\r\n"
					case "PING":
						return "+PONG\r\n"
					case "CONFIG":
						if tc.failAt == "config" {
							return "-ERR cannot enable AOF\r\n"
						}
						return "+OK\r\n"
					case "INFO":
						status, scheduled := "ok", "0"
						if tc.failAt == "rewrite" {
							status, scheduled = "err", "1"
						}
						body := "aof_enabled:1\r\naof_rewrite_in_progress:0\r\naof_rewrite_scheduled:" + scheduled + "\r\naof_last_bgrewrite_status:" + status + "\r\n"
						return "$" + strconv.Itoa(len(body)) + "\r\n" + body + "\r\n"
					default:
						return "-ERR unexpected command\r\n"
					}
				})
				_, portStr, err := net.SplitHostPort(addr)
				if err != nil {
					t.Fatal(err)
				}
				port, err = strconv.Atoi(portStr)
				if err != nil {
					t.Fatal(err)
				}
			}
			c := Config{Dir: t.TempDir(), Port: port, Password: "test-password"}
			dump := filepath.Join(c.DataDir(), "dump.rdb")
			aofDir := filepath.Join(c.DataDir(), "appendonlydir")
			aof := filepath.Join(aofDir, "appendonly.aof.1.incr.aof")
			if !tc.noPrevious {
				if err := os.MkdirAll(aofDir, 0o700); err != nil {
					t.Fatal(err)
				}
				for path, body := range map[string]string{dump: "old snapshot", aof: "old AOF"} {
					if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			read := func(path, want string) {
				t.Helper()
				if b, err := os.ReadFile(path); err != nil || string(b) != want {
					t.Errorf("read %s = %q, %v; want %q", path, b, err, want)
				}
			}
			p := &restoreTestProcess{done: make(chan struct{})}
			t.Cleanup(func() { p.Terminate() })
			inst, err := New(Options{Server: filepath.Join(c.Dir, "redis-server.exe"), Config: c,
				CheckPort: func(int) error { return nil },
				Runner: restoreTestRunner(func(context.Context, proc.Spec) (proc.Process, error) {
					if tc.failAt == "read" {
						t.Error("server started with a partial snapshot")
					}
					read(dump, "new snapshot")
					if _, err := os.Stat(aofDir); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("old AOF present during restore: %v", err)
					}
					if tc.failAt == "start" {
						p.Terminate()
					}
					return p, nil
				})})
			if err != nil {
				t.Fatal(err)
			}
			var rdb io.Reader = strings.NewReader("new snapshot")
			if tc.failAt == "read" {
				rdb = io.MultiReader(rdb, iotest.ErrReader(errors.New("snapshot read failed")))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			err = inst.Restore(ctx, rdb)
			if tc.wantErr == "" {
				if err != nil || !inst.Running() {
					t.Fatalf("restore err = %v, running = %v", err, inst.Running())
				}
				read(dump, "new snapshot")
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || inst.Running() {
					t.Fatalf("restore err = %v, running = %v; want %q and stopped", err, inst.Running(), tc.wantErr)
				}
				if tc.noPrevious {
					if _, err := os.Stat(c.DataDir()); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("data folder left after failed first restore: %v", err)
					}
				} else {
					read(dump, "old snapshot")
					read(aof, "old AOF")
				}
			}
			if dirs, err := filepath.Glob(filepath.Join(c.Dir, "data.restore-*")); err != nil || len(dirs) != 0 {
				t.Errorf("restore workspaces left: %v, %v", dirs, err)
			}
		})
	}
}
