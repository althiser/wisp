//go:build windows

package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Read-only recovery (SPEC section 7, "Copying local folders"): asset files
// of a local-folder release are read-only and may be shared with other
// releases. When an install, build or release command fails with an access
// error in such a release, the deploy makes the release's files private and
// writable, puts the release back to how it was before the step, and runs
// the step once more. If that succeeds, the site copies every file from
// then on.

// readOnlyFailure is a command failure that may come from a read-only
// asset file.
type readOnlyFailure struct{ err error }

func (e *readOnlyFailure) Error() string { return e.err.Error() }
func (e *readOnlyFailure) Unwrap() error { return e.err }

// recoverHook, if set, runs when a recovery starts (tests cancel there).
var recoverHook func(ctx context.Context)

// releaseState is what a release held at some point: relative slash paths
// of files and folders, without node_modules folders (install's own).
type releaseState map[string]bool

// snapshot records the state of dir. It does not follow links.
func snapshot(dir string) (releaseState, error) {
	st := releaseState{}
	err := walkRelease(dir, "", false, func(rel string, d fs.DirEntry) error {
		st[rel] = true
		return nil
	})
	return st, err
}

// walkRelease calls fn for every entry under dir (rel ""), parents first,
// without following links; node_modules folders are passed to fn but only
// entered when withModules is set. fn returning fs.SkipDir skips a folder.
func walkRelease(dir, rel string, withModules bool, fn func(rel string, d fs.DirEntry) error) error {
	entries, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		return err
	}
	for _, e := range entries {
		r := e.Name()
		if rel != "" {
			r = rel + "/" + r
		}
		if e.Name() == "node_modules" && e.IsDir() && !withModules {
			continue
		}
		err := fn(r, e)
		if errors.Is(err, fs.SkipDir) {
			continue
		}
		if err != nil {
			return err
		}
		if e.Type() == fs.ModeDir { // a real folder, not a junction or symlink
			if err := walkRelease(dir, r, withModules, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// restore removes from dir everything not in st, and every node_modules
// folder when modules is set (a clean install).
func restore(ctx context.Context, dir string, st releaseState, modules bool) error {
	var drop []string
	err := walkRelease(dir, "", true, func(rel string, d fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Name() == "node_modules" && d.IsDir() {
			if modules {
				drop = append(drop, rel)
			}
			return fs.SkipDir
		}
		if !st[rel] {
			drop = append(drop, rel)
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, rel := range drop {
		// os.RemoveAll deletes read-only files without clearing the
		// attribute other names of the same file keep.
		if err := os.RemoveAll(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			return err
		}
	}
	return nil
}

// unshare makes every read-only file under dir private and writable: a
// file with other names (a hard link shared with another release) is
// copied to a new file that replaces this name only; a file with one name
// just loses its read-only attribute. No other release's file is written
// or has its attributes changed. It returns how many files it changed.
func unshare(ctx context.Context, dir string) (int, error) {
	n := 0
	err := walkRelease(dir, "", true, func(rel string, d fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil || fi.Mode().Perm()&0o200 != 0 {
			return err
		}
		p := filepath.Join(dir, filepath.FromSlash(rel))
		links, err := linkCount(p)
		if err != nil {
			return err
		}
		if links > 1 {
			err = privateCopy(p, fi)
		} else {
			err = os.Chmod(p, 0o644)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		n++
		return nil
	})
	return n, err
}

func linkCount(p string) (uint32, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &info); err != nil {
		return 0, err
	}
	return info.NumberOfLinks, nil
}

// privateCopy replaces the name p of a shared file with a new, writable
// copy: the content goes to a new file next to it, this one name is
// removed (os.Root.Remove ignores the read-only attribute without clearing
// it, so the other names keep it), and the copy is renamed into place.
func privateCopy(p string, fi fs.FileInfo) error {
	tmp := p + ".nextserver-copy"
	in, err := os.Open(p)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		in.Close()
		return err
	}
	_, err = io.Copy(out, in)
	in.Close()
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chtimes(tmp, fi.ModTime(), fi.ModTime())
	}
	if err == nil {
		var r *os.Root
		if r, err = os.OpenRoot(filepath.Dir(p)); err == nil {
			err = r.Remove(filepath.Base(p))
			r.Close()
		}
	}
	if err == nil {
		err = os.Rename(tmp, p)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// recovery is a one-time fix for a step failure of a known kind: the
// release is prepared, the step runs once more, and if the step then
// works the site remembers the fix so later deploys need no retry. Each
// recovery runs at most once per deploy.
type recovery struct {
	// match reports whether err is this recovery's kind of failure (and
	// the recovery has not run in this deploy).
	match func(err error) bool
	// start is the plain log line written before the retry.
	start string
	// prepare readies the release for the retry; an error ends the step
	// with the original failure (couldNot says what failed, for the log).
	prepare  func(ctx context.Context) error
	couldNot string
	// remember runs after a retry that worked.
	remember func(ctx context.Context)
}

// withRecovery runs a step's work and applies the deploy's recoveries to
// its failures: read-only asset files (local-folder copies) and, for the
// build, older build tools that need Node's legacy OpenSSL provider. Both
// can apply in turn; what made the step work is remembered for the site.
func (j *job) withRecovery(ctx context.Context, b *built, step string, run func(context.Context) error) error {
	return j.recoverable(ctx, run, j.readOnlyRecovery(b, step), j.legacyOpenSSLRecovery(b))
}

func (j *job) recoverable(ctx context.Context, run func(context.Context) error, rs ...recovery) error {
	err := run(ctx)
	var applied []recovery
	for err != nil && ctx.Err() == nil {
		var r *recovery
		for i := range rs {
			if rs[i].match(err) {
				r = &rs[i]
				break
			}
		}
		if r == nil {
			return err
		}
		j.sys("%s", r.start)
		if recoverHook != nil {
			recoverHook(ctx)
		}
		if perr := r.prepare(ctx); perr != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			j.sys("%s: %v", r.couldNot, perr)
			return err
		}
		applied = append(applied, *r)
		err = run(ctx)
	}
	if err == nil {
		for _, r := range applied {
			r.remember(context.WithoutCancel(ctx))
		}
	}
	return err
}

// readOnlyRecovery: a failure on what may be a read-only asset file makes
// the release's files private and writable, restores the release to before
// the step and runs it again; then the site copies every file.
func (j *job) readOnlyRecovery(b *built, step string) recovery {
	return recovery{
		match: func(err error) bool {
			var ro *readOnlyFailure
			if b.recovered || !errors.As(err, &ro) {
				return false
			}
			b.recovered = true
			return true
		},
		start: recoverStartLine(step),
		prepare: func(ctx context.Context) error {
			if err := j.prepareRerun(ctx, b, step); err != nil {
				return err
			}
			b.readOnly = 0
			return nil
		},
		couldNot: "NextServer could not make the files writable",
		remember: j.copyEveryFileFromNowOn,
	}
}

// prepareRerun puts the release back to how it was before step and makes
// its files private and writable. Install: every node_modules folder and
// everything that was not in the copied folder goes. Build: everything
// that was not there after the install goes (node_modules stays). Release
// command: nothing is removed (its effects are outside the release).
func (j *job) prepareRerun(ctx context.Context, b *built, step string) error {
	dir := b.rel.Folder
	var err error
	switch {
	case step == StepInstall && b.fetched != nil:
		err = restore(ctx, dir, b.fetched, true)
	case step == StepBuild && b.installed != nil:
		err = restore(ctx, dir, b.installed, false)
	}
	if err != nil {
		return err
	}
	_, err = unshare(ctx, dir)
	return err
}

func recoverStartLine(step string) string {
	what := map[string]string{StepInstall: "install", StepBuild: "build", StepRelease: "release command"}[step]
	return fmt.Sprintf("The %s was refused write access to a file. Image, font and other asset files in this release are read-only because they are shared with the last deploy; NextServer made them private and writable and is running the %s again.", what, what)
}

// copyEveryFileFromNowOn turns "Copy every file on each deploy" on after
// a deploy that only worked once its files were writable.
func (j *job) copyEveryFileFromNowOn(ctx context.Context) {
	s, err := j.d.o.Store.GetSite(ctx, j.site.ID)
	if err != nil {
		return
	}
	if !s.CopyAllFiles {
		s.CopyAllFiles = true
		if _, err := j.d.o.Store.UpdateSite(ctx, s); err != nil {
			j.d.log.Warn("turn on copy every file", "site", s.Name, "err", err)
			return
		}
	}
	j.sys("This project changes image, font or other asset files while it installs or builds, which needs its own writable copies of them.")
	j.sys(`So "Copy every file on each deploy" is now on for this site (site Settings, under Source); later deploys copy every file and do not need this retry.`)
}
