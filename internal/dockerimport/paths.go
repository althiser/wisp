package dockerimport

import (
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// PathKind says what kind of path Docker recorded in a compose label or a
// build context. Docker Desktop records paths in the namespace of whoever
// ran compose: Windows paths from a Windows shell, Linux paths from inside
// WSL or from a runner container (S9).
type PathKind string

// Path kinds.
const (
	PathWindows  PathKind = "windows"   // C:\src\shop
	PathWSLUNC   PathKind = "wsl_unc"   // \\wsl$\Ubuntu\home\me, \\wsl.localhost\Ubuntu\home\me
	PathUNC      PathKind = "unc"       // \\nas\share\x
	PathLinuxMnt PathKind = "linux_mnt" // /mnt/c/..., /run/desktop/mnt/host/c/..., /host_mnt/c/...
	PathLinux    PathKind = "linux"     // /home/me/shop: inside a WSL distro or a container
	PathOther    PathKind = "other"     // relative or unrecognised
)

var (
	reDrive     = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	reLinuxMnt  = regexp.MustCompile(`^(?:/mnt|/run/desktop/mnt/host|/host_mnt|/mnt/host)/([A-Za-z])(/.*)?$`)
	reWSLPrefix = regexp.MustCompile(`(?i)^\\\\(wsl\$|wsl\.localhost)\\([^\\]+)(\\.*)?$`)
)

// isLinuxPath reports an absolute POSIX path.
func isLinuxPath(p string) bool { return strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") }

// ClassifyPath says what kind of path p is.
func ClassifyPath(p string) PathKind {
	switch {
	case reDrive.MatchString(p):
		return PathWindows
	case reWSLPrefix.MatchString(p):
		return PathWSLUNC
	case strings.HasPrefix(p, `\\`):
		return PathUNC
	case reLinuxMnt.MatchString(p):
		return PathLinuxMnt
	case isLinuxPath(p):
		return PathLinux
	}
	return PathOther
}

// HostCandidates returns the Windows paths NextServer can try for p, in
// order. distros are the WSL distributions this account can see; the
// NextServer service sees none (S9), so a bare Linux path usually has no
// candidate at all.
func HostCandidates(p string, distros []string) []string {
	switch ClassifyPath(p) {
	case PathWindows, PathUNC:
		return []string{filepath.Clean(p)}
	case PathWSLUNC:
		m := reWSLPrefix.FindStringSubmatch(p)
		other := `wsl.localhost`
		if strings.EqualFold(m[1], "wsl.localhost") {
			other = `wsl$`
		}
		return []string{p, `\\` + other + `\` + m[2] + m[3]}
	case PathLinuxMnt:
		m := reLinuxMnt.FindStringSubmatch(p)
		rest := m[2]
		if rest == "" {
			rest = "/"
		}
		return []string{strings.ToUpper(m[1]) + `:` + filepath.FromSlash(rest)}
	case PathLinux:
		var out []string
		for _, d := range distros {
			out = append(out, `\\wsl.localhost\`+d+filepath.FromSlash(p))
		}
		return out
	}
	return nil
}

// unreadableReason explains in one sentence why a recorded path could not be
// read. err is the last error from trying its candidates (nil when there was
// no candidate to try).
func unreadableReason(what, p string, err error) string {
	switch ClassifyPath(p) {
	case PathLinux:
		if looksLikeRunnerPath(p) {
			return "Docker recorded the " + what + " at " + p + ", a path inside the container of a self-hosted GitHub Actions runner that started this project; it does not exist on Windows."
		}
		return "Docker recorded the " + what + " at the Linux path " + p + ", from a project started inside WSL or another container; NextServer can't read it from Windows."
	case PathWSLUNC:
		return "The " + what + " is inside WSL (" + p + "), which NextServer can't read."
	case PathOther:
		return "Docker recorded the " + what + " as " + p + ", which is not a full path."
	}
	if err != nil && isNotExist(err) {
		return "The " + what + " " + p + " no longer exists."
	}
	if err != nil && isPermission(err) {
		return "NextServer isn't allowed to read the " + what + " " + p + "."
	}
	if err != nil {
		return "NextServer couldn't read the " + what + " " + p + "."
	}
	return "NextServer can't read the " + what + " " + p + "."
}

// looksLikeRunnerPath: the paths S9 saw from a runner container
// (/tmp/github-runner/...), and the usual actions-runner work folders.
func looksLikeRunnerPath(p string) bool {
	l := strings.ToLower(p)
	return strings.Contains(l, "github-runner") || strings.Contains(l, "actions-runner") ||
		strings.Contains(l, "/_work/") || strings.HasPrefix(l, "/runner/")
}

// joinNative joins rel onto base using the base's own path style.
func joinNative(base, rel string) string {
	if isLinuxPath(base) {
		if isLinuxPath(rel) {
			return path.Clean(rel)
		}
		return path.Join(base, filepath.ToSlash(rel))
	}
	if filepath.IsAbs(rel) || isLinuxPath(rel) || strings.HasPrefix(rel, `\\`) {
		if isLinuxPath(rel) {
			return path.Clean(rel)
		}
		return filepath.Clean(rel)
	}
	return filepath.Join(base, filepath.FromSlash(rel))
}

// dirNative is the folder holding f, in f's own path style.
func dirNative(f string) string {
	if isLinuxPath(f) {
		i := strings.LastIndex(f, "/")
		if i <= 0 {
			return "/"
		}
		return f[:i]
	}
	return filepath.Dir(f)
}

// samePath compares two recorded paths: case-insensitively for Windows
// paths, exactly for Linux ones.
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if isLinuxPath(a) || isLinuxPath(b) {
		return path.Clean(a) == path.Clean(b)
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}
