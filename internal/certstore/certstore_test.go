package certstore

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"net"
	"testing"
	"time"
)

func TestMatchName(t *testing.T) {
	cases := []struct {
		pattern, host string
		want          bool
	}{
		{"www.example.com", "www.example.com", true},
		{"WWW.Example.com.", "www.example.com", true},
		{"*.example.com", "shop.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "a.b.example.com", false},
		{"*.com", "example.com", false},
		{"*", "example", false},
		{"", "", false},
	}
	for _, tc := range cases {
		if got := MatchName(tc.pattern, tc.host); got != tc.want {
			t.Errorf("MatchName(%q, %q) = %v", tc.pattern, tc.host, got)
		}
	}
}

func TestCoversAndRenewal(t *testing.T) {
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	mk := func(thumb, cn string, names []string, from, to time.Time, key bool) Cert {
		leaf := &x509.Certificate{Subject: pkix.Name{CommonName: cn}, Issuer: pkix.Name{CommonName: "Contoso CA"}, DNSNames: names,
			NotBefore: from, NotAfter: to}
		return Cert{Thumbprint: thumb, Subject: leaf.Subject.String(), Issuer: leaf.Issuer.String(), NotBefore: from, NotAfter: to,
			Names: Names(leaf), HasKey: key, Leaf: leaf}
	}
	old := mk("A1", "shop.example.com", []string{"shop.example.com"}, now.AddDate(-1, 0, 0), now.AddDate(0, 0, 10), true)
	renewed := mk("B2", "shop.example.com", []string{"shop.example.com"}, now.AddDate(0, 0, -1), now.AddDate(1, 0, 0), true)
	noKey := mk("C3", "shop.example.com", []string{"shop.example.com"}, now, now.AddDate(2, 0, 0), false)
	wild := mk("D4", "*.example.com", []string{"*.example.com"}, now.AddDate(0, -1, 0), now.AddDate(1, 0, 0), true)
	expired := mk("E5", "shop.example.com", []string{"shop.example.com"}, now.AddDate(-2, 0, 0), now.AddDate(0, 0, -1), true)
	cnOnly := mk("F6", "legacy.example.com", nil, now.AddDate(0, -1, 0), now.AddDate(1, 0, 0), true)
	all := []Cert{old, renewed, noKey, wild, expired, cnOnly}

	us := Usable(all, "shop.example.com", now)
	var got []string
	for _, c := range us {
		got = append(got, c.Thumbprint)
	}
	if want := []string{"B2", "D4", "A1"}; len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("usable = %v, want %v", got, want)
	}
	r, ok := Renewal(all, old.Subject, old.Issuer, "shop.example.com", now)
	if !ok || r.Thumbprint != "B2" {
		t.Errorf("renewal = %v %v", r.Thumbprint, ok)
	}
	if _, ok := Renewal(all, "CN=other", old.Issuer, "shop.example.com", now); ok {
		t.Error("renewal for another subject")
	}
	if !cnOnly.Covers("legacy.example.com") {
		t.Error("common name should count without DNS names")
	}
	ipc := &x509.Certificate{IPAddresses: []net.IP{net.ParseIP("10.0.0.5")}}
	if !Covers(ipc, "10.0.0.5") || Covers(ipc, "10.0.0.6") {
		t.Error("IP address matching")
	}
}

func TestNormalizeThumbprint(t *testing.T) {
	if got := NormalizeThumbprint("‎ab cd:ef 01"); got != "ABCDEF01" {
		t.Errorf("got %q", got)
	}
}
