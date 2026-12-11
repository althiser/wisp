package dotenv

import (
	"strings"
	"unicode"
)

// Line kinds of an example file (ExampleLine.Kind).
const (
	LineComment  = "comment"
	LineBlank    = "blank"
	LineVariable = "variable"
)

// ExampleLine is one line of an example file (.env.example and similar).
// The environment page mirrors the file with these, line for line.
//
//   - comment: Text is the comment without its "#" marks and decoration
//     ("# --- Auth ---" is "Auth"). A commented-out variable ("# FOO=bar")
//     is a comment. Lines that are only marks ("#", "# ======") are left out.
//   - blank: one or more blank lines (never first or last).
//   - variable: Name, Example (the value written in the file: a hint, never
//     a real value) and Comment (a trailing "# comment" on the same line).
//     A name listed twice keeps its first line only. A value in double
//     quotes that spans lines is one variable.
//
// Lines that are not valid KEY=value lines are left out.
type ExampleLine struct {
	Kind    string `json:"kind"`
	Text    string `json:"text,omitempty"`
	Name    string `json:"name,omitempty"`
	Example string `json:"example,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// ParseExample parses an example file into its lines, in file order.
func ParseExample(text string) []ExampleLine {
	c := &exampleLines{seen: map[string]bool{}}
	parse(text, c)
	for len(c.out) > 0 && c.out[len(c.out)-1].Kind == LineBlank {
		c.out = c.out[:len(c.out)-1]
	}
	return c.out
}

// ExampleNames returns the variable names of lines, in order.
func ExampleNames(lines []ExampleLine) []string {
	var out []string
	for _, l := range lines {
		if l.Kind == LineVariable {
			out = append(out, l.Name)
		}
	}
	return out
}

// visitor receives the lines of a file as parse reads it.
type visitor interface {
	blank()
	comment(line string)
	variable(key, value, inline string)
}

// exampleLines collects ExampleLines.
type exampleLines struct {
	out  []ExampleLine
	seen map[string]bool
}

func (c *exampleLines) blank() {
	if n := len(c.out); n > 0 && c.out[n-1].Kind != LineBlank {
		c.out = append(c.out, ExampleLine{Kind: LineBlank})
	}
}

func (c *exampleLines) comment(line string) {
	if t := CommentText(line); t != "" {
		c.out = append(c.out, ExampleLine{Kind: LineComment, Text: t})
	}
}

func (c *exampleLines) variable(key, value, inline string) {
	if c.seen[key] {
		return
	}
	c.seen[key] = true
	c.out = append(c.out, ExampleLine{Kind: LineVariable, Name: key, Example: value, Comment: inline})
}

// decoration reports whether r is a character used to draw lines and boxes
// in comments.
func decoration(r rune) bool {
	switch r {
	case '#', '-', '=', '*', '~', '+', '|':
		return true
	}
	return r >= 0x2500 && r <= 0x259F // box drawing and block elements
}

// CommentText returns the text of a comment line without its leading "#"
// marks and decoration: runs of two or more of # - = * ~ + | (or box
// drawing characters) at either end, and one such character when the
// text both starts and ends with it ("| Auth |"). A line with no letter or
// digit is "".
func CommentText(line string) string {
	t := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
	if !strings.ContainsFunc(t, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	for {
		before := t
		r := []rune(t)
		i := 0
		for i < len(r) && decoration(r[i]) {
			i++
		}
		if i >= 2 {
			r = r[i:]
		}
		j := len(r)
		for j > 0 && decoration(r[j-1]) {
			j--
		}
		if len(r)-j >= 2 {
			r = r[:j]
		}
		if len(r) > 2 && r[0] == r[len(r)-1] && decoration(r[0]) && unicode.IsSpace(r[1]) && unicode.IsSpace(r[len(r)-2]) {
			r = r[1 : len(r)-1]
		}
		t = strings.TrimSpace(string(r))
		if t == before {
			return t
		}
	}
}

// trailingComment returns the text of a "# comment" after a value, or "".
func trailingComment(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "#") {
		return ""
	}
	return CommentText(s)
}
