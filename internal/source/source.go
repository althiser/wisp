package source

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Kind is a source kind, as in docs/api.md ("folder" or "github").
type Kind string

// Source kinds.
const (
	KindFolder Kind = "folder"
	KindGitHub Kind = "github"
)

// Error codes.
const (
	CodeNotFound    = "not_found"
	CodeNotAFolder  = "not_a_folder"
	CodeSubmodules  = "submodules"
	CodeLFS         = "lfs"
	CodeFetchFailed = "fetch_failed"
	CodeInvalid     = "invalid_input"
)

// Error is a source failure a user can act on.
type Error struct {
	Code    string
	Message string // one plain sentence
	Field   string // request field for invalid_input ("source.path", "source.url")
	Err     error  // underlying cause, for logs
}

func (e *Error) Error() string {
	if e.Err != nil {
		return e.Message + " (" + e.Err.Error() + ")"
	}
	return e.Message
}

func (e *Error) Unwrap() error { return e.Err }

// AsError returns err as *Error if it is one.
func AsError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

// Spec says where a site's code comes from.
type Spec struct {
	Kind Kind
	// Path is the absolute folder path (KindFolder).
	Path string
	// Owner and Repo name the GitHub repository (KindGitHub); Branch "" means
	// the default branch.
	Owner, Repo, Branch string
}

// URL returns the normalised https://github.com/<owner>/<repo> URL.
func (s Spec) URL() string {
	if s.Kind != KindGitHub {
		return ""
	}
	return "https://github.com/" + s.Owner + "/" + s.Repo
}

// Commit describes a fetched commit.
type Commit struct {
	SHA         string
	Message     string // first line
	Author      string
	CommittedAt time.Time
}

// Revision is a resolved source: the exact thing Fetch will download.
type Revision struct {
	Spec   Spec
	Branch string  // resolved branch (GitHub)
	Commit *Commit // nil for folders
}

// Result describes a fetch.
type Result struct {
	// Ref identifies the content: the commit SHA, or for folders "f" plus a
	// 15-hex-digit content fingerprint.
	Ref     string
	Commit  *Commit
	Files   int
	Bytes   int64
	Skipped []string // symlinks, junctions, rejected names (relative paths with a reason)
	// LeftOutDirs and LeftOutFiles count what a folder copy left out on
	// purpose (.gitignore, the built-in skip list, FetchOptions.Exclude).
	LeftOutDirs, LeftOutFiles int
	// Linked and LinkedBytes count the files (included in Files and Bytes)
	// a folder copy shared with the previous copy instead of copying.
	Linked      int
	LinkedBytes int64
	// ReadOnly counts the asset files made or found read-only (folder
	// copies; see Linkable).
	ReadOnly int
	// Manifest lists the files of a folder copy, for the next copy.
	Manifest *Manifest
	// GitHub fetches. Tree lists the files as GitHub's file list gave
	// them, for the next deploy (nil when GitHub's list could not be
	// read, or did not match the archive). Size is the repo's size (nil
	// when not known). Incremental is set when only changed files were
	// downloaded: Changed and ChangedBytes count them, Reused and
	// ReusedBytes the files copied from opt.Previous. FullReason says why
	// the whole repo was downloaded instead ("first deploy").
	Tree            *TreeManifest
	Size            *RepoSize
	Incremental     bool
	Changed, Reused int
	ChangedBytes    int64
	ReusedBytes     int64
	FullReason      string
}

// Progress reports a folder copy in progress.
type Progress struct {
	Files int   // copied so far, not counting Linked
	Bytes int64 // copied so far, not counting linked files
	// Linked is the number of unchanged files shared with the previous
	// copy so far (a GitHub fetch of changed files: copied from the last
	// deploy).
	Linked int
	// Of is the number of changed files a GitHub fetch downloads (Files
	// counts those done); 0 for an archive download.
	Of int
	// Biggest is set once, on the report made when the copy first passes
	// LargeFolderBytes: up to three of the largest top-level folders
	// copied so far, largest first.
	Biggest []DirSize
}

// DirSize is a top-level folder and the bytes copied from it.
type DirSize struct {
	Name  string
	Bytes int64
}

// Fetcher resolves and fetches sources.
type Fetcher interface {
	// Resolve checks the source and pins a revision (GitHub: branch head).
	Resolve(ctx context.Context, s Spec) (Revision, error)
	// Fetch writes the revision into dest, which must not exist yet. On
	// failure dest may be partly written; the caller removes it.
	Fetch(ctx context.Context, rev Revision, dest string, opt FetchOptions) (Result, error)
}

// FetchOptions adjust a fetch.
type FetchOptions struct {
	// Exclude lists extra relative slash paths (folder sources) to leave
	// out, for example a static site's output folder when re-copying a
	// release.
	Exclude []string
	// Keep lists relative slash paths (folder sources) copied in full even
	// if .gitignore or the built-in skip list would leave them out, for
	// example a static site's prebuilt output folder.
	Keep []string
	// Progress, if set, is called during a folder copy at most about once
	// a second, and once more when the copy passes LargeFolderBytes. A
	// GitHub download reports the archive bytes received so far (Bytes).
	Progress func(Progress)
	// Previous is an earlier copy of the same source and PreviousFiles
	// (folder sources) or PreviousTree (GitHub) the list it was made
	// with: unchanged files are taken from it instead of copied or
	// downloaded (see Folder.Fetch and GitHub.Fetch).
	Previous      string
	PreviousFiles *Manifest
	PreviousTree  *TreeManifest
	// Log, if set, is told plain lines worth a deploy log (GitHub: which
	// way the code is fetched).
	Log func(line string)
	// CopyAll copies every file and leaves them all writable: nothing is
	// shared with Previous or made read-only.
	CopyAll bool
}

// ParseFolder validates an absolute Windows folder path (drive letter or
// UNC). It does not touch the disk.
func ParseFolder(path string) (Spec, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return Spec{}, &Error{Code: CodeInvalid, Field: "source.path", Message: "Enter the folder's full path, like C:\\Sites\\blog."}
	}
	p = strings.ReplaceAll(p, "/", `\`)
	device := strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`)
	isUNC := strings.HasPrefix(p, `\\`) && !device
	isDrive := len(p) >= 3 && p[1] == ':' && p[2] == '\\' && (p[0]|0x20 >= 'a' && p[0]|0x20 <= 'z')
	if device || !(isUNC || isDrive) || strings.ContainsAny(p, "<>\"|?*\x00") {
		return Spec{}, &Error{Code: CodeInvalid, Field: "source.path", Message: "Enter the folder's full path, like C:\\Sites\\blog."}
	}
	return Spec{Kind: KindFolder, Path: filepath.Clean(p)}, nil
}

var (
	ghNameRE    = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	ghRepoRE    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	branchBadRE = regexp.MustCompile(`[\x00-\x20~^:?*\[\\]|\.\.|@\{|//`)
)

// ParseGitHubURL parses https://github.com/<owner>/<repo>, accepting a
// trailing ".git", "/tree/<branch>" or "/". branch, if not empty, wins over
// a branch in the URL.
func ParseGitHubURL(raw, branch string) (Spec, error) {
	bad := func(msg string) (Spec, error) {
		return Spec{}, &Error{Code: CodeInvalid, Field: "source.url", Message: msg}
	}
	s := strings.TrimSpace(raw)
	if !strings.Contains(s, "://") && strings.HasPrefix(strings.ToLower(s), "github.com/") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return bad("Enter a GitHub address like https://github.com/owner/repo.")
	}
	host := strings.ToLower(u.Hostname())
	if host == "www.github.com" {
		host = "github.com"
	}
	if host != "github.com" {
		return bad("Only github.com repositories are supported for now.")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return bad("Enter a GitHub address like https://github.com/owner/repo.")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return bad("Enter a GitHub address like https://github.com/owner/repo.")
	}
	owner, repo := parts[0], strings.TrimSuffix(parts[1], ".git")
	urlBranch := ""
	if len(parts) > 2 {
		if parts[2] != "tree" || len(parts) < 4 {
			return bad("Enter a GitHub address like https://github.com/owner/repo.")
		}
		urlBranch = strings.Join(parts[3:], "/")
	}
	if !ghNameRE.MatchString(owner) || !ghRepoRE.MatchString(repo) || repo == "." || repo == ".." {
		return bad("Enter a GitHub address like https://github.com/owner/repo.")
	}
	b := strings.TrimSpace(branch)
	if b == "" {
		b = urlBranch
	}
	if b != "" && (branchBadRE.MatchString(b) || strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".lock") || len(b) > 255) {
		return Spec{}, &Error{Code: CodeInvalid, Field: "source.branch", Message: "That branch name is not valid."}
	}
	return Spec{Kind: KindGitHub, Owner: owner, Repo: repo, Branch: b}, nil
}

// Sources dispatches to the fetcher for each kind.
type Sources struct {
	Folder *Folder
	GitHub *GitHub
}

// NewSources returns Sources with default Folder and anonymous GitHub
// fetchers.
func NewSources() *Sources { return &Sources{Folder: &Folder{}, GitHub: &GitHub{}} }

func (s *Sources) pick(k Kind) (Fetcher, error) {
	switch {
	case k == KindFolder && s.Folder != nil:
		return s.Folder, nil
	case k == KindGitHub && s.GitHub != nil:
		return s.GitHub, nil
	}
	return nil, fmt.Errorf("source kind %q is not supported", k)
}

// Resolve implements Fetcher.
func (s *Sources) Resolve(ctx context.Context, spec Spec) (Revision, error) {
	f, err := s.pick(spec.Kind)
	if err != nil {
		return Revision{}, err
	}
	return f.Resolve(ctx, spec)
}

// ResolveCommit pins an exact GitHub commit (see GitHub.ResolveCommit).
func (s *Sources) ResolveCommit(ctx context.Context, spec Spec, sha string) (Revision, error) {
	if spec.Kind != KindGitHub || s.GitHub == nil {
		return Revision{}, fmt.Errorf("source kind %q has no commits", spec.Kind)
	}
	return s.GitHub.ResolveCommit(ctx, spec, sha)
}

// Fetch implements Fetcher.
func (s *Sources) Fetch(ctx context.Context, rev Revision, dest string, opt FetchOptions) (Result, error) {
	f, err := s.pick(rev.Spec.Kind)
	if err != nil {
		return Result{}, err
	}
	return f.Fetch(ctx, rev, dest, opt)
}
