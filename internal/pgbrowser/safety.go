package pgbrowser

import (
	"fmt"
	"strings"
	"unicode"
)

// DestructiveOp describes a DROP DATABASE, DROP SCHEMA, DROP TABLE or
// TRUNCATE statement found in SQL, naming what it affects (SPEC section 23).
type DestructiveOp struct {
	Kind   string `json:"kind"`   // "DROP DATABASE", "DROP SCHEMA", "DROP TABLE", "TRUNCATE"
	Target string `json:"target"` // object name(s) affected
}

// DestructiveError is returned when SQL contains destructive statements and
// ConfirmDestructive was not set.
type DestructiveError struct {
	Ops []DestructiveOp
}

func (e *DestructiveError) Error() string {
	parts := make([]string, 0, len(e.Ops))
	for _, op := range e.Ops {
		if op.Target != "" {
			parts = append(parts, op.Kind+" "+op.Target)
		} else {
			parts = append(parts, op.Kind)
		}
	}
	return "This query will run: " + strings.Join(parts, "; ") + ". Confirm to proceed."
}

// QuoteIdent safely quotes a PostgreSQL identifier.
func QuoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// QuoteLiteral safely quotes a PostgreSQL string literal.
func QuoteLiteral(s string) string {
	return `'` + strings.ReplaceAll(s, `'`, `''`) + `'`
}

// SplitStatements splits a PostgreSQL script into individual non-empty
// statements, respecting single-quoted strings, double-quoted identifiers,
// dollar-quoted strings ($tag$...$tag$), line comments (--), and nested
// block comments (/* ... */).
func SplitStatements(sql string) []string {
	var out []string
	var cur strings.Builder
	n := len(sql)
	i := 0
	for i < n {
		ch := sql[i]
		// Line comment
		if ch == '-' && i+1 < n && sql[i+1] == '-' {
			start := i
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			cur.WriteString(sql[start:i])
			continue
		}
		// Block comment (PostgreSQL supports nesting)
		if ch == '/' && i+1 < n && sql[i+1] == '*' {
			start := i
			i += 2
			depth := 1
			for i < n && depth > 0 {
				if sql[i] == '/' && i+1 < n && sql[i+1] == '*' {
					depth++
					i += 2
				} else if sql[i] == '*' && i+1 < n && sql[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			cur.WriteString(sql[start:i])
			continue
		}
		// Single-quoted string
		if ch == '\'' {
			start := i
			i++
			for i < n {
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			cur.WriteString(sql[start:i])
			continue
		}
		// Double-quoted identifier
		if ch == '"' {
			start := i
			i++
			for i < n {
				if sql[i] == '"' {
					if i+1 < n && sql[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			cur.WriteString(sql[start:i])
			continue
		}
		// Dollar-quoted string
		if ch == '$' {
			if tag, end, ok := matchDollarTag(sql, i); ok {
				start := i
				i = end
				closeIdx := strings.Index(sql[i:], tag)
				if closeIdx >= 0 {
					i += closeIdx + len(tag)
				} else {
					i = n
				}
				cur.WriteString(sql[start:i])
				continue
			}
		}
		// Statement separator
		if ch == ';' {
			stmt := strings.TrimSpace(cur.String())
			if hasCode(stmt) {
				out = append(out, stmt)
			}
			cur.Reset()
			i++
			continue
		}
		cur.WriteByte(ch)
		i++
	}
	if stmt := strings.TrimSpace(cur.String()); hasCode(stmt) {
		out = append(out, stmt)
	}
	return out
}

func matchDollarTag(s string, pos int) (tag string, end int, ok bool) {
	n := len(s)
	if pos >= n || s[pos] != '$' {
		return "", 0, false
	}
	j := pos + 1
	if j < n && s[j] == '$' {
		return "$$", j + 1, true
	}
	if j < n && (isIdentStart(s[j])) {
		j++
		for j < n && isIdentPart(s[j]) {
			j++
		}
		if j < n && s[j] == '$' {
			return s[pos : j+1], j + 1, true
		}
	}
	return "", 0, false
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

// hasCode reports whether s contains anything other than whitespace and SQL comments.
func hasCode(s string) bool {
	return len(tokenizeSQL(s)) > 0
}

// DestructiveCheck scans SQL statements for DROP DATABASE, DROP SCHEMA,
// DROP TABLE, and TRUNCATE, returning each operation and what it affects.
func DestructiveCheck(sql string) []DestructiveOp {
	var ops []DestructiveOp
	for _, stmt := range SplitStatements(sql) {
		toks := tokenizeSQL(stmt)
		if len(toks) == 0 {
			continue
		}
		upper0 := strings.ToUpper(toks[0])
		if upper0 == "DROP" && len(toks) >= 2 {
			upper1 := strings.ToUpper(toks[1])
			var kind string
			switch upper1 {
			case "DATABASE":
				kind = "DROP DATABASE"
			case "SCHEMA":
				kind = "DROP SCHEMA"
			case "TABLE":
				kind = "DROP TABLE"
			}
			if kind != "" {
				idx := 2
				// Skip IF EXISTS
				if idx+1 < len(toks) && strings.EqualFold(toks[idx], "IF") && strings.EqualFold(toks[idx+1], "EXISTS") {
					idx += 2
				}
				target := collectTargets(toks[idx:])
				ops = append(ops, DestructiveOp{Kind: kind, Target: target})
			}
		} else if upper0 == "TRUNCATE" {
			idx := 1
			if idx < len(toks) && strings.EqualFold(toks[idx], "TABLE") {
				idx++
			}
			if idx < len(toks) && strings.EqualFold(toks[idx], "ONLY") {
				idx++
			}
			target := collectTargets(toks[idx:])
			ops = append(ops, DestructiveOp{Kind: "TRUNCATE", Target: target})
		}
	}
	return ops
}

var stopWords = map[string]bool{
	"CASCADE":  true,
	"RESTRICT": true,
	"RESTART":  true,
	"CONTINUE": true,
	"WITH":     true,
}

func collectTargets(toks []string) string {
	var parts []string
	var cur strings.Builder
	for _, t := range toks {
		if t == "," {
			if cur.Len() > 0 {
				parts = append(parts, cur.String())
				cur.Reset()
			}
			continue
		}
		if stopWords[strings.ToUpper(t)] {
			break
		}
		if t == "." {
			cur.WriteString(".")
			continue
		}
		if cur.Len() > 0 && !strings.HasSuffix(cur.String(), ".") {
			// Unexpected space-separated token (e.g. "WITH (FORCE)")
			break
		}
		cur.WriteString(t)
	}
	if cur.Len() > 0 {
		parts = append(parts, cur.String())
	}
	return strings.Join(parts, ", ")
}

// tokenizeSQL strips comments and whitespace and returns SQL tokens
// (identifiers, quoted identifiers, punctuation ',', '.', and words).
func tokenizeSQL(s string) []string {
	var toks []string
	n := len(s)
	i := 0
	for i < n {
		ch := s[i]
		if unicode.IsSpace(rune(ch)) {
			i++
			continue
		}
		if ch == '-' && i+1 < n && s[i+1] == '-' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < n && s[i+1] == '*' {
			i += 2
			depth := 1
			for i < n && depth > 0 {
				if s[i] == '/' && i+1 < n && s[i+1] == '*' {
					depth++
					i += 2
				} else if s[i] == '*' && i+1 < n && s[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			continue
		}
		if ch == '"' {
			start := i
			i++
			for i < n {
				if s[i] == '"' {
					if i+1 < n && s[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			toks = append(toks, s[start:i])
			continue
		}
		if ch == '\'' {
			start := i
			i++
			for i < n {
				if s[i] == '\'' {
					if i+1 < n && s[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			toks = append(toks, s[start:i])
			continue
		}
		if ch == ',' || ch == '.' || ch == '(' || ch == ')' {
			toks = append(toks, string(ch))
			i++
			continue
		}
		start := i
		for i < n && !unicode.IsSpace(rune(s[i])) && s[i] != ',' && s[i] != '.' && s[i] != '(' && s[i] != ')' && s[i] != ';' && s[i] != '"' && s[i] != '\'' {
			if (s[i] == '-' && i+1 < n && s[i+1] == '-') || (s[i] == '/' && i+1 < n && s[i+1] == '*') {
				break
			}
			i++
		}
		if i > start {
			toks = append(toks, s[start:i])
		} else {
			i++
		}
	}
	return toks
}

// formatSQLValue formats a Go value as a PostgreSQL SQL literal for
// human-readable SQL previews.
func formatSQLValue(v any) string {
	if v == nil {
		return "NULL"
	}
	switch x := v.(type) {
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case string:
		return QuoteLiteral(x)
	default:
		return QuoteLiteral(fmt.Sprint(x))
	}
}
