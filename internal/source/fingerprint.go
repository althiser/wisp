package source

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io/fs"
	"path/filepath"
	"strings"
)

// FingerprintOptions tunes Folder.Fingerprint.
type FingerprintOptions struct {
	// Exclude lists slash-separated relative paths left out of the scan.
	Exclude []string
	// Keep lists slash-separated relative paths included even when a
	// .gitignore or built-in exclude would leave them out (Exclude wins).
	Keep []string
}

// Fingerprint computes a fast metadata fingerprint ("m" + 15 hex digits) of
// the files Folder.Fetch would copy from path, hashing each file's relative
// path, size, and modification time without reading file contents.
func (f *Folder) Fingerprint(ctx context.Context, path string, opt FingerprintOptions) (string, error) {
	src := filepath.Clean(path)
	if _, err := f.Resolve(ctx, Spec{Kind: KindFolder, Path: src}); err != nil {
		return "", err
	}
	w := &folderScan{
		ctx:     ctx,
		skipAbs: f.SkipAbs,
		exclude: map[string]bool{},
		sum:     sha256.New(),
	}
	for _, e := range opt.Exclude {
		if e = cleanRel(e); e != "" {
			w.exclude[e] = true
		}
	}
	for _, k := range opt.Keep {
		if k = cleanRel(k); k != "" {
			w.keep = append(w.keep, k)
		}
	}
	if err := w.walk(src, "", nil, false); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return "", &Error{Code: CodeFetchFailed, Message: "NextServer can't read the folder " + src + ".", Err: err}
	}
	return "m" + hex.EncodeToString(w.sum.Sum(nil))[:15], nil
}

type folderScan struct {
	ctx     context.Context
	skipAbs []string
	exclude map[string]bool
	keep    []string
	sum     hash.Hash
}

func (w *folderScan) keepState(lowerRel string) (inside, above bool) {
	for _, k := range w.keep {
		if lowerRel == k || strings.HasPrefix(lowerRel, k+"/") {
			return true, false
		}
		if strings.HasPrefix(k, lowerRel+"/") {
			above = true
		}
	}
	return false, above
}

func (w *folderScan) isSkipAbs(p string) bool {
	for _, s := range w.skipAbs {
		if strings.EqualFold(p, s) {
			return true
		}
	}
	return false
}

func (w *folderScan) walk(dirAbs, rel string, st ignoreStack, kept bool) error {
	if !kept {
		st = st.with(dirAbs, rel)
	}
	entries, err := readDir(dirAbs)
	if err != nil {
		if rel != "" && errors.Is(err, fs.ErrNotExist) {
			return nil // transient directory removed mid-scan
		}
		return err
	}
	for _, e := range entries {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		name := e.Name()
		childAbs := filepath.Join(dirAbs, name)
		childRel := name
		if rel != "" {
			childRel = rel + "/" + name
		}
		lower := strings.ToLower(childRel)
		inside, above := w.keepState(lower)
		inside = inside || kept
		if e.IsDir() {
			if w.exclude[lower] || w.isSkipAbs(childAbs) {
				continue
			}
			if !inside && !above && (hasName(DefaultFolderExcludes, name) || st.ignored(childRel, true)) {
				continue
			}
			if err := w.walk(childAbs, childRel, st, inside); err != nil {
				return err
			}
			continue
		}
		if w.exclude[lower] || !e.Type().IsRegular() {
			continue
		}
		if !inside && leaveOutScanFile(childRel, name, st) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // transient file removed mid-scan
			}
			return err
		}
		w.sum.Write([]byte(childRel))
		var meta [17]byte
		binary.LittleEndian.PutUint64(meta[1:9], uint64(info.Size()))
		binary.LittleEndian.PutUint64(meta[9:17], uint64(info.ModTime().UnixNano()))
		w.sum.Write(meta[:])
	}
	return nil
}

func leaveOutScanFile(rel, name string, st ignoreStack) bool {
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
