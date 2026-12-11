package source

import (
	"bufio"
	"compress/gzip"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
)

// linkableExtensions are the file types a folder copy shares with the
// previous release through a hard link when they are unchanged (SPEC
// section 7): images, fonts, audio, video, documents and archives, which
// builds read but do not rewrite. Everything else (SVG, JSON, text, source,
// config, lockfiles, anything unknown) is always copied. Files of these
// types are made read-only in every release unless the site copies every
// file, so a tool that writes one in place fails instead of changing
// another release.
const linkableExtensions = ".png .jpg .jpeg .jfif .gif .webp .avif .ico .bmp .tif .tiff .heic .heif " +
	".woff .woff2 .ttf .otf .eot " +
	".mp3 .wav .ogg .oga .opus .flac .m4a .aac .mp4 .m4v .webm .ogv .mov .avi .mkv " +
	".pdf .zip .gz .tgz .7z .rar .bz2 .xz"

var linkable = func() map[string]bool {
	m := map[string]bool{}
	for _, e := range strings.Fields(linkableExtensions) {
		m[e] = true
	}
	return m
}()

// Linkable reports whether a file of this name is an asset a folder copy
// may share with the previous release (linkableExtensions).
func Linkable(name string) bool { return linkable[strings.ToLower(path.Ext(name))] }

// Manifest lists the files of one folder copy with the size and
// modification time the source file had and its content hash (the hash
// that went into the fingerprint).
type Manifest struct {
	Files map[string]ManifestFile // by relative slash path, as found
}

// ManifestFile is one file of a Manifest. Size is -1 when the file changed
// while it was copied, so it never counts as unchanged.
type ManifestFile struct {
	Size    int64
	ModTime int64 // Unix nanoseconds
	Hash    [32]byte
}

// ManifestPath is where the manifest of a release folder is kept: next to
// it, so nothing is added to the site's own files.
func ManifestPath(folder string) string { return strings.TrimRight(folder, `\/`) + ".files" }

const manifestHeader = "nextserver-files 1"

// WriteManifest saves m (gzip-compressed lines of size, time, hash, path).
func WriteManifest(p string, m *Manifest) error {
	f, err := os.Create(p)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	w := bufio.NewWriter(zw)
	w.WriteString(manifestHeader + "\n")
	for rel, e := range m.Files {
		fmt.Fprintf(w, "%d\t%d\t%x\t%s\n", e.Size, e.ModTime, e.Hash, rel)
	}
	err = w.Flush()
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(p)
	}
	return err
}

// ReadManifest loads a manifest saved by WriteManifest.
func ReadManifest(p string) (*Manifest, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	if !sc.Scan() || sc.Text() != manifestHeader {
		return nil, fmt.Errorf("%s is not a file list", p)
	}
	m := &Manifest{Files: map[string]ManifestFile{}}
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), "\t", 4)
		if len(parts) != 4 || parts[3] == "" {
			return nil, fmt.Errorf("%s: bad line", p)
		}
		var e ManifestFile
		var err1, err2 error
		e.Size, err1 = strconv.ParseInt(parts[0], 10, 64)
		e.ModTime, err2 = strconv.ParseInt(parts[1], 10, 64)
		h, err3 := hex.DecodeString(parts[2])
		if err1 != nil || err2 != nil || err3 != nil || len(h) != len(e.Hash) {
			return nil, fmt.Errorf("%s: bad line", p)
		}
		copy(e.Hash[:], h)
		m.Files[parts[3]] = e
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return m, nil
}
