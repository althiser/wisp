//go:build windows

package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/store"
)

// The build cache keeps build work between a site's releases, in
// sites/<site>/cache/build (paths.Layout.SiteBuildCache):
//
//	next/        build-time subfolders of the app's .next/cache (compiler caches)
//	next.app     the app folder the Next.js cache belongs to
//	turbo/       Turborepo's local cache (TURBO_CACHE_DIR)
//	turbo.key    hash of what the Turborepo cache cannot see (variables, tools)
//	.building    start time of a build that is using the cache right now
//
// Only builds touch it, never a running release, and builds run one at a
// time, so nothing else writes it while a build does:
//
//   - The Next.js cache is copied into the new release's .next/cache before
//     the build, and after a successful build its subfolders are moved back
//     out (the running site never needs them). The live release keeps its
//     own .next/cache, which it may write at run time (fetch, ISR, images);
//     those runtime folders are never kept.
//   - Turborepo writes straight into turbo/. Its entries are named by a
//     content hash, so a finished entry is never wrong. A failed or
//     cancelled build removes every entry written since it started (one
//     may be half written), and so does the next build after NextServer
//     stopped mid-build (the .building marker).
//   - Turborepo runs with --env-mode=loose (detect.WorkspaceBuildCommand),
//     so it does not hash the site's variables; turbo.key does, and the
//     Turborepo cache starts over when they, Node or pnpm change.
//
// The whole cache is kept under BuildCacheLimit: the oldest Turborepo
// entries go first, then the Next.js cache.

// BuildCacheLimit caps a site's build cache.
const BuildCacheLimit int64 = 2 << 30

// nextRuntimeCache are .next/cache subfolders written by the running site
// (or holding fetched data), never kept between builds.
var nextRuntimeCache = map[string]bool{"images": true, "fetch-cache": true}

// ClearBuildCache deletes a site's build cache. The caller makes sure no
// build of the site is running.
func ClearBuildCache(l paths.Layout, site string) error {
	return removeAll(l.SiteBuildCache(site))
}

// buildCache is the cache as one build uses it.
type buildCache struct {
	j       *job
	dir     string
	turbo   string
	next    string
	appNext string // the release's <app>/.next/cache ("" unless Next.js)
	rootDir string
	started time.Time
}

const buildMarker = ".building"

// openBuildCache prepares the cache for b's build and logs one line saying
// what earlier work is reused. nil means no cache for this build.
func (j *job) openBuildCache(ctx context.Context, b *built) *buildCache {
	dir := j.d.o.Layout.SiteBuildCache(j.site.Name)
	c := &buildCache{j: j, dir: dir, turbo: filepath.Join(dir, "turbo"), next: filepath.Join(dir, "next"),
		rootDir: b.rm.RootDir, started: time.Now()}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		j.sys("No earlier build work to reuse, so this build starts from scratch (the cache folder could not be created: %v).", err)
		return nil
	}
	if t, ok := readMarker(dir); ok {
		removeNewer(c.turbo, t) // a build that never finished
	}
	reset := false
	key := c.key(ctx, b)
	if old, err := os.ReadFile(filepath.Join(dir, "turbo.key")); err != nil || string(old) != key {
		reset = err == nil && treeSize(c.turbo) > 0
		removeAll(c.turbo)
		os.WriteFile(filepath.Join(dir, "turbo.key"), []byte(key), 0o644)
	}
	os.WriteFile(filepath.Join(dir, buildMarker), []byte(c.started.UTC().Format(time.RFC3339Nano)), 0o644)

	var reused []string
	if j.site.Type == store.SiteNext {
		c.appNext = filepath.Join(b.project, ".next", "cache")
		if app, err := os.ReadFile(filepath.Join(dir, "next.app")); err != nil || string(app) != c.rootDir {
			removeAll(c.next) // another app's cache, or none
		}
		if n := treeSize(c.next); n > 0 {
			if _, err := os.Stat(c.appNext); errors.Is(err, fs.ErrNotExist) {
				if err := copyTree(c.next, c.appNext); err != nil {
					removeAll(c.appNext)
					j.sys("Note: the saved Next.js cache could not be copied (%v).", err)
				} else {
					reused = append(reused, "Next.js cache ("+sizeText(n)+")")
				}
			}
		}
	}
	if n := treeSize(c.turbo); n > 0 {
		reused = append(reused, "Turborepo cache ("+sizeText(n)+")")
	}
	switch {
	case len(reused) > 0 && reset:
		j.sys("Reusing work from earlier builds: %s. The Turborepo cache was started over because the variables or tools changed.", strings.Join(reused, ", "))
	case len(reused) > 0:
		j.sys("Reusing work from earlier builds: %s.", strings.Join(reused, ", "))
	case reset:
		j.sys("No earlier build work to reuse (the variables or tools changed), so this build starts from scratch.")
	default:
		j.sys("No earlier build work to reuse, so this build starts from scratch.")
	}
	return c
}

// key hashes what the Turborepo cache depends on but does not see: the
// site's variables (loose env mode) and the Node and pnpm versions.
func (c *buildCache) key(ctx context.Context, b *built) string {
	h := sha256.New()
	fmt.Fprintf(h, "node=%s\n", b.ts.node.Version)
	if b.ts.pnpm != nil {
		fmt.Fprintf(h, "pnpm=%s\n", b.ts.pnpm.Version)
	}
	vars, err := c.j.d.o.Env.SiteVars(ctx, c.j.site)
	if err != nil {
		fmt.Fprintf(h, "unreadable=%d\n", time.Now().UnixNano())
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%d:%s\n", k, len(vars[k]), vars[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// env returns the build environment with Turborepo pointed at the cache.
func (c *buildCache) env(base *proc.Env) *proc.Env {
	e := base.Clone()
	e.Set("TURBO_CACHE_DIR", c.turbo)
	return e
}

// finish ends the build's use of the cache. ok says the build succeeded;
// only then is anything kept. Safe on a nil cache.
func (c *buildCache) finish(ok bool) {
	if c == nil {
		return
	}
	defer os.Remove(filepath.Join(c.dir, buildMarker))
	if !ok {
		removeNewer(c.turbo, c.started)
		return
	}
	if c.appNext != "" {
		if err := c.saveNext(); err != nil {
			c.j.sys("Note: the Next.js build cache could not be saved (%v).", err)
		}
	}
	c.prune()
}

// saveNext moves the build-time parts of the release's .next/cache into
// the cache, replacing what was there. If the build left none (for example
// Turborepo replayed it), the saved cache stays as it is.
func (c *buildCache) saveNext() error {
	entries, err := os.ReadDir(c.appNext)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var keep []string
	for _, e := range entries {
		if !nextRuntimeCache[strings.ToLower(e.Name())] {
			keep = append(keep, e.Name())
		}
	}
	if len(keep) == 0 {
		return nil
	}
	staging := c.next + ".new"
	removeAll(staging)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}
	for _, name := range keep {
		src, dst := filepath.Join(c.appNext, name), filepath.Join(staging, name)
		if err := os.Rename(src, dst); err != nil {
			// A file still open in the release: copy instead.
			if cerr := copyTree(src, dst); cerr != nil {
				removeAll(staging)
				return errors.Join(err, cerr)
			}
		}
	}
	old := c.next + ".old"
	removeAll(old)
	if err := os.Rename(c.next, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		removeAll(staging)
		return err
	}
	if err := os.Rename(staging, c.next); err != nil {
		os.Rename(old, c.next)
		removeAll(staging)
		return err
	}
	removeAll(old)
	return os.WriteFile(filepath.Join(c.dir, "next.app"), []byte(c.rootDir), 0o644)
}

// prune keeps the cache under BuildCacheLimit.
func (c *buildCache) prune() {
	total := treeSize(c.next) + treeSize(c.turbo)
	if total <= BuildCacheLimit {
		return
	}
	type entry struct {
		path string
		size int64
		mod  time.Time
	}
	var files []entry
	filepath.WalkDir(c.turbo, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				files = append(files, entry{p, fi.Size(), fi.ModTime()})
			}
		}
		return nil
	})
	sort.Slice(files, func(i, k int) bool { return files[i].mod.Before(files[k].mod) })
	for _, f := range files {
		if total <= BuildCacheLimit {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
		}
	}
	if total > BuildCacheLimit {
		removeAll(c.next)
		os.Remove(filepath.Join(c.dir, "next.app"))
	}
	c.j.sys("Trimmed the build cache to %s.", sizeText(BuildCacheLimit))
}

func readMarker(dir string) (time.Time, bool) {
	b, err := os.ReadFile(filepath.Join(dir, buildMarker))
	if err != nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b)))
	return t, err == nil
}

// removeNewer deletes the files under dir changed at or after t (with a
// second's slack for coarse timestamps).
func removeNewer(dir string, t time.Time) {
	t = t.Add(-time.Second)
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil && !fi.ModTime().Before(t) {
			os.Remove(p)
		}
		return nil
	})
}

// treeSize is the total size of the regular files under dir (0 if none).
func treeSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// copyTree copies the folders and regular files under src to dst, keeping
// modification times. Links are skipped.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case !d.Type().IsRegular():
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if err := copyFile(p, target); err != nil {
			return err
		}
		return os.Chtimes(target, fi.ModTime(), fi.ModTime())
	})
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
