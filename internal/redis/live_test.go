//go:build windows

package redis

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/tools"
)

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestLiveRedis runs the real pinned Redis build as the current user in a
// temp folder whose path has a space and non-ASCII letters: sign-in with and
// without the password, the generated config in effect, write, clean stop
// and restart, hard kill and restart, a leftover of the same instance on its
// port, a port held by another program, two instances side by side, status
// info, and a restore from a snapshot. Opt in with NEXTSERVER_LIVE_TESTS=1.
// The download is cached in .cache\live-tools. No password or URL is
// printed.
func TestLiveRedis(t *testing.T) {
	if os.Getenv("NEXTSERVER_LIVE_TESTS") != "1" {
		t.Skip("set NEXTSERVER_LIVE_TESTS=1 to run against the real Redis build")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	_, file, _, _ := runtime.Caller(0)
	cache := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".cache", "live-tools"))
	l, _ := paths.New(cache)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	rb, err := tools.New(tools.Options{Layout: l}).EnsureRedis(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(t.TempDir(), "sites with space", "shöp ü")

	var assigned []int
	newInst := func(name, pw string, out *syncBuf) *Instance {
		t.Helper()
		port, err := PickPort(16380, 16479, assigned, CheckPort)
		if err != nil {
			t.Fatal(err)
		}
		assigned = append(assigned, port)
		in, err := New(Options{Server: rb.Server, Config: Config{Port: port, Password: pw, Dir: filepath.Join(base, name), MaxMemory: 64 << 20},
			Output: out, StopTimeout: 20 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { in.Kill() })
		return in
	}
	must := func(c *Conn, args ...string) Reply {
		t.Helper()
		r, err := c.Do(args...)
		if err != nil {
			t.Fatalf("%s: %v", args[0], err)
		}
		return r
	}
	get := func(in *Instance, key string) string {
		t.Helper()
		c, err := in.Dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return must(c, "GET", key).Str
	}

	// A password with characters a plain ACL line or URL would choke on.
	pwA := NewPassword(24) + ` "q'#>%@:/x`
	outA := &syncBuf{}
	a := newInst("a", pwA, outA)
	if u, err := url.Parse(a.URL()); err != nil || func() string { p, _ := u.User.Password(); return p }() != pwA {
		t.Fatal("REDIS_URL does not round-trip the password")
	}
	start := time.Now()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("instance a: port %d, ready in %s, pid %d", a.Config().Port, time.Since(start).Round(time.Millisecond), a.PID())

	// Without and with a wrong password.
	addrA := net.JoinHostPort("127.0.0.1", strconv.Itoa(a.Config().Port))
	raw, err := Dial(ctx, addrA, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Do("PING"); !IsServerError(err, "NOAUTH") {
		t.Fatalf("PING without password: %v", err)
	}
	if _, err := raw.Do("GET", "x"); !IsServerError(err, "NOAUTH") {
		t.Fatalf("GET without password: %v", err)
	}
	if err := raw.Auth("default", "wrong"); !IsServerError(err, "WRONGPASS") {
		t.Fatalf("wrong password: %v", err)
	}
	if err := raw.Auth("default", pwA); err != nil {
		t.Fatalf("right password: %v", err)
	}
	if err := raw.Ping(); err != nil {
		t.Fatal(err)
	}
	// The generated config is in effect, and protected configs are locked.
	for k, want := range map[string]string{"maxmemory-policy": "noeviction", "appendonly": "yes", "appendfsync": "everysec",
		"protected-mode": "yes", "maxmemory": strconv.Itoa(64 << 20), "bind": "127.0.0.1"} {
		r := must(raw, "CONFIG", "GET", k)
		if len(r.Array) != 2 || r.Array[1].Str != want {
			t.Errorf("CONFIG GET %s = %+v, want %s", k, r.Array, want)
		}
	}
	if _, err := raw.Do("CONFIG", "SET", "dir", os.TempDir()); err == nil {
		t.Error("CONFIG SET dir allowed")
	}
	if _, err := raw.Do("DEBUG", "SLEEP", "0"); err == nil {
		t.Error("DEBUG allowed")
	}
	must(raw, "SET", "k1", "clean")
	raw.Close()

	// Clean stop, restart, read back.
	if err := a.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if a.Running() {
		t.Fatal("running after stop")
	}
	st, _ := a.ExitStatus()
	t.Logf("clean stop exit code %d", st.Code)
	if _, err := os.Stat(filepath.Join(a.Config().DataDir(), "dump.rdb")); err != nil {
		t.Fatalf("no RDB after SHUTDOWN: %v", err)
	}
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if v := get(a, "k1"); v != "clean" {
		t.Fatalf("after clean restart k1 = %q", v)
	}

	// Hard kill 1.5 s after a write (appendfsync everysec), restart.
	c, _ := a.Dial(ctx)
	must(c, "SET", "k2", "hard")
	c.Close()
	time.Sleep(1500 * time.Millisecond)
	if err := a.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if v := get(a, "k2"); v != "hard" {
		t.Fatalf("after hard kill k2 = %q", v)
	}

	// A second Instance with a's config finds a's server on the port, signs
	// in with the password, shuts it down (saving) and takes over.
	a2, err := New(Options{Server: rb.Server, Config: a.Config(), Output: outA})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a2.Kill() })
	if err := a2.Start(ctx); err != nil {
		t.Fatalf("take over from leftover: %v", err)
	}
	select {
	case <-a.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the leftover server did not exit")
	}
	if v := get(a2, "k2"); v != "hard" {
		t.Fatalf("after takeover k2 = %q", v)
	}
	a = a2

	// A port held by another program.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	busy, err := New(Options{Server: rb.Server, Config: Config{Port: ln.Addr().(*net.TCPAddr).Port, Password: NewPassword(32), Dir: filepath.Join(base, "busy")}})
	if err != nil {
		t.Fatal(err)
	}
	err = busy.Start(ctx)
	var pe *PortInUseError
	if !errors.Is(err, ErrPortInUse) || !errors.As(err, &pe) {
		t.Fatalf("taken port: %v", err)
	}
	t.Logf("taken port: %v", err)

	// A second site's instance side by side.
	pwB := NewPassword(PasswordLength)
	b := newInst("b", pwB, &syncBuf{})
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	ca, _ := a.Dial(ctx)
	cb, _ := b.Dial(ctx)
	must(ca, "SET", "shared", "from-a")
	must(cb, "SET", "shared", "from-b")
	if must(ca, "GET", "shared").Str != "from-a" || must(cb, "GET", "shared").Str != "from-b" {
		t.Fatal("instances share data")
	}
	if n, _ := cb.DBSize(); n != 1 {
		t.Fatalf("b sees %d keys", n)
	}
	ca.Close()
	cb.Close()
	if _, err := DialAuth(ctx, b.Config().Port, pwA, 0); !IsServerError(err, "WRONGPASS") {
		t.Fatalf("a's password on b: %v", err)
	}

	// Status info.
	in, err := a.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if in.Version != tools.RedisVersion || in.Keys != 3 || in.KeysAllDBs != 3 || !in.AOFEnabled || !in.AOFLastWriteOK || in.MaxMemory != 64<<20 || in.UsedMemory <= 0 {
		t.Fatalf("info %+v", in)
	}
	t.Logf("info a: version %s, used %d bytes, keys %d, aof %v, last rdb ok %v", in.Version, in.UsedMemory, in.Keys, in.AOFEnabled, in.RDBLastSaveOK)

	// Snapshot b, restore its dump.rdb into a fresh instance folder.
	if err := b.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	rdb, err := os.ReadFile(filepath.Join(b.Config().DataDir(), "dump.rdb"))
	if err != nil {
		t.Fatal(err)
	}
	r := newInst("restored", NewPassword(PasswordLength), &syncBuf{})
	if err := r.Restore(ctx, strings.NewReader(string(rdb))); err != nil {
		t.Fatal(err)
	}
	if v := get(r, "shared"); v != "from-b" {
		t.Fatalf("restored shared = %q", v)
	}
	// The restored data survives a hard kill (it is in the new AOF).
	if err := r.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if v := get(r, "shared"); v != "from-b" {
		t.Fatalf("restored shared after kill = %q", v)
	}

	// A start failure carries the server's own words: a corrupt dump.rdb.
	bad := newInst("bad", NewPassword(PasswordLength), &syncBuf{})
	if err := bad.Restore(ctx, strings.NewReader(string(rdb[:len(rdb)/2]))); err == nil {
		t.Fatal("start with a corrupt dump.rdb succeeded")
	} else {
		var se *StartError
		if !errors.As(err, &se) || len(se.Log) == 0 {
			t.Fatalf("bad start: %v", err)
		}
		t.Logf("bad start: %v", err)
	}
	if bad.Running() {
		t.Fatal("failed instance still running")
	}

	for _, in := range []*Instance{a, b, r} {
		if err := in.Stop(ctx); err != nil {
			t.Errorf("stop port %d: %v", in.Config().Port, err)
		}
	}
	log := outA.String()
	if strings.Contains(log, pwA) || strings.Contains(log, pwB) {
		t.Fatal("a password reached the server log")
	}
	if !strings.Contains(log, "Ready to accept connections") {
		t.Fatalf("server log lacks the ready line:\n%s", log)
	}
	t.Logf("server log tail:\n%s", strings.Join(a.Tail(4), "\n"))
}
