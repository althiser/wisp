//go:build windows

package main

import (
	"strconv"
	"strings"
	"time"
)

// buildInfo identifies one build of nextserver.exe. Development builds share
// a version string, so the build time (and commit, when known) tell them
// apart.
type buildInfo struct {
	Version string    // "" = unknown
	Built   time.Time // zero = unknown
	Commit  string    // "" = unknown
}

// currentBuild is this executable's own build (version, buildTime and
// commit are stamped by build.ps1).
func currentBuild() buildInfo {
	return makeBuild(version, buildTime, commit)
}

// makeBuild parses the stamped values; a malformed time is unknown.
func makeBuild(v, built, c string) buildInfo {
	b := buildInfo{Version: strings.TrimSpace(v), Commit: strings.TrimSpace(c)}
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(built)); err == nil {
		b.Built = t.UTC()
	}
	return b
}

// String is "0.2.0 (15 Nov 2026, 14:03)", the version alone when the build
// time is unknown, or "unknown version".
func (b buildInfo) String() string {
	if b.Version == "" {
		return "unknown version"
	}
	if b.Built.IsZero() {
		return b.Version
	}
	return b.Version + " (" + b.Built.Local().Format("2 Jan 2006, 15:04") + ")"
}

// compareBuilds orders the file's build against the installed one: 1 when
// the file is newer, -1 when older, 0 when it is the same build. known is
// false when that cannot be told (installed version unknown, versions that
// do not parse, or equal versions without build stamps to compare).
func compareBuilds(file, installed buildInfo) (order int, known bool) {
	if file.Version == "" || installed.Version == "" {
		return 0, false
	}
	c, ok := compareVersions(file.Version, installed.Version)
	if !ok {
		return 0, false
	}
	if c != 0 {
		return c, true
	}
	if !file.Built.IsZero() && !installed.Built.IsZero() {
		ft, it := file.Built.Truncate(time.Second), installed.Built.Truncate(time.Second)
		switch {
		case ft.After(it):
			return 1, true
		case ft.Before(it):
			return -1, true
		}
		return 0, true
	}
	if file.Commit != "" && file.Commit == installed.Commit {
		return 0, true
	}
	return 0, false
}

// compareVersions compares two version strings the semantic-versioning way
// ("v" prefix allowed, up to four numeric parts, "-prerelease" sorts before
// the release, "+metadata" ignored). ok is false when either does not parse,
// unless the two strings are equal.
func compareVersions(a, b string) (int, bool) {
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

// comparePre compares prerelease identifiers: numbers numerically and
// below words, words in ASCII order.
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
