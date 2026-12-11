package postgres

import (
	"archive/zip"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Extension packs (SPEC section 22). A pack is a checksummed Windows build
// of one extension version for one PostgreSQL major version. The list is
// embedded (packs.json) like the pinned tools; a pack is listed only after
// its spike passed (spikes/s11-extension-packs/RESULT.md).

//go:embed packs.json
var packsJSON []byte

// Pack is one extension pack.
type Pack struct {
	ID        string   `json:"id"`        // e.g. "timescaledb-2.32.1-pg18"
	Name      string   `json:"name"`      // "TimescaleDB"
	Extension string   `json:"extension"` // the extension CREATE EXTENSION makes
	Provides  []string `json:"provides"`  // every extension the pack's files bring
	Version   string   `json:"version"`
	PGMajor   int      `json:"pgMajor"`
	URL       string   `json:"url"`
	SHA256    string   `json:"sha256"`
	Size      int64    `json:"size"`
	// Strip is the zip's top folder ("x/"), removed from every name.
	Strip string      `json:"strip"`
	Files []PackFiles `json:"files"`
	// Preload is the library the server must load at start
	// (shared_preload_libraries), "" for none.
	Preload string `json:"preload"`
	// PreRestore runs in a new database before pg_restore, PostRestore
	// after it.
	PreRestore  []string    `json:"preRestore"`
	PostRestore []string    `json:"postRestore"`
	License     PackLicense `json:"license"`
	Spike       string      `json:"spike"`
}

// PackFiles maps part of the zip into the PostgreSQL build: the files under
// From (after Strip; "" is the top) whose base name matches one of Include
// (all when empty) and none of Exclude go to To (a folder of the build,
// slash-separated), keeping their sub-folders unless Flat (then only From's
// own files are taken).
type PackFiles struct {
	From    string   `json:"from"`
	To      string   `json:"to"`
	Include []string `json:"include"`
	Exclude []string `json:"exclude"`
	Flat    bool     `json:"flat"`
}

// PackLicense is shown before a pack is installed.
type PackLicense struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Summary string `json:"summary"`
}

// EmbeddedPacks returns the embedded pack list.
func EmbeddedPacks() []Pack {
	var out []Pack
	if err := json.Unmarshal(packsJSON, &out); err != nil {
		panic("postgres: packs.json: " + err.Error())
	}
	return out
}

// provides reports whether the pack brings extension ext.
func (p Pack) provides(ext string) bool {
	ext = strings.ToLower(ext)
	if strings.EqualFold(p.Extension, ext) {
		return true
	}
	for _, e := range p.Provides {
		if strings.EqualFold(e, ext) {
			return true
		}
	}
	return false
}

// packFor returns the pack that brings ext for a major version (the newest
// version when there are several).
func packFor(packs []Pack, ext string, major int) (Pack, bool) {
	var best Pack
	found := false
	for _, p := range packs {
		if p.PGMajor == major && p.provides(ext) && (!found || p.Version > best.Version) {
			best, found = p, true
		}
	}
	return best, found
}

func packByID(packs []Pack, id string) (Pack, bool) {
	for _, p := range packs {
		if p.ID == id {
			return p, true
		}
	}
	return Pack{}, false
}

// majorsWith lists the majors that have a pack for ext, newest first.
func majorsWith(packs []Pack, ext string) []int {
	seen := map[int]bool{}
	var out []int
	for _, p := range packs {
		if p.provides(ext) && !seen[p.PGMajor] {
			seen[p.PGMajor] = true
			out = append(out, p.PGMajor)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(out)))
	return out
}

// PackFinder answers whether an extension pack exists for an extension and
// a PostgreSQL major version (the requirements check of SPEC section 21).
// Its zero value uses the embedded list.
type PackFinder struct {
	// Packs replaces the embedded list (tests).
	Packs []Pack
}

// Find reports whether a pack brings ext for pgMajor, and its name (the
// pack ID, e.g. "timescaledb-2.32.1-pg18"); name is "" when there is none.
func (f PackFinder) Find(ext string, pgMajor int) (available bool, name string) {
	packs := f.Packs
	if packs == nil {
		packs = EmbeddedPacks()
	}
	p, ok := packFor(packs, ext, pgMajor)
	if !ok {
		return false, ""
	}
	return true, p.ID
}

// matches reports whether name is taken by r.
func (r PackFiles) matches(name string) bool {
	base := path.Base(name)
	for _, x := range r.Exclude {
		if strings.EqualFold(x, base) {
			return false
		}
	}
	if len(r.Include) == 0 {
		return true
	}
	for _, g := range r.Include {
		if ok, _ := path.Match(strings.ToLower(g), strings.ToLower(base)); ok {
			return true
		}
	}
	return false
}

// target returns where a zip member goes inside the build (slash path), or
// "" when the pack does not take it.
func (p Pack) target(member string) string {
	name := strings.ReplaceAll(member, `\`, "/")
	if p.Strip != "" {
		var ok bool
		if name, ok = strings.CutPrefix(name, p.Strip); !ok {
			return ""
		}
	}
	if name == "" || strings.HasSuffix(name, "/") || strings.Contains(name, ":") || strings.HasPrefix(name, "/") {
		return ""
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return ""
		}
	}
	for _, r := range p.Files {
		rest, ok := strings.CutPrefix(name, r.From)
		if !ok || rest == "" {
			continue
		}
		if r.Flat && strings.Contains(rest, "/") {
			continue
		}
		if !r.matches(rest) {
			continue
		}
		return path.Join(r.To, rest)
	}
	return ""
}

// unpackPack extracts the files the pack takes from its zip into dir,
// laid out as they go into the build (dir\lib\..., dir\share\extension\...).
// It refuses unsafe names and returns the files written (slash paths).
func unpackPack(p Pack, zipPath, dir string) ([]string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", filepath.Base(zipPath), err)
	}
	defer zr.Close()
	var out []string
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		t := p.target(f.Name)
		if t == "" {
			continue
		}
		clean := path.Clean(t)
		if strings.HasPrefix(clean, "../") || clean == ".." || strings.HasPrefix(clean, "/") || strings.Contains(clean, ":") {
			return nil, fmt.Errorf("unsafe name %q in %s", f.Name, filepath.Base(zipPath))
		}
		dst := filepath.Join(dir, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		w, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			r.Close()
			return nil, err
		}
		_, cerr := io.Copy(w, r)
		r.Close()
		if err := w.Close(); cerr == nil {
			cerr = err
		}
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, clean)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s has none of the pack's files", filepath.Base(zipPath))
	}
	sort.Strings(out)
	return out, nil
}

// applyPackFiles copies the unpacked pack in src into the PostgreSQL build
// at buildDir. A file the build already has is never replaced (PostGIS
// bundles an older OpenSSL than the build's; spike S11). It returns how
// many files it copied.
func applyPackFiles(src, buildDir string) (int, error) {
	n := 0
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() == packMarker {
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		dst := filepath.Join(buildDir, rel)
		if _, err := os.Stat(dst); err == nil {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := copyPlain(p, dst); err != nil {
			return err
		}
		n++
		return nil
	})
	return n, err
}

func copyPlain(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".partial"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// packMarker is written last into an unpacked pack's folder.
const packMarker = ".nextserver-pack.json"
