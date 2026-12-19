package backup

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// A site backup file (wisp-<site>-<UTC>.wispbak) is a zip whose
// entries are stored, not compressed (the dump and the snapshot are already
// compressed, the settings are encrypted):
//
//	database.dump   pg_dump custom format            (when the site has a database)
//	redis.rdb       a fresh Redis snapshot           (when the site's Redis is on)
//	settings.nxsx   the site's variables, sealed with the backup password
//	                (package secrets' export format)  (when it has any and a password is set)
//	storage/...     the storage folder, file by file (unless the site leaves it out)
//	site.json       the site's configuration         (always)
//	manifest.json   written last: what is in the file, with sizes and SHA-256
//
// A part is trusted only when its bytes match the manifest; storage files
// are checked one by one. Entry names are checked before anything is
// written (no absolute paths, no "..", no drive or stream names).

// Part names.
const (
	PartDatabase = "database"
	PartRedis    = "redis"
	PartSettings = "settings"
	PartStorage  = "storage"
	PartSite     = "site"
)

// AllParts in restore order.
var AllParts = []string{PartDatabase, PartRedis, PartSettings, PartStorage, PartSite}

const (
	archiveFormat  = "wisp-site-backup"
	archiveVersion = 1
	manifestName   = "manifest.json"
	storagePrefix  = "storage/"
	manifestLimit  = 64 << 20
	siteJSONLimit  = 1 << 20
	settingsLimit  = 64 << 20
)

var partEntry = map[string]string{
	PartDatabase: "database.dump",
	PartRedis:    "redis.rdb",
	PartSettings: "settings.nxsx",
	PartSite:     "site.json",
}

// Manifest is manifest.json.
type Manifest struct {
	Format    string         `json:"format"`
	Version   int            `json:"version"`
	WISP      string         `json:"wispVersion"`
	Site      string         `json:"site"`
	Kind      string         `json:"kind"`
	CreatedAt time.Time      `json:"createdAt"`
	Parts     []ManifestPart `json:"parts"`
	Database  string         `json:"database,omitempty"`
	Postgres  string         `json:"postgresVersion,omitempty"`
	// DatabaseEnvKey is the name of the managed connection variable.
	DatabaseEnvKey string `json:"databaseEnvKey,omitempty"`
	// Packs are the extension packs the database had (SPEC section 22); a
	// restore installs them first.
	Packs []string `json:"packs,omitempty"`
	Redis string   `json:"redisVersion,omitempty"`
	// KeySalt and KeyID identify the backup password the settings were
	// sealed with (a salted fingerprint, password.go); never the password.
	KeySalt string `json:"keySalt,omitempty"`
	KeyID   string `json:"keyId,omitempty"`
	// Storage lists every storage file (path relative to the folder, slash
	// form) with its size and SHA-256; Folders the folders (so empty ones
	// come back too); Skipped what was left out and why.
	Storage  []StorageFile `json:"storage,omitempty"`
	Folders  []string      `json:"folders,omitempty"`
	Skipped  []SkippedFile `json:"skipped,omitempty"`
	Warnings []string      `json:"warnings,omitempty"`
}

// ManifestPart is one part's entry: its size and SHA-256 (storage: the sum
// of its files' sizes and no checksum, and Files).
type ManifestPart struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
	Files  int    `json:"files,omitempty"`
}

// StorageFile is one file of the storage folder.
type StorageFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// SkippedFile is a storage entry that is not in the backup.
type SkippedFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"` // "link" or "unreadable"
}

// Has reports whether the manifest lists part.
func (mf *Manifest) Has(part string) bool { return mf.part(part) != nil }

func (mf *Manifest) part(name string) *ManifestPart {
	for i := range mf.Parts {
		if mf.Parts[i].Name == name {
			return &mf.Parts[i]
		}
	}
	return nil
}

// PartNames lists the parts present, in restore order.
func (mf *Manifest) PartNames() []string {
	out := []string{}
	for _, p := range AllParts {
		if mf.Has(p) {
			out = append(out, p)
		}
	}
	return out
}

// errDamaged is a file that is not a site backup or does not match its
// manifest.
var errDamaged = errors.New("the backup file is damaged or was changed")

// ---- writing --------------------------------------------------------------

// packer writes an archive. Parts are added in any order; Close writes the
// manifest last.
type packer struct {
	f  *os.File
	zw *zip.Writer
	mf *Manifest
}

func newPacker(file string, mf *Manifest) (*packer, error) {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &packer{f: f, zw: zip.NewWriter(f), mf: mf}, nil
}

func (p *packer) entry(name string, modified time.Time) (io.Writer, error) {
	h := &zip.FileHeader{Name: name, Method: zip.Store}
	if !modified.IsZero() {
		h.Modified = modified
	}
	return p.zw.CreateHeader(h)
}

// addFile stores the file src as part (database, redis, settings, site).
func (p *packer) addFile(part, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	w, err := p.entry(partEntry[part], p.mf.CreatedAt)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), in)
	if err != nil {
		return err
	}
	p.mf.Parts = append(p.mf.Parts, ManifestPart{Name: part, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))})
	return nil
}

// addBytes stores b as part.
func (p *packer) addBytes(part string, b []byte) error {
	w, err := p.entry(partEntry[part], p.mf.CreatedAt)
	if err != nil {
		return err
	}
	if _, err := w.Write(b); err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	p.mf.Parts = append(p.mf.Parts, ManifestPart{Name: part, Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])})
	return nil
}

// addStorage stores the folder dir file by file. Links, junctions and
// other reparse points are skipped (never followed); a file that cannot be
// opened is skipped. Both are recorded in the manifest. A file that fails
// half-way through is an error (its entry would be incomplete). Files the
// app writes meanwhile are read as they are.
func (p *packer) addStorage(dir string) error {
	part := ManifestPart{Name: PartStorage}
	err := filepath.WalkDir(dir, func(full string, d fs.DirEntry, err error) error {
		rel, rerr := filepath.Rel(dir, full)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if err != nil {
			if full == dir {
				if errors.Is(err, fs.ErrNotExist) {
					return fs.SkipAll
				}
				return err
			}
			p.mf.Skipped = append(p.mf.Skipped, SkippedFile{Path: rel, Reason: "unreadable"})
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if full == dir {
			return nil
		}
		switch t := d.Type(); {
		case t.IsDir():
			if !safeRel(rel) {
				p.mf.Skipped = append(p.mf.Skipped, SkippedFile{Path: rel, Reason: "unreadable"})
				return fs.SkipDir
			}
			p.mf.Folders = append(p.mf.Folders, rel)
			_, err := p.entry(storagePrefix+rel+"/", time.Time{})
			return err
		case !t.IsRegular():
			// A symbolic link, junction or other reparse point.
			p.mf.Skipped = append(p.mf.Skipped, SkippedFile{Path: rel, Reason: "link"})
			return nil
		}
		if !safeRel(rel) {
			p.mf.Skipped = append(p.mf.Skipped, SkippedFile{Path: rel, Reason: "unreadable"})
			return nil
		}
		in, err := os.Open(full)
		if err != nil {
			p.mf.Skipped = append(p.mf.Skipped, SkippedFile{Path: rel, Reason: "unreadable"})
			return nil
		}
		defer in.Close()
		var mod time.Time
		if fi, err := in.Stat(); err == nil {
			mod = fi.ModTime()
		}
		w, err := p.entry(storagePrefix+rel, mod)
		if err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(w, h), in)
		if err != nil {
			return fmt.Errorf("read %s: %w", rel, err)
		}
		p.mf.Storage = append(p.mf.Storage, StorageFile{Path: rel, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))})
		part.Size += n
		part.Files++
		return nil
	})
	if err != nil {
		return err
	}
	p.mf.Parts = append(p.mf.Parts, part)
	return nil
}

// Close writes the manifest and closes the file.
func (p *packer) Close() error {
	sort.SliceStable(p.mf.Parts, func(i, j int) bool { return partOrder(p.mf.Parts[i].Name) < partOrder(p.mf.Parts[j].Name) })
	b, err := json.MarshalIndent(p.mf, "", "  ")
	if err == nil {
		var w io.Writer
		if w, err = p.entry(manifestName, p.mf.CreatedAt); err == nil {
			_, err = w.Write(b)
		}
	}
	if cerr := p.zw.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = p.f.Sync()
	}
	if cerr := p.f.Close(); err == nil {
		err = cerr
	}
	return err
}

// abort closes the file without a manifest (the caller deletes it).
func (p *packer) abort() { p.f.Close() }

func partOrder(name string) int {
	for i, p := range AllParts {
		if p == name {
			return i
		}
	}
	return len(AllParts)
}

// safeRel reports whether rel (slash form, relative) is a path that can be
// written back under a folder: no empty, "." or ".." parts, no drive or
// stream (":"), no backslash, and a name Windows allows.
func safeRel(rel string) bool {
	if rel == "" || strings.ContainsAny(rel, "\\:\x00") || strings.HasPrefix(rel, "/") || len(rel) > 4000 {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return filepath.IsLocal(filepath.FromSlash(rel))
}

// ---- reading --------------------------------------------------------------

// archive is an opened backup file.
type archive struct {
	zr *zip.ReadCloser
	mf Manifest
	// entries by name
	byName map[string]*zip.File
}

// openArchive opens file and reads and checks its manifest: the format,
// the parts' names, and that every part listed has its entry. It does not
// read the parts.
func openArchive(file string) (*archive, error) {
	zr, err := zip.OpenReader(file)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return nil, err
		}
		return nil, errDamaged
	}
	a := &archive{zr: zr, byName: map[string]*zip.File{}}
	for _, f := range zr.File {
		if _, dup := a.byName[f.Name]; dup {
			zr.Close()
			return nil, errDamaged
		}
		a.byName[f.Name] = f
	}
	mf, ok := a.byName[manifestName]
	if !ok || mf.UncompressedSize64 > manifestLimit {
		zr.Close()
		return nil, errDamaged
	}
	b, err := readEntry(mf, manifestLimit)
	if err != nil || json.Unmarshal(b, &a.mf) != nil || a.mf.Format != archiveFormat {
		zr.Close()
		return nil, errDamaged
	}
	if a.mf.Version > archiveVersion {
		zr.Close()
		return nil, errNewerFormat
	}
	if !siteNameRE.MatchString(a.mf.Site) || !a.mf.Has(PartSite) {
		zr.Close()
		return nil, errDamaged
	}
	seen := map[string]bool{}
	for _, p := range a.mf.Parts {
		if seen[p.Name] || partOrder(p.Name) == len(AllParts) {
			zr.Close()
			return nil, errDamaged
		}
		seen[p.Name] = true
		if p.Name == PartStorage {
			continue
		}
		f, ok := a.byName[partEntry[p.Name]]
		if !ok || int64(f.UncompressedSize64) != p.Size || len(p.SHA256) != 64 {
			zr.Close()
			return nil, errDamaged
		}
	}
	if a.mf.Has(PartStorage) {
		var total int64
		for _, s := range a.mf.Storage {
			f, ok := a.byName[storagePrefix+s.Path]
			if !safeRel(s.Path) || !ok || int64(f.UncompressedSize64) != s.Size || len(s.SHA256) != 64 {
				zr.Close()
				return nil, errDamaged
			}
			total += s.Size
		}
		for _, d := range a.mf.Folders {
			if !safeRel(d) {
				zr.Close()
				return nil, errDamaged
			}
		}
		if p := a.mf.part(PartStorage); p.Size != total || p.Files != len(a.mf.Storage) {
			zr.Close()
			return nil, errDamaged
		}
	}
	return a, nil
}

var errNewerFormat = errors.New("the backup was made by a newer WISP")

func (a *archive) Close() error { return a.zr.Close() }

func readEntry(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errDamaged
	}
	return b, nil
}

// partBytes reads a small part (settings, site) and checks it.
func (a *archive) partBytes(part string, limit int64) ([]byte, error) {
	p := a.mf.part(part)
	if p == nil {
		return nil, errDamaged
	}
	b, err := readEntry(a.byName[partEntry[part]], limit)
	if err != nil {
		return nil, errDamaged
	}
	sum := sha256.Sum256(b)
	if int64(len(b)) != p.Size || hex.EncodeToString(sum[:]) != p.SHA256 {
		return nil, errDamaged
	}
	return b, nil
}

// extractPart copies a part (database, redis) to dst and checks it.
func (a *archive) extractPart(part, dst string) error {
	p := a.mf.part(part)
	if p == nil {
		return errDamaged
	}
	return extractEntry(a.byName[partEntry[part]], dst, p.Size, p.SHA256)
}

func extractEntry(f *zip.File, dst string, size int64, sum string) error {
	rc, err := f.Open()
	if err != nil {
		return errDamaged
	}
	defer rc.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(rc, size+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		var pe *fs.PathError
		if errors.As(err, &pe) {
			return err // writing on this PC failed
		}
		return errDamaged
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != sum {
		os.Remove(dst)
		return errDamaged
	}
	return nil
}

// verify checks every part listed in parts (storage file by file) against
// the manifest without keeping anything.
func (a *archive) verify(parts []string) error {
	check := func(f *zip.File, size int64, sum string) error {
		rc, err := f.Open()
		if err != nil {
			return errDamaged
		}
		defer rc.Close()
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(rc, size+1))
		if err != nil || n != size || hex.EncodeToString(h.Sum(nil)) != sum {
			return errDamaged
		}
		return nil
	}
	for _, part := range parts {
		p := a.mf.part(part)
		if p == nil {
			return errDamaged
		}
		if part == PartStorage {
			for _, s := range a.mf.Storage {
				if err := check(a.byName[storagePrefix+s.Path], s.Size, s.SHA256); err != nil {
					return err
				}
			}
			continue
		}
		if err := check(a.byName[partEntry[part]], p.Size, p.SHA256); err != nil {
			return err
		}
	}
	return nil
}

// extractStorage writes the storage files into dir (which must not exist
// yet), checking each against the manifest. On failure dir is removed.
func (a *archive) extractStorage(dir string) error {
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	fail := func(err error) error {
		os.RemoveAll(dir)
		return err
	}
	for _, d := range a.mf.Folders {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(d)), 0o755); err != nil {
			return fail(err)
		}
	}
	for _, s := range a.mf.Storage {
		dst := filepath.Join(dir, filepath.FromSlash(s.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fail(err)
		}
		if err := extractEntry(a.byName[storagePrefix+s.Path], dst, s.Size, s.SHA256); err != nil {
			return fail(err)
		}
		if f := a.byName[storagePrefix+s.Path]; !f.Modified.IsZero() {
			os.Chtimes(dst, f.Modified, f.Modified)
		}
	}
	return nil
}

// siteConfig reads site.json.
func (a *archive) siteConfig() (SiteConfig, error) {
	b, err := a.partBytes(PartSite, siteJSONLimit)
	if err != nil {
		return SiteConfig{}, err
	}
	var c SiteConfig
	if err := json.Unmarshal(b, &c); err != nil || c.Format != siteConfigFormat {
		return SiteConfig{}, errDamaged
	}
	return c, nil
}

// warningsOf are the plain sentences for a manifest's warnings.
func warningsOf(mf *Manifest) []string {
	out := append([]string{}, mf.Warnings...)
	links, unread := 0, 0
	for _, s := range mf.Skipped {
		if s.Reason == "link" {
			links++
		} else {
			unread++
		}
	}
	if unread > 0 {
		out = append(out, plural(unread, "file in the storage folder couldn't be read, so it isn't", "files in the storage folder couldn't be read, so they aren't")+" in this backup.")
	}
	if links > 0 {
		out = append(out, plural(links, "link in the storage folder was", "links in the storage folder were")+" left out (links are never followed).")
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
