package proxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestIdentityCheck(t *testing.T) {
	p, addr := startProxy(t)
	_, u := upstream(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "site:"+r.URL.Path) })
	p.SetSite("shop", []string{"www.example.com"})
	p.SetTarget("shop", NewUpstreamTarget(u))
	var mu sync.Mutex
	now := time.Now()
	p.ident.init()
	p.ident.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	c := &http.Client{}

	token, want := p.IssueCheckToken()
	if len(token) != 64 || len(want) != 64 {
		t.Fatalf("token %q want %q", token, want)
	}
	mac := hmac.New(sha256.New, p.ident.key)
	mac.Write([]byte(token))
	if want != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatal("the reply is not the token's HMAC")
	}
	// A valid token is answered for any host, a site's or not.
	for _, host := range []string{"www.example.com", "unknown.example.net"} {
		code, body, h := get(t, c, addr, host, IdentityPath+token)
		if code != 200 || body != want || h.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %q", host, code, body)
		}
	}
	// Tokens differ and keys never show.
	token2, want2 := p.IssueCheckToken()
	if token2 == token || want2 == want {
		t.Fatal("tokens repeat")
	}
	// Unknown tokens, the bare prefix and other methods reach the site.
	for _, path := range []string{IdentityPath + "nope", IdentityPath, IdentityPath + token + "x"} {
		code, body, _ := get(t, c, addr, "www.example.com", path)
		if code != 200 || body != "site:"+path {
			t.Fatalf("%s: %d %q", path, code, body)
		}
	}
	req, _ := http.NewRequest("POST", "http://"+addr+IdentityPath+token, nil)
	req.Host = "www.example.com"
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "site:"+IdentityPath+token {
		t.Fatalf("POST answered by the proxy: %q", b)
	}
	// Expired after five minutes: the site answers again.
	mu.Lock()
	now = now.Add(IdentityTTL + time.Second)
	mu.Unlock()
	code, body, _ := get(t, c, addr, "www.example.com", IdentityPath+token)
	if code != 200 || body != "site:"+IdentityPath+token {
		t.Fatalf("expired token: %d %q", code, body)
	}
	// Without a site, an unknown token gets the usual 404.
	code, _, _ = get(t, c, addr, "unknown.example.net", IdentityPath+"nope")
	if code != http.StatusNotFound {
		t.Fatalf("unknown host: %d", code)
	}
	// Issuing prunes expired tokens.
	p.IssueCheckToken()
	p.ident.mu.Lock()
	_, kept := p.ident.tokens[token]
	p.ident.mu.Unlock()
	if kept {
		t.Fatal("an expired token was kept")
	}
}
