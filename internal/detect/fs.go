package detect

import (
	"io"
	"io/fs"
	"os"
)

// FS is what detection reads. Names are OS paths built with filepath.Join
// from the srcDir given to [DetectFS], as with the real disk ([OS]). A
// sparse copy of a GitHub commit (package source) implements it too, so a
// repository can be inspected without downloading it: it knows every path
// and fetches a file's content only when detection reads it.
//
// The methods behave as their package os namesakes: ReadDir is sorted by
// name, a missing name is an error wrapping fs.ErrNotExist, and on Windows
// names match without regard to case.
type FS interface {
	ReadFile(name string) ([]byte, error)
	// Open is used for files detection reads only the start of
	// (pnpm-lock.yaml).
	Open(name string) (io.ReadCloser, error)
	Stat(name string) (fs.FileInfo, error)
	ReadDir(name string) ([]fs.DirEntry, error)
}

// Prefetcher is implemented by an FS whose reads are slow (each one a
// request): detection names the files it is about to read, so they can be
// fetched together. Names that do not exist are ignored.
type Prefetcher interface {
	Prefetch(names []string)
}

// OS is the real file system.
var OS FS = osFS{}

type osFS struct{}

func (osFS) ReadFile(name string) ([]byte, error)       { return os.ReadFile(name) }
func (osFS) Open(name string) (io.ReadCloser, error)    { return os.Open(name) }
func (osFS) Stat(name string) (fs.FileInfo, error)      { return os.Stat(name) }
func (osFS) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(name) }

// prefetch passes names to fsys's Prefetch, if it has one.
func prefetch(fsys FS, names ...string) {
	if p, ok := fsys.(Prefetcher); ok && len(names) > 0 {
		p.Prefetch(names)
	}
}
