//go:build windows

package engine

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"nextserver/internal/docker"
	"nextserver/internal/dockerimport"
)

// Copying data out of Docker: the database through the container's own
// pg_dump, volumes through archive reads (SPEC section 14).

// copyDatabase streams pg_dump -Fc out of the database container into the
// backup staging folder, checks it with pg_restore --list and restores it
// into the site's database with the backup restore (a new database,
// swapped in when complete). The staged file is always deleted.
func (e *Engine) copyDatabase(ctx context.Context, d ImportDocker, x *importRec, password string) error {
	p := x.plan.Database
	db := e.imp.deps.Database
	cmd, err := docker.PgDump(p.User, p.Name)
	if err != nil {
		return errf(CodeInvalidState, "The database's name or user can't be used for a copy.")
	}
	dir := e.layout.BackupStaging()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file := filepath.Join(dir, fmt.Sprintf("import-%d-%d.dump", x.row.ID, time.Now().UnixNano()))
	defer os.Remove(file)
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	res, err := d.Exec(ctx, p.ContainerID, cmd.WithPassword(password), f)
	if cerr := f.Close(); err == nil && cerr != nil {
		return cerr
	}
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		line := strings.TrimSpace(res.Stderr)
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		msg := fmt.Sprintf("pg_dump in the container %s failed (exit code %d)", p.Container, res.ExitCode)
		if line != "" {
			msg += ": " + line
		}
		return errf(CodeInvalidState, strings.TrimSuffix(msg, ".")+".")
	}
	if err := db.CheckArchive(ctx, file); err != nil {
		return &Error{Code: CodeInvalidState, Message: "The copy of the database is damaged (pg_restore --list refused it). Try again.", Err: err}
	}
	if err := db.Restore(ctx, x.row.Site, file); err != nil {
		return &Error{Code: CodeInvalidState, Message: "Restoring the copy into the site's database failed. Details are in the service log.", Err: err}
	}
	e.log.Info("copied a database out of Docker", "site", x.row.Site, "container", p.Container, "bytes", res.StdoutBytes)
	return nil
}

// copyVolumes copies the chosen volumes into the site's storage folder,
// each into its own folder (volumeFolders). keepPrevious moves files
// already there aside (Switch over); otherwise they are replaced (a retry
// of the import). It returns how many volumes were copied.
func (e *Engine) copyVolumes(ctx context.Context, d ImportDocker, x *importRec, keepPrevious bool) (int, error) {
	folders := e.volumeFolders(x)
	n := 0
	x.progress.Skipped = nil
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for _, v := range x.plan.Volumes {
		copyIt := v.Copy
		if c, ok := x.choices.Volumes[v.Name]; ok {
			copyIt = c
		}
		if !copyIt {
			continue
		}
		skipped, prev, err := e.copyVolume(ctx, d, x.row.Site, v, folders[v.Name], keepPrevious, stamp)
		if err != nil {
			return n, err
		}
		for _, s := range skipped {
			if len(x.progress.Skipped) < 50 {
				x.progress.Skipped = append(x.progress.Skipped, v.Name+": "+s)
			}
		}
		if prev != "" {
			x.progress.Previous = append(x.progress.Previous, prev)
		}
		n++
	}
	return n, nil
}

func (e *Engine) copyVolume(ctx context.Context, d ImportDocker, site string, v dockerimport.Volume, folder string, keepPrevious bool, stamp string) (skipped []string, previous string, err error) {
	storage := e.layout.SiteStorage(site)
	if err := os.MkdirAll(storage, 0o755); err != nil {
		return nil, "", err
	}
	stage := filepath.Join(e.layout.SiteDir(site), "import-staging", folder)
	if err := os.RemoveAll(stage); err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(filepath.Dir(stage))
	a, err := d.Archive(ctx, v.ContainerID, v.Destination)
	if err != nil {
		return nil, "", err
	}
	skipped, err = extractTar(a, stage, true)
	a.Close()
	if err != nil {
		return nil, "", err
	}
	target := filepath.Join(storage, folder)
	if _, err := os.Lstat(target); err == nil {
		if keepPrevious {
			prevDir := filepath.Join(e.layout.SiteDir(site), "import-previous-"+stamp)
			if err := os.MkdirAll(prevDir, 0o755); err != nil {
				return nil, "", err
			}
			previous = filepath.Join(prevDir, folder)
			for n := 2; ; n++ {
				if _, err := os.Lstat(previous); err != nil {
					break
				}
				previous = filepath.Join(prevDir, fmt.Sprintf("%s-%d", folder, n))
			}
			if err := renameRetry(target, previous); err != nil {
				return nil, "", fmt.Errorf("move the previous files aside: %w", err)
			}
		} else if err := removeAllRetry(target); err != nil {
			return nil, "", err
		}
	}
	if err := renameRetry(stage, target); err != nil {
		return nil, previous, fmt.Errorf("put the copied files in place: %w", err)
	}
	e.log.Info("copied a Docker volume", "site", site, "volume", v.Name, "folder", target, "skipped", len(skipped))
	return skipped, previous, nil
}

// renameRetry renames a folder, retrying for a few seconds: a virus
// scanner looking at files just written holds them briefly.
func renameRetry(from, to string) error {
	var err error
	for i := 0; i < 20; i++ {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return err
}

// extractTar unpacks a tar stream into dest (an empty folder). Only
// regular files and folders are written. Entries with an absolute path or
// a ".." part, links, devices and other special files, and names Windows
// cannot hold are skipped and returned by name. stripTop drops the first
// path part (Docker's archive of /app/uploads names everything
// "uploads/...").
func extractTar(r io.Reader, dest string, stripTop bool) (skipped []string, err error) {
	tr := tar.NewReader(r)
	root, err := filepath.Abs(dest)
	if err != nil {
		return nil, err
	}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return skipped, nil
		}
		if err != nil {
			return skipped, fmt.Errorf("read the files from Docker: %w", err)
		}
		name := h.Name
		rel, ok := safeTarPath(name, stripTop)
		if !ok {
			skipped = append(skipped, name)
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeRegA:
		default:
			skipped = append(skipped, name)
			continue
		}
		if rel == "" {
			continue // the archived folder itself
		}
		target := filepath.Join(root, filepath.FromSlash(rel))
		if r, err := filepath.Rel(root, target); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			skipped = append(skipped, name)
			continue
		}
		if h.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(target, 0o755); err != nil {
				skipped = append(skipped, name)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			skipped = append(skipped, name)
			continue
		}
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			skipped = append(skipped, name)
			continue
		}
		_, err = io.Copy(f, tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(target)
			return skipped, fmt.Errorf("copy %s: %w", name, err)
		}
		if !h.ModTime.IsZero() {
			os.Chtimes(target, h.ModTime, h.ModTime)
		}
	}
}

// safeTarPath checks a tar entry name and returns it relative to the
// extraction folder (slash form).
func safeTarPath(name string, stripTop bool) (string, bool) {
	if name == "" || strings.ContainsRune(name, 0) || strings.ContainsRune(name, '\\') {
		return "", false
	}
	if strings.HasPrefix(name, "/") || (len(name) >= 2 && name[1] == ':') {
		return "", false
	}
	parts := strings.Split(strings.TrimSuffix(name, "/"), "/")
	for _, p := range parts {
		if p == ".." {
			return "", false
		}
	}
	clean := path.Clean(name)
	if clean == "." {
		return "", true
	}
	parts = strings.Split(clean, "/")
	if stripTop {
		parts = parts[1:]
	}
	for _, p := range parts {
		if !windowsSafeName(p) {
			return "", false
		}
	}
	return strings.Join(parts, "/"), true
}

var reservedWin = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true}

// windowsSafeName reports whether one path part can be a Windows file name.
func windowsSafeName(p string) bool {
	if p == "" || p == "." || strings.HasSuffix(p, ".") || strings.HasSuffix(p, " ") {
		return false
	}
	for _, r := range p {
		if r < 0x20 || strings.ContainsRune(`<>:"|?*`, r) {
			return false
		}
	}
	base := strings.ToUpper(p)
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	return !reservedWin[base]
}
