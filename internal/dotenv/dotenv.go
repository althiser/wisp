// Package dotenv parses pasted .env text with the rules in docs/api.md
// section 8 ("POST /api/env/parse"). It is the one .env parser in
// NextServer: the API uses it for the parse endpoint and package detect for
// .env.example files.
//
// Rules: one KEY=value per line; a leading "export " is ignored; blank lines
// and lines starting with # are skipped; unquoted values are trimmed and
// " #" starts a comment; 'single' quotes are literal; "double" quotes
// understand \n \r \t \" \\ and may span lines; the last occurrence of a
// key wins; keys match ^[A-Za-z_][A-Za-z0-9_]*$.
//
// Example files (.env.example and similar) are also read with
// [ParseExample], which keeps every comment, blank line and variable in
// file order (documented.go).
//
// Exported surface: [Parse], [Var], [Invalid], [Result], [ValidKey],
// [ParseExample], [ExampleLine], [ExampleNames], [CommentText] and the
// Line* kinds.
package dotenv

import (
	"regexp"
	"strings"
)

// Var is one parsed variable.
type Var struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Invalid is a line that could not be parsed (1-based line number).
type Invalid struct {
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

// Result is the parse outcome. Vars keep first-appearance order, with the
// value of the last occurrence.
type Result struct {
	Vars    []Var     `json:"vars"`
	Invalid []Invalid `json:"invalid"`
}

var keyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidKey reports whether k is an acceptable variable name.
func ValidKey(k string) bool { return keyRE.MatchString(k) }

// Parse parses text. It never fails; bad lines are reported in Invalid.
func Parse(text string) Result {
	return parse(text, nil)
}

// parse parses text; v, when set, also receives every line.
func parse(text string, v visitor) Result {
	text = strings.TrimPrefix(text, "\xef\xbb\xbf") // UTF-8 byte order mark
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")

	res := Result{Vars: []Var{}, Invalid: []Invalid{}}
	index := map[string]int{}
	inline := ""
	vis := v
	set := func(k, val string) {
		if vis != nil {
			vis.variable(k, val, inline)
		}
		if i, ok := index[k]; ok {
			res.Vars[i].Value = val
			return
		}
		index[k] = len(res.Vars)
		res.Vars = append(res.Vars, Var{Key: k, Value: val})
	}

	for i := 0; i < len(lines); i++ {
		lineNo := i + 1
		line := strings.TrimSpace(lines[i])
		inline = ""
		if line == "" {
			if vis != nil {
				vis.blank()
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			if vis != nil {
				vis.comment(line)
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export "); ok {
			line = strings.TrimLeft(rest, " \t")
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			res.Invalid = append(res.Invalid, Invalid{Line: lineNo, Reason: "Missing “=”."})
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if !ValidKey(key) {
			reason := "“" + key + "” isn't a valid name. Use letters, digits and _, not starting with a digit."
			if key == "" {
				reason = "The name before “=” is missing."
			}
			res.Invalid = append(res.Invalid, Invalid{Line: lineNo, Reason: reason})
			continue
		}
		raw := strings.TrimLeft(line[eq+1:], " \t")

		switch {
		case strings.HasPrefix(raw, "'"):
			end := strings.IndexByte(raw[1:], '\'')
			if end < 0 {
				res.Invalid = append(res.Invalid, Invalid{Line: lineNo, Reason: "The closing ' is missing."})
				continue
			}
			if !trailingOK(raw[end+2:]) {
				res.Invalid = append(res.Invalid, Invalid{Line: lineNo, Reason: "There is text after the closing quote."})
				continue
			}
			inline = trailingComment(raw[end+2:])
			set(key, raw[1:end+1])

		case strings.HasPrefix(raw, `"`):
			// May span lines: keep consuming until an unescaped quote.
			var b strings.Builder
			body := raw[1:]
			startLine := lineNo
			closed := false
			var tail string
			for {
				j, done := scanDouble(body, &b)
				if done {
					closed = true
					tail = body[j+1:]
					break
				}
				if i+1 >= len(lines) {
					break
				}
				b.WriteByte('\n')
				i++
				body = lines[i]
			}
			if !closed {
				// Resume right after the opening line, so one stray quote
				// does not swallow the rest of the file.
				i = startLine - 1
				res.Invalid = append(res.Invalid, Invalid{Line: startLine, Reason: `The closing " is missing.`})
				continue
			}
			if !trailingOK(tail) {
				res.Invalid = append(res.Invalid, Invalid{Line: startLine, Reason: "There is text after the closing quote."})
				continue
			}
			inline = trailingComment(tail)
			set(key, b.String())

		default:
			v := raw
			if strings.HasPrefix(v, "#") && len(raw) < len(line)-eq-1 {
				// "KEY= # comment": the space before # starts a comment.
				inline, v = trailingComment(v), ""
			}
			if k := strings.Index(v, " #"); k >= 0 {
				inline, v = trailingComment(v[k:]), v[:k]
			}
			if k := strings.Index(v, "\t#"); k >= 0 {
				inline, v = trailingComment(v[k:]), v[:k]
			}
			set(key, strings.TrimSpace(v))
		}
	}
	return res
}

// scanDouble appends decoded characters of a double-quoted body to b until
// an unescaped quote; it returns the quote's index and true, or false when
// the body ends first.
func scanDouble(s string, b *strings.Builder) (int, bool) {
	for j := 0; j < len(s); j++ {
		c := s[j]
		switch {
		case c == '"':
			return j, true
		case c == '\\' && j+1 < len(s):
			j++
			switch s[j] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			default:
				b.WriteByte('\\')
				b.WriteByte(s[j])
			}
		default:
			b.WriteByte(c)
		}
	}
	return 0, false
}

// trailingOK accepts nothing, whitespace, or a comment after a quoted value.
func trailingOK(s string) bool {
	s = strings.TrimSpace(s)
	return s == "" || strings.HasPrefix(s, "#")
}
