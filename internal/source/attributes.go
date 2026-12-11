package source

import (
	"strings"
)

// The parts of .gitattributes a GitHub archive applies, read from a
// commit's tree so that a copy built from GitHub's file list holds what
// the archive would (git archive reads the tree's own .gitattributes):
//
//   - export-ignore leaves a path out; on a folder the whole folder (git
//     archive does not descend into it). "-export-ignore" unsets it and
//     "!export-ignore" makes it unspecified again;
//   - a pattern without a slash matches a name at any depth, one with a
//     slash is anchored to the folder of its .gitattributes, a trailing
//     slash matches folders only, "x/**" matches everything inside x;
//   - deeper .gitattributes files win over shallower ones and later lines
//     over earlier ones; matching is case-sensitive, as on GitHub's
//     servers; negative patterns and [attr] macro lines are ignored, as
//     git ignores them.
//
// export-subst (which rewrites file contents in the archive) and
// filter=lfs are only reported.

// attrRule is one .gitattributes line that mentions export-ignore.
type attrRule struct {
	segs    []string
	dirOnly bool
	set     bool // export-ignore set; false: unset or unspecified
}

// attrFile is one .gitattributes file and the folder it is in ("" = top).
type attrFile struct {
	base  string
	rules []attrRule
}

// attrInfo is what one .gitattributes file says.
type attrInfo struct {
	rules  []attrRule
	subst  bool // some line sets export-subst
	lfs    bool // some line sets filter=lfs
	ignore bool // some line sets export-ignore
}

// parseAttributes reads the text of a .gitattributes file.
func parseAttributes(text string) attrInfo {
	var out attrInfo
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || line[0] == '#' || strings.HasPrefix(line, "[attr]") {
			continue
		}
		pat, rest := attrPattern(line)
		if pat == "" || pat[0] == '!' {
			continue
		}
		state := 0 // 1 set, -1 unset or unspecified
		for _, a := range strings.Fields(rest) {
			switch {
			case a == "export-ignore" || strings.HasPrefix(a, "export-ignore="):
				state = 1
				out.ignore = true
			case a == "-export-ignore" || a == "!export-ignore":
				state = -1
			case a == "export-subst" || strings.HasPrefix(a, "export-subst="):
				out.subst = true
			case a == "filter=lfs":
				out.lfs = true
			}
		}
		if state == 0 {
			continue
		}
		r := attrRule{set: state == 1}
		if strings.HasSuffix(pat, "/") {
			r.dirOnly = true
			pat = strings.TrimRight(pat, "/")
		}
		if pat == "" {
			continue
		}
		anchored := strings.Contains(pat, "/")
		pat = strings.TrimPrefix(pat, "/")
		r.segs = strings.Split(pat, "/")
		for i, s := range r.segs {
			r.segs[i] = classNegation(s)
		}
		if !anchored {
			r.segs = append([]string{"**"}, r.segs...)
		}
		out.rules = append(out.rules, r)
	}
	return out
}

// attrPattern splits a line into its pattern (unquoted) and the rest.
func attrPattern(line string) (string, string) {
	if line[0] != '"' {
		i := strings.IndexAny(line, " \t")
		if i < 0 {
			return line, ""
		}
		return line[:i], line[i:]
	}
	var b strings.Builder
	for i := 1; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\\' && i+1 < len(line):
			i++
			switch line[i] {
			case 't':
				b.WriteByte('\t')
			case 'n':
				b.WriteByte('\n')
			default:
				b.WriteByte(line[i])
			}
		case c == '"':
			return b.String(), line[i+1:]
		default:
			b.WriteByte(c)
		}
	}
	return "", "" // unterminated quote: git skips the line
}

// attrStack is every .gitattributes file of a tree that has export-ignore
// rules.
type attrStack []attrFile

// ignored reports whether the export-ignore attribute is set for rel (a
// slash path from the top). Folders above rel are not checked here.
func (st attrStack) ignored(rel string, isDir bool) bool {
	best := -1 // depth of the file that decided
	result := false
	for _, f := range st {
		sub := rel
		depth := 0
		if f.base != "" {
			var ok bool
			if sub, ok = strings.CutPrefix(rel, f.base+"/"); !ok {
				continue
			}
			depth = strings.Count(f.base, "/") + 1
		}
		if depth < best {
			continue
		}
		segs := strings.Split(sub, "/")
		for j := len(f.rules) - 1; j >= 0; j-- {
			r := f.rules[j]
			if r.dirOnly && !isDir {
				continue
			}
			if matchSegs(r.segs, segs) {
				best, result = depth, r.set
				break
			}
		}
	}
	return result
}
