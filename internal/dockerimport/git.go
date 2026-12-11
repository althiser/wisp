package dockerimport

import (
	"errors"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

// gitInfo is what the scan reads from a clone's files (no git.exe;
// NextServer does not ship Git). Remote URLs are never kept: only the
// GitHub owner/repo taken from them.
type gitInfo struct {
	Root      string // the folder holding .git
	GitHub    string // owner/repo of the "origin" remote, else of the first GitHub remote
	HasRemote bool   // any remote at all
	Branch    string // "" on a detached HEAD
	Commit    string
	Detached  bool
}

var errNoGit = errors.New("no .git folder at or above the build folder")

// CloneOf reads the Git clone whose top is dir (a .git folder or file in
// dir itself, not above it) from its files: the GitHub owner/repo of its
// "origin" remote (else its first GitHub remote), the branch ("" on a
// detached HEAD) and the commit. ok is false when dir is not the top of a
// clone or the clone has no GitHub remote. Import from IIS uses it for the
// "Link <repo>" suggestion.
func CloneOf(fsys FS, dir string) (repo, branch, commit string, ok bool) {
	if fsys == nil {
		fsys = OSFS{}
	}
	if _, err := fsys.Stat(filepath.Join(dir, ".git")); err != nil {
		return "", "", "", false
	}
	gi, err := findGit(fsys, dir)
	if gi == nil || gi.GitHub == "" || (err != nil && gi.Branch == "" && gi.Commit == "") {
		return "", "", "", false
	}
	return gi.GitHub, gi.Branch, gi.Commit, true
}

// findGit walks up from dir (at most 12 levels) to the first folder with a
// .git folder or file and reads remotes, branch and commit from the files.
func findGit(fsys FS, dir string) (*gitInfo, error) {
	d := filepath.Clean(dir)
	for i := 0; i < 12; i++ {
		g := filepath.Join(d, ".git")
		fi, err := fsys.Stat(g)
		if err == nil {
			gitDir := g
			if !fi.IsDir() { // worktree or submodule: "gitdir: <path>"
				b, err := fsys.ReadFile(g)
				if err != nil {
					return nil, err
				}
				p := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), "gitdir:"))
				if !filepath.IsAbs(p) {
					p = filepath.Join(d, p)
				}
				gitDir = filepath.Clean(p)
			}
			return readGit(fsys, d, gitDir)
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return nil, errNoGit
}

func readGit(fsys FS, root, gitDir string) (*gitInfo, error) {
	gi := &gitInfo{Root: root}
	common := gitDir
	if b, err := fsys.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		c := strings.TrimSpace(string(b))
		if !filepath.IsAbs(c) {
			c = filepath.Join(gitDir, c)
		}
		common = filepath.Clean(c)
	}
	cfg, err := fsys.ReadFile(filepath.Join(common, "config"))
	if err != nil {
		return gi, err
	}
	remotes := parseGitRemotes(string(cfg))
	gi.HasRemote = len(remotes) > 0
	for _, r := range remotes {
		if o, rp, ok := parseGitHubURL(r.url); ok && (gi.GitHub == "" || r.name == "origin") {
			gi.GitHub = o + "/" + rp
			if r.name == "origin" {
				break
			}
		}
	}
	head, err := fsys.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return gi, err
	}
	h := strings.TrimSpace(string(head))
	if ref, ok := strings.CutPrefix(h, "ref: "); ok {
		gi.Branch = strings.TrimPrefix(ref, "refs/heads/")
		gi.Commit = resolveRef(fsys, common, gitDir, ref)
	} else {
		gi.Detached, gi.Commit = true, h
	}
	return gi, nil
}

func resolveRef(fsys FS, common, gitDir, ref string) string {
	for _, base := range []string{gitDir, common} {
		if b, err := fsys.ReadFile(filepath.Join(base, filepath.FromSlash(ref))); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	b, err := fsys.ReadFile(filepath.Join(common, "packed-refs"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		sha, name, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && name == ref {
			return sha
		}
	}
	return "" // unborn branch
}

type gitRemote struct{ name, url string }

// parseGitRemotes extracts the url of each remote from a .git/config.
func parseGitRemotes(data string) []gitRemote {
	var out []gitRemote
	section := ""
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			section = strings.TrimSpace(strings.Trim(line, "[]"))
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) == "url" && strings.HasPrefix(section, "remote ") {
			name := strings.Trim(strings.TrimSpace(strings.TrimPrefix(section, "remote ")), `"`)
			out = append(out, gitRemote{name: name, url: strings.TrimSpace(v)})
		}
	}
	return out
}

var (
	reGitHubSSH   = regexp.MustCompile(`^(?:ssh://)?git@github\.com[:/]([^/]+)/([^/]+?)(?:\.git)?/?$`)
	reGitHubHTTPS = regexp.MustCompile(`^(?:https?://)?(?:[^@/]+@)?(?:www\.)?github\.com/([^/]+)/([^/#?]+?)(?:\.git)?/?(?:[#?].*)?$`)
)

// parseGitHubURL returns owner/repo for a GitHub remote or build URL.
func parseGitHubURL(u string) (owner, repo string, ok bool) {
	u = strings.TrimSpace(u)
	for _, re := range []*regexp.Regexp{reGitHubSSH, reGitHubHTTPS} {
		if m := re.FindStringSubmatch(u); m != nil {
			return m[1], m[2], true
		}
	}
	return "", "", false
}

// isGitContext reports a compose build context that is a Git URL.
func isGitContext(c string) bool {
	l := strings.ToLower(c)
	return strings.HasPrefix(l, "git@") || strings.HasPrefix(l, "git://") || strings.HasPrefix(l, "ssh://") ||
		strings.HasPrefix(l, "github.com/") ||
		((strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://")) &&
			(strings.Contains(l, ".git") || strings.Contains(l, "github.com/")))
}

// gitContextRef splits a Git build context's "#ref:subdir" fragment.
func gitContextRef(c string) (repoURL, ref, subdir string) {
	repoURL, frag, _ := strings.Cut(c, "#")
	ref, subdir, _ = strings.Cut(frag, ":")
	ref = strings.TrimPrefix(ref, "refs/heads/")
	subdir = strings.Trim(subdir, "/")
	if u, err := url.Parse(repoURL); err == nil && u.User != nil {
		u.User = nil
		repoURL = u.String()
	}
	return repoURL, ref, subdir
}
