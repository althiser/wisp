package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Backup files. WISP writes, at a destination, only files named
//
//	wisp-<site>-<UTC yyyyMMddTHHmmssZ>.wispbak    (whole-site backups)
//
// and, before whole-site backups, it wrote
//
//	wisp-<database>-<UTC yyyyMMddTHHmmssZ>.dump   with a <name>.json sidecar
//
// A file is WISP's own only when its name matches one pattern exactly
// for this site (or its database) and its manifest (or sidecar) agrees
// (ownFiles). Listing, restore and retention all go through ownFiles, so
// nothing else in a folder, however it is named, is ever offered, read or
// deleted.

const (
	filePrefix   = "wisp-"
	fileExt      = ".dump"
	siteExt      = ".wispbak"
	oldSiteExt   = ".nsbackup"
	sidecarExt   = ".json"
	partialExt   = ".partial"
	stampLayout  = "20060102T150405Z"
	sidecarProd  = "WISP"
	sidecarLimit = 64 << 10
)

// File formats (File.Format).
const (
	FormatSite     = "site"
	FormatDatabase = "database"
)

// dbNameRE is the shape of a managed database name (package postgres
// allows no other); siteNameRE the shape of a site name (package engine).
var (
	dbNameRE   = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	siteNameRE = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,38}[a-z0-9])?$`)
)

// FileName is the legacy backup file name of database db taken at t.
func FileName(db string, t time.Time) string {
	return filePrefix + db + "-" + t.UTC().Format(stampLayout) + fileExt
}

// SiteFileName is the backup file name of site taken at t.
func SiteFileName(site string, t time.Time) string {
	return filePrefix + site + "-" + t.UTC().Format(stampLayout) + siteExt
}

func parseStamp(rest, ext string) (time.Time, bool) {
	stamp, ok := strings.CutSuffix(rest, ext)
	if !ok || len(stamp) != len(stampLayout) {
		return time.Time{}, false
	}
	t, err := time.Parse(stampLayout, stamp)
	if err != nil || t.UTC().Format(stampLayout) != stamp {
		return time.Time{}, false
	}
	return t, true
}

// parseFileName returns the time in a legacy backup file name of database db.
func parseFileName(db, name string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(name, filePrefix+db+"-")
	if !ok || !dbNameRE.MatchString(db) {
		return time.Time{}, false
	}
	return parseStamp(rest, fileExt)
}

// parseSiteFileName returns the time in a backup file name of site.
func parseSiteFileName(site, name string) (time.Time, bool) {
	actual, stamp, ok := parseAnySiteFileName(name)
	return stamp, ok && actual == site
}

// parseAnySiteFileName returns the site and time of any site backup name.
func parseAnySiteFileName(name string) (string, time.Time, bool) {
	rest, ok := strings.CutPrefix(name, filePrefix)
	ext := siteExt
	if strings.HasSuffix(rest, oldSiteExt) {
		ext = oldSiteExt
	}
	if !ok || len(rest) < len(stampLayout)+len(ext)+2 {
		return "", time.Time{}, false
	}
	cut := len(rest) - len(stampLayout) - len(ext)
	site, tail := rest[:cut-1], rest[cut:]
	if rest[cut-1] != '-' || !siteNameRE.MatchString(site) {
		return "", time.Time{}, false
	}
	t, ok := parseStamp(tail, ext)
	return site, t, ok
}

// ValidFileName reports whether name is a legacy backup file name of
// database db (and so a safe single path element).
func ValidFileName(db, name string) bool {
	_, ok := parseFileName(db, name)
	return ok
}

// sidecar is the .json next to each legacy backup file.
type sidecar struct {
	Product   string    `json:"product"`
	Database  string    `json:"database"`
	File      string    `json:"file"`
	Kind      string    `json:"kind"`
	CreatedAt time.Time `json:"createdAt"`
	SizeBytes int64     `json:"sizeBytes"`
	SHA256    string    `json:"sha256"`
}

// File is one of a site's backups at its destination.
type File struct {
	Name      string
	Format    string // FormatSite or FormatDatabase
	Kind      string // KindScheduled, KindManual or KindSafety
	CreatedAt time.Time
	SizeBytes int64
	SHA256    string   // legacy files: from the sidecar
	Parts     []string // in restore order
	Warnings  int
	// KeySalt and KeyID: the backup password's fingerprint ("" without
	// settings). KeyMatches is filled in by Files.
	KeySalt, KeyID string
	KeyMatches     *bool
	Site           string // the site in the manifest
}

// ownBackups lists database db's legacy backups in dir, newest first: files
// whose name matches the pattern and whose sidecar names this product, this
// database, this file and its actual size. Anything else is left out.
func ownBackups(dir, db string) ([]File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []File
	for _, e := range entries {
		name := e.Name()
		stamp, ok := parseFileName(db, name)
		if !ok || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		sc, ok := readSidecar(filepath.Join(dir, name+sidecarExt))
		if !ok || sc.Product != sidecarProd || sc.Database != db || sc.File != name || sc.SizeBytes != info.Size() || len(sc.SHA256) != 64 {
			continue
		}
		out = append(out, File{Name: name, Format: FormatDatabase, Kind: sc.Kind, CreatedAt: stamp, SizeBytes: sc.SizeBytes, SHA256: sc.SHA256, Parts: []string{PartDatabase}})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// siteFileOf reads the manifest of the site backup dir\name and returns
// it as a File, if it is a backup of site.
func siteFileOf(dir, name, site string) (File, bool) {
	stamp, ok := parseSiteFileName(site, name)
	if !ok {
		return File{}, false
	}
	p := filepath.Join(dir, name)
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return File{}, false
	}
	a, err := openArchive(p)
	if err != nil {
		return File{}, false
	}
	defer a.Close()
	if a.mf.Site != site {
		return File{}, false
	}
	return File{Name: name, Format: FormatSite, Kind: a.mf.Kind, CreatedAt: stamp, SizeBytes: fi.Size(), Parts: a.mf.PartNames(),
		Warnings: len(warningsOf(&a.mf)), KeySalt: a.mf.KeySalt, KeyID: a.mf.KeyID, Site: a.mf.Site}, true
}

// ownFiles lists the site's backups in dir, newest first: its site backup
// files whose manifest names it, and the legacy backups of its database db
// ("" for none).
func ownFiles(dir, site, db string) ([]File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []File
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		if f, ok := siteFileOf(dir, e.Name(), site); ok {
			out = append(out, f)
		}
	}
	if db != "" {
		legacy, err := ownBackups(dir, db)
		if err != nil {
			return nil, err
		}
		out = append(out, legacy...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func readSidecar(path string) (sidecar, bool) {
	f, err := os.Open(path)
	if err != nil {
		return sidecar{}, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > sidecarLimit {
		return sidecar{}, false
	}
	var sc sidecar
	if err := json.NewDecoder(io.LimitReader(f, sidecarLimit)).Decode(&sc); err != nil {
		return sidecar{}, false
	}
	return sc, true
}

// applyRetention deletes the site's own backups in the current run's group
// beyond the newest keep. Manual, scheduled and legacy regular backups
// share one group. Safety backups have their own group because they may
// hold only the parts selected for a restore.
func applyRetention(dir, site, db, kind string, keep int) ([]string, error) {
	if keep < 1 {
		return nil, errors.New("retention must keep at least one backup")
	}
	files, err := ownFiles(dir, site, db)
	if err != nil {
		return nil, err
	}
	var deleted []string
	var errs []error
	kept, safety := 0, kind == KindSafety
	for _, f := range files {
		if (f.Kind == KindSafety) != safety {
			continue
		}
		if kept < keep {
			kept++
			continue
		}
		p := filepath.Join(dir, f.Name)
		if err := os.Remove(p); err != nil {
			errs = append(errs, err)
			continue
		}
		if f.Format == FormatDatabase {
			if err := os.Remove(p + sidecarExt); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		deleted = append(deleted, f.Name)
	}
	return deleted, errors.Join(errs...)
}

// hashFile returns the size and SHA-256 of a file.
func hashFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// copyIn copies src into dir as name: under a temporary name first, flushed
// to disk, then renamed, then read back and compared with want (the
// SHA-256 of src). A legacy sidecar sc (nil for a site backup) is written
// the same way before the rename. On failure nothing it made is left.
func copyIn(src, dir, name string, sc *sidecar, want string) error {
	final := filepath.Join(dir, name)
	partial := final + partialExt
	side := final + sidecarExt
	if _, err := os.Lstat(final); err == nil {
		return fmt.Errorf("%s already exists", final)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != want {
		err = errors.New("the staged file changed while it was copied")
	}
	if err == nil && sc != nil {
		err = writeSidecar(side, *sc)
	}
	if err == nil {
		err = os.Rename(partial, final)
	}
	if err != nil {
		os.Remove(partial)
		if sc != nil {
			os.Remove(side)
		}
		return err
	}
	_, got, err := hashFile(final)
	if err == nil && got != want {
		err = errMismatch
	}
	if err != nil {
		os.Remove(final)
		if sc != nil {
			os.Remove(side)
		}
		return err
	}
	return nil
}

var errMismatch = errors.New("the copy does not match the original")

func writeSidecar(path string, sc sidecar) error {
	b, err := json.MarshalIndent(sc, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + partialExt
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// fetch copies a legacy backup out of dir into the staging file dst and
// checks it against its sidecar.
func fetch(dir string, f File, dst string) error {
	in, err := os.Open(filepath.Join(dir, f.Name))
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && (n != f.SizeBytes || hex.EncodeToString(h.Sum(nil)) != f.SHA256) {
		err = errMismatch
	}
	if err != nil {
		os.Remove(dst)
	}
	return err
}

// fetchCopy copies src to dst (a site backup into staging) and returns
// its size.
func fetchCopy(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
	}
	return n, err
}
