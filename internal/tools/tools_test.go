package tools

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"nextserver/internal/paths"
)

func TestRanges(t *testing.T) {
	cases := []struct {
		rng string
		yes []string
		no  []string
	}{
		{">=18", []string{"18.0.0", "26.1.0"}, []string{"17.9.9"}},
		{">=18 <23", []string{"22.11.0"}, []string{"23.0.0", "16.0.0"}},
		{"^20.9.0", []string{"20.9.0", "20.18.1"}, []string{"21.0.0", "20.8.9"}},
		{"^0.2.3", []string{"0.2.9"}, []string{"0.3.0"}},
		{"~20.1", []string{"20.1.5"}, []string{"20.2.0"}},
		{"~20", []string{"20.9.0"}, []string{"21.0.0"}},
		{"20.x", []string{"20.0.0", "20.99.0"}, []string{"21.0.0"}},
		{"22", []string{"22.3.1"}, []string{"23.0.0"}},
		{"18 || 20", []string{"18.1.0", "20.2.0"}, []string{"19.0.0"}},
		{"18 - 20", []string{"18.0.0", "20.9.9"}, []string{"21.0.0"}},
		{">20", []string{"21.0.0"}, []string{"20.9.0"}},
		{"<=20", []string{"20.9.0"}, []string{"21.0.0"}},
		{">= 18.17.0", []string{"18.17.0"}, []string{"18.16.9"}},
		{"*", []string{"1.0.0"}, nil},
		{"v24.1.0", []string{"24.1.0"}, []string{"24.1.1"}},
	}
	for _, c := range cases {
		r, err := parseRange(c.rng)
		if err != nil {
			t.Errorf("%q: %v", c.rng, err)
			continue
		}
		for _, s := range c.yes {
			v, _ := parseVersion(s)
			if !r.match(v) {
				t.Errorf("%q should match %s", c.rng, s)
			}
		}
		for _, s := range c.no {
			v, _ := parseVersion(s)
			if r.match(v) {
				t.Errorf("%q should not match %s", c.rng, s)
			}
		}
	}
	for _, bad := range []string{"abc", "1.2.3.4", ">=x1"} {
		if _, err := parseRange(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// ---- fixture servers ----

type fixture struct {
	srv       *httptest.Server
	requests  atomic.Int64
	zipBytes  map[string][]byte // version -> zip
	badSum    bool
	npm       map[string]npmPkg // "name@version"
	integrity string            // override for @pnpm/exe.win32-x64@12.18.0
	tarballAt string            // override tarball URL, same package
}

type npmPkg struct {
	tgz      []byte
	optional map[string]string
}

func makeNodeZip(t *testing.T, v string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	top := "node-" + v + "-win-x64/"
	for name, body := range map[string]string{
		top + "node.exe":                        "fake node " + v,
		top + "node_modules/npm/bin/npm-cli.js": "// npm",
		top + "node_modules/npm/package.json":   `{"name":"npm"}`,
		top + "LICENSE":                         "MIT",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	zw.Close()
	return buf.Bytes()
}

func makeTgz(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{zipBytes: map[string][]byte{}}
	for _, v := range []string{"v26.13.1", "v24.11.0", "v25.2.1", "v22.21.0"} {
		f.zipBytes[v] = makeNodeZip(t, v)
	}
	pkg := func(id string, optional map[string]string, files map[string]string) {
		f.npm[id] = npmPkg{tgz: makeTgz(t, files), optional: optional}
	}
	f.npm = map[string]npmPkg{}
	// pnpm 12: native exe; @pnpm/exe adds node-gyp and wrappers.
	pkg("@pnpm/exe@12.18.0", map[string]string{"@pnpm/exe.linux-x64": "12.18.0", "@pnpm/exe.win32-x64": "12.18.0"}, map[string]string{
		"package/package.json": `{"name":"@pnpm/exe"}`, "package/pnpm": "placeholder", "package/dist/node-gyp-bin/node-gyp.cmd": "@echo off"})
	pkg("@pnpm/exe.win32-x64@12.18.0", nil, map[string]string{"package/pnpm.exe": "fake pnpm", "package/package.json": `{"name":"@pnpm/exe.win32-x64"}`, "package/LICENSE": "MIT"})
	// pnpm 11: the exe loads dist/pnpm.mjs, which only @pnpm/exe has.
	pkg("@pnpm/exe@11.10.0", map[string]string{"@pnpm/win-x64": "11.10.0", "@pnpm/linux-x64": "11.10.0"}, map[string]string{
		"package/package.json": `{"name":"@pnpm/exe"}`, "package/pnpm": "This file intentionally left blank",
		"package/dist/pnpm.mjs": "// pnpm 11", "package/dist/node_modules/semver/index.js": "// semver"})
	pkg("@pnpm/win-x64@11.10.0", nil, map[string]string{"package/pnpm.exe": "fake pnpm 11", "package/package.json": `{"name":"@pnpm/win-x64"}`, "package/README.md": "x"})
	// pnpm 9: self-contained exe; @pnpm/exe holds only shims.
	pkg("@pnpm/exe@9.15.9", map[string]string{"@pnpm/win-x64": "9.15.9"}, map[string]string{
		"package/package.json": `{"name":"@pnpm/exe"}`, "package/pnpm": "This file intentionally left blank", "package/setup.js": "//"})
	pkg("@pnpm/win-x64@9.15.9", nil, map[string]string{"package/pnpm.exe": "fake pnpm 9", "package/package.json": `{"name":"@pnpm/win-x64"}`})
	// Unknown layouts.
	pkg("@pnpm/exe@13.0.0", map[string]string{"@pnpm/exe.win32-x64": "13.0.0"}, map[string]string{"package/package.json": "{}"})
	pkg("@pnpm/exe.win32-x64@13.0.0", nil, map[string]string{"package/pnpm.exe": "x", "package/package.json": "{}", "package/pnpm.dll": "x"})
	pkg("@pnpm/exe@14.0.0", map[string]string{"@pnpm/exe.linux-x64": "14.0.0"}, map[string]string{"package/package.json": "{}"})
	pkg("@pnpm/exe@15.0.0", map[string]string{"@pnpm/exe.win32-x64": "15.0.1"}, map[string]string{"package/package.json": "{}"})
	mux := http.NewServeMux()
	mux.HandleFunc("/dist/index.json", func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		json.NewEncoder(w).Encode([]map[string]any{
			{"version": "v26.13.1", "lts": "Lithium", "files": []string{"win-x64-zip", "linux-x64"}},
			{"version": "v25.2.1", "lts": false, "files": []string{"win-x64-zip"}},
			{"version": "v27.0.0", "lts": false, "files": []string{"linux-x64"}}, // no Windows build
			{"version": "v24.11.0", "lts": "Krypton", "files": []string{"win-x64-zip"}},
			{"version": "v22.21.0", "lts": "Jod", "files": []string{"win-x64-zip"}},
		})
	})
	mux.HandleFunc("/dist/", func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/dist/"), "/")
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		v, file := parts[0], parts[1]
		z, ok := f.zipBytes[v]
		if !ok {
			http.NotFound(w, r)
			return
		}
		switch file {
		case "SHASUMS256.txt":
			sum := sha256.Sum256(z)
			if f.badSum {
				sum[0] ^= 1
			}
			fmt.Fprintf(w, "%s  node-%s-x64.msi\n%s  node-%s-win-x64.zip\n", strings.Repeat("0", 64), v, hex.EncodeToString(sum[:]), v)
		case "node-" + v + "-win-x64.zip":
			w.Header().Set("Content-Length", fmt.Sprint(len(z)))
			w.Write(z)
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/npm/", func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		rest := strings.TrimPrefix(r.URL.Path, "/npm/")
		if name, file, ok := strings.Cut(rest, "/-/"); ok { // tarball
			p, ok := f.npm[name+"@"+strings.TrimSuffix(file, ".tgz")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Write(p.tgz)
			return
		}
		i := strings.LastIndex(rest, "/")
		if i < 0 {
			http.NotFound(w, r)
			return
		}
		name, ver := rest[:i], rest[i+1:]
		p, ok := f.npm[name+"@"+ver]
		if !ok {
			http.NotFound(w, r)
			return
		}
		sum := sha512.Sum512(p.tgz)
		integrity := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
		tarball := f.srv.URL + "/npm/" + name + "/-/" + ver + ".tgz"
		if name+"@"+ver == "@pnpm/exe.win32-x64@12.18.0" {
			if f.integrity != "" {
				integrity = f.integrity
			}
			if f.tarballAt != "" {
				tarball = f.tarballAt
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"name": name, "version": ver, "optionalDependencies": p.optional,
			"dist": map[string]any{"tarball": tarball, "integrity": integrity}})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func newManager(t *testing.T, f *fixture) (*Manager, paths.Layout) {
	l, _ := paths.New(t.TempDir())
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	return New(Options{Layout: l, NodeDistURL: f.srv.URL + "/dist", NpmRegistryURL: f.srv.URL + "/npm"}), l
}

func writeProject(t *testing.T, files map[string]string) string {
	dir := t.TempDir()
	for name, body := range files {
		os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)
	}
	return dir
}

func TestResolveNodeVersion(t *testing.T) {
	f := newFixture(t)
	m, _ := newManager(t, f)
	ctx := context.Background()
	cases := []struct {
		files    map[string]string
		override string
		want     string
		source   string
	}{
		{nil, "", "v26.13.1", "newest LTS"},
		{nil, "22", "v22.21.0", "site setting"},
		{map[string]string{".nvmrc": "lts/krypton\n"}, "", "v24.11.0", ".nvmrc"},
		{map[string]string{".nvmrc": "# pinned\nv24\n"}, "", "v24.11.0", ".nvmrc"},
		{map[string]string{".nvmrc": "lts/*"}, "", "v26.13.1", ".nvmrc"},
		{map[string]string{".nvmrc": "node"}, "", "v26.13.1", ".nvmrc"},
		{map[string]string{".nvmrc": "25"}, "", "v25.2.1", ".nvmrc"},
		{map[string]string{"package.json": `{"engines":{"node":">=20"}}`}, "", "v26.13.1", "engines.node"},
		// LTS preferred over the newer non-LTS 25.x for a range.
		{map[string]string{"package.json": `{"engines":{"node":">=24 <26"}}`}, "", "v24.11.0", "engines.node"},
		{map[string]string{"package.json": `{"engines":{"node":"^25.0.0"}}`}, "", "v25.2.1", "engines.node"},
		{map[string]string{".nvmrc": "22", "package.json": `{"engines":{"node":">=24"}}`}, "", "v22.21.0", ".nvmrc"},
	}
	for i, c := range cases {
		dir := writeProject(t, c.files)
		got, err := m.ResolveNodeVersion(ctx, dir, c.override)
		if err != nil {
			t.Errorf("case %d: %v", i, err)
			continue
		}
		if got.Version != c.want || got.Source != c.source {
			t.Errorf("case %d: got %+v, want %s from %s", i, got, c.want, c.source)
		}
	}
	if _, err := m.ResolveNodeVersion(ctx, writeProject(t, map[string]string{".nvmrc": "27"}), ""); err == nil {
		t.Error("27 has no Windows build, should fail")
	}
	// Exact versions need no network.
	f.srv.Close()
	m2, _ := newManager(t, f)
	got, err := m2.ResolveNodeVersion(ctx, writeProject(t, map[string]string{".nvmrc": "v20.1.2"}), "")
	if err != nil || got.Version != "v20.1.2" {
		t.Fatalf("exact offline: %+v %v", got, err)
	}
}

func TestIndexOfflineFallback(t *testing.T) {
	f := newFixture(t)
	l, _ := paths.New(t.TempDir())
	l.EnsureBase()
	m := New(Options{Layout: l, NodeDistURL: f.srv.URL + "/dist"})
	if _, err := m.ResolveNodeVersion(context.Background(), t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	f.srv.Close()
	m2 := New(Options{Layout: l, NodeDistURL: f.srv.URL + "/dist"}) // fresh memory cache
	got, err := m2.ResolveNodeVersion(context.Background(), t.TempDir(), "")
	if err != nil || got.Version != "v26.13.1" {
		t.Fatalf("saved index not used: %+v %v", got, err)
	}
}

func TestEnsureNodeConcurrentIdempotent(t *testing.T) {
	f := newFixture(t)
	m, l := newManager(t, f)
	ctx := context.Background()
	var phases sync.Map
	var wg sync.WaitGroup
	errs := make([]error, 6)
	nodes := make([]Node, 6)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			nodes[i], errs[i] = m.EnsureNode(ctx, "26.13.1", func(p Progress) { phases.Store(p.Phase, true) })
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
		if nodes[i].Version != "v26.13.1" || nodes[i].Exe != filepath.Join(l.NodeDir("v26.13.1"), "node.exe") {
			t.Fatalf("caller %d: %+v", i, nodes[i])
		}
	}
	if b, _ := os.ReadFile(nodes[0].Exe); string(b) != "fake node v26.13.1" {
		t.Fatalf("node.exe content %q", b)
	}
	if nodes[0].NpmCLI == "" {
		t.Fatal("npm CLI not found")
	}
	if n := f.requests.Load(); n != 2 { // SHASUMS256.txt + zip, once
		t.Fatalf("%d requests, want 2 (one shared download)", n)
	}
	for _, ph := range []string{PhaseDownload, PhaseVerify, PhaseUnpack, PhaseDone} {
		if _, ok := phases.Load(ph); !ok {
			t.Errorf("no %s progress event", ph)
		}
	}
	if _, err := m.EnsureNode(ctx, "v26.13.1", nil); err != nil || f.requests.Load() != 2 {
		t.Fatalf("second call downloaded again: %v, %d requests", err, f.requests.Load())
	}
	if left, _ := os.ReadDir(l.StagingDir()); len(left) != 0 {
		t.Fatalf("staging not cleaned: %d entries", len(left))
	}
}

func TestEnsureNodeChecksumMismatch(t *testing.T) {
	f := newFixture(t)
	f.badSum = true
	m, l := newManager(t, f)
	if _, err := m.EnsureNode(context.Background(), "v24.11.0", nil); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("want checksum error, got %v", err)
	}
	if _, err := os.Stat(l.NodeDir("v24.11.0")); !os.IsNotExist(err) {
		t.Fatal("node folder exists after a failed verify")
	}
	if left, _ := os.ReadDir(l.StagingDir()); len(left) != 0 {
		t.Fatal("staging not cleaned")
	}
	// A folder without the marker is not trusted.
	os.MkdirAll(l.NodeDir("v22.21.0"), 0o755)
	os.WriteFile(filepath.Join(l.NodeDir("v22.21.0"), "node.exe"), []byte("planted"), 0o644)
	if _, ok := m.InstalledNode("v22.21.0"); ok {
		t.Fatal("unmarked folder accepted")
	}
	f.badSum = false
	n, err := m.EnsureNode(context.Background(), "v22.21.0", nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(n.Exe); string(b) != "fake node v22.21.0" {
		t.Fatalf("planted file kept: %q", b)
	}
}

func TestEnsurePnpm(t *testing.T) {
	f := newFixture(t)
	m, l := newManager(t, f)
	p, err := m.EnsurePnpm(context.Background(), "12.18.0", nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Exe != filepath.Join(l.PnpmDir("12.18.0"), "pnpm.exe") {
		t.Fatalf("%+v", p)
	}
	if b, _ := os.ReadFile(p.Exe); string(b) != "fake pnpm" {
		t.Fatalf("pnpm.exe %q", b)
	}
	// The whole @pnpm/exe package is there, and its "pnpm" placeholder is
	// the binary now.
	for name, want := range map[string]string{"dist/node-gyp-bin/node-gyp.cmd": "@echo off", "pnpm": "fake pnpm"} {
		if b, err := os.ReadFile(filepath.Join(p.Dir, name)); err != nil || string(b) != want {
			t.Errorf("%s: %q %v", name, b, err)
		}
	}
	if _, err := os.Stat(filepath.Join(p.Dir, "LICENSE")); err == nil {
		t.Error("platform package metadata copied")
	}
	mk, _ := readMarker(p.Dir)
	if mk.Layout != pnpmLayout || len(mk.Packages) != 2 {
		t.Errorf("marker %+v", mk)
	}
	if _, err := m.EnsurePnpm(context.Background(), "12.18", nil); err == nil {
		t.Fatal("inexact version accepted")
	}
}

// TestPnpmLayouts installs each packaging pnpm has used (fake tarballs
// shaped like the real ones; see the table in pnpm.go).
func TestPnpmLayouts(t *testing.T) {
	f := newFixture(t)
	m, _ := newManager(t, f)
	ctx := context.Background()
	cases := []struct {
		version string
		exe     string
		files   []string // must exist beside pnpm.exe
	}{
		{"9.15.9", "fake pnpm 9", []string{"setup.js", "pnpm"}},
		{"11.10.0", "fake pnpm 11", []string{"dist/pnpm.mjs", "dist/node_modules/semver/index.js", "pnpm"}},
		{"12.18.0", "fake pnpm", []string{"dist/node-gyp-bin/node-gyp.cmd"}},
	}
	for _, c := range cases {
		p, err := m.EnsurePnpm(ctx, c.version, nil)
		if err != nil {
			t.Errorf("%s: %v", c.version, err)
			continue
		}
		if b, _ := os.ReadFile(p.Exe); string(b) != c.exe {
			t.Errorf("%s: pnpm.exe %q", c.version, b)
		}
		for _, name := range c.files {
			if _, err := os.Stat(filepath.Join(p.Dir, filepath.FromSlash(name))); err != nil {
				t.Errorf("%s: %v", c.version, err)
			}
		}
	}
	for v, want := range map[string]string{
		"13.0.0": "ships files besides pnpm.exe (pnpm.dll)",
		"14.0.0": "names no Windows x64 package",
		"15.0.0": "expected the same version",
	} {
		if _, err := m.EnsurePnpm(ctx, v, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", v, want, err)
		}
		if _, ok := m.InstalledPnpm(v); ok {
			t.Errorf("%s installed", v)
		}
	}
}

// TestPnpmOldFolderReplaced: a folder from the old installer (pnpm.exe only,
// marker without a layout) is not reused, and RemovePnpm deletes a folder.
func TestPnpmOldFolderReplaced(t *testing.T) {
	f := newFixture(t)
	m, l := newManager(t, f)
	dir := l.PnpmDir("11.10.0")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "pnpm.exe"), []byte("old"), 0o755)
	os.WriteFile(filepath.Join(dir, markerName), []byte(`{"tool":"pnpm","version":"11.10.0"}`), 0o644)
	if _, ok := m.InstalledPnpm("11.10.0"); ok {
		t.Fatal("old folder counted as installed")
	}
	p, err := m.EnsurePnpm(context.Background(), "11.10.0", nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p.Exe); string(b) != "fake pnpm 11" {
		t.Fatalf("pnpm.exe %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "dist", "pnpm.mjs")); err != nil {
		t.Fatal(err)
	}
	if err := m.RemovePnpm("11.10.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("folder still there: %v", err)
	}
	if err := m.RemovePnpm("11.10.0"); err != nil {
		t.Fatalf("removing a missing folder: %v", err)
	}
}

func TestEnsurePnpmIntegrityAndOrigin(t *testing.T) {
	f := newFixture(t)
	good := f.integrity
	sum := sha512.Sum512([]byte("other"))
	f.integrity = "sha1-abc sha512-" + base64.StdEncoding.EncodeToString(sum[:])
	m, l := newManager(t, f)
	if _, err := m.EnsurePnpm(context.Background(), "12.18.0", nil); err == nil || !strings.Contains(err.Error(), "integrity mismatch") {
		t.Fatalf("want integrity error, got %v", err)
	}
	if _, err := os.Stat(l.PnpmDir("12.18.0")); !os.IsNotExist(err) {
		t.Fatal("pnpm installed despite bad integrity")
	}
	f.integrity = good
	f.tarballAt = "https://evil.example/pnpm.tgz"
	if _, err := m.EnsurePnpm(context.Background(), "12.18.0", nil); err == nil || !strings.Contains(err.Error(), "not on the registry") {
		t.Fatalf("want origin error, got %v", err)
	}
}

func TestDetectPackageManager(t *testing.T) {
	cases := []struct {
		files map[string]string
		want  PackageManager
		bad   bool
	}{
		{map[string]string{"package.json": `{"packageManager":"pnpm@12.17.0+sha512.abc"}`}, PackageManager{"pnpm", "12.17.0", "packageManager"}, false},
		{map[string]string{"package.json": `{}`, "pnpm-lock.yaml": ""}, PackageManager{"pnpm", DefaultPnpmVersion, "pnpm-lock.yaml"}, false},
		{map[string]string{"package.json": `{"packageManager":"npm@11.0.0"}`}, PackageManager{"npm", "", "packageManager"}, false},
		{map[string]string{"package.json": `{}`}, PackageManager{"npm", "", "no lockfile"}, false},
		{map[string]string{"package.json": `{"packageManager":"yarn@4.0.0"}`}, PackageManager{}, true},
		{map[string]string{"package.json": `{"packageManager":"pnpm@latest"}`}, PackageManager{}, true},
	}
	for i, c := range cases {
		got, err := DetectPackageManager(writeProject(t, c.files))
		if c.bad {
			if err == nil {
				t.Errorf("case %d: want error", i)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("case %d: got %+v %v, want %+v", i, got, err, c.want)
		}
	}
}

func TestArchiveTraversalRejected(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"../../evil.exe", "/abs", `C:\x`, "..", "a/../../b", `a\..\..\b`} {
		if _, err := safeJoin(dir, name); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
	if _, err := safeJoin(dir, "a/b/../c.txt"); err != nil {
		t.Errorf("inner .. rejected: %v", err)
	}
	tgz := makeTgz(t, map[string]string{"package/../../evil.txt": "x"})
	p := filepath.Join(dir, "a.tgz")
	os.WriteFile(p, tgz, 0o644)
	if err := untgzPackage(p, filepath.Join(dir, "out")); err == nil {
		t.Fatal("traversal tarball extracted")
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("node-v1-win-x64/../../evil.txt")
	w.Write([]byte("x"))
	zw.Close()
	zp := filepath.Join(dir, "a.zip")
	os.WriteFile(zp, buf.Bytes(), 0o644)
	if err := unzipStrip(zp, filepath.Join(dir, "zout")); err == nil {
		t.Fatal("traversal zip extracted")
	}
}
