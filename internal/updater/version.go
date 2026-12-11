package updater

import (
	"strconv"
	"strings"
)

// CompareVersions compares two semantic versions ("v" prefix allowed, up to
// four numeric parts, "-prerelease" sorts before the release, "+metadata"
// ignored). ok is false when either does not parse, unless the two strings
// are equal.
func CompareVersions(a, b string) (int, bool) {
	an, ap, aok := parseVersion(a)
	bn, bp, bok := parseVersion(b)
	if !aok || !bok {
		return 0, strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	for i := 0; i < 4; i++ {
		if an[i] != bn[i] {
			if an[i] > bn[i] {
				return 1, true
			}
			return -1, true
		}
	}
	switch {
	case len(ap) == 0 && len(bp) == 0:
		return 0, true
	case len(ap) == 0:
		return 1, true
	case len(bp) == 0:
		return -1, true
	}
	for i := 0; i < len(ap) && i < len(bp); i++ {
		if c := comparePre(ap[i], bp[i]); c != 0 {
			return c, true
		}
	}
	switch {
	case len(ap) > len(bp):
		return 1, true
	case len(ap) < len(bp):
		return -1, true
	}
	return 0, true
}

func parseVersion(s string) (nums [4]int, pre []string, ok bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	core, p, hasPre := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) == 0 || len(parts) > 4 {
		return nums, nil, false
	}
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || part == "" || strings.HasPrefix(part, "+") {
			return nums, nil, false
		}
		nums[i] = n
	}
	if hasPre {
		if p == "" {
			return nums, nil, false
		}
		pre = strings.Split(p, ".")
	}
	return nums, pre, true
}

func comparePre(a, b string) int {
	an, aerr := strconv.Atoi(a)
	bn, berr := strconv.Atoi(b)
	switch {
	case aerr == nil && berr == nil:
		switch {
		case an > bn:
			return 1
		case an < bn:
			return -1
		}
		return 0
	case aerr == nil:
		return -1
	case berr == nil:
		return 1
	}
	return strings.Compare(a, b)
}

// NormalizeVersion strips a leading "v" or "V" and surrounding whitespace.
func NormalizeVersion(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	return s
}
