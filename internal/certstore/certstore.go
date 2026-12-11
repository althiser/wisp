// Package certstore reads certificates from the Windows certificate store
// and uses their private keys where they are, through Windows CNG (NCrypt),
// so keys marked non-exportable work (SPEC section 17). Nothing is ever
// written to the store and no key permission is changed.
//
// The store is LocalMachine\My by default, as IIS uses; tests use
// CurrentUser\My, which needs no administrator rights.
package certstore

import (
	"crypto/sha1"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net"
	"sort"
	"strings"
	"time"
)

// Location is a certificate store location.
type Location int

// Store locations.
const (
	LocalMachine Location = iota // Local Computer (needs LocalSystem or an administrator to use machine keys)
	CurrentUser
)

func (l Location) String() string {
	if l == CurrentUser {
		return "CurrentUser"
	}
	return "LocalMachine"
}

// Store names one system store.
type Store struct {
	Location Location
	Name     string // "My" (Personal), "WebHosting", ...
}

// Personal is LocalMachine\My.
var Personal = Store{Location: LocalMachine, Name: "My"}

func (s Store) String() string {
	name := s.Name
	if name == "" {
		name = "My"
	}
	return s.Location.String() + `\` + name
}

// ErrNotFound is returned by Load when no certificate has the thumbprint.
var ErrNotFound = errors.New("certificate not found in the store")

// ErrUnsupported is returned on platforms without a Windows store.
var ErrUnsupported = errors.New("the Windows certificate store is only available on Windows")

// Cert describes one certificate in a store.
type Cert struct {
	// Thumbprint is the SHA-1 of the certificate, upper-case hex, as
	// Windows and IIS show it.
	Thumbprint string
	Subject    string // RFC 4514-ish, as Go prints it ("CN=www.example.com,O=Contoso")
	Issuer     string
	NotBefore  time.Time
	NotAfter   time.Time
	// Names are the DNS names (and IP addresses) it is valid for; the
	// subject common name when it has none.
	Names []string
	// HasKey reports whether Windows holds a private key for it.
	HasKey bool
	// FriendlyName is the store's friendly name ("" if none).
	FriendlyName string
	Leaf         *x509.Certificate
}

// Valid reports whether now is within the certificate's validity.
func (c Cert) Valid(now time.Time) bool { return !now.Before(c.NotBefore) && now.Before(c.NotAfter) }

// Covers reports whether the certificate is valid for host.
func (c Cert) Covers(host string) bool { return c.Leaf != nil && Covers(c.Leaf, host) }

// Thumbprint returns the upper-case hex SHA-1 of der.
func Thumbprint(der []byte) string {
	sum := sha1.Sum(der)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// NormalizeThumbprint upper-cases a thumbprint and drops spaces, colons and
// the invisible mark the Windows certificate dialog copies with it.
func NormalizeThumbprint(t string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(t) {
		if (r >= '0' && r <= '9') || (r >= 'A' && r <= 'F') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Describe builds a Cert from a parsed certificate.
func Describe(leaf *x509.Certificate) Cert {
	return Cert{Thumbprint: Thumbprint(leaf.Raw), Subject: leaf.Subject.String(), Issuer: leaf.Issuer.String(),
		NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter, Names: Names(leaf), Leaf: leaf}
}

// Names lists the names a certificate is valid for: its DNS names and IP
// addresses, or its subject common name when it has neither.
func Names(c *x509.Certificate) []string {
	var out []string
	out = append(out, c.DNSNames...)
	for _, ip := range c.IPAddresses {
		out = append(out, ip.String())
	}
	if len(out) == 0 && c.Subject.CommonName != "" {
		out = append(out, c.Subject.CommonName)
	}
	return out
}

// Covers reports whether c is valid for host: a DNS name or IP address of
// the certificate (a wildcard "*.example.com" covers one label), or its
// common name when it has no DNS names or IP addresses (older certificates
// some internal CAs still issue).
func Covers(c *x509.Certificate, host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		for _, cip := range c.IPAddresses {
			if cip.Equal(ip) {
				return true
			}
		}
		return false
	}
	names := c.DNSNames
	if len(names) == 0 && len(c.IPAddresses) == 0 && c.Subject.CommonName != "" {
		names = []string{c.Subject.CommonName}
	}
	for _, n := range names {
		if MatchName(n, host) {
			return true
		}
	}
	return false
}

// MatchName reports whether certificate name pattern (possibly a wildcard
// "*.example.com") matches host. A wildcard covers exactly one label and
// never a bare domain.
func MatchName(pattern, host string) bool {
	pattern = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(pattern)), ".")
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if pattern == host {
		return pattern != ""
	}
	rest, ok := strings.CutPrefix(pattern, "*.")
	if !ok || rest == "" || !strings.Contains(rest, ".") {
		return false
	}
	label, after, ok := strings.Cut(host, ".")
	return ok && label != "" && after == rest
}

// Usable filters certs to those valid at now, with a private key, covering
// host (or any name when host is ""), newest first (latest NotBefore, then
// latest NotAfter).
func Usable(certs []Cert, host string, now time.Time) []Cert {
	var out []Cert
	for _, c := range certs {
		if c.HasKey && c.Valid(now) && (host == "" || c.Covers(host)) {
			out = append(out, c)
		}
	}
	SortNewest(out)
	return out
}

// SortNewest sorts newest first: latest NotBefore, then latest NotAfter,
// then thumbprint (stable output).
func SortNewest(cs []Cert) {
	sort.SliceStable(cs, func(i, j int) bool {
		a, b := cs[i], cs[j]
		if !a.NotBefore.Equal(b.NotBefore) {
			return a.NotBefore.After(b.NotBefore)
		}
		if !a.NotAfter.Equal(b.NotAfter) {
			return a.NotAfter.After(b.NotAfter)
		}
		return a.Thumbprint < b.Thumbprint
	})
}

// Renewal returns the newest certificate among certs that renews cur: same
// subject and issuer, covers host, valid at now, with a key. ok is false
// when there is none. It may be cur itself.
func Renewal(certs []Cert, subject, issuer, host string, now time.Time) (Cert, bool) {
	for _, c := range Usable(certs, host, now) {
		if c.Subject == subject && c.Issuer == issuer {
			return c, true
		}
	}
	return Cert{}, false
}
