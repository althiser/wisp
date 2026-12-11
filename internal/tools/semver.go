package tools

import (
	"fmt"
	"strconv"
	"strings"
)

// version is a release version major.minor.patch.
type version [3]int

func (v version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

func (v version) less(o version) bool {
	for i := 0; i < 3; i++ {
		if v[i] != o[i] {
			return v[i] < o[i]
		}
	}
	return false
}

// parseVersion parses an exact version, with or without a leading "v".
// Pre-release and build suffixes are rejected.
func parseVersion(s string) (version, error) {
	v, n, err := parsePartial(s)
	if err != nil {
		return version{}, err
	}
	if n != 3 {
		return version{}, fmt.Errorf("version %q is not exact (major.minor.patch)", s)
	}
	return v, nil
}

// parsePartial parses "1", "1.2", "1.2.3", "v1.2", "1.x", "1.2.*", "*".
// n is the number of numeric parts before the first wildcard or the end.
func parsePartial(s string) (v version, n int, err error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	s = strings.TrimPrefix(s, "=")
	if s == "" || s == "*" || s == "x" || s == "X" {
		return version{}, 0, nil
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return version{}, 0, fmt.Errorf("bad version %q", s)
	}
	for i, p := range parts {
		if p == "x" || p == "X" || p == "*" {
			for _, rest := range parts[i+1:] {
				if rest != "x" && rest != "X" && rest != "*" {
					return version{}, 0, fmt.Errorf("bad version %q", s)
				}
			}
			return v, i, nil
		}
		num, err := strconv.Atoi(p)
		if err != nil || num < 0 || (len(p) > 1 && p[0] == '0') {
			return version{}, 0, fmt.Errorf("bad version %q", s)
		}
		v[i] = num
		n = i + 1
	}
	return v, n, nil
}

// bump increments part n-1 of v and zeroes the rest (n >= 1).
func bump(v version, n int) version {
	v[n-1]++
	for i := n; i < 3; i++ {
		v[i] = 0
	}
	return v
}

// constraint is a half-open interval [lo, hi); hasHi false means no upper bound.
type constraint struct {
	lo    version
	hi    version
	hasHi bool
}

func (c constraint) match(v version) bool {
	if v.less(c.lo) {
		return false
	}
	return !c.hasHi || v.less(c.hi)
}

// semverRange is an OR of ANDed constraints (npm range syntax subset).
type semverRange [][]constraint

func (r semverRange) match(v version) bool {
	for _, and := range r {
		ok := true
		for _, c := range and {
			if !c.match(v) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// parseRange parses the npm range syntax used in engines.node: "||"
// alternatives of space-separated comparators (>=, <=, >, <, =, ^, ~, bare
// and x-ranges) and hyphen ranges ("18 - 20").
func parseRange(s string) (semverRange, error) {
	var out semverRange
	for _, alt := range strings.Split(s, "||") {
		alt = strings.TrimSpace(alt)
		var and []constraint
		toks := strings.Fields(normaliseOps(alt))
		if len(toks) == 3 && toks[1] == "-" {
			lo, _, err := parsePartial(toks[0])
			if err != nil {
				return nil, err
			}
			hi, n, err := parsePartial(toks[2])
			if err != nil {
				return nil, err
			}
			c := constraint{lo: lo}
			if n == 3 {
				c.hi, c.hasHi = bump(hi, 3), true
			} else if n > 0 {
				c.hi, c.hasHi = bump(hi, n), true
			}
			out = append(out, []constraint{c})
			continue
		}
		for _, tok := range toks {
			c, err := parseComparator(tok)
			if err != nil {
				return nil, fmt.Errorf("bad range %q: %w", s, err)
			}
			and = append(and, c)
		}
		if len(and) == 0 {
			and = []constraint{{}} // "" or "*": anything
		}
		out = append(out, and)
	}
	return out, nil
}

// normaliseOps removes spaces between an operator and its version (">= 18").
func normaliseOps(s string) string {
	for _, op := range []string{">=", "<=", ">", "<", "=", "^", "~"} {
		for strings.Contains(s, op+" ") {
			s = strings.ReplaceAll(s, op+" ", op)
		}
	}
	return s
}

func parseComparator(tok string) (constraint, error) {
	op := ""
	for _, o := range []string{">=", "<=", ">", "<", "=", "^", "~"} {
		if strings.HasPrefix(tok, o) {
			op, tok = o, tok[len(o):]
			break
		}
	}
	tok = strings.TrimPrefix(tok, "=") // "~=" style
	v, n, err := parsePartial(tok)
	if err != nil {
		return constraint{}, err
	}
	switch op {
	case "", "=":
		if n == 0 {
			return constraint{}, nil
		}
		if n == 3 {
			return constraint{lo: v, hi: bump(v, 3), hasHi: true}, nil
		}
		return constraint{lo: v, hi: bump(v, n), hasHi: true}, nil
	case ">=":
		return constraint{lo: v}, nil
	case ">":
		if n == 0 {
			return constraint{lo: version{1 << 30}}, nil // nothing
		}
		return constraint{lo: bump(v, n)}, nil
	case "<":
		if n == 0 {
			return constraint{hasHi: true}, nil // nothing (< 0.0.0)
		}
		return constraint{hi: v, hasHi: true}, nil
	case "<=":
		if n == 0 {
			return constraint{}, nil
		}
		return constraint{hi: bump(v, n), hasHi: true}, nil
	case "~":
		if n == 0 {
			return constraint{}, nil
		}
		if n == 1 {
			return constraint{lo: v, hi: bump(v, 1), hasHi: true}, nil
		}
		return constraint{lo: v, hi: bump(v, 2), hasHi: true}, nil
	case "^":
		if n == 0 {
			return constraint{}, nil
		}
		// Bump the first non-zero specified part; if all specified are zero,
		// bump the last specified one.
		at := n
		for i := 0; i < n; i++ {
			if v[i] != 0 {
				at = i + 1
				break
			}
		}
		return constraint{lo: v, hi: bump(v, at), hasHi: true}, nil
	}
	return constraint{}, fmt.Errorf("unknown operator %q", op)
}
