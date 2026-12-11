package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Sparse inspection (docs/api.md section 4): a commit's file list comes from
// one git trees request, and a file's content is fetched (git blobs) only
// when detection reads it, so a large repository is inspected in seconds
// without downloading its archive. Paths the repo's .gitattributes mark
// export-ignore are left out, as the archive leaves them out.

// ErrTreeTruncated: GitHub's file list of the commit is incomplete (over
// 100 000 entries or 7 MB), so a sparse copy can't stand in for the
// archive; download it instead.
var ErrTreeTruncated = errors.New("github: the repo's file list is too long to read in one request")

// ErrBlobTooLarge is returned by SparseFS.ReadFile for a file larger than
// GitHub.SparseMaxBlob.
var ErrBlobTooLarge = errors.New("github: file too large for a sparse read")

// DefaultSparseMaxBlob is the largest file a sparse copy reads.
const DefaultSparseMaxBlob = 1 << 20

// Bounds of the cache of trees and file contents (both are fixed by their
// SHA, so a later inspection of the same commit makes no requests for
// them).
const (
	sparseCacheTrees = 4
	sparseCacheBytes = 32 << 20
	sparseParallel   = 8
)

type treeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

type sparseCache struct {
	mu        sync.Mutex
	trees     map[string][]treeEntry
	treeOrder []string
	blobs     map[string][]byte
	blobOrder []string
	blobBytes int
}

func (c *sparseCache) tree(key string) ([]treeEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.trees[key]
	return t, ok
}

func (c *sparseCache) putTree(key string, t []treeEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.trees == nil {
		c.trees = map[string][]treeEntry{}
	}
	if _, ok := c.trees[key]; ok {
		return
	}
	c.trees[key] = t
	c.treeOrder = append(c.treeOrder, key)
	for len(c.treeOrder) > sparseCacheTrees {
		delete(c.trees, c.treeOrder[0])
		c.treeOrder = c.treeOrder[1:]
	}
}

func (c *sparseCache) blob(sha string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.blobs[sha]
	return b, ok
}

func (c *sparseCache) putBlob(sha string, b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blobs == nil {
		c.blobs = map[string][]byte{}
	}
	if _, ok := c.blobs[sha]; ok || len(b) > sparseCacheBytes/4 {
		return
	}
	c.blobs[sha] = b
	c.blobOrder = append(c.blobOrder, sha)
	c.blobBytes += len(b)
	for c.blobBytes > sparseCacheBytes && len(c.blobOrder) > 0 {
		old := c.blobOrder[0]
		c.blobOrder = c.blobOrder[1:]
		c.blobBytes -= len(c.blobs[old])
		delete(c.blobs, old)
	}
}

func (g *GitHub) repoPath(rev Revision) string {
	return "/repos/" + url.PathEscape(rev.Spec.Owner) + "/" + url.PathEscape(rev.Spec.Repo)
}

// tree lists every entry of the revision's commit (GET
// /repos/{o}/{r}/git/trees/{sha}?recursive=1).
func (g *GitHub) tree(ctx context.Context, rev Revision) ([]treeEntry, error) {
	key := strings.ToLower(rev.Spec.Owner+"/"+rev.Spec.Repo) + "@" + rev.Commit.SHA
	if t, ok := g.cache.tree(key); ok {
		return t, nil
	}
	resp, err := g.request(ctx, g.repoPath(rev)+"/git/trees/"+rev.Commit.SHA+"?recursive=1", "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, g.apiError(resp, "This commit could not be read; the repo may have become private.")
	}
	var body struct {
		Tree      []treeEntry `json:"tree"`
		Truncated bool        `json:"truncated"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&body); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &Error{Code: CodeFetchFailed, Message: "GitHub sent a response NextServer could not read.", Err: err}
	}
	if body.Truncated {
		return nil, ErrTreeTruncated
	}
	g.cache.putTree(key, body.Tree)
	return body.Tree, nil
}

// openBlob streams one file's content (GET /repos/{o}/{r}/git/blobs/{sha}
// as raw bytes).
func (g *GitHub) openBlob(ctx context.Context, rev Revision, sha string) (io.ReadCloser, error) {
	resp, err := g.request(ctx, g.repoPath(rev)+"/git/blobs/"+sha, "application/vnd.github.raw+json")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, g.apiError(resp, "A file of this commit could not be read; the repo may have become private.")
	}
	return resp.Body, nil
}

// readBlob reads one file's content (at most max bytes), from the cache
// when it was read before.
func (g *GitHub) readBlob(ctx context.Context, rev Revision, sha string, max int64) ([]byte, error) {
	if b, ok := g.cache.blob(sha); ok {
		return b, nil
	}
	rc, err := g.openBlob(ctx, rev, sha)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, max))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &Error{Code: CodeFetchFailed, Message: "The download from GitHub failed or was damaged; try again.", Err: err}
	}
	g.cache.putBlob(sha, b)
	return b, nil
}

// SparseFS is a commit of a GitHub repository as a read-only file system
// rooted at an OS path (package detect's FS): the names come from one
// trees request; a file's content is fetched when it is read. Names match
// without regard to case, as on Windows. What an archive download would
// not create is left out: symlinks and names Windows can't use.
//
// A failed fetch is returned to the reader and kept (Err): a reader that
// treats unreadable files as missing would otherwise see a different
// project than the archive holds. A file over the size limit is reported
// by Incomplete, except env files, which detection skips when they are
// that large anyway.
type SparseFS struct {
	g    *GitHub
	ctx  context.Context
	rev  Revision
	root string
	max  int64

	nodes map[string]*sparseNode // lower-case slash path ("" = the top)
	plan  *treePlan

	mu         sync.Mutex
	inflight   map[string]chan struct{}
	err        error
	incomplete string
	requests   atomic.Int64
}

type sparseNode struct {
	name string
	dir  bool
	size int64
	sha  string
	kids []*sparseNode
}

// Sparse lists the revision's files into a SparseFS rooted at root (an OS
// path; nothing is written there). It refuses repositories that use
// submodules or Git LFS and ones over the extraction limits, as Fetch
// does, and returns ErrTreeTruncated when GitHub's list is incomplete.
// ctx bounds every later read.
func (g *GitHub) Sparse(ctx context.Context, rev Revision, root string) (*SparseFS, error) {
	if rev.Commit == nil || rev.Commit.SHA == "" {
		return nil, errors.New("github sparse: revision has no commit; call Resolve first")
	}
	entries, err := g.tree(ctx, rev)
	if err != nil {
		return nil, err
	}
	var requests int64
	max := g.SparseMaxBlob
	if max <= 0 {
		max = DefaultSparseMaxBlob
	}
	attrs, err := readAttrs(entries, func(e treeEntry) ([]byte, error) {
		if _, ok := g.cache.blob(e.SHA); !ok {
			requests++
		}
		return g.readBlob(ctx, rev, e.SHA, 4<<20)
	})
	if err != nil {
		return nil, err
	}
	plan, err := planTree(entries, attrs, g.Limits)
	if err != nil {
		return nil, err
	}
	s := &SparseFS{g: g, ctx: ctx, rev: rev, root: filepath.Clean(root), max: max, plan: plan,
		nodes: map[string]*sparseNode{"": {dir: true}}, inflight: map[string]chan struct{}{}}
	s.requests.Add(requests)
	for _, d := range plan.dirs {
		s.add(d, true, 0, "")
	}
	for _, f := range plan.files {
		s.add(f.path, false, f.size, f.sha)
	}
	for _, n := range s.nodes {
		if n.dir {
			sort.Slice(n.kids, func(i, j int) bool { return n.kids[i].name < n.kids[j].name })
		}
	}
	return s, nil
}

// add records a file or folder and the folders above it.
func (s *SparseFS) add(rel string, dir bool, size int64, sha string) *sparseNode {
	key := strings.ToLower(rel)
	if n, ok := s.nodes[key]; ok {
		if !dir {
			n.dir, n.size, n.sha, n.kids = false, size, sha, nil
		}
		return n
	}
	parent := ""
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		parent = rel[:i]
	}
	p := s.nodes[strings.ToLower(parent)]
	if p == nil {
		p = s.add(parent, true, 0, "")
	}
	n := &sparseNode{name: path.Base(rel), dir: dir, size: size, sha: sha}
	s.nodes[key] = n
	p.kids = append(p.kids, n)
	return n
}

// Size describes the size of the commit's files as an archive holds them.
func (s *SparseFS) Size() RepoSize { return s.plan.size() }

// Requests is the number of file contents fetched from GitHub so far.
func (s *SparseFS) Requests() int { return int(s.requests.Load()) }

// Err returns the first failed fetch, or nil.
func (s *SparseFS) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Incomplete names a file that was read but is too large for a sparse copy
// ("" when none): the result may differ from the archive's.
func (s *SparseFS) Incomplete() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.incomplete
}

func (s *SparseFS) fail(err error) error {
	if s.ctx.Err() != nil {
		err = s.ctx.Err()
	}
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	return err
}

// lookup maps an OS path under the root to its node.
func (s *SparseFS) lookup(op, name string) (*sparseNode, error) {
	rel, err := filepath.Rel(s.root, filepath.Clean(name))
	if err == nil && rel == "." {
		rel = ""
	}
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	n, ok := s.nodes[strings.ToLower(filepath.ToSlash(rel))]
	if !ok {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	return n, nil
}

// content returns a file's content, fetching it once however many readers
// ask at the same time.
func (s *SparseFS) content(n *sparseNode, max int64) ([]byte, error) {
	for {
		if b, ok := s.g.cache.blob(n.sha); ok {
			return b, nil
		}
		s.mu.Lock()
		if ch, ok := s.inflight[n.sha]; ok {
			s.mu.Unlock()
			select {
			case <-ch:
				if b, ok := s.g.cache.blob(n.sha); ok {
					return b, nil
				}
				if err := s.Err(); err != nil {
					return nil, err
				}
				continue
			case <-s.ctx.Done():
				return nil, s.fail(s.ctx.Err())
			}
		}
		ch := make(chan struct{})
		s.inflight[n.sha] = ch
		s.mu.Unlock()
		s.requests.Add(1)
		b, err := s.g.readBlob(s.ctx, s.rev, n.sha, max)
		s.mu.Lock()
		delete(s.inflight, n.sha)
		s.mu.Unlock()
		close(ch)
		if err != nil {
			return nil, s.fail(err)
		}
		return b, nil
	}
}

// ReadFile implements detect.FS.
func (s *SparseFS) ReadFile(name string) ([]byte, error) {
	n, err := s.lookup("open", name)
	if err != nil {
		return nil, err
	}
	if n.dir {
		return nil, &fs.PathError{Op: "read", Path: name, Err: errors.New("is a directory")}
	}
	if n.size > s.max {
		if !strings.HasPrefix(strings.ToLower(n.name), ".env") {
			s.mu.Lock()
			if s.incomplete == "" {
				s.incomplete = name
			}
			s.mu.Unlock()
		}
		return nil, &fs.PathError{Op: "read", Path: name, Err: ErrBlobTooLarge}
	}
	b, err := s.content(n, n.size+1)
	if err != nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: err}
	}
	return append([]byte(nil), b...), nil
}

// Open implements detect.FS: a file read from the start, streamed (only
// what the reader takes is downloaded).
func (s *SparseFS) Open(name string) (io.ReadCloser, error) {
	n, err := s.lookup("open", name)
	if err != nil {
		return nil, err
	}
	if n.dir {
		return nil, &fs.PathError{Op: "read", Path: name, Err: errors.New("is a directory")}
	}
	if b, ok := s.g.cache.blob(n.sha); ok {
		return io.NopCloser(bytes.NewReader(b)), nil
	}
	if n.size <= s.max {
		b, err := s.content(n, n.size+1)
		if err != nil {
			return nil, &fs.PathError{Op: "open", Path: name, Err: err}
		}
		return io.NopCloser(bytes.NewReader(b)), nil
	}
	s.requests.Add(1)
	rc, err := s.g.openBlob(s.ctx, s.rev, n.sha)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: s.fail(err)}
	}
	return &sparseStream{s: s, rc: rc, r: io.LimitReader(rc, n.size)}, nil
}

type sparseStream struct {
	s  *SparseFS
	rc io.ReadCloser
	r  io.Reader
}

func (t *sparseStream) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && err != io.EOF {
		t.s.fail(&Error{Code: CodeFetchFailed, Message: "The download from GitHub failed or was damaged; try again.", Err: err})
	}
	return n, err
}

func (t *sparseStream) Close() error { return t.rc.Close() }

// Stat implements detect.FS.
func (s *SparseFS) Stat(name string) (fs.FileInfo, error) {
	n, err := s.lookup("stat", name)
	if err != nil {
		return nil, err
	}
	return sparseInfo{n}, nil
}

// ReadDir implements detect.FS: the folder's entries sorted by name.
func (s *SparseFS) ReadDir(name string) ([]fs.DirEntry, error) {
	n, err := s.lookup("open", name)
	if err != nil {
		return nil, err
	}
	if !n.dir {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errors.New("not a directory")}
	}
	out := make([]fs.DirEntry, 0, len(n.kids))
	for _, k := range n.kids {
		out = append(out, fs.FileInfoToDirEntry(sparseInfo{k}))
	}
	return out, nil
}

// Prefetch implements detect.Prefetcher: the named files that exist and
// are small enough are fetched together, a few at a time.
func (s *SparseFS) Prefetch(names []string) {
	var todo []*sparseNode
	seen := map[string]bool{}
	for _, name := range names {
		n, err := s.lookup("open", name)
		if err != nil || n.dir || n.size > s.max || seen[n.sha] {
			continue
		}
		if _, ok := s.g.cache.blob(n.sha); ok {
			continue
		}
		seen[n.sha] = true
		todo = append(todo, n)
	}
	if len(todo) == 0 {
		return
	}
	sem := make(chan struct{}, sparseParallel)
	var wg sync.WaitGroup
	for _, n := range todo {
		wg.Add(1)
		sem <- struct{}{}
		go func(n *sparseNode) {
			defer wg.Done()
			defer func() { <-sem }()
			s.content(n, n.size+1)
		}(n)
	}
	wg.Wait()
}

type sparseInfo struct{ n *sparseNode }

func (i sparseInfo) Name() string { return i.n.name }
func (i sparseInfo) Size() int64 {
	if i.n.dir {
		return 0
	}
	return i.n.size
}
func (i sparseInfo) Mode() fs.FileMode {
	if i.n.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (i sparseInfo) ModTime() time.Time { return time.Time{} }
func (i sparseInfo) IsDir() bool        { return i.n.dir }
func (i sparseInfo) Sys() any           { return nil }

// String describes the sparse copy for logs.
func (s *SparseFS) String() string {
	return fmt.Sprintf("sparse %s/%s@%s (%d entries)", s.rev.Spec.Owner, s.rev.Spec.Repo, s.rev.Commit.SHA, len(s.nodes))
}
