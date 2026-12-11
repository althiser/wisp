package source

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ExtractLimits bound an extraction. Zero fields use the defaults.
type ExtractLimits struct {
	MaxFiles int   // default DefaultMaxFiles
	MaxBytes int64 // uncompressed, default DefaultMaxBytes
}

// ExtractStats describes an extracted archive (adapted from spike S6).
type ExtractStats struct {
	TopLevel      string
	GlobalComment string // pax global header comment: the commit SHA for GitHub archives
	Files         int
	Dirs          int
	Bytes         int64
	Symlinks      []string // "name -> target", never created
	Hardlinks     []string
	Rejected      []string // unsafe or Windows-invalid names, not written
	Gitmodules    []string // .gitmodules files
	EmptyDirs     []string // git archive writes gitlinks (submodules) as empty folders
	LFSAttr       []string // .gitattributes files with filter=lfs
	LFSPointers   []string // Git LFS pointer files
}

// Refusal returns an *Error when the tree uses submodules or Git LFS, which
// an archive cannot carry.
func (st *ExtractStats) Refusal() error {
	if len(st.Gitmodules) > 0 {
		return &Error{Code: CodeSubmodules, Message: "This repo uses Git submodules, which NextServer can't fetch."}
	}
	if len(st.LFSAttr) > 0 || len(st.LFSPointers) > 0 {
		return &Error{Code: CodeLFS, Message: "This repo stores files with Git LFS, which NextServer can't fetch."}
	}
	return nil
}

var winReserved = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true}

// WindowsNameProblem returns why a relative slash path cannot be written
// safely on Windows, or "".
func WindowsNameProblem(rel string) string {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, `\`) {
		return "absolute path or backslash"
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return "path traversal or empty segment"
		}
		if strings.ContainsAny(seg, `<>:"|?*`) {
			return "character not allowed on Windows"
		}
		for _, c := range seg {
			if c < 32 {
				return "control character"
			}
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return "trailing dot or space"
		}
		base := strings.ToUpper(seg)
		if i := strings.IndexByte(base, '.'); i >= 0 {
			base = base[:i]
		}
		if winReserved[strings.TrimRight(base, " ")] {
			return "reserved Windows device name"
		}
	}
	return ""
}

const lfsPointerPrefix = "version https://git-lfs.github.com/spec/v1"

// ExtractTarGz extracts a GitHub-style tar.gz into dest (created), stripping
// the single top-level folder. Symlinks and hard links are reported, not
// created. Unsafe names are skipped and reported.
func ExtractTarGz(ctx context.Context, r io.Reader, dest string, lim ExtractLimits) (*ExtractStats, error) {
	if lim.MaxFiles <= 0 {
		lim.MaxFiles = DefaultMaxFiles
	}
	if lim.MaxBytes <= 0 {
		lim.MaxBytes = DefaultMaxBytes
	}
	st := &ExtractStats{}
	destAbs, err := filepath.Abs(dest)
	if err != nil {
		return st, err
	}
	if err := os.MkdirAll(destAbs, 0o755); err != nil {
		return st, err
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return st, fmt.Errorf("gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	dirChildren := map[string]int{}
	var dirs []string
	for {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return st, fmt.Errorf("tar: %w", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			st.GlobalComment = h.PAXRecords["comment"]
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		top, rel, _ := strings.Cut(name, "/")
		if st.TopLevel == "" {
			st.TopLevel = top
		} else if top != st.TopLevel {
			return st, fmt.Errorf("archive has more than one top-level entry (%q and %q)", st.TopLevel, top)
		}
		if rel == "" {
			continue
		}
		if why := WindowsNameProblem(rel); why != "" {
			st.Rejected = append(st.Rejected, rel+" ("+why+")")
			continue
		}
		parent := path.Dir(rel)
		if parent == "." {
			parent = ""
		}
		dirChildren[parent]++
		target := filepath.Join(destAbs, filepath.FromSlash(rel))
		if !strings.HasPrefix(target, destAbs+string(os.PathSeparator)) {
			st.Rejected = append(st.Rejected, rel+" (escapes destination)")
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			st.Dirs++
			dirs = append(dirs, rel)
			if err := os.MkdirAll(target, 0o755); err != nil {
				return st, err
			}
		case tar.TypeReg, tar.TypeRegA:
			st.Files++
			st.Bytes += h.Size
			if st.Files > lim.MaxFiles {
				return st, &Error{Code: CodeFetchFailed, Message: fmt.Sprintf("The repo has more than %s files, the most NextServer accepts.", countText(lim.MaxFiles))}
			}
			if st.Bytes > lim.MaxBytes {
				return st, &Error{Code: CodeFetchFailed, Message: fmt.Sprintf("The repo is over %s, larger than NextServer allows.", SizeText(lim.MaxBytes))}
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return st, err
			}
			base := path.Base(rel)
			var src io.Reader = tr
			if h.Size <= 1024 || base == ".gitattributes" {
				b, err := io.ReadAll(io.LimitReader(tr, 4<<20))
				if err != nil {
					return st, err
				}
				if bytes.HasPrefix(b, []byte(lfsPointerPrefix)) {
					st.LFSPointers = append(st.LFSPointers, rel)
				}
				if base == ".gitattributes" && bytes.Contains(b, []byte("filter=lfs")) {
					st.LFSAttr = append(st.LFSAttr, rel)
				}
				src = io.MultiReader(bytes.NewReader(b), tr)
			}
			if base == ".gitmodules" {
				st.Gitmodules = append(st.Gitmodules, rel)
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if err != nil {
				return st, err
			}
			_, err = io.Copy(f, io.LimitReader(src, h.Size))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return st, err
			}
			if !h.ModTime.IsZero() {
				os.Chtimes(target, h.ModTime, h.ModTime)
			}
		case tar.TypeSymlink:
			st.Symlinks = append(st.Symlinks, rel+" -> "+h.Linkname)
		case tar.TypeLink:
			st.Hardlinks = append(st.Hardlinks, rel+" => "+h.Linkname)
		default:
			st.Rejected = append(st.Rejected, fmt.Sprintf("%s (unsupported entry type %q)", rel, h.Typeflag))
		}
	}
	for _, d := range dirs {
		if dirChildren[d] == 0 {
			st.EmptyDirs = append(st.EmptyDirs, d)
		}
	}
	return st, nil
}
