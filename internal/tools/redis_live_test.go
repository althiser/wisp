//go:build windows

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
)

// TestLiveRedis downloads the pinned Redis build from GitHub (cached in
// .cache/live-tools), checks it against the pinned SHA-256 and runs
// "redis-server --version".
func TestLiveRedis(t *testing.T) {
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 to download the real Redis build (cached in .cache/live-tools)")
	}
	root := filepath.Join(projectRoot(t), ".cache", "live-tools")
	l, _ := paths.New(root)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	m := New(Options{Layout: l})
	r, err := m.EnsureRedis(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	mk, _ := readMarker(r.Dir)
	if mk.Digest != "sha256:"+RedisSHA256 {
		t.Fatalf("installed digest %q, want the pinned one", mk.Digest)
	}
	sys := os.Getenv("SystemRoot")
	env := proc.NewEnv()
	env.Set("SystemRoot", sys)
	env.Set("PATH", r.Dir+";"+filepath.Join(sys, "System32"))
	var out strings.Builder
	st, err := proc.Run(ctx, proc.NewDirect(nil), proc.Spec{Path: r.Server, Args: []string{"--version"}, Dir: r.Dir, Env: env.Slice(), Stdout: &out, Stderr: &out})
	if err != nil || st.Code != 0 {
		t.Fatalf("redis-server --version: %+v %v\n%s", st, err, out.String())
	}
	if v := out.String(); !strings.Contains(v, "v="+RedisVersion) {
		t.Fatalf("redis-server --version = %q, want v=%s", v, RedisVersion)
	}
	t.Logf("redis ok: %s", strings.TrimSpace(out.String()))
}
