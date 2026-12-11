package source

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DefaultFolderExcludes are folders left out of every folder copy, at any
// depth, with or without a .gitignore: installed packages, build caches,
// Git metadata, and tool, cache and editor folders. Build output folders
// (dist, build, out) are not listed: a static site may ship them prebuilt,
// and .gitignore usually covers them otherwise.
var DefaultFolderExcludes = []string{
	"node_modules", ".next", ".git",
	".claude", ".tmp", ".temp", ".cache", ".turbo", ".vercel",
	".vscode", ".idea", ".github", ".husky", "coverage",
}

// defaultFileExcludes are files left out at any depth.
var defaultFileExcludes = []string{".DS_Store", "Thumbs.db"}

// CopyIgnoredEnvFiles: a file named .env or .env.<name> is copied even when
// a .gitignore leaves it out, because someone pointing NextServer at their
// own folder expects their settings to come along. Example files
// (.env.example, .env.sample, .env.template, .env.defaults, .env.dist)
// follow the normal rules.
const CopyIgnoredEnvFiles = true

// LargeFolderBytes is the copy size past which the deploy log warns that the
// folder is unusually large.
var LargeFolderBytes int64 = 2 << 30

// progressEvery is how often a folder copy reports progress.
var progressEvery = time.Second

// readDir lists a folder; tests replace it to see which folders are opened.
var readDir = os.ReadDir

// Folder fetches local folders.
type Folder struct {
	// SkipAbs lists absolute folders never copied (for example the
	// NextServer root, in case a source folder contains it).
	SkipAbs []string
}

// Resolve implements Fetcher: the folder must exist and be a folder.
func (f *Folder) Resolve(ctx context.Context, s Spec) (Revision, error) {
	if s.Kind != KindFolder {
		return Revision{}, fmt.Errorf("folder fetcher: wrong kind %q", s.Kind)
	}
	fi, err := os.Stat(s.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Revision{}, &Error{Code: CodeNotFound, Message: fmt.Sprintf("The folder %s does not exist.", s.Path), Err: err}
	case err != nil:
		return Revision{}, &Error{Code: CodeNotFound, Message: fmt.Sprintf("NextServer can't read the folder %s.", s.Path), Err: err}
	case !fi.IsDir():
		return Revision{}, &Error{Code: CodeNotAFolder, Message: fmt.Sprintf("%s is a file, not a folder.", s.Path)}
	}
	return Revision{Spec: s}, nil
}

// Fetch implements Fetcher: copy the folder into dest (created) and
// fingerprint the content. Left out: anything the folder's .gitignore files
// ignore (except .env files, see CopyIgnoredEnvFiles), DefaultFolderExcludes
// and defaultFileExcludes, *.log files at the top, and opt.Exclude; opt.Keep
// wins over all but opt.Exclude. Left-out folders are not read at all.
// Symlinks and junctions are not followed or copied; they are listed in
// Result.Skipped.
//
// With opt.PreviousFiles, a file whose path, size and modification time
// match its entry there is unchanged: its hash is taken from the manifest
// instead of computed, and if it is an asset (Linkable) it is hard-linked
// from opt.Previous instead of copied, provided the file there is still
// read-only with the same size and time. Anything else, and any link that
// fails, is copied. Unless opt.CopyAll, every asset copied is made
// read-only, so a later copy can share it. The fingerprint does not depend
// on whether a file was linked or copied.
func (f *Folder) Fetch(ctx context.Context, rev Revision, dest string, opt FetchOptions) (Result, error) {
	src := filepath.Clean(rev.Spec.Path)
	if _, err := f.Resolve(ctx, rev.Spec); err != nil {
		return Result{}, err
	}
	if _, err := os.Lstat(dest); err == nil {
		return Result{}, fmt.Errorf("copy folder: destination %s already exists", dest)
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return Result{}, fmt.Errorf("copy folder: %w", err)
	}
	destAbs, _ := filepath.Abs(dest)
	c := &folderCopy{
		ctx: ctx, dest: dest, skipAbs: append([]string{destAbs}, f.SkipAbs...),
		exclude: map[string]bool{}, sum: sha256.New(), buf: make([]byte, 256<<10),
		progress: opt.Progress, last: time.Now(), top: map[string]int64{},
		prevFiles: opt.PreviousFiles, copyAll: opt.CopyAll,
		manifest: &Manifest{Files: map[string]ManifestFile{}},
	}
	if opt.Previous != "" && !opt.CopyAll {
		c.previous = filepath.Clean(opt.Previous)
	}
	for _, e := range opt.Exclude {
		if e = cleanRel(e); e != "" {
			c.exclude[e] = true
		}
	}
	for _, k := range opt.Keep {
		if k = cleanRel(k); k != "" {
			c.keep = append(c.keep, k)
		}
	}
	err := c.walk(src, "", nil, false)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return c.res, err
		}
		return c.res, &Error{Code: CodeFetchFailed, Message: "NextServer could not copy the site's folder.", Err: err}
	}
	c.res.Ref = "f" + hex.EncodeToString(c.sum.Sum(nil))[:15]
	c.res.Manifest = c.manifest
	return c.res, nil
}

func cleanRel(p string) string { return strings.Trim(strings.ToLower(filepath.ToSlash(p)), "/") }

// folderCopy is one running folder copy.
type folderCopy struct {
	ctx      context.Context
	dest     string
	skipAbs  []string
	exclude  map[string]bool // lower-case slash paths
	keep     []string        // lower-case slash paths
	res      Result
	sum      hash.Hash
	buf      []byte
	progress func(Progress)
	last     time.Time
	copied   int64            // bytes so far, including the file being copied
	top      map[string]int64 // bytes per top-level folder
	curTop   string
	warned   bool

	prevFiles *Manifest // the previous copy's manifest, or nil
	previous  string    // the previous copy's folder ("" = link nothing)
	copyAll   bool
	linkFails int // link failures in a row
	manifest  *Manifest
}

// keepState says whether lowerRel is inside a Keep path, or above one.
func (c *folderCopy) keepState(lowerRel string) (inside, above bool) {
	for _, k := range c.keep {
		if lowerRel == k || strings.HasPrefix(lowerRel, k+"/") {
			return true, false
		}
		if strings.HasPrefix(k, lowerRel+"/") {
			above = true
		}
	}
	return false, above
}

func (c *folderCopy) walk(dirAbs, rel string, st ignoreStack, kept bool) error {
	if !kept {
		st = st.with(dirAbs, rel)
	}
	entries, err := readDir(dirAbs)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		name := e.Name()
		childAbs := filepath.Join(dirAbs, name)
		childRel := name
		if rel != "" {
			childRel = rel + "/" + name
		}
		lower := strings.ToLower(childRel)
		inside, above := c.keepState(lower)
		inside = inside || kept
		if e.IsDir() {
			if c.exclude[lower] {
				c.res.LeftOutDirs++
				continue
			}
			if c.isSkipAbs(childAbs) {
				continue
			}
			if !inside && !above && (hasName(DefaultFolderExcludes, name) || st.ignored(childRel, true)) {
				c.res.LeftOutDirs++
				continue
			}
			if err := os.MkdirAll(filepath.Join(c.dest, filepath.FromSlash(childRel)), 0o755); err != nil {
				return err
			}
			if err := c.walk(childAbs, childRel, st, inside); err != nil {
				return err
			}
			continue
		}
		if c.exclude[lower] {
			c.res.LeftOutFiles++
			continue
		}
		if !e.Type().IsRegular() {
			c.res.Skipped = append(c.res.Skipped, childRel+" (link or special file, not copied)")
			continue
		}
		if !inside && c.leaveOutFile(childRel, name, st) {
			c.res.LeftOutFiles++
			continue
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		c.curTop = ""
		if rel != "" {
			c.curTop, _, _ = strings.Cut(childRel, "/")
		}
		n, err := c.addFile(childAbs, filepath.Join(c.dest, filepath.FromSlash(childRel)), info, childRel)
		if err != nil {
			return err
		}
		c.res.Files++
		c.res.Bytes += n
		c.tick()
	}
	return nil
}

func (c *folderCopy) isSkipAbs(p string) bool {
	for _, s := range c.skipAbs {
		if strings.EqualFold(p, s) {
			return true
		}
	}
	return false
}

// leaveOutFile applies the file rules (not opt.Exclude or opt.Keep).
func (c *folderCopy) leaveOutFile(rel, name string, st ignoreStack) bool {
	if hasName(defaultFileExcludes, name) {
		return true
	}
	if !strings.Contains(rel, "/") && strings.HasSuffix(strings.ToLower(name), ".log") {
		return true
	}
	if CopyIgnoredEnvFiles && isEnvFile(name) {
		return false
	}
	return st.ignored(rel, false)
}

// isEnvFile reports whether name is .env or .env.<name>, but not an
// example file.
func isEnvFile(name string) bool {
	n := strings.ToLower(name)
	if n == ".env" {
		return true
	}
	rest, ok := strings.CutPrefix(n, ".env.")
	if !ok || rest == "" {
		return false
	}
	switch rest {
	case "example", "sample", "template", "defaults", "dist":
		return false
	}
	return true
}

func hasName(list []string, name string) bool {
	for _, n := range list {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// tick reports progress when due, and once when the copy gets large.
func (c *folderCopy) tick() {
	if c.progress == nil {
		return
	}
	if !c.warned && c.copied >= LargeFolderBytes {
		c.warned = true
		c.last = time.Now()
		c.progress(Progress{Files: c.res.Files - c.res.Linked, Bytes: c.copied, Linked: c.res.Linked, Biggest: c.biggest(3)})
		return
	}
	if now := time.Now(); now.Sub(c.last) >= progressEvery {
		c.last = now
		c.progress(Progress{Files: c.res.Files - c.res.Linked, Bytes: c.copied, Linked: c.res.Linked})
	}
}

// biggest returns up to n top-level folders by bytes copied, largest first.
func (c *folderCopy) biggest(n int) []DirSize {
	var out []DirSize
	for name, b := range c.top {
		out = append(out, DirSize{Name: name, Bytes: b})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bytes != out[j].Bytes {
			return out[i].Bytes > out[j].Bytes
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// countingReader stops a copy when the context ends and counts bytes.
type countingReader struct {
	c *folderCopy
	r io.Reader
}

func (r *countingReader) Read(p []byte) (int, error) {
	if err := r.c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	r.c.copied += int64(n)
	if r.c.curTop != "" {
		r.c.top[r.c.curTop] += int64(n)
	}
	r.c.tick()
	return n, err
}

// maxLinkFails is how many hard links may fail in a row before a copy
// stops trying (another volume, a file system without links).
const maxLinkFails = 8

// linkFile makes a hard link; tests replace it to inject failures.
var linkFile = os.Link

// addFile puts one file into the copy, linking or copying it (see Fetch),
// and adds "<rel>\0<size>\0<sha256>" to the fingerprint.
func (c *folderCopy) addFile(src, dst string, info fs.FileInfo, rel string) (int64, error) {
	var prev ManifestFile
	unchanged := false
	if c.prevFiles != nil {
		prev, unchanged = c.prevFiles.Files[rel]
		unchanged = unchanged && prev.Size == info.Size() && prev.ModTime == info.ModTime().UnixNano()
	}
	asset := !c.copyAll && Linkable(rel)
	if unchanged && asset && c.link(rel, dst, prev) {
		c.res.Linked++
		c.res.LinkedBytes += prev.Size
		c.res.ReadOnly++
		c.add(rel, prev.Size, prev.Hash, prev)
		return prev.Size, nil
	}
	var known *[32]byte
	if unchanged {
		known = &prev.Hash
	}
	n, sum, err := c.copyFile(src, dst, info, known)
	if err != nil {
		return n, err
	}
	if asset && os.Chmod(dst, 0o444) == nil {
		c.res.ReadOnly++
	}
	e := ManifestFile{Size: info.Size(), ModTime: info.ModTime().UnixNano(), Hash: sum}
	if n != info.Size() {
		e.Size = -1 // changed while copied
	}
	c.add(rel, n, sum, e)
	return n, nil
}

// add records a file in the fingerprint and the manifest.
func (c *folderCopy) add(rel string, n int64, sum [32]byte, e ManifestFile) {
	c.sum.Write([]byte(rel))
	var sz [9]byte
	binary.LittleEndian.PutUint64(sz[1:], uint64(n))
	c.sum.Write(sz[:])
	c.sum.Write(sum[:])
	c.manifest.Files[rel] = e
}

// link hard-links rel from the previous copy to dst if the file there is
// still the one the manifest describes: a regular, read-only file of the
// same size and time. Linked files share their data and their read-only
// attribute, which is stored per file, not per name.
func (c *folderCopy) link(rel, dst string, want ManifestFile) bool {
	if c.previous == "" || c.linkFails >= maxLinkFails {
		return false
	}
	from := filepath.Join(c.previous, filepath.FromSlash(rel))
	fi, err := os.Lstat(from)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != want.Size || fi.ModTime().UnixNano() != want.ModTime || fi.Mode().Perm()&0o200 != 0 {
		return false
	}
	if err := linkFile(from, dst); err != nil {
		c.linkFails++
		return false
	}
	c.linkFails = 0
	return true
}

// copyFile copies one file and returns its size and SHA-256. known, if
// set, is the hash from the previous manifest (the file is unchanged), so
// the content is not hashed again.
func (c *folderCopy) copyFile(src, dst string, info fs.FileInfo, known *[32]byte) (int64, [32]byte, error) {
	var sum [32]byte
	in, err := os.Open(src)
	if err != nil {
		return 0, sum, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, sum, err
	}
	fh := sha256.New()
	var w io.Writer = io.MultiWriter(out, fh)
	if known != nil {
		w = struct{ io.Writer }{out} // CopyBuffer uses c.buf, not ReadFrom
	}
	n, err := io.CopyBuffer(w, &countingReader{c: c, r: in}, c.buf)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, sum, err
	}
	os.Chtimes(dst, info.ModTime(), info.ModTime())
	if known != nil {
		sum = *known
	} else {
		fh.Sum(sum[:0])
	}
	return n, sum, nil
}
