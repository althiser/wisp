//go:build windows

package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"nextserver/internal/detect"
	"nextserver/internal/paths"
	"nextserver/internal/store"
)

// Live folder (SPEC section 7, "Live folder"): a static site from a local
// folder with no build command can be served straight from that folder,
// so files added there are live at once. A deploy of such a site copies
// nothing: its one step (swap) points the site at the folder and records a
// release whose Meta.Live is that folder. The release row's own Folder is
// an empty placeholder under the site's releases folder, never the source,
// so prune, Recover, a failed deploy's cleanup and site deletion (which all
// delete release folders) can only ever delete the placeholder.

// LiveDir is the folder a live-folder site serves: its source folder
// joined with the root folder and the output folder (the site's, else the
// detected one, else the folder itself), as a copied release would serve
// them. It does not check that the folder exists.
func LiveDir(site store.Site) string {
	src := site.SourceLocation
	out := site.OutputDir
	if out == "" {
		out = "."
		ov := detect.Overrides{OutputDir: site.OutputDir, NoBuild: true, NoWorkspace: !site.Workspace}
		if det, err := detect.Detect(src, site.RootDir, ov); err == nil && det.OutputDir != "" {
			out = det.OutputDir
		}
	}
	dir := src
	if site.RootDir != "" {
		dir = filepath.Join(dir, filepath.FromSlash(site.RootDir))
	}
	return filepath.Clean(filepath.Join(dir, filepath.FromSlash(out)))
}

// CheckLiveDir makes sure dir can be served: it is a folder the service
// can list, outside NextServer's own folders.
func CheckLiveDir(l paths.Layout, dir string) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("the folder %s is not a full path", dir)
	}
	if within(l.Root(), dir) || within(dir, l.Root()) {
		return fmt.Errorf("the folder %s is inside NextServer's own folders (or contains them), so it can't be served live", dir)
	}
	fi, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("the folder %s does not exist", dir)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("NextServer is not allowed to read the folder %s", dir)
	case err != nil:
		return fmt.Errorf("the folder %s can't be read: %v", dir, err)
	case !fi.IsDir():
		return fmt.Errorf("%s is a file, not a folder", dir)
	}
	f, err := os.Open(dir)
	if err == nil {
		_, err = f.ReadDir(1)
		f.Close()
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("NextServer is not allowed to read the folder %s", dir)
		}
		return fmt.Errorf("the folder %s can't be read: %v", dir, err)
	}
	return nil
}

// within reports whether p is root or inside it (case-insensitive, as on
// Windows).
func within(root, p string) bool {
	if root == "" || p == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(p))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// removableRelease reports whether a release folder may be deleted: only a
// folder inside the site's releases folder, never the folder a live
// release serves (a safety net: live releases' folders are placeholders).
func (d *Deployer) removableRelease(site string, r store.Release) bool {
	if !within(d.o.Layout.ReleasesDir(site), r.Folder) || strings.EqualFold(filepath.Clean(r.Folder), filepath.Clean(d.o.Layout.ReleasesDir(site))) {
		return false
	}
	if live := ParseReleaseMeta(r.Meta).Live; live != "" && (within(live, r.Folder) || within(r.Folder, live)) {
		return false
	}
	return true
}

// deployLive is the deploy of a live-folder site: one swap step that
// points the site at its source folder.
func (j *job) deployLive() error {
	d := j.d
	site := j.site
	var rel store.Release
	live := false
	defer func() {
		if rel.ID != 0 && !live {
			d.o.Store.SetReleaseStatus(context.Background(), rel.ID, store.ReleaseFailed)
			if d.removableRelease(site.Name, rel) {
				go removeRelease(rel.Folder)
			}
		}
	}()
	err := j.step(StepSwap, func(ctx context.Context) error {
		dir := LiveDir(site)
		j.sys("Serving %s live: files added or changed there are live at once, without deploying.", dir)
		if err := CheckLiveDir(d.o.Layout, dir); err != nil {
			return fail(ErrSwapFailed, upperFirst(err.Error())+".", err)
		}
		if err := d.o.Layout.EnsureSite(site.Name); err != nil {
			return err
		}
		ref := "live-" + strconv.FormatInt(j.dep.Number, 10)
		placeholder := d.o.Layout.ReleaseDir(site.Name, ref)
		if _, err := os.Stat(placeholder); err == nil {
			ref += "-" + strconv.FormatInt(j.dep.ID, 10)
			placeholder = d.o.Layout.ReleaseDir(site.Name, ref)
		}
		if err := os.MkdirAll(placeholder, 0o755); err != nil {
			return fail(ErrSwapFailed, "The release record could not be created.", err)
		}
		j.mu.Lock()
		src := j.meta.Source
		j.mu.Unlock()
		rm := ReleaseMeta{Number: j.dep.Number, Source: src, Type: string(site.Type), RootDir: site.RootDir, OutputDir: site.OutputDir, Live: dir}
		var err error
		rel, err = d.o.Store.CreateRelease(ctx, store.Release{SiteID: site.ID, Ref: ref, Folder: placeholder, Status: store.ReleaseReady, Meta: rm.encode()})
		if err != nil {
			os.Remove(placeholder)
			return err
		}
		j.mu.Lock()
		j.dep.ReleaseID = rel.ID
		j.mu.Unlock()
		return j.swapStatic(ctx, rel, dir)
	})
	if err != nil {
		return err
	}
	live = true
	// Old placeholders and copies from before the site served live; not a
	// step of its own (it never touches the source folder).
	if err := j.prune(context.Background()); err != nil {
		d.log.Warn("prune after live deploy", "site", site.Name, "err", err)
	}
	return nil
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
