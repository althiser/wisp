package dockerimport

import (
	"regexp"
	"strings"

	"nextserver/internal/paths"
)

// secretSubstrings: an upper-cased name containing any of these is secret.
var secretSubstrings = []string{
	"PASS", "SECRET", "TOKEN", "PRIVATE", "CREDENTIAL", "AUTH", "SALT",
	"COOKIE", "SESSION", "SIGNATURE", "APIKEY", "ACCESSKEY", "CERT",
}

// secretTokens: whole tokens of a name (split on non-alphanumerics) that are
// secret.
var secretTokens = map[string]bool{
	"KEY": true, "PWD": true, "DSN": true, "PW": true, "PIN": true, "OTP": true,
	"WEBHOOK": true, "HASH": true,
}

var nonAlnum = regexp.MustCompile(`[^A-Z0-9]+`)

// secretName reports whether a variable or flag name looks secret.
func secretName(name string) bool {
	u := strings.ToUpper(name)
	for _, s := range secretSubstrings {
		if strings.Contains(u, s) {
			return true
		}
	}
	for _, t := range nonAlnum.Split(u, -1) {
		if t != "" && (secretTokens[t] || (strings.HasSuffix(t, "KEY") && len(t) > 3)) {
			return true
		}
	}
	return false
}

var (
	reURLCreds   = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^/\s:@'"]*):[^\s@'"]*@`)
	reAssignment = regexp.MustCompile(`(^|[\s'"])(-{0,2}[A-Za-z_][A-Za-z0-9_.-]*)=([^\s'"]+)`)
)

// maskCommand hides passwords in a command line: the password of a URL with
// credentials, and the value of NAME=value or --name=value where the name
// looks secret. masked reports whether anything was hidden; the command is
// then not usable as is, and the review says so.
func maskCommand(s string) (out string, masked bool) {
	out = reURLCreds.ReplaceAllStringFunc(s, func(m string) string {
		masked = true
		sub := reURLCreds.FindStringSubmatch(m)
		return sub[1] + ":***@"
	})
	out = reAssignment.ReplaceAllStringFunc(out, func(m string) string {
		sub := reAssignment.FindStringSubmatch(m)
		if !secretName(strings.TrimLeft(sub[2], "-")) || sub[3] == "***" {
			return m
		}
		masked = true
		return sub[1] + sub[2] + "=***"
	})
	return out, masked
}

// SecretName reports whether a setting name looks secret. Import from IIS
// uses it too.
func SecretName(name string) bool { return secretName(name) }

// SiteName makes a compose project name into a valid site name (the
// engine's rule: 1 to 40 lower-case letters, digits and single hyphens,
// starting with a letter and ending with a letter or digit, not a Windows
// device name). Whether the name is free is the engine's question.
func SiteName(project string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(project) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "imported-site"
	}
	if s[0] < 'a' || s[0] > 'z' {
		s = "site-" + s
	}
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	if paths.ValidateSiteName(s) != nil {
		s = strings.TrimRight(s[:min(len(s), 35)], "-") + "-site"
	}
	return s
}
