package deploy

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// A site's storage folder (paths.Layout.SiteStorage, SPEC section 4) keeps
// files between deploys. This file holds the pure parts: the folder a
// setting should use inside it (the same rule as the environment form's
// "Use storage folder"), making the folders the site's settings point at,
// and reading a "this path does not exist" failure that names a path from
// a Linux or Docker setup.

// linuxRoots are the top folders of a Linux system a Docker project's
// settings usually point into (/data/assets, /var/lib/app).
var linuxRoots = map[string]bool{
	"data": true, "secrets": true, "var": true, "app": true, "tmp": true, "home": true,
	"mnt": true, "srv": true, "opt": true, "usr": true,
}

// genericFolders are dropped from the front of a suggested path: they say
// where the file sat on Linux, not what it is (/data/assets -> assets).
var genericFolders = map[string]bool{
	"data": true, "var": true, "app": true, "tmp": true, "home": true, "mnt": true,
	"srv": true, "opt": true, "usr": true, "lib": true, "run": true, "storage": true,
}

// pathSuffixes mark a setting name as a file-system location.
var pathSuffixes = []string{"_DIRECTORY", "_FOLDER", "_DIR", "_PATH", "_FILE"}

// folderSuffixes mark a setting name as a folder (never a file).
var folderSuffixes = []string{"_DIRECTORY", "_FOLDER", "_DIR"}

var driveRE = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// LooksLikePath reports whether example is a file-system path: it starts
// with /, ./, ../ or a drive letter and is not a URL.
func LooksLikePath(example string) bool {
	e := trimQuotes(example)
	if e == "" || strings.Contains(e, "://") || strings.HasPrefix(e, "//") {
		return false
	}
	return strings.HasPrefix(e, "/") || strings.HasPrefix(e, "./") || strings.HasPrefix(e, "../") ||
		strings.HasPrefix(e, `.\`) || strings.HasPrefix(e, `..\`) || driveRE.MatchString(e)
}

// IsPathSetting reports whether a setting is a file-system location by its
// name (ends with _DIR, _DIRECTORY, _PATH, _FILE or _FOLDER) or its
// example value (LooksLikePath), the example is not a URL and the name is
// not one a browser build reads (NEXT_PUBLIC_ and similar). The web UI's
// lib/storagePath.ts has the same rule.
func IsPathSetting(name, example string) bool {
	e := trimQuotes(example)
	if strings.Contains(e, "://") {
		return false
	}
	for _, p := range []string{"NEXT_PUBLIC_", "VITE_", "PUBLIC_", "REACT_APP_"} {
		if strings.HasPrefix(strings.ToUpper(name), p) {
			return false // read by a browser build, never a file here
		}
	}
	return hasSuffix(name, pathSuffixes) != "" || LooksLikePath(e)
}

// StoragePathFor is the path inside storage a setting should use, derived
// from the example's last path segments: /secrets/app-secrets.json ->
// <storage>\secrets\app-secrets.json, /data/assets -> <storage>\assets,
// ./.assets -> <storage>\assets (leading dots dropped). With no usable
// example: <storage>\<name lowercased without its suffix>. A file keeps its
// folder (the last two segments); a folder keeps its own name only. Leading
// generic Linux folders (data, var, app...) are dropped.
func StoragePathFor(storage, name, example string) string {
	segs := pathSegments(example)
	if LooksLikePath(example) && len(segs) > 0 {
		last := segs[len(segs)-1]
		keep := 1
		if hasSuffix(name, folderSuffixes) == "" && hasExtension(last) {
			keep = 2
		}
		if len(segs) > keep {
			segs = segs[len(segs)-keep:]
		}
		for len(segs) > 1 && genericFolders[strings.ToLower(segs[0])] {
			segs = segs[1:]
		}
		return storage + `\` + strings.Join(segs, `\`)
	}
	base := strings.ToLower(name)
	if s := hasSuffix(name, pathSuffixes); s != "" {
		base = strings.ToLower(name[:len(name)-len(s)])
	}
	if base == "" {
		base = "files"
	}
	return storage + `\` + base
}

// pathSegments splits a path on / and \, dropping a drive, empty parts, .
// and .., and the leading dots of each part.
func pathSegments(p string) []string {
	p = trimQuotes(p)
	if driveRE.MatchString(p) {
		p = p[2:]
	}
	var out []string
	for _, s := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		s = strings.TrimLeft(s, ".")
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func hasExtension(seg string) bool {
	i := strings.LastIndexByte(seg, '.')
	return i > 0 && i < len(seg)-1
}

func hasSuffix(name string, suffixes []string) string {
	u := strings.ToUpper(name)
	for _, s := range suffixes {
		if strings.HasSuffix(u, s) && len(u) > len(s) {
			return s
		}
	}
	return ""
}

func trimQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
	}
	return s
}

// insideStorage returns p relative to storage when p is an absolute path
// inside it (or storage itself, "."), else "".
func insideStorage(storage, p string) string {
	p = trimQuotes(p)
	if storage == "" || !filepath.IsAbs(p) {
		return ""
	}
	rel, err := filepath.Rel(filepath.Clean(storage), filepath.Clean(p))
	if err != nil || rel == ".." || strings.HasPrefix(rel, `..\`) || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return ""
	}
	return rel
}

// StorageFolders returns the folders to create for the site's settings
// whose value is an absolute path inside storage: the folder itself when
// the name ends with _DIR, _DIRECTORY or _FOLDER, else its parent folder.
// Every result is inside storage.
func StorageFolders(storage string, vars map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	for name, v := range vars {
		rel := insideStorage(storage, v)
		if rel == "" || rel == "." {
			continue
		}
		dir := filepath.Join(filepath.Clean(storage), rel)
		// Only a name that says "folder" gets the path itself created. For
		// anything else the path may be a file (APP_SECRETS_FILE=...\app_secrets
		// has no extension), and a folder made in its place breaks the app
		// for good, while a missing folder is at worst a clear error.
		if hasSuffix(name, folderSuffixes) == "" {
			dir = filepath.Dir(dir)
		}
		if r := insideStorage(storage, dir); r == "" || r == "." || seen[strings.ToLower(dir)] {
			continue
		}
		seen[strings.ToLower(dir)] = true
		out = append(out, dir)
	}
	sort.Strings(out)
	return out
}

// errLinkInStorage refuses to create a folder through a link: the site's
// account can make links in its storage folder, and NextServer must never
// create anything outside it.
var errLinkInStorage = errors.New("a part of the path is a link")

// EnsureStorageFolders creates the folders StorageFolders names, one level
// at a time from storage down, refusing to pass through a symbolic link or
// junction. storage itself must exist. It never creates anything outside
// storage; the first error of each folder is returned joined.
func EnsureStorageFolders(storage string, vars map[string]string) error {
	var errs []error
	root := filepath.Clean(storage)
	for _, dir := range StorageFolders(root, vars) {
		rel := insideStorage(root, dir)
		cur := root
		if fi, err := os.Lstat(cur); err != nil || !fi.IsDir() || fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			errs = append(errs, fmt.Errorf("storage folder %s: %w", root, orLink(err)))
			break
		}
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			cur = filepath.Join(cur, part)
			fi, err := os.Lstat(cur)
			if errors.Is(err, fs.ErrNotExist) {
				if err := os.Mkdir(cur, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
					errs = append(errs, fmt.Errorf("create %s: %w", cur, err))
					break
				}
				continue
			}
			if err != nil {
				errs = append(errs, err)
				break
			}
			if !fi.IsDir() || fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
				if fi.Mode().IsRegular() {
					break // a file of that name: the app's business
				}
				errs = append(errs, fmt.Errorf("create %s: %w", cur, errLinkInStorage))
				break
			}
		}
	}
	return errors.Join(errs...)
}

func orLink(err error) error {
	if err != nil {
		return err
	}
	return errLinkInStorage
}
