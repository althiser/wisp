package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"nextserver/internal/paths"
)

func TestEnsureCloudflared(t *testing.T) {
	exe := []byte("MZ fake cloudflared")
	sum := sha256.Sum256(exe)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rel/"+CloudflaredAsset {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.Write(exe)
	}))
	defer srv.Close()
	newMgr := func(sha string) (*Manager, paths.Layout) {
		l, _ := paths.New(t.TempDir())
		l.EnsureBase()
		return New(Options{Layout: l, CloudflaredURL: srv.URL + "/rel", CloudflaredSHA256: sha}), l
	}

	// A wrong checksum installs nothing.
	bad := sum
	bad[0] ^= 1
	m, l := newMgr(hex.EncodeToString(bad[:]))
	if _, err := m.EnsureCloudflared(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("bad checksum: %v", err)
	}
	if _, err := os.Stat(l.CloudflaredDir(CloudflaredVersion)); !os.IsNotExist(err) {
		t.Fatalf("a failed install left a folder: %v", err)
	}

	hits.Store(0)
	m, l = newMgr(hex.EncodeToString(sum[:]))
	if _, ok := m.InstalledCloudflared(""); ok {
		t.Fatal("installed before install")
	}
	var phases []string
	c, err := m.EnsureCloudflared(context.Background(), func(p Progress) {
		if len(phases) == 0 || phases[len(phases)-1] != p.Phase {
			phases = append(phases, p.Phase)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(phases, ",") != "download,verify,unpack,done" {
		t.Errorf("phases %v", phases)
	}
	if c.Version != CloudflaredVersion || c.Exe != filepath.Join(l.CloudflaredDir(CloudflaredVersion), "cloudflared.exe") {
		t.Errorf("installed %+v", c)
	}
	if b, _ := os.ReadFile(c.Exe); string(b) != string(exe) {
		t.Errorf("exe content %q", b)
	}
	// Installed: no second download.
	if _, err := m.EnsureCloudflared(context.Background(), nil); err != nil || hits.Load() != 1 {
		t.Fatalf("second ensure: %v, %d downloads", err, hits.Load())
	}
	// An older version is recognised by its marker and can be removed.
	old := l.CloudflaredDir("2026.1.0")
	os.MkdirAll(old, 0o755)
	os.WriteFile(filepath.Join(old, "cloudflared.exe"), []byte("old"), 0o755)
	if _, ok := m.InstalledCloudflared("2026.1.0"); ok {
		t.Fatal("a folder without a marker counts as installed")
	}
	os.WriteFile(filepath.Join(old, markerName), []byte(`{"tool":"cloudflared","version":"2026.1.0"}`), 0o644)
	if _, ok := m.InstalledCloudflared("2026.1.0"); !ok {
		t.Fatal("old version not found")
	}
	if err := m.RemoveCloudflared("2026.1.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old version still there: %v", err)
	}
}
