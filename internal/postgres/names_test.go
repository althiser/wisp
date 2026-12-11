package postgres

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestDatabaseName(t *testing.T) {
	ok := map[string]string{
		"shop":                              "shop",
		"my-shop":                           "my_shop",
		"a":                                 "a",
		"1shop":                             "site__1shop",
		"postgres":                          "site__postgres",
		"template1":                         "site__template1",
		"pg-admin":                          "site__pg_admin",
		"public":                            "site__public",
		"site-postgres":                     "site_postgres",
		"x" + strings.Repeat("y", 38) + "z": "x" + strings.Repeat("y", 38) + "z",
	}
	seen := map[string]string{}
	for site, want := range ok {
		got, err := DatabaseName(site)
		if err != nil || got != want {
			t.Errorf("%s: got %q %v, want %q", site, got, err, want)
		}
		if other, dup := seen[got]; dup {
			t.Errorf("%s and %s both map to %s", site, other, got)
		}
		seen[got] = site
	}
	for _, bad := range []string{"", "Shop", "a--b", "-a", "a-", `a"b`, "a;drop", "a b", "con", strings.Repeat("a", 41), "ä"} {
		if n, err := DatabaseName(bad); err == nil {
			t.Errorf("%q accepted as %q", bad, n)
		}
	}
}

func TestQuoting(t *testing.T) {
	if q, err := quoteIdent("my_shop"); err != nil || q != `"my_shop"` {
		t.Fatalf("ident %q %v", q, err)
	}
	for _, bad := range []string{`a"b`, "A", "a-b", "", "1a", "a;b", strings.Repeat("a", 64)} {
		if q, err := quoteIdent(bad); err == nil {
			t.Errorf("ident %q quoted as %s", bad, q)
		}
	}
	cases := map[string]string{
		"plain":       "'plain'",
		"it's":        "'it''s'",
		`back\slash`:  `'back\slash'`,
		"''; DROP --": "'''''; DROP --'",
	}
	for in, want := range cases {
		if got, err := quoteLiteral(in); err != nil || got != want {
			t.Errorf("literal %q: %s %v", in, got, err)
		}
	}
	if _, err := quoteLiteral("a\x00b"); err == nil {
		t.Error("NUL accepted")
	}
}

func TestPasswordAndURL(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		p := NewPassword(32)
		if len(p) != 32 || strings.Trim(p, passwordAlphabet) != "" || seen[p] {
			t.Fatalf("bad password %q", p)
		}
		seen[p] = true
	}
	if u := ConnectionURL("my_shop", "Abc123", 5433, "my_shop"); u != "postgres://my_shop:Abc123@localhost:5433/my_shop" {
		t.Fatalf("url %s", u)
	}
}

// TestSCRAMVerifier checks the verifier's format. That PostgreSQL accepts
// it (a role made with it can sign in) is proven by the live test.
func TestSCRAMVerifier(t *testing.T) {
	salt, _ := base64.StdEncoding.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	v, err := scramVerifier("pencil", salt)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(v, "$")
	if len(parts) != 3 || parts[0] != "SCRAM-SHA-256" || parts[1] != "4096:W22ZaJ0SNY7soEsUEjb6gQ==" {
		t.Fatalf("verifier %s", v)
	}
	keys := strings.Split(parts[2], ":")
	if len(keys) != 2 {
		t.Fatalf("keys %s", parts[2])
	}
	for _, k := range keys {
		if b, err := base64.StdEncoding.DecodeString(k); err != nil || len(b) != 32 {
			t.Fatalf("key %s", k)
		}
	}
	if _, err := scramVerifier("bad pass", salt); err == nil {
		t.Fatal("space accepted")
	}
	a, _ := newVerifier("x")
	b, _ := newVerifier("x")
	if a == b {
		t.Fatal("salt not random")
	}
}
