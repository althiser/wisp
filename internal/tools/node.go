package tools

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// NodeResolution says which Node version a project gets and why.
type NodeResolution struct {
	Version string // exact, with "v": "v26.13.1"
	Source  string // "site setting", ".nvmrc", "engines.node" or "newest LTS"
	Spec    string // the text that was resolved ("" for newest LTS)
}

// Node is an installed portable Node build.
type Node struct {
	Version string
	Dir     string // folder holding node.exe (put on PATH)
	Exe     string // node.exe
	NpmCLI  string // npm's CLI script, run as: node.exe <NpmCLI> ...
}

type nodeRelease struct {
	Version string          `json:"version"`
	LTS     json.RawMessage `json:"lts"`
	Files   []string        `json:"files"`

	v       version
	ltsName string // "" if not LTS
}

// ResolveNodeVersion picks the Node version for the project in projectDir:
// override (the site's Node setting) if set, else .nvmrc, else
// engines.node in package.json, else the newest LTS. An exact version
// (x.y.z) resolves without contacting nodejs.org.
func (m *Manager) ResolveNodeVersion(ctx context.Context, projectDir, override string) (NodeResolution, error) {
	if s := strings.TrimSpace(override); s != "" {
		v, err := m.resolveNodeSpec(ctx, s, false)
		if err != nil {
			return NodeResolution{}, fmt.Errorf("resolve Node version from site setting %q: %w", s, err)
		}
		return NodeResolution{Version: v, Source: "site setting", Spec: s}, nil
	}
	if b, err := os.ReadFile(filepath.Join(projectDir, ".nvmrc")); err == nil {
		if s := nvmrcSpec(string(b)); s != "" {
			v, err := m.resolveNodeSpec(ctx, s, false)
			if err != nil {
				return NodeResolution{}, fmt.Errorf("resolve Node version from .nvmrc %q: %w", s, err)
			}
			return NodeResolution{Version: v, Source: ".nvmrc", Spec: s}, nil
		}
	}
	if b, err := os.ReadFile(filepath.Join(projectDir, "package.json")); err == nil {
		var pkg struct {
			Engines map[string]string `json:"engines"`
		}
		if err := json.Unmarshal(b, &pkg); err != nil {
			return NodeResolution{}, fmt.Errorf("read package.json: %w", err)
		}
		if s := strings.TrimSpace(pkg.Engines["node"]); s != "" {
			v, err := m.resolveNodeSpec(ctx, s, true)
			if err != nil {
				return NodeResolution{}, fmt.Errorf("resolve Node version from engines.node %q: %w", s, err)
			}
			return NodeResolution{Version: v, Source: "engines.node", Spec: s}, nil
		}
	}
	v, err := m.resolveNodeSpec(ctx, "lts/*", false)
	if err != nil {
		return NodeResolution{}, fmt.Errorf("resolve newest LTS Node version: %w", err)
	}
	return NodeResolution{Version: v, Source: "newest LTS"}, nil
}

// nvmrcSpec returns the first meaningful token of an .nvmrc file.
func nvmrcSpec(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// resolveNodeSpec turns an nvm-style alias or a semver range into an exact
// version. With preferLTS, the newest LTS release that satisfies the range
// wins over a newer non-LTS one.
func (m *Manager) resolveNodeSpec(ctx context.Context, spec string, preferLTS bool) (string, error) {
	low := strings.ToLower(strings.TrimSpace(spec))
	if v, err := parseVersion(low); err == nil {
		return "v" + v.String(), nil
	}
	rels, err := m.nodeReleases(ctx)
	if err != nil {
		return "", err
	}
	pick := func(ok func(nodeRelease) bool) (string, bool) {
		for _, r := range rels { // newest first
			if ok(r) {
				return r.Version, true
			}
		}
		return "", false
	}
	var v string
	var found bool
	switch {
	case low == "lts/*" || low == "lts" || low == "lts/latest":
		v, found = pick(func(r nodeRelease) bool { return r.ltsName != "" })
	case strings.HasPrefix(low, "lts/"):
		name := strings.TrimPrefix(low, "lts/")
		v, found = pick(func(r nodeRelease) bool { return strings.EqualFold(r.ltsName, name) })
	case low == "node" || low == "latest" || low == "current" || low == "stable":
		v, found = pick(func(nodeRelease) bool { return true })
	default:
		rng, err := parseRange(low)
		if err != nil {
			return "", err
		}
		if preferLTS {
			v, found = pick(func(r nodeRelease) bool { return r.ltsName != "" && rng.match(r.v) })
		}
		if !found {
			v, found = pick(func(r nodeRelease) bool { return rng.match(r.v) })
		}
	}
	if !found {
		return "", fmt.Errorf("no Node release for Windows x64 matches %q", spec)
	}
	return v, nil
}

// nodeReleases returns win-x64 releases, newest first, from a cache, the
// network, or (if the network fails) the last saved index.
func (m *Manager) nodeReleases(ctx context.Context) ([]nodeRelease, error) {
	m.mu.Lock()
	if m.index != nil && time.Since(m.indexAt) < m.indexTTL {
		rels := m.index
		m.mu.Unlock()
		return rels, nil
	}
	m.mu.Unlock()

	cacheFile := filepath.Join(m.layout.ToolsDir(), "node", "index.json")
	var raw []nodeRelease
	url := m.nodeDist + "/index.json"
	ferr := m.getJSON(ctx, url, "application/json", 64<<20, &raw)
	if ferr == nil {
		if b, err := json.Marshal(raw); err == nil {
			os.MkdirAll(filepath.Dir(cacheFile), 0o755)
			writeFileAtomic(cacheFile, b)
		}
	} else {
		b, err := os.ReadFile(cacheFile)
		if err != nil || json.Unmarshal(b, &raw) != nil {
			m.mu.Lock()
			stale := m.index
			m.mu.Unlock()
			if stale != nil {
				m.log.Warn("Node release index unavailable; using cached copy", "err", ferr)
				return stale, nil
			}
			return nil, fmt.Errorf("fetch Node release index: %w", ferr)
		}
		m.log.Warn("Node release index unavailable; using saved copy", "err", ferr, "file", cacheFile)
	}
	rels := make([]nodeRelease, 0, len(raw))
	for _, r := range raw {
		v, err := parseVersion(r.Version)
		if err != nil || !contains(r.Files, "win-x64-zip") {
			continue
		}
		r.v = v
		var name string
		if json.Unmarshal(r.LTS, &name) == nil {
			r.ltsName = name
		}
		rels = append(rels, r)
	}
	sort.SliceStable(rels, func(i, j int) bool { return rels[j].v.less(rels[i].v) })
	m.mu.Lock()
	m.index, m.indexAt = rels, time.Now()
	m.mu.Unlock()
	return rels, nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func normaliseNodeVersion(version string) (string, error) {
	v, err := parseVersion(version)
	if err != nil {
		return "", fmt.Errorf("node version %q: %w", version, err)
	}
	return "v" + v.String(), nil
}

// InstalledNode returns the installed build of version, if present.
func (m *Manager) InstalledNode(version string) (Node, bool) {
	v, err := normaliseNodeVersion(version)
	if err != nil {
		return Node{}, false
	}
	dir := m.layout.NodeDir(v)
	if _, ok := readMarker(dir); !ok {
		return Node{}, false
	}
	exe := filepath.Join(dir, "node.exe")
	if _, err := os.Stat(exe); err != nil {
		return Node{}, false
	}
	n := Node{Version: v, Dir: dir, Exe: exe}
	n.NpmCLI, _ = NpmCLI(dir)
	return n, true
}

// EnsureNode installs version (exact, e.g. "v26.13.1") into tools/node if it
// is not there yet: download the win-x64 zip, verify it against
// SHASUMS256.txt, unpack into staging, rename into place. Concurrent callers
// share one download.
func (m *Manager) EnsureNode(ctx context.Context, version string, progress ProgressFunc) (Node, error) {
	v, err := normaliseNodeVersion(version)
	if err != nil {
		return Node{}, err
	}
	if n, ok := m.InstalledNode(v); ok {
		return n, nil
	}
	err = m.do(ctx, "node@"+v, progress, func(report ProgressFunc) error {
		if _, ok := m.InstalledNode(v); ok {
			return nil
		}
		return m.installNode(ctx, v, report)
	})
	if err != nil {
		return Node{}, fmt.Errorf("install Node %s: %w", v, err)
	}
	n, ok := m.InstalledNode(v)
	if !ok {
		return Node{}, fmt.Errorf("install Node %s: not present after install", v)
	}
	return n, nil
}

func (m *Manager) installNode(ctx context.Context, v string, report ProgressFunc) error {
	file := "node-" + v + "-win-x64.zip"
	base := m.nodeDist + "/" + v + "/"
	p := Progress{Tool: "node", Version: v}

	want, err := m.nodeChecksum(ctx, base+"SHASUMS256.txt", file)
	if err != nil {
		return err
	}
	staging, err := m.newStaging("node-" + v)
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	zipPath := filepath.Join(staging, file)
	h := sha256.New()
	if err := m.download(ctx, base+file, zipPath, h, report, p); err != nil {
		return err
	}
	p.Phase = PhaseVerify
	report(p)
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return fmt.Errorf("checksum mismatch for %s: got %s, SHASUMS256.txt says %s", file, got, want)
	}
	p.Phase = PhaseUnpack
	report(p)
	mk := marker{Tool: "node", Version: v, Source: base + file, Digest: "sha256:" + got, InstalledAt: time.Now().UTC()}
	if err := install(staging, m.layout.NodeDir(v), mk, func(dir string) error {
		if err := unzipStrip(zipPath, dir); err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(dir, "node.exe")); err != nil {
			return fmt.Errorf("%s has no node.exe", file)
		}
		return nil
	}); err != nil {
		return err
	}
	p.Phase = PhaseDone
	report(p)
	m.log.Info("installed Node", "version", v, "dir", m.layout.NodeDir(v))
	return nil
}

func (m *Manager) nodeChecksum(ctx context.Context, url, file string) (string, error) {
	resp, err := m.get(ctx, url, "")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == file {
			if _, err := hex.DecodeString(f[0]); err != nil || len(f[0]) != 64 {
				return "", fmt.Errorf("bad checksum line for %s in %s", file, url)
			}
			return strings.ToLower(f[0]), nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("read %s: %w", url, err)
	}
	return "", fmt.Errorf("%s has no checksum for %s", url, file)
}

// NpmCLI returns the path of npm's CLI script inside a portable Node folder.
// Run it as node.exe <path> <args>; never through npm.cmd.
func NpmCLI(nodeDir string) (string, error) {
	p := filepath.Join(nodeDir, "node_modules", "npm", "bin", "npm-cli.js")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("npm not found in %s: %w", nodeDir, err)
	}
	return p, nil
}

func writeFileAtomic(path string, b []byte) error {
	tmp := fmt.Sprintf("%s.%d.tmp", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
