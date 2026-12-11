package deploy

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"nextserver/internal/detect"
)

// MissingPath is a path from a Linux or Docker setup that a failed build,
// release command or start could not use (ErrorInfo.MissingPath): the app
// said ENOENT, EACCES, EPERM or "no such file or directory" for /data/...,
// /secrets/... and similar, or for the Linux-style path one of the site's
// settings holds. Only such paths are ever carried, never another value.
type MissingPath struct {
	// Path is the Linux-style path (the setting's when one matched).
	Path string `json:"path"`
	// Folder: the path is a folder (else a file).
	Folder bool `json:"folder"`
	// Setting is the site's setting that holds the path ("" if none), from
	// its value or, when it has none, from the project's example file.
	Setting string `json:"setting,omitempty"`
	// Set: Setting has a value of the site's own (replacing it needs a
	// confirmation).
	Set bool `json:"set,omitempty"`
	// Value is what Setting can be set to: a path inside the site's storage
	// folder (StoragePathFor); "" without a Setting.
	Value string `json:"value,omitempty"`
	// Message is the plain sentences added to the failure message.
	Message string `json:"message"`
}

// PathInput is what FindMissingPath looks at.
type PathInput struct {
	// Output is the captured output of the command or the new version.
	Output []string
	// Vars are the site's own settings (values are compared, never kept
	// unless they are the Linux-style path that matched).
	Vars map[string]string
	// Examples are the example values of names the site has no value for.
	Examples map[string]string
	// Storage is the site's storage folder.
	Storage string
}

var (
	// Node: "ENOENT: no such file or directory, open '/secrets/x.json'",
	// "EACCES: permission denied, mkdir '/data'".
	nodePathRE = regexp.MustCompile(`\b(?:ENOENT|EACCES|EPERM)\b[^\n']{0,120}'([^'\n]+)'`)
	// Node's error object: code: 'ENOENT', syscall: 'open', path: '/x'.
	nodePathObjRE = regexp.MustCompile(`code: '(?:ENOENT|EACCES|EPERM)',\s*syscall: '\w+',\s*path: '([^'\n]+)'`)
	// Python: [Errno 2] No such file or directory: '/data/x'.
	pyPathRE = regexp.MustCompile(`\[Errno (?:1|2|13)\] [^:\n]{1,60}: '([^'\n]+)'`)
	// Go and shells: "open /data/x: no such file or directory",
	// "cat: /data/x: No such file or directory", and Go on Windows:
	// "open /data/x: The system cannot find the path specified."
	colonPathRE = regexp.MustCompile(`(?i)(?:^|[\s'"])([A-Za-z]:[\\/][^\s:'"]*|/[^\s:'"]+): (?:no such file or directory|permission denied|operation not permitted|the system cannot find the (?:path|file) specified|access is denied)`)
)

// missingPathCandidates returns the paths text says could not be used, in
// order of appearance.
func missingPathCandidates(text string) []string {
	type hit struct {
		pos int
		p   string
	}
	var hits []hit
	for _, re := range []*regexp.Regexp{nodePathRE, nodePathObjRE, pyPathRE, colonPathRE} {
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			hits = append(hits, hit{m[2], strings.TrimRight(text[m[2]:m[3]], ".,;)")})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].pos < hits[j].pos })
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.p)
	}
	return out
}

// linuxPath returns p with forward slashes when it is a Linux-style
// absolute path, and for a drive path (C:\data\x, what Node prints after
// resolving /data/x on Windows) the part after the drive; drive reports the
// latter.
func linuxPath(p string) (lp string, drive bool) {
	p = strings.ReplaceAll(trimQuotes(p), `\`, "/")
	if driveRE.MatchString(p) {
		return p[2:], true
	}
	if strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") {
		return p, false
	}
	return "", false
}

// underLinuxRoot reports whether lp starts with a typical Linux top folder.
func underLinuxRoot(lp string) bool {
	first, _, _ := strings.Cut(strings.TrimPrefix(lp, "/"), "/")
	return linuxRoots[strings.ToLower(first)]
}

// linuxValue returns a setting's value as a Linux-style absolute path, or
// "" when it is not one.
func linuxValue(v string) string {
	v = strings.TrimRight(trimQuotes(v), "/")
	if !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.Contains(v, "://") || strings.ContainsAny(v, " \t\n") || len(v) < 2 {
		return ""
	}
	return v
}

// related: the error's path is the setting's path, a folder above it (a
// recursive mkdir fails at the first missing folder) or a file below it.
func related(lp, v string, fold bool) bool {
	eq := func(a, b string) bool { return a == b || fold && strings.EqualFold(a, b) }
	pre := func(s, p string) bool { return len(s) > len(p) && eq(s[:len(p)], p) && s[len(p)] == '/' }
	lp = strings.TrimRight(lp, "/")
	return eq(lp, v) || pre(v, lp) && lp != "" || pre(lp, v)
}

// FindMissingPath reads the output for a path from a Linux or Docker setup
// that could not be used, and explains it, or returns nil.
func FindMissingPath(in PathInput) *MissingPath {
	type setting struct{ name, path string }
	var own, examples []setting
	collect := func(m map[string]string) []setting {
		var out []setting
		for k, v := range m {
			if p := linuxValue(v); p != "" {
				out = append(out, setting{k, p})
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
		return out
	}
	own, examples = collect(in.Vars), collect(in.Examples)
	for _, c := range missingPathCandidates(strings.Join(in.Output, "\n")) {
		lp, drive := linuxPath(c)
		if lp == "" || lp == "/" {
			continue
		}
		var match *setting
		set := false
		for g, group := range [][]setting{own, examples} {
			for i := range group {
				if related(lp, group[i].path, drive) {
					match, set = &group[i], g == 0
					break
				}
			}
			if match != nil {
				break
			}
		}
		if match == nil && (drive || !underLinuxRoot(lp)) {
			continue
		}
		mp := &MissingPath{Path: strings.TrimRight(lp, "/")}
		if match != nil {
			mp.Path, mp.Setting, mp.Set = match.path, match.name, set
		}
		base := mp.Path[strings.LastIndexByte(mp.Path, '/')+1:]
		mp.Folder = !hasExtension(base) || hasSuffix(mp.Setting, folderSuffixes) != ""
		if mp.Setting != "" && in.Storage != "" {
			mp.Value = StoragePathFor(in.Storage, mp.Setting, mp.Path)
		}
		mp.Message = missingPathMessage(mp)
		return mp
	}
	return nil
}

func missingPathMessage(mp *MissingPath) string {
	what := "file"
	if mp.Folder {
		what = "folder"
	}
	s := fmt.Sprintf("The app tried to use the %s %s, which is a path from a Linux or Docker setup and doesn't exist on this PC.", what, mp.Path)
	if mp.Setting != "" {
		return s + fmt.Sprintf(" Its %s setting can point at this site's storage folder instead.", mp.Setting)
	}
	return s + " If one of its settings holds that path, point it at this site's storage folder instead (shown under Environment variables)."
}

// ExampleValues returns the example values of x for the names vars has no
// value for (names compared without case).
func ExampleValues(x *detect.EnvExample, vars map[string]string) map[string]string {
	if x == nil {
		return nil
	}
	have := map[string]bool{}
	for k := range vars {
		have[strings.ToUpper(k)] = true
	}
	out := map[string]string{}
	add := func(name, example string) {
		if name != "" && example != "" && !have[strings.ToUpper(name)] {
			if _, ok := out[name]; !ok {
				out[name] = example
			}
		}
	}
	for _, l := range x.Lines {
		add(l.Name, l.Example)
	}
	for _, o := range x.Others {
		for _, l := range o.Lines {
			add(l.Name, l.Example)
		}
	}
	return out
}
