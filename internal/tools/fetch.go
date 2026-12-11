package tools

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// markerName is written into every installed tool folder last, before the
// folder is renamed into place; a folder without it is never trusted.
const markerName = ".nextserver-install.json"

type marker struct {
	Tool        string    `json:"tool"`
	Version     string    `json:"version"`
	Source      string    `json:"source"`
	Digest      string    `json:"digest"`
	InstalledAt time.Time `json:"installedAt"`
	// Layout identifies how the folder was assembled (pnpm: pnpmLayout).
	Layout int `json:"layout,omitempty"`
	// Packages lists every tarball the folder was built from.
	Packages []markerPackage `json:"packages,omitempty"`
}

type markerPackage struct {
	Name      string `json:"name"` // name@version
	Tarball   string `json:"tarball"`
	Integrity string `json:"integrity"`
}

func readMarker(dir string) (marker, bool) {
	b, err := os.ReadFile(filepath.Join(dir, markerName))
	if err != nil {
		return marker{}, false
	}
	var m marker
	if json.Unmarshal(b, &m) != nil {
		return marker{}, false
	}
	return m, true
}

// flight de-duplicates concurrent installs of one tool version in this
// process; other processes are handled by the atomic rename.
type flight struct {
	done     chan struct{}
	err      error
	progress []ProgressFunc // guarded by Manager.mu
}

// do runs fn once per key; concurrent callers wait and share its error.
// Every caller's progress function receives the events.
func (m *Manager) do(ctx context.Context, key string, progress ProgressFunc, fn func(report ProgressFunc) error) error {
	m.mu.Lock()
	if f, ok := m.flights[key]; ok {
		if progress != nil {
			f.progress = append(f.progress, progress)
		}
		m.mu.Unlock()
		select {
		case <-f.done:
			return f.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f := &flight{done: make(chan struct{})}
	if progress != nil {
		f.progress = append(f.progress, progress)
	}
	m.flights[key] = f
	m.mu.Unlock()

	report := func(p Progress) {
		m.mu.Lock()
		fns := append([]ProgressFunc(nil), f.progress...)
		m.mu.Unlock()
		for _, fn := range fns {
			fn(p)
		}
	}
	f.err = fn(report)
	m.mu.Lock()
	delete(m.flights, key)
	m.mu.Unlock()
	close(f.done)
	return f.err
}

// newStaging makes a fresh folder under the layout's staging dir.
func (m *Manager) newStaging(name string) (string, error) {
	base := m.layout.StagingDir()
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", fmt.Errorf("create staging folder: %w", err)
	}
	var rnd [6]byte
	rand.Read(rnd[:])
	dir := filepath.Join(base, name+"-"+hex.EncodeToString(rnd[:]))
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", fmt.Errorf("create staging folder: %w", err)
	}
	return dir, nil
}

// removeToolDir deletes an installed tool folder, if present. It is first
// renamed into staging, so a half-deleted folder is never left in place.
func (m *Manager) removeToolDir(dir string) error {
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	}
	aside, err := m.newStaging("remove-" + filepath.Base(dir))
	if err != nil {
		return err
	}
	if err := os.Rename(dir, filepath.Join(aside, "old")); err != nil {
		os.Remove(aside)
		return fmt.Errorf("remove %s: %w", dir, err)
	}
	if err := os.RemoveAll(aside); err != nil {
		m.log.Warn("could not delete a removed tool folder", "dir", aside, "err", err)
	}
	return nil
}

// get performs a GET and returns the response for a 200, or an error.
func (m *Manager) get(ctx context.Context, url string, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "NextServer")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp, nil
}

// getJSON fetches url and decodes it into v (limit bytes at most).
func (m *Manager) getJSON(ctx context.Context, url, accept string, limit int64, v any) error {
	resp, err := m.get(ctx, url, accept)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(v); err != nil {
		return fmt.Errorf("decode %s: %w", url, err)
	}
	return nil
}

// download streams url into path, hashing with h, reporting progress.
func (m *Manager) download(ctx context.Context, url, path string, h hash.Hash, report ProgressFunc, p Progress) error {
	resp, err := m.get(ctx, url, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer f.Close()
	p.Phase, p.Total = PhaseDownload, resp.ContentLength
	report(p)
	buf := make([]byte, 256<<10)
	last := time.Time{}
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				return fmt.Errorf("write %s: %w", path, err)
			}
			h.Write(buf[:n])
			p.Done += int64(n)
			if time.Since(last) > 100*time.Millisecond {
				report(p)
				last = time.Now()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("download %s: %w", url, rerr)
		}
	}
	if p.Total > 0 && p.Done != p.Total {
		return fmt.Errorf("download %s: got %d of %d bytes", url, p.Done, p.Total)
	}
	report(p)
	return f.Close()
}

// safeJoin joins an archive member name under dir, rejecting traversal.
func safeJoin(dir, name string) (string, error) {
	name = strings.ReplaceAll(name, `\`, "/")
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, ":") {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	clean := filepath.Clean(filepath.FromSlash(name))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	return filepath.Join(dir, clean), nil
}

// unzipStrip extracts a zip into dir, removing the single top-level folder
// (node-vX-win-x64/).
func unzipStrip(zipPath, dir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()
	prefix := ""
	for _, f := range zr.File {
		top, _, _ := strings.Cut(strings.ReplaceAll(f.Name, `\`, "/"), "/")
		if prefix == "" {
			prefix = top + "/"
		} else if top+"/" != prefix {
			return fmt.Errorf("zip has more than one top-level folder (%q, %q)", prefix, top)
		}
	}
	for _, f := range zr.File {
		name := strings.TrimPrefix(strings.ReplaceAll(f.Name, `\`, "/"), prefix)
		if name == "" {
			continue
		}
		dst, err := safeJoin(dir, name)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
			continue
		}
		if !f.Mode().IsRegular() {
			return fmt.Errorf("zip member %q is not a regular file", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := extractFile(f, dst); err != nil {
			return fmt.Errorf("extract %s: %w", f.Name, err)
		}
	}
	return nil
}

func extractFile(f *zip.File, dst string) error {
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, r); err != nil {
		w.Close()
		return err
	}
	return w.Close()
}

// untgzPackage extracts an npm tarball into dir, removing the "package/"
// prefix.
func untgzPackage(tgzPath, dir string) error {
	f, err := os.Open(tgzPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open tarball: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tarball: %w", err)
		}
		name := strings.ReplaceAll(hdr.Name, `\`, "/")
		_, rest, ok := strings.Cut(name, "/") // npm tarballs use "package/", some use another top folder
		if !ok || rest == "" {
			continue
		}
		dst, err := safeJoin(dir, rest)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			w, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
			if err != nil {
				return err
			}
			if _, err := io.Copy(w, tr); err != nil {
				w.Close()
				return err
			}
			if err := w.Close(); err != nil {
				return err
			}
		default:
			// Links and devices are never needed for these packages.
			return fmt.Errorf("tarball member %q has unsupported type %c", hdr.Name, hdr.Typeflag)
		}
	}
}

// install unpacks with unpack into a staging folder, writes the marker and
// renames the folder to final. If another process installed final first,
// its copy is kept (when valid) and ours is discarded.
func install(staging, final string, mk marker, unpack func(dir string) error) error {
	content := filepath.Join(staging, "content")
	if err := os.Mkdir(content, 0o755); err != nil {
		return err
	}
	if err := unpack(content); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(mk, "", "  ")
	if err := os.WriteFile(filepath.Join(content, markerName), b, 0o644); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return err
	}
	err := os.Rename(content, final)
	if err == nil {
		return nil
	}
	if _, ok := readMarker(final); ok {
		return nil // someone else won the race
	}
	if _, statErr := os.Stat(final); statErr == nil {
		// An invalid leftover (no marker): move it aside and retry once.
		aside := final + ".invalid-" + filepath.Base(staging)
		if os.Rename(final, aside) == nil {
			os.RemoveAll(aside)
			if err := os.Rename(content, final); err == nil {
				return nil
			}
		}
	}
	return fmt.Errorf("move %s into place: %w", final, err)
}
