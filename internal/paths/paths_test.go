package paths

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveRootPrecedence(t *testing.T) {
	dir := t.TempDir()
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == EnvRoot {
				return v
			}
			return ""
		}
	}

	got, err := ResolveRoot(dir, env(`C:\elsewhere`))
	if err != nil || got != filepath.Clean(dir) {
		t.Fatalf("flag should win: got %q, %v", got, err)
	}
	got, err = ResolveRoot("", env(dir))
	if err != nil || got != filepath.Clean(dir) {
		t.Fatalf("env should be used: got %q, %v", got, err)
	}
	got, err = ResolveRoot("", env(""))
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	if !strings.EqualFold(got, filepath.Dir(exe)) {
		// EvalSymlinks may canonicalise; accept the same folder by stat.
		a, _ := os.Stat(got)
		b, _ := os.Stat(filepath.Dir(exe))
		if a == nil || b == nil || !os.SameFile(a, b) {
			t.Fatalf("exe folder expected: got %q want %q", got, filepath.Dir(exe))
		}
	}
}

func TestNewRejectsRelative(t *testing.T) {
	if _, err := New(`relative\dir`); err == nil {
		t.Fatal("expected error for relative root")
	}
}

func TestLayoutAndEnsure(t *testing.T) {
	root := t.TempDir()
	l, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{l.DataDir(), l.SitesDir(), l.LogsDir(), l.ToolsDir(), l.ShimDir(), l.StagingDir(), l.BackupsDir()} {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			t.Fatalf("%s not created: %v", d, err)
		}
	}
	if err := l.EnsureSite("blog"); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{l.ReleasesDir("blog"), l.SharedDir("blog"), l.SiteAppData("blog"), l.SiteLocalAppData("blog"),
		l.SiteTemp("blog"), l.SiteStore("blog"), l.SitePnpmHome("blog"), l.SiteStorage("blog"), l.SiteLogsDir("blog")} {
		if _, err := os.Stat(d); err != nil {
			t.Fatalf("%s not created: %v", d, err)
		}
		if !strings.HasPrefix(d, root) {
			t.Fatalf("%s escapes root", d)
		}
	}
	if got, want := l.SiteStorage("blog"), filepath.Join(root, "sites", "blog", "storage"); got != want {
		t.Fatalf("SiteStorage %q want %q", got, want)
	}
	if got, want := l.StateDB(), filepath.Join(root, "data", "state.db"); got != want {
		t.Fatalf("StateDB %q want %q", got, want)
	}
	if got, want := l.DeployLog("blog", 42), filepath.Join(root, "logs", "blog", "deploy-42.log"); got != want {
		t.Fatalf("DeployLog %q want %q", got, want)
	}
	if got, want := l.NodeDir("v26.13.1"), filepath.Join(root, "tools", "node", "v26.13.1"); got != want {
		t.Fatalf("NodeDir %q want %q", got, want)
	}
	if err := l.EnsureSite("../evil"); !errors.Is(err, ErrInvalidSiteName) {
		t.Fatalf("expected invalid name, got %v", err)
	}
}

func TestValidateSiteName(t *testing.T) {
	good := []string{"a", "blog", "my-site", "site1", strings.Repeat("a", 40)}
	bad := []string{"", "-a", "a-", "A", "my_site", "a--b", "con", "nul", "a.b", `a\b`, "a/b", strings.Repeat("a", 41), "café"}
	for _, n := range good {
		if err := ValidateSiteName(n); err != nil {
			t.Errorf("%q should be valid: %v", n, err)
		}
	}
	for _, n := range bad {
		if err := ValidateSiteName(n); err == nil {
			t.Errorf("%q should be invalid", n)
		}
	}
}
