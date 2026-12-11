package tools

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"nextserver/internal/paths"
)

func makeRedisZip(t *testing.T) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	top := "Redis-" + RedisVersion + "-Windows-x64-msys2/"
	zw.Create(top)
	for _, name := range []string{"redis-server.exe", "redis-cli.exe", "redis-check-aof.exe", "redis-check-rdb.exe",
		"redis-benchmark.exe", "redis-sentinel.exe", "msys-2.0.dll", "msys-ssl-3.dll", "README.md", "README.zh_CN.md",
		"redis.conf", "sentinel.conf", "start.bat"} {
		w, _ := zw.Create(top + name)
		w.Write([]byte("fake " + name))
	}
	zw.Close()
	return buf.Bytes()
}

func TestEnsureRedis(t *testing.T) {
	z := makeRedisZip(t)
	sum := sha256.Sum256(z)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rel/"+RedisAsset {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.Write(z)
	}))
	defer srv.Close()
	newMgr := func() *Manager {
		l, _ := paths.New(t.TempDir())
		l.EnsureBase()
		return New(Options{Layout: l})
	}

	// A wrong checksum installs nothing.
	bad := sum
	bad[0] ^= 1
	m := newMgr()
	if _, err := m.EnsureRedisFrom(context.Background(), srv.URL+"/rel", hex.EncodeToString(bad[:]), nil); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("bad checksum: %v", err)
	}
	if _, err := os.Stat(m.RedisDir(RedisVersion)); !os.IsNotExist(err) {
		t.Fatal("folder installed despite checksum mismatch")
	}

	m = newMgr()
	if _, ok := m.InstalledRedis(); ok {
		t.Fatal("installed before install")
	}
	var phases []string
	r, err := m.EnsureRedisFrom(context.Background(), srv.URL+"/rel/", strings.ToUpper(hex.EncodeToString(sum[:])), func(p Progress) {
		if len(phases) == 0 || phases[len(phases)-1] != p.Phase {
			phases = append(phases, p.Phase)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(phases, ",") != "download,verify,unpack,done" {
		t.Fatalf("phases %v", phases)
	}
	if r.Dir != filepath.Join(m.layout.ToolsDir(), "redis", RedisVersion) || r.Server != filepath.Join(r.Dir, "redis-server.exe") || r.CLI != filepath.Join(r.Dir, "redis-cli.exe") {
		t.Fatalf("paths %+v", r)
	}
	if b, _ := os.ReadFile(r.Server); string(b) != "fake redis-server.exe" {
		t.Fatalf("top folder not stripped: %q", b)
	}
	entries, _ := os.ReadDir(r.Dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	want := []string{markerName, "README.md", "msys-2.0.dll", "msys-ssl-3.dll", "redis-check-aof.exe", "redis-cli.exe", "redis-server.exe"}
	sort.Strings(want)
	if strings.Join(names, "|") != strings.Join(want, "|") {
		t.Fatalf("installed files %v, want %v", names, want)
	}
	mk, _ := readMarker(r.Dir)
	if mk.Tool != "redis" || mk.Digest != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("marker %+v", mk)
	}
	// Second call: no download.
	if _, err := m.EnsureRedisFrom(context.Background(), srv.URL+"/rel", hex.EncodeToString(sum[:]), nil); err != nil || hits.Load() != 2 {
		t.Fatalf("second ensure: %v, %d downloads", err, hits.Load())
	}
	// A missing DLL makes the install invalid.
	os.Remove(filepath.Join(r.Dir, "msys-2.0.dll"))
	if _, ok := m.InstalledRedis(); ok {
		t.Fatal("incomplete install accepted")
	}

	// EnsureRedis reads the source from Options.
	l, _ := paths.New(t.TempDir())
	l.EnsureBase()
	m = New(Options{Layout: l, RedisURL: srv.URL + "/rel/", RedisSHA256: hex.EncodeToString(sum[:])})
	if r, err := m.EnsureRedis(context.Background(), nil); err != nil || r.Dir != l.RedisDir(RedisVersion) {
		t.Fatalf("EnsureRedis with options: %+v %v", r, err)
	}
}

func TestRedisPins(t *testing.T) {
	if len(RedisSHA256) != 64 || strings.ToLower(RedisSHA256) != RedisSHA256 {
		t.Fatal("RedisSHA256 is not a lower-case SHA-256")
	}
	if DefaultRedisURL+"/"+RedisAsset != "https://github.com/redis-windows/redis-windows/releases/download/8.10.3/Redis-8.10.3-Windows-x64-msys2.zip" {
		t.Fatalf("pinned URL %s/%s", DefaultRedisURL, RedisAsset)
	}
}
