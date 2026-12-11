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
	"strings"
	"sync/atomic"
	"testing"

	"nextserver/internal/paths"
)

func makePostgresZip(t *testing.T) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	top := "postgresql-" + PostgresVersion + "-x86_64-pc-windows-msvc/"
	for _, exe := range postgresTools {
		w, _ := zw.Create(top + "bin/" + exe)
		w.Write([]byte("fake " + exe))
	}
	w, _ := zw.Create(top + "share/postgres.bki")
	w.Write([]byte("bki"))
	zw.Close()
	return buf.Bytes()
}

func TestEnsurePostgres(t *testing.T) {
	z := makePostgresZip(t)
	sum := sha256.Sum256(z)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rel/"+PostgresAsset {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.Write(z)
	}))
	defer srv.Close()
	newMgr := func(sha string) (*Manager, paths.Layout) {
		l, _ := paths.New(t.TempDir())
		l.EnsureBase()
		return New(Options{Layout: l, PostgresURL: srv.URL + "/rel", PostgresSHA256: sha}), l
	}

	// A wrong checksum installs nothing.
	bad := sum
	bad[0] ^= 1
	m, l := newMgr(hex.EncodeToString(bad[:]))
	if _, err := m.EnsurePostgres(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("bad checksum: %v", err)
	}
	if _, err := os.Stat(l.PostgresDir(PostgresVersion)); !os.IsNotExist(err) {
		t.Fatal("folder installed despite checksum mismatch")
	}

	m, l = newMgr(hex.EncodeToString(sum[:]))
	if _, ok := m.InstalledPostgres(); ok {
		t.Fatal("installed before install")
	}
	var phases []string
	p, err := m.EnsurePostgres(context.Background(), func(p Progress) {
		if len(phases) == 0 || phases[len(phases)-1] != p.Phase {
			phases = append(phases, p.Phase)
		}
		if p.Phase == PhaseDownload && p.Total != int64(len(z)) && p.Total != PostgresZipBytes {
			t.Errorf("total %d", p.Total)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(phases, ",") != "download,verify,unpack,done" {
		t.Fatalf("phases %v", phases)
	}
	if p.Bin != filepath.Join(l.PostgresDir(PostgresVersion), "bin") || p.Exe("psql") != filepath.Join(p.Bin, "psql.exe") {
		t.Fatalf("paths %+v", p)
	}
	if b, _ := os.ReadFile(p.Exe("postgres")); string(b) != "fake postgres.exe" {
		t.Fatalf("top folder not stripped: %q", b)
	}
	// Second call: no download.
	if _, err := m.EnsurePostgres(context.Background(), nil); err != nil || hits.Load() != 2 {
		t.Fatalf("second ensure: %v, %d downloads", err, hits.Load())
	}
	// A missing program makes the install invalid.
	os.Remove(p.Exe("pg_ctl"))
	if _, ok := m.InstalledPostgres(); ok {
		t.Fatal("incomplete install accepted")
	}
}
