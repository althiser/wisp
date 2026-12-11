package source

import (
	"os"
	"path"
	"path/filepath"
	"strings"
)

// A compact .gitignore matcher (git's own rules, no git needed):
//
//   - blank lines and lines starting with # are skipped; \# and \! escape
//     a leading # or !; trailing spaces are dropped unless escaped;
//   - ! re-includes what an earlier pattern left out;
//   - a trailing / matches folders only;
//   - a / at the start or in the middle anchors the pattern to the folder
//     of its .gitignore, otherwise it matches a name at any depth;
//   - * and ? never match /, [a-z] and [!a-z] are character classes,
//     a leading **/ matches in every folder, a trailing /** matches
//     everything inside, and /**/ matches zero or more folders;
//   - deeper .gitignore files win over shallower ones, and later lines
//     win over earlier ones.
//
// Matching ignores case, as git does on Windows (core.ignorecase).

// ignoreRule is one parsed .gitignore line.
type ignoreRule struct {
	segs    []string // lower-case pattern split on "/"
	negate  bool
	dirOnly bool
}

// ignoreFile holds the rules of one .gitignore and the folder it is in,
// as a slash path relative to the copied root ("" for the root).
type ignoreFile struct {
	base  string
	rules []ignoreRule
}

// parseIgnore parses the text of a .gitignore file.
func parseIgnore(text string) []ignoreRule {
	var rules []ignoreRule
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		line = trimTrailingSpaces(line)
		if line == "" || line[0] == '#' {
			continue
		}
		var r ignoreRule
		if line[0] == '!' {
			r.negate = true
			line = line[1:]
		} else if strings.HasPrefix(line, `\!`) || strings.HasPrefix(line, `\#`) {
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		if line == "" {
			continue
		}
		anchored := strings.Contains(line, "/")
		line = strings.TrimPrefix(line, "/")
		r.segs = strings.Split(strings.ToLower(line), "/")
		for i, s := range r.segs {
			r.segs[i] = classNegation(s)
		}
		if !anchored {
			r.segs = append([]string{"**"}, r.segs...)
		}
		rules = append(rules, r)
	}
	return rules
}

// trimTrailingSpaces drops trailing spaces that are not escaped with \.
func trimTrailingSpaces(s string) string {
	for strings.HasSuffix(s, " ") {
		t := strings.TrimSuffix(s, " ")
		if n := len(t) - len(strings.TrimRight(t, `\`)); n%2 == 1 {
			return s // escaped space
		}
		s = t
	}
	return s
}

// classNegation turns git's [!...] into path.Match's [^...], leaving an
// escaped \[ alone.
func classNegation(s string) string {
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		switch {
		case b[i] == '\\':
			i++
		case b[i] == '[' && i+1 < len(b) && b[i+1] == '!':
			b[i+1] = '^'
		}
	}
	return string(b)
}

// matchSegs matches pattern segments against path segments.
func matchSegs(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			rest := pat[1:]
			if len(rest) == 0 {
				return len(name) > 0 // "x/**" matches inside x, not x itself
			}
			for i := 0; i <= len(name); i++ {
				if matchSegs(rest, name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, err := path.Match(pat[0], name[0]); err != nil || !ok {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}

// ignoreStack is the .gitignore files that apply in one folder, root first.
type ignoreStack []*ignoreFile

// ignored reports whether rel (slash path from the copied root) is left out.
func (st ignoreStack) ignored(rel string, isDir bool) bool {
	lower := strings.ToLower(rel)
	for i := len(st) - 1; i >= 0; i-- {
		f := st[i]
		sub := lower
		if f.base != "" {
			var ok bool
			if sub, ok = strings.CutPrefix(lower, strings.ToLower(f.base)+"/"); !ok {
				continue // not inside this .gitignore's folder
			}
		}
		segs := strings.Split(sub, "/")
		for j := len(f.rules) - 1; j >= 0; j-- {
			r := f.rules[j]
			if r.dirOnly && !isDir {
				continue
			}
			if matchSegs(r.segs, segs) {
				return !r.negate
			}
		}
	}
	return false
}

// with returns the stack plus dir/.gitignore if the folder has one.
func (st ignoreStack) with(dirAbs, rel string) ignoreStack {
	b, err := os.ReadFile(filepath.Join(dirAbs, ".gitignore"))
	if err != nil {
		return st
	}
	rules := parseIgnore(string(b))
	if len(rules) == 0 {
		return st
	}
	out := make(ignoreStack, len(st), len(st)+1)
	copy(out, st)
	return append(out, &ignoreFile{base: rel, rules: rules})
}
