package postgres

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"nextserver/internal/paths"
)

// SuperUser is the cluster's superuser role, made by initdb.
const SuperUser = "postgres"

// reservedPrefix marks a database name that could not be the plain site
// name. Mapped site names never contain "__" (site names have no "--"), so
// a prefixed name can never equal another site's plain name.
const reservedPrefix = "site__"

// identRE is the only shape of database or role name NextServer ever sends
// to PostgreSQL. Every name is also double-quoted (quoteIdent).
var identRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// DatabaseName maps a site name to its database and role name through a
// strict allow-list: the site name must pass paths.ValidateSiteName (lower
// case letters, digits, single inner hyphens), hyphens become underscores,
// and a result PostgreSQL reserves (postgres, template0/1, public, any
// pg_ name) or that starts with a digit gets the "site__" prefix.
func DatabaseName(site string) (string, error) {
	if err := paths.ValidateSiteName(site); err != nil {
		return "", err
	}
	n := strings.ReplaceAll(site, "-", "_")
	switch {
	case n[0] >= '0' && n[0] <= '9', reservedName(n):
		n = reservedPrefix + n
	}
	if !identRE.MatchString(n) {
		return "", fmt.Errorf("site %q does not map to a database name", site)
	}
	return n, nil
}

func reservedName(n string) bool {
	switch n {
	case "postgres", "template0", "template1", "public", "nextserver":
		return true
	}
	return strings.HasPrefix(n, "pg_")
}

// quoteIdent double-quotes a name for SQL. It refuses anything outside
// identRE, so a caller bug can never become SQL injection.
func quoteIdent(name string) (string, error) {
	if !identRE.MatchString(name) {
		return "", fmt.Errorf("refusing unsafe SQL name %q", name)
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`, nil
}

// quoteLiteral single-quotes s as a standard SQL string literal (the
// session sets standard_conforming_strings on, so backslashes are plain
// characters). NUL bytes cannot be sent and are refused.
func quoteLiteral(s string) (string, error) {
	if strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("refusing SQL text with a NUL byte")
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'", nil
}

const passwordAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// NewPassword returns n random letters and digits (no character that needs
// escaping in a URL, a pgpass file or SQL). 32 characters carry about 190
// bits.
func NewPassword(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	out := make([]byte, n)
	for i := range b {
		// 256 % 62 != 0; reject the biased top values.
		for b[i] >= 248 {
			var one [1]byte
			rand.Read(one[:])
			b[i] = one[0]
		}
		out[i] = passwordAlphabet[int(b[i])%len(passwordAlphabet)]
	}
	return string(out)
}

// scramIterations matches PostgreSQL's default scram_iterations.
const scramIterations = 4096

// scramVerifier computes the SCRAM-SHA-256 verifier PostgreSQL stores for
// password (RFC 5802/7677; the same format pg_authid holds), so CREATE ROLE
// and ALTER ROLE never carry the password itself, only the verifier. The
// password must be ASCII without control characters, for which SASLprep is
// the identity.
func scramVerifier(password string, salt []byte) (string, error) {
	for _, r := range password {
		if r < 0x21 || r > 0x7e {
			return "", fmt.Errorf("password must be printable ASCII")
		}
	}
	salted, err := pbkdf2.Key(sha256.New, password, salt, scramIterations, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	clientKey := mac(salted, "Client Key")
	stored := sha256.Sum256(clientKey)
	serverKey := mac(salted, "Server Key")
	b64 := base64.StdEncoding.EncodeToString
	return "SCRAM-SHA-256$" + strconv.Itoa(scramIterations) + ":" + b64(salt) + "$" + b64(stored[:]) + ":" + b64(serverKey), nil
}

// newVerifier is scramVerifier with a fresh random 16-byte salt.
func newVerifier(password string) (string, error) {
	salt := make([]byte, 16)
	rand.Read(salt)
	return scramVerifier(password, salt)
}

// ConnectionURL is the DATABASE_URL a site gets.
func ConnectionURL(role, password string, port int, db string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(role, password), Host: "localhost:" + strconv.Itoa(port), Path: "/" + db}
	return u.String()
}
