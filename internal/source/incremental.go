package source

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Incremental GitHub fetches (docs/api.md section 6, the fetch step): when
// the site's last release came from GitHub and kept its file list
// (TreeManifest, next to the release folder), a deploy lists the new
// commit's files (one trees request), copies every file whose blob SHA the
// last release had from that release folder, and downloads only the
// others, one blob request each. Every file, copied or downloaded, is
// checked against its git blob SHA as it is written, so a file the last
// build changed in place is never reused: it is downloaded instead. The
// result holds exactly what the archive would hold (the archive's rules
// are applied: export-ignore, no symlinks, Windows-invalid names skipped,
// submodules and Git LFS refused).

// Limits of an incremental fetch: past them, or when GitHub's request
// limit left is within incrementalRateMargin of the files to download,
// the whole archive is downloaded instead.
var (
	IncrementalMaxFiles         = 2000
	IncrementalMaxBytes   int64 = 200 << 20
	incrementalRateMargin int64 = 100
	reuseParallel               = 4
)

// diskFree returns the bytes free for the caller on dir's drive, or -1
// when not known; tests replace it.
var diskFree = freeSpace

// Fetch implements Fetcher: write the resolved commit into dest. It lists
// the commit's files first (one trees request, cached after an
// inspection) to check that the drive has room, then fetches only the
// changed files when opt.PreviousTree and opt.Previous describe the last
// release (see above), else downloads the tarball and extracts it.
// opt.Log is told which way it went; opt.Progress the bytes downloaded
// (and, fetching changed files, the files done).
func (g *GitHub) Fetch(ctx context.Context, rev Revision, dest string, opt FetchOptions) (Result, error) {
	if rev.Commit == nil || rev.Commit.SHA == "" {
		return Result{}, errors.New("github fetch: revision has no commit; call Resolve first")
	}
	var plan *treePlan
	reason := ""
	entries, err := g.tree(ctx, rev)
	switch {
	case errors.Is(err, ErrTreeTruncated):
		reason = "GitHub's file list of this commit is too long to read in one request"
	case err != nil:
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		reason = "GitHub's file list could not be read"
	default:
		prevDir := ""
		if opt.PreviousTree != nil {
			prevDir = opt.Previous
		}
		attrs, aerr := readAttrs(entries, func(e treeEntry) ([]byte, error) {
			if b, ok := localBlob(prevDir, opt.PreviousTree, e); ok {
				return b, nil
			}
			return g.readBlob(ctx, rev, e.SHA, 4<<20)
		})
		if aerr != nil {
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			reason = "the repo's .gitattributes could not be read"
			break
		}
		if plan, err = planTree(entries, attrs, g.Limits); err != nil {
			return Result{}, err
		}
	}
	var size *RepoSize
	if plan != nil {
		s := plan.size()
		size = &s
	}
	if err := g.checkDisk(ctx, rev, dest, plan); err != nil {
		return Result{}, err
	}
	if plan != nil {
		switch {
		case opt.PreviousTree == nil && opt.Previous == "":
			reason = "first deploy"
		case opt.PreviousTree == nil:
			reason = "the last deploy kept no file list"
		default:
			res, why, err := g.incremental(ctx, rev, dest, opt, plan)
			if err != nil {
				return Result{}, err
			}
			if why == "" {
				res.Size = size
				return res, nil
			}
			reason = why
		}
	}
	line := "Downloading the whole repo"
	if plan != nil {
		line += ", " + SizeText(plan.total)
	}
	if opt.Log != nil {
		opt.Log(fmt.Sprintf("%s (%s).", line, reason))
	}
	res, st, err := g.fetchArchive(ctx, rev, dest, opt)
	if err != nil {
		return Result{}, err
	}
	res.FullReason, res.Size = reason, size
	if plan != nil {
		res.Tree = archiveManifest(plan, rev, dest, st)
	}
	return res, nil
}

// archiveManifest is the plan's file list if the extracted archive holds
// exactly the plan's files (else nil: NextServer's reading of the repo's
// .gitattributes differs from GitHub's, so later deploys download the
// whole archive).
func archiveManifest(plan *treePlan, rev Revision, dest string, st *ExtractStats) *TreeManifest {
	if st == nil || st.Files != len(plan.files) {
		return nil
	}
	for _, f := range plan.files {
		fi, err := os.Lstat(filepath.Join(dest, filepath.FromSlash(f.path)))
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != f.size {
			return nil
		}
	}
	targets := map[string]string{}
	for _, s := range st.Symlinks {
		if i := bytes.Index([]byte(s), []byte(" -> ")); i > 0 {
			targets[s[:i]] = s[i+4:]
		}
	}
	return plan.manifest(rev, targets)
}

// checkDisk refuses a fetch the drive has no room for: the files' size
// (from the plan, else an estimate from the repo's size on GitHub) plus a
// tenth and 64 MB to work with.
func (g *GitHub) checkDisk(ctx context.Context, rev Revision, dest string, plan *treePlan) error {
	var need int64
	if plan != nil {
		need = plan.total
	} else {
		need = g.estimate(ctx, rev)
	}
	if need <= 0 {
		return nil
	}
	need += need/10 + 64<<20
	dir := filepath.Dir(filepath.Clean(dest))
	for {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		up := filepath.Dir(dir)
		if up == dir {
			return nil
		}
		dir = up
	}
	free, err := diskFree(dir)
	if err != nil || free < 0 || free >= need {
		return nil
	}
	where := "the drive"
	if v := filepath.VolumeName(dir); v != "" {
		where = "drive " + v
		if len(v) > 2 {
			where = v
		}
	}
	return &Error{Code: CodeFetchFailed, Message: fmt.Sprintf("There isn't enough free space on %s for this repo: it needs about %s and the drive has %s free.",
		where, SizeText(need), SizeText(free))}
}

// estimate is a generous guess at a checkout's size when GitHub's file list
// can't tell: twice the repo's size on GitHub (its packed history), or 0
// when unknown.
func (g *GitHub) estimate(ctx context.Context, rev Revision) int64 {
	var repo struct {
		Size int64 `json:"size"` // KB
	}
	if err := g.getJSON(ctx, g.repoPath(rev), "This repo does not exist, or it is private.", &repo); err != nil {
		return 0
	}
	return repo.Size << 11
}

// localBlob reads a blob from the previous release when the previous list
// had it and the file there still is that blob.
func localBlob(prevDir string, prev *TreeManifest, e treeEntry) ([]byte, bool) {
	if prevDir == "" || prev == nil {
		return nil, false
	}
	for _, p := range candidates(prev, e.SHA, e.Path) {
		b, err := os.ReadFile(filepath.Join(prevDir, filepath.FromSlash(p)))
		if err == nil && gitBlobSHA(b) == e.SHA {
			return b, true
		}
	}
	return nil, false
}

// candidates lists the paths the previous list has for a blob, the same
// path first.
func candidates(prev *TreeManifest, sha, same string) []string {
	var out []string
	if f, ok := prev.Files[same]; ok && f.SHA == sha && f.Mode != "120000" {
		out = append(out, same)
	}
	for p, f := range prev.Files {
		if f.SHA == sha && p != same && f.Mode != "120000" {
			out = append(out, p)
		}
	}
	return out
}

func gitBlobSHA(b []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// tooMany says why a set of changed files is too large for an
// incremental fetch ("" when it is not).
func tooMany(files int, bytes int64) string {
	switch {
	case files > IncrementalMaxFiles:
		return fmt.Sprintf("%s files changed", countText(files))
	case bytes > IncrementalMaxBytes:
		return fmt.Sprintf("%s of files changed", SizeText(bytes))
	}
	return ""
}

// incremental fetches the plan's files into dest from opt.Previous and
// GitHub's blobs. why is not "" (and dest is gone) when the whole archive
// should be downloaded instead; err is returned for a cancelled fetch or
// a refusal.
func (g *GitHub) incremental(ctx context.Context, rev Revision, dest string, opt FetchOptions, plan *treePlan) (res Result, why string, err error) {
	prev := opt.PreviousTree
	switch {
	case prev.Repo != repoKey(rev):
		return res, "the last deploy came from another repo", nil
	case prev.Attrs != plan.attrKey:
		return res, "the repo's .gitattributes changed", nil
	case plan.subst:
		return res, "the repo uses export-subst", nil
	case plan.collision:
		return res, "the repo has file names that differ only in upper and lower case", nil
	}
	if fi, err := os.Stat(opt.Previous); err != nil || !fi.IsDir() {
		return res, "the last deploy's folder is gone", nil
	}
	bySHA := map[string][]string{}
	linkBySHA := map[string]string{}
	for p, f := range prev.Files {
		if f.Mode == "120000" {
			linkBySHA[f.SHA] = f.Target
			continue
		}
		bySHA[f.SHA] = append(bySHA[f.SHA], p)
	}
	type reuseJob struct {
		f     planFile
		cands []string
	}
	var reuse []reuseJob
	var fetch []planFile
	var fetchBytes int64
	for _, f := range plan.files {
		if len(bySHA[f.sha]) == 0 {
			fetch = append(fetch, f)
			fetchBytes += f.size
			continue
		}
		reuse = append(reuse, reuseJob{f: f, cands: candidates(prev, f.sha, f.path)})
	}
	targets := map[string]string{}
	var linkFetch []planFile
	for _, l := range plan.links {
		if t, ok := linkBySHA[l.sha]; ok {
			targets[l.path] = t
		} else {
			linkFetch = append(linkFetch, l)
		}
	}
	checkLimits := func() string {
		if why := tooMany(len(fetch)+len(linkFetch), fetchBytes); why != "" {
			return why
		}
		if r := g.rateRemaining(); r >= 0 && r < int64(len(fetch)+len(linkFetch))+incrementalRateMargin {
			return "GitHub's request limit is nearly used up"
		}
		return ""
	}
	if why := checkLimits(); why != "" {
		return res, why, nil
	}
	giveUp := func(why string, err error) (Result, string, error) {
		os.RemoveAll(dest)
		return Result{}, why, err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return giveUp("", &Error{Code: CodeFetchFailed, Message: "NextServer could not write the new release folder.", Err: err})
	}
	for _, d := range plan.dirs {
		if err := os.MkdirAll(filepath.Join(dest, filepath.FromSlash(d)), 0o755); err != nil {
			return giveUp("", &Error{Code: CodeFetchFailed, Message: "NextServer could not write the new release folder.", Err: err})
		}
	}

	var mu sync.Mutex
	var reused, done int
	var reusedBytes, downloaded int64
	var pointers []string
	var writeErr error
	last := time.Now()
	report := func(force bool) { // with mu held
		if opt.Progress == nil {
			return
		}
		if now := time.Now(); force || now.Sub(last) >= progressEvery {
			last = now
			opt.Progress(Progress{Files: done, Bytes: downloaded, Linked: reused, Of: len(fetch)})
		}
	}

	// Copy the unchanged files from the last release, each checked
	// against its blob SHA.
	runParallel(ctx, reuseParallel, len(reuse), func(ctx context.Context, i int, buf []byte) error {
		j := reuse[i]
		dst := filepath.Join(dest, filepath.FromSlash(j.f.path))
		for _, c := range j.cands {
			in, err := os.Open(filepath.Join(opt.Previous, filepath.FromSlash(c)))
			if err != nil {
				continue
			}
			ptr, bad, err := writeBlob(in, dst, j.f, buf)
			in.Close()
			var we *writeError
			if errors.As(err, &we) {
				mu.Lock()
				if writeErr == nil {
					writeErr = we.err
				}
				mu.Unlock()
				return nil
			}
			if err != nil || bad {
				continue
			}
			mu.Lock()
			reused++
			reusedBytes += j.f.size
			if ptr {
				pointers = append(pointers, j.f.path)
			}
			report(false)
			mu.Unlock()
			return nil
		}
		mu.Lock()
		fetch = append(fetch, j.f)
		fetchBytes += j.f.size
		mu.Unlock()
		return nil
	})
	if ctx.Err() != nil {
		return giveUp("", ctx.Err())
	}
	if writeErr != nil {
		return giveUp("", &Error{Code: CodeFetchFailed, Message: "NextServer could not write the new release folder.", Err: writeErr})
	}
	if why := checkLimits(); why != "" {
		return giveUp(why, nil)
	}

	// Download the changed files.
	var fetchErr error
	mu.Lock()
	report(true)
	mu.Unlock()
	runParallel(ctx, sparseParallel, len(fetch), func(ctx context.Context, i int, buf []byte) error {
		f := fetch[i]
		rc, err := g.openBlob(ctx, rev, f.sha)
		if err != nil {
			mu.Lock()
			if fetchErr == nil {
				fetchErr = err
			}
			mu.Unlock()
			return err
		}
		ptr, bad, err := writeBlob(&countReader{r: rc, n: &downloaded, mu: &mu}, filepath.Join(dest, filepath.FromSlash(f.path)), f, buf)
		rc.Close()
		if err == nil && bad {
			err = fmt.Errorf("blob %s of %s: content does not match", f.sha, f.path)
		}
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			if fetchErr == nil {
				fetchErr = err
			}
			return err
		}
		done++
		if ptr {
			pointers = append(pointers, f.path)
		}
		report(false)
		return nil
	})
	for _, l := range linkFetch {
		if fetchErr != nil || ctx.Err() != nil {
			break
		}
		b, err := g.readBlob(ctx, rev, l.sha, 1<<20)
		if err != nil {
			fetchErr = err
			break
		}
		targets[l.path] = string(b)
	}
	if ctx.Err() != nil {
		return giveUp("", ctx.Err())
	}
	if fetchErr != nil {
		var we *writeError
		if errors.As(fetchErr, &we) {
			return giveUp("", &Error{Code: CodeFetchFailed, Message: "NextServer could not write the new release folder.", Err: we.err})
		}
		return giveUp("a changed file could not be downloaded", nil)
	}
	if len(pointers) > 0 {
		return giveUp("", (&ExtractStats{LFSPointers: pointers}).Refusal())
	}
	mu.Lock()
	report(true)
	mu.Unlock()
	if at := rev.Commit.CommittedAt; !at.IsZero() {
		for _, f := range plan.files {
			os.Chtimes(filepath.Join(dest, filepath.FromSlash(f.path)), at, at)
		}
	}
	res = Result{Ref: rev.Commit.SHA, Commit: rev.Commit, Files: len(plan.files), Bytes: plan.total, Incremental: true,
		Changed: len(fetch), ChangedBytes: fetchBytes, Reused: reused, ReusedBytes: reusedBytes, Tree: plan.manifest(rev, targets)}
	for _, l := range plan.links {
		res.Skipped = append(res.Skipped, l.path+" -> "+targets[l.path]+" (symlink, not created)")
	}
	res.Skipped = append(res.Skipped, plan.rejected...)
	return res, "", nil
}

// runParallel calls fn for 0..n-1 on up to par goroutines, each with its
// own copy buffer; the first error stops handing out work.
func runParallel(ctx context.Context, par, n int, fn func(ctx context.Context, i int, buf []byte) error) {
	if n == 0 {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	next := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < par && w < n; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 256<<10)
			for i := range next {
				if fn(ctx, i, buf) != nil {
					cancel()
				}
			}
		}()
	}
	for i := 0; i < n; i++ {
		select {
		case next <- i:
			continue
		case <-ctx.Done():
		}
		break
	}
	close(next)
	wg.Wait()
}

// countReader adds what it reads to *n (under mu).
type countReader struct {
	r  io.Reader
	n  *int64
	mu *sync.Mutex
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.mu.Lock()
	*c.n += int64(n)
	c.mu.Unlock()
	return n, err
}

// writeError is a failure to write the destination (not to read).
type writeError struct{ err error }

func (e *writeError) Error() string { return e.err.Error() }
func (e *writeError) Unwrap() error { return e.err }

type taggedWriter struct{ w io.Writer }

func (t taggedWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil {
		err = &writeError{err}
	}
	return n, err
}

// writeBlob writes r into the new file dst and checks that it is f's
// blob: bad (and dst removed) when it is not. pointer: a small file that
// is a Git LFS pointer. A *writeError is a failure to write dst.
func writeBlob(r io.Reader, dst string, f planFile, buf []byte) (pointer, bad bool, err error) {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return false, false, &writeError{err}
	}
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", f.size)
	w := io.MultiWriter(taggedWriter{out}, h)
	var n int64
	if f.size <= 1024 {
		var b []byte
		if b, err = io.ReadAll(io.LimitReader(r, f.size+1)); err == nil {
			pointer = bytes.HasPrefix(b, []byte(lfsPointerPrefix))
			var m int
			m, err = w.Write(b)
			n = int64(m)
		}
	} else {
		n, err = io.CopyBuffer(w, io.LimitReader(r, f.size+1), buf)
	}
	if cerr := out.Close(); err == nil && cerr != nil {
		err = &writeError{cerr}
	}
	if err == nil && (n != f.size || hex.EncodeToString(h.Sum(nil)) != f.sha) {
		bad = true
	}
	if err != nil || bad {
		os.Remove(dst)
		return false, bad, err
	}
	return pointer, false, nil
}
