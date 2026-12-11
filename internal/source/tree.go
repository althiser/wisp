package source

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
)

// A commit's file list (the git trees API) as the archive would hold it:
// what to write, what to leave out, and how big it is. Both the sparse
// inspection and the incremental fetch work from it.

// Extraction limits. They are sanity guards against absurd repositories,
// not size limits: the deploy checks the drive's free space against the
// repo's real size before it downloads anything (GitHub.Fetch). GitHub
// itself refuses pushes of files over 100 MB and lists at most 100 000
// entries in one trees answer; a repo past these numbers is almost
// certainly a mistake (a committed disk image, a vendored package cache).
const (
	// DefaultMaxFiles bounds the files of one copy of a repo.
	DefaultMaxFiles = 2_000_000
	// DefaultMaxBytes bounds the uncompressed size of one copy (64 GiB).
	DefaultMaxBytes int64 = 64 << 30
)

// LargeRepoBytes is the repo size past which inspection warns (not
// blocking) that the first deploy downloads a lot.
var LargeRepoBytes int64 = 1 << 30

// planFile is one file (or symlink) of a commit.
type planFile struct {
	path, mode, sha string
	size            int64
}

// treePlan is what an archive extraction of a commit would write.
type treePlan struct {
	files    []planFile // regular files, in tree order
	links    []planFile // symlinks (reported, not created)
	dirs     []string   // folders to create (parents of what is written, and gitlinks)
	rejected []string   // names Windows can't use, with the reason
	total    int64      // bytes of files
	// attrKey identifies the .gitattributes files (paths and SHAs).
	attrKey string
	// subst: some .gitattributes uses export-subst, which changes file
	// contents in the archive. collision: two paths differ only in case.
	subst, collision bool
}

// readAttrs returns the content of every .gitattributes file of the tree
// (symlinks aside), by path. read fetches one blob.
func readAttrs(entries []treeEntry, read func(e treeEntry) ([]byte, error)) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, e := range entries {
		if e.Type != "blob" || e.Mode == "120000" || path.Base(e.Path) != ".gitattributes" {
			continue
		}
		b, err := read(e)
		if err != nil {
			return nil, err
		}
		out[e.Path] = b
	}
	return out, nil
}

// planTree works out what an archive of the tree holds (see attributes.go
// and ExtractTarGz) and refuses what Fetch refuses: submodules, Git LFS
// and repos past the limits.
func planTree(entries []treeEntry, attrs map[string][]byte, lim ExtractLimits) (*treePlan, error) {
	if lim.MaxFiles <= 0 {
		lim.MaxFiles = DefaultMaxFiles
	}
	if lim.MaxBytes <= 0 {
		lim.MaxBytes = DefaultMaxBytes
	}
	p := &treePlan{}
	var st attrStack
	lfsAttr := map[string]bool{}
	names := make([]string, 0, len(attrs))
	for name := range attrs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		text := string(attrs[name])
		info := parseAttributes(text)
		sha := ""
		for _, e := range entries {
			if e.Path == name {
				sha = e.SHA
				break
			}
		}
		p.attrKey += name + ":" + sha + ";"
		if info.subst {
			p.subst = true
		}
		if strings.Contains(text, "filter=lfs") {
			lfsAttr[name] = true
		}
		if len(info.rules) > 0 {
			base := path.Dir(name)
			if base == "." {
				base = ""
			}
			st = append(st, attrFile{base: base, rules: info.rules})
		}
	}
	// A folder marked export-ignore is left out with all it holds (git
	// archive does not descend into it).
	dirIgnored := map[string]bool{}
	underIgnored := func(rel string) bool {
		for i := 0; i < len(rel); i++ {
			if rel[i] != '/' {
				continue
			}
			d := rel[:i]
			v, ok := dirIgnored[d]
			if !ok {
				v = st.ignored(d, true)
				dirIgnored[d] = v
			}
			if v {
				return true
			}
		}
		return false
	}
	dirSeen := map[string]bool{}
	addDir := func(d string) {
		if d != "" && !dirSeen[d] {
			dirSeen[d] = true
			p.dirs = append(p.dirs, d)
		}
	}
	addParents := func(rel string) {
		parts := strings.Split(rel, "/")
		for i := 1; i < len(parts); i++ {
			d := strings.Join(parts[:i], "/")
			if WindowsNameProblem(d) != "" {
				return
			}
			addDir(d)
		}
	}
	lower := map[string]bool{}
	note := func(rel string) {
		k := strings.ToLower(rel)
		if lower[k] {
			p.collision = true
		}
		lower[k] = true
	}
	submodules, lfs := false, false
	for _, e := range entries {
		if e.Path == "" || underIgnored(e.Path) {
			continue
		}
		isDir := e.Type == "tree" || e.Type == "commit"
		if st.ignored(e.Path, isDir) {
			continue
		}
		if why := WindowsNameProblem(e.Path); why != "" {
			p.rejected = append(p.rejected, e.Path+" ("+why+")")
			addParents(e.Path)
			continue
		}
		switch {
		case e.Type == "tree":
			// Created as the parent of what it holds: git archive writes
			// no folder whose content is all left out.
		case e.Type == "commit":
			addParents(e.Path)
			addDir(e.Path)
			note(e.Path)
		case e.Type == "blob" && e.Mode == "120000":
			addParents(e.Path)
			p.links = append(p.links, planFile{path: e.Path, mode: e.Mode, sha: e.SHA, size: e.Size})
		case e.Type == "blob":
			addParents(e.Path)
			note(e.Path)
			p.files = append(p.files, planFile{path: e.Path, mode: e.Mode, sha: e.SHA, size: e.Size})
			p.total += e.Size
			switch path.Base(e.Path) {
			case ".gitmodules":
				submodules = true
			case ".gitattributes":
				if lfsAttr[e.Path] {
					lfs = true
				}
			}
		}
	}
	switch {
	case len(p.files) > lim.MaxFiles:
		return nil, &Error{Code: CodeFetchFailed, Message: fmt.Sprintf("The repo has more than %s files, the most NextServer accepts.", countText(lim.MaxFiles))}
	case p.total > lim.MaxBytes:
		return nil, &Error{Code: CodeFetchFailed, Message: fmt.Sprintf("The repo is %s, larger than NextServer allows (%s).", SizeText(p.total), SizeText(lim.MaxBytes))}
	case submodules:
		return nil, (&ExtractStats{Gitmodules: []string{".gitmodules"}}).Refusal()
	case lfs:
		return nil, (&ExtractStats{LFSAttr: []string{".gitattributes"}}).Refusal()
	}
	return p, nil
}

// RepoSize describes how big a commit's files are (docs/api.md section
// 4, repoSize).
type RepoSize struct {
	Bytes int64
	Files int
	// Folders are the folders the warning names, largest first (Name
	// without a trailing slash); empty when no folder stands out.
	Folders []DirSize
	// Warning is a plain message when the repo is over LargeRepoBytes,
	// else "".
	Warning string
}

// size summarises the plan's files.
func (p *treePlan) size() RepoSize {
	top := map[string]int64{}
	second := map[string]int64{}
	for _, f := range p.files {
		parts := strings.SplitN(f.path, "/", 3)
		if len(parts) >= 2 {
			top[parts[0]] += f.size
		}
		if len(parts) == 3 {
			second[parts[0]+"/"+parts[1]] += f.size
		}
	}
	return sizeSummary(p.total, len(p.files), top, second)
}

// sizeSummary picks the folders to name and writes the warning. A folder
// holding over half the bytes is named alone (the second-level folder
// when one holds over half, else the top-level one). Otherwise the two or
// three biggest top-level folders are named when together they hold over
// half, each holds at least a tenth and the next biggest is smaller than
// the last one named; else no folder is named.
func sizeSummary(total int64, files int, top, second map[string]int64) RepoSize {
	rs := RepoSize{Bytes: total, Files: files, Folders: []DirSize{}}
	half := total / 2
	pick := func(m map[string]int64) (DirSize, bool) {
		for name, b := range m {
			if b > half {
				return DirSize{Name: name, Bytes: b}, true
			}
		}
		return DirSize{}, false
	}
	if d, ok := pick(second); ok && total > 0 {
		rs.Folders = []DirSize{d}
	} else if d, ok := pick(top); ok && total > 0 {
		rs.Folders = []DirSize{d}
	} else if total > 0 {
		var ds []DirSize
		for name, b := range top {
			ds = append(ds, DirSize{Name: name, Bytes: b})
		}
		sort.Slice(ds, func(i, j int) bool {
			if ds[i].Bytes != ds[j].Bytes {
				return ds[i].Bytes > ds[j].Bytes
			}
			return ds[i].Name < ds[j].Name
		})
		var sum int64
		for i := 0; i < len(ds) && i < 3; i++ {
			if ds[i].Bytes*10 < total {
				break
			}
			sum += ds[i].Bytes
			if sum > half {
				// Named only if they stand out: the next folder must be
				// smaller than the last one named.
				if i >= 1 && (i+1 == len(ds) || ds[i+1].Bytes < ds[i].Bytes) {
					rs.Folders = ds[:i+1]
				}
				break
			}
		}
	}
	if total <= LargeRepoBytes {
		return rs
	}
	msg := "This repo is " + SizeText(total) + " on GitHub"
	f := rs.Folders
	switch len(f) {
	case 1:
		msg += fmt.Sprintf(", mostly %s/ (%s)", f[0].Name, SizeText(f[0].Bytes))
	case 2:
		msg += fmt.Sprintf(", mostly in %s/ (%s) and %s/ (%s)", f[0].Name, SizeText(f[0].Bytes), f[1].Name, SizeText(f[1].Bytes))
	case 3:
		msg += fmt.Sprintf(", mostly in %s/ (%s), %s/ (%s) and %s/ (%s)", f[0].Name, SizeText(f[0].Bytes), f[1].Name, SizeText(f[1].Bytes), f[2].Name, SizeText(f[2].Bytes))
	}
	msg += ". The first deploy downloads all of it; later deploys download only the files that changed."
	if len(f) > 0 {
		msg += fmt.Sprintf(` To leave a folder out of downloads, add "%s/** export-ignore" to the repo's .gitattributes.`, f[0].Name)
	} else {
		msg += " To leave files out of downloads, mark them export-ignore in the repo's .gitattributes."
	}
	rs.Warning = msg
	return rs
}

// SizeText writes a byte count for people ("2.4 GB").
func SizeText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

func countText(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Size lists the revision's files (one trees request, cached) and
// summarises their size as an archive would hold them. It returns
// ErrTreeTruncated when GitHub's list is incomplete.
func (g *GitHub) Size(ctx context.Context, rev Revision) (RepoSize, error) {
	if rev.Commit == nil || rev.Commit.SHA == "" {
		return RepoSize{}, fmt.Errorf("github size: revision has no commit")
	}
	entries, err := g.tree(ctx, rev)
	if err != nil {
		return RepoSize{}, err
	}
	attrs, err := readAttrs(entries, func(e treeEntry) ([]byte, error) { return g.readBlob(ctx, rev, e.SHA, 4<<20) })
	if err != nil {
		return RepoSize{}, err
	}
	p, err := planTree(entries, attrs, g.Limits)
	if err != nil {
		return RepoSize{}, err
	}
	return p.size(), nil
}

// ---- the file list kept with a GitHub release ----

// TreeManifest lists the files of a release fetched from GitHub as
// GitHub's file list gave them, so the next deploy can tell which files
// changed (see GitHub.Fetch).
type TreeManifest struct {
	Repo   string              `json:"repo"` // owner/repo, lower case
	Commit string              `json:"commit"`
	Attrs  string              `json:"attrs"` // the .gitattributes files (treePlan.attrKey)
	Files  map[string]TreeFile `json:"files"`
}

// TreeFile is one file of a TreeManifest. Target is a symlink's target
// (mode 120000), which the release does not hold.
type TreeFile struct {
	Mode   string `json:"m"`
	SHA    string `json:"s"`
	Size   int64  `json:"z"`
	Target string `json:"t,omitempty"`
}

// TreeManifestPath is where the GitHub file list of a release folder is
// kept: next to it, like ManifestPath.
func TreeManifestPath(folder string) string { return strings.TrimRight(folder, `\/`) + ".tree" }

const treeManifestVersion = "nextserver-tree 1"

// WriteTreeManifest saves m (gzip-compressed JSON).
func WriteTreeManifest(p string, m *TreeManifest) error {
	f, err := os.Create(p)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	zw.Comment = treeManifestVersion
	err = json.NewEncoder(zw).Encode(m)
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

// ReadTreeManifest loads a list saved by WriteTreeManifest.
func ReadTreeManifest(p string) (*TreeManifest, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	if zr.Comment != treeManifestVersion {
		return nil, fmt.Errorf("%s is not a GitHub file list", p)
	}
	var m TreeManifest
	if err := json.NewDecoder(zr).Decode(&m); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if m.Files == nil || len(m.Commit) != 40 {
		return nil, fmt.Errorf("%s: incomplete", p)
	}
	return &m, nil
}

// manifest returns the plan's file list.
func (p *treePlan) manifest(rev Revision, targets map[string]string) *TreeManifest {
	m := &TreeManifest{Repo: repoKey(rev), Commit: rev.Commit.SHA, Attrs: p.attrKey, Files: make(map[string]TreeFile, len(p.files)+len(p.links))}
	for _, f := range p.files {
		m.Files[f.path] = TreeFile{Mode: f.mode, SHA: f.sha, Size: f.size}
	}
	for _, l := range p.links {
		if t, ok := targets[l.path]; ok {
			m.Files[l.path] = TreeFile{Mode: l.mode, SHA: l.sha, Size: l.size, Target: t}
		}
	}
	return m
}

func repoKey(rev Revision) string { return strings.ToLower(rev.Spec.Owner + "/" + rev.Spec.Repo) }
