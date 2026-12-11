package redis

import (
	"crypto/rand"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// PasswordLength is the length NewPassword is called with by default: 32
// letters and digits carry about 190 bits.
const PasswordLength = 32

const passwordAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// NewPassword returns n random letters and digits (nothing that needs
// escaping in a URL, a .env file or a shell). The rest of the package
// accepts any password, so one set by hand still works.
func NewPassword(n int) string {
	out := make([]byte, n)
	var one [1]byte
	for i := range out {
		for {
			rand.Read(one[:])
			if one[0] < 248 { // 248 = 4*62: reject the biased top values
				break
			}
		}
		out[i] = passwordAlphabet[int(one[0])%len(passwordAlphabet)]
	}
	return string(out)
}

// URLUser is the ACL user in every REDIS_URL.
const URLUser = "default"

// URL is the REDIS_URL a site gets:
// redis://default:<password>@127.0.0.1:<port>/0. The password is
// percent-encoded where needed.
func URL(password string, port int) string {
	u := url.URL{Scheme: "redis", User: url.UserPassword(URLUser, password), Host: "127.0.0.1:" + strconv.Itoa(port), Path: "/0"}
	return u.String()
}

// redisURLRE finds redis:// and rediss:// URLs with a user-info part in
// free text.
var redisURLRE = regexp.MustCompile(`(?i)\brediss?://[^\s@/]*@`)

// RedactURL returns s with the password of every redis:// URL in it
// replaced by "xxxxx" (for logs and errors). A string that is exactly one
// URL is parsed; free text is matched by pattern.
func RedactURL(s string) string {
	if u, err := url.Parse(s); err == nil && (u.Scheme == "redis" || u.Scheme == "rediss") && u.User != nil {
		if _, ok := u.User.Password(); ok {
			return u.Redacted()
		}
		return s
	}
	return redisURLRE.ReplaceAllStringFunc(s, func(m string) string {
		scheme, rest, _ := strings.Cut(m, "://")
		user, _, hasPw := strings.Cut(strings.TrimSuffix(rest, "@"), ":")
		if !hasPw {
			return m
		}
		return scheme + "://" + user + ":xxxxx@"
	})
}

// Redact replaces every occurrence of password in s (raw and
// percent-encoded) with "xxxxx". Use it on any text that might echo a
// secret, such as server output.
func Redact(s, password string) string {
	if password == "" {
		return s
	}
	s = strings.ReplaceAll(s, password, "xxxxx")
	if enc := url.UserPassword("u", password).String(); enc != "u:"+password {
		s = strings.ReplaceAll(s, strings.TrimPrefix(enc, "u:"), "xxxxx")
	}
	return s
}
