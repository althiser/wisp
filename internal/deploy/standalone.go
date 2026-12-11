//go:build windows

package deploy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"nextserver/internal/store"
)

// Next.js output: "standalone" (SPEC section 7, "Next.js specifics"): the
// build writes a minimal server, .next/standalone/<app folder relative to
// the tracing root>/server.js. Standalone output exists to make small
// Docker images; on this host the whole project and its node_modules are
// on disk, so it brings little, and it breaks apps that find files at run
// time (the server runs in its own folder, without what file tracing
// missed). So a site starts with next start by default, and NextServer
// only records where server.js is. The standalone server is used when
// the site's "Start from the standalone build" setting (store.Site.
// Standalone) is on, or once as a fallback when next start does not come
// up in a deploy (fallback.go); .next/static and public are copied next
// to server.js only then. A start command the user changed is left alone.

// standaloneEligible reports whether the site runs Next.js with the
// detected start command, so a standalone server may replace it.
func standaloneEligible(site store.Site) bool {
	if site.Type != store.SiteNext {
		return false
	}
	start := strings.Join(strings.Fields(site.Commands.Start), " ")
	return start == "" || start == "next start"
}

// findStandalone returns server.js of the standalone output in project
// (the app folder), or "". rootDir is the app folder relative to the
// release top: in a workspace the tracing root is the top, so the server
// sits under that path.
func findStandalone(project, rootDir string) string {
	base := filepath.Join(project, ".next", "standalone")
	if fi, err := os.Stat(base); err != nil || !fi.IsDir() {
		return ""
	}
	var cands []string
	if rootDir != "" {
		cands = append(cands, filepath.Join(base, filepath.FromSlash(rootDir), "server.js"))
	}
	cands = append(cands, filepath.Join(base, "server.js"))
	for _, c := range cands {
		if fi, err := os.Stat(c); err == nil && fi.Mode().IsRegular() {
			return c
		}
	}
	// Another tracing root: the server.js that has a .next folder beside
	// it, a few folders down, outside node_modules.
	found := ""
	filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return fs.SkipDir
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(base, p)
			if d.Name() == "node_modules" || d.Name() == ".next" || strings.Count(rel, string(filepath.Separator)) > 4 {
				return fs.SkipDir
			}
			return nil
		}
		if d.Name() == "server.js" {
			if fi, err := os.Stat(filepath.Join(filepath.Dir(p), ".next")); err == nil && fi.IsDir() {
				found = p
			}
		}
		return nil
	})
	return found
}

// prepareStandalone records the standalone server of b's build (if any)
// in the release. When the site starts from it, .next/static and public
// are copied next to it now; otherwise not, and they are copied if the
// deploy falls back to it. Any problem is logged and leaves the site on
// next start.
func (j *job) prepareStandalone(b *built) {
	if !standaloneEligible(j.site) {
		return
	}
	server := findStandalone(b.project, b.rm.RootDir)
	if server == "" {
		return
	}
	rel, err := filepath.Rel(b.rel.Folder, server)
	if err != nil || strings.HasPrefix(rel, "..") {
		j.sys("The build made a standalone server (output: \"standalone\"), but it is outside the release (%s); the site starts with next start.", server)
		return
	}
	b.rm.Standalone = filepath.ToSlash(rel)
	b.rel.Meta = b.rm.encode()
	if err := j.d.o.Store.UpdateRelease(context.Background(), b.rel); err != nil {
		b.rm.Standalone = ""
		j.sys("The build made a standalone server (output: \"standalone\"), but NextServer could not record it (%v); the site starts with next start.", err)
		return
	}
	if !j.site.Standalone {
		j.sys("The build made a standalone server (output: \"standalone\" in the Next.js config). NextServer starts the site with next start, which works for every app, and keeps the standalone server in case next start does not.")
		return
	}
	if err := prepareStandaloneAssets(b.project, server); err != nil {
		j.sys("The build made a standalone server, but NextServer could not copy .next/static and public next to it (%v), so the site starts with next start.", err)
		return
	}
	j.sys("The build made a standalone server (output: \"standalone\" in the Next.js config). \"Start from the standalone build\" is on for this site, so NextServer copied .next/static and public next to it and starts the site with node %s.", b.rm.Standalone)
}

// prepareStandaloneAssets copies project's .next/static and public next
// to server (the Next.js documentation's step for standalone output). A
// folder already there is kept, so it is cheap to call before every
// standalone start; each copy goes to a temporary name first, so a copy
// that was cut off is never taken for a finished one.
func prepareStandaloneAssets(project, server string) error {
	dir := filepath.Dir(server)
	for _, sub := range []string{filepath.Join(".next", "static"), "public"} {
		dst := filepath.Join(dir, sub)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		tmp := dst + ".nextserver-copy"
		os.RemoveAll(tmp)
		if err := copyTreeNew(filepath.Join(project, sub), tmp); err != nil {
			os.RemoveAll(tmp)
			return err
		}
		if _, err := os.Stat(tmp); errors.Is(err, fs.ErrNotExist) {
			continue // nothing to copy
		}
		if err := os.Rename(tmp, dst); err != nil {
			os.RemoveAll(tmp)
			return err
		}
	}
	return nil
}

// copyTreeNew copies the folder src to dst (files and folders; dst must
// not exist). A missing src copies nothing.
func copyTreeNew(src, dst string) error {
	fi, err := os.Stat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", src)
	}
	if _, err := os.Stat(dst); err == nil {
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
	}
	return os.CopyFS(dst, os.DirFS(src))
}
