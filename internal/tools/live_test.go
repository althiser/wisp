//go:build windows

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
)

// EnvLiveTests enables tests that download real Node and pnpm builds. The
// downloads are cached under <project>/.cache/live-tools so they happen once.
const EnvLiveTests = "NEXTSERVER_LIVE_TESTS"

func projectRoot(t *testing.T) string {
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func TestLiveNodeAndPnpm(t *testing.T) {
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 to download real Node and pnpm (cached in .cache/live-tools)")
	}
	root := filepath.Join(projectRoot(t), ".cache", "live-tools")
	l, _ := paths.New(root)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	if err := l.EnsureSite("live"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	m := New(Options{Layout: l})

	res, err := m.ResolveNodeVersion(ctx, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("newest LTS today: %s", res.Version)

	node, err := m.EnsureNode(ctx, "v26.13.1", func(p Progress) {
		if p.Phase != PhaseDownload {
			t.Logf("node %s %s", p.Version, p.Phase)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	pnpm, err := m.EnsurePnpm(ctx, DefaultPnpmVersion, nil)
	if err != nil {
		t.Fatal(err)
	}
	if node.NpmCLI == "" {
		t.Fatal("npm CLI missing from the Node build")
	}

	env, _, err := proc.BuildEnv(proc.SiteBaseEnv(l, "live", node.Dir, pnpm.Dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	run := func(exe string, args ...string) string {
		var out strings.Builder
		st, err := proc.Run(ctx, proc.NewDirect(nil), proc.Spec{Site: "live", Path: exe, Args: args, Dir: root, Env: env.Slice(), Stdout: &out, Stderr: &out})
		if err != nil || st.Code != 0 {
			t.Fatalf("%s %v: %+v %v\n%s", exe, args, st, err, out.String())
		}
		return strings.TrimSpace(out.String())
	}
	if v := run(node.Exe, "--version"); v != "v26.13.1" {
		t.Fatalf("node --version = %q", v)
	}
	if v := run(pnpm.Exe, "--version"); v != DefaultPnpmVersion {
		t.Fatalf("pnpm --version = %q", v)
	}
	if v := run(node.Exe, node.NpmCLI, "--version"); v == "" {
		t.Fatal("npm --version printed nothing")
	}
}

// TestLivePnpmLayouts installs the newest 9.x, 10.x, 11.x and 12.x and
// 11.10.0 (the version that first showed the incomplete pnpm 11 install)
// from the real registry and runs pnpm --version in a deploy environment.
func TestLivePnpmLayouts(t *testing.T) {
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 to download real pnpm builds (cached in .cache/live-tools)")
	}
	root := filepath.Join(projectRoot(t), ".cache", "live-tools")
	l, _ := paths.New(root)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	if err := l.EnsureSite("live"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	m := New(Options{Layout: l})
	node, err := m.EnsureNode(ctx, "v26.13.1", nil)
	if err != nil {
		t.Fatal(err)
	}

	var doc struct {
		Versions map[string]json.RawMessage `json:"versions"`
	}
	if err := m.getJSON(ctx, m.registry+"/@pnpm%2fexe", "application/vnd.npm.install-v1+json", 64<<20, &doc); err != nil {
		t.Fatal(err)
	}
	newest := map[int]version{}
	for s := range doc.Versions {
		v, err := parseVersion(s)
		if err != nil || strings.ContainsAny(s, "-+") {
			continue // pre-releases
		}
		if cur, ok := newest[v[0]]; !ok || cur.less(v) {
			newest[v[0]] = v
		}
	}
	versions := []string{"11.10.0"}
	for _, major := range []int{9, 10, 11, 12} {
		v, ok := newest[major]
		if !ok {
			t.Fatalf("no pnpm %d.x on the registry", major)
		}
		versions = append(versions, v.String())
	}
	for _, ver := range versions {
		t.Run(ver, func(t *testing.T) {
			p, err := m.EnsurePnpm(ctx, ver, nil)
			if err != nil {
				t.Fatal(err)
			}
			env, _, err := proc.BuildEnv(proc.SiteBaseEnv(l, "live", node.Dir, p.Dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr strings.Builder
			st, err := proc.Run(ctx, proc.NewDirect(nil), proc.Spec{Site: "live", Path: p.Exe, Args: []string{"--version"}, Dir: l.SiteHome("live"),
				Env: env.Slice(), Stdout: &stdout, Stderr: &stderr})
			if err != nil || st.Code != 0 || strings.TrimSpace(stdout.String()) != ver {
				t.Fatalf("pnpm --version: %+v %v\nstdout: %s\nstderr: %s", st, err, stdout.String(), stderr.String())
			}
			mk, _ := readMarker(p.Dir)
			t.Logf("pnpm %s ok, built from %v", ver, mk.Packages)
		})
	}
}

// TestLiveCloudflared downloads the pinned cloudflared build from GitHub,
// checks it against the pinned SHA-256 and runs "cloudflared --version".
// No Cloudflare account is needed.
func TestLiveCloudflared(t *testing.T) {
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 to download the real cloudflared build (cached in .cache/live-tools)")
	}
	root := filepath.Join(projectRoot(t), ".cache", "live-tools")
	l, _ := paths.New(root)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	m := New(Options{Layout: l})
	start := time.Now()
	c, err := m.EnsureCloudflared(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	mk, _ := readMarker(c.Dir)
	if mk.Digest != "sha256:"+CloudflaredSHA256 {
		t.Fatalf("installed digest %q, want the pinned one", mk.Digest)
	}
	fi, err := os.Stat(c.Exe)
	if err != nil || fi.Size() != CloudflaredBytes {
		t.Fatalf("installed exe: %v, size %d", err, fi.Size())
	}
	sys := os.Getenv("SystemRoot")
	env := proc.NewEnv()
	env.Set("SystemRoot", sys)
	env.Set("PATH", c.Dir)
	env.Set("HOME", t.TempDir())
	var out strings.Builder
	st, err := proc.Run(ctx, proc.NewDirect(nil), proc.Spec{Path: c.Exe, Args: []string{"--version"}, Dir: c.Dir, Env: env.Slice(), Stdout: &out, Stderr: &out})
	if err != nil || st.Code != 0 {
		t.Fatalf("cloudflared --version: %+v %v\n%s", st, err, out.String())
	}
	v := strings.TrimSpace(out.String())
	if !strings.Contains(v, "version "+CloudflaredVersion) {
		t.Fatalf("cloudflared --version = %q, want version %s", v, CloudflaredVersion)
	}
	t.Logf("cloudflared ok in %s (download skipped when cached): %s", time.Since(start).Round(time.Millisecond), v)
}
