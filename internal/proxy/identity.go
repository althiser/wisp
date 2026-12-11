package proxy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The identity check (SPEC section 16): the tunnel check fetches
// IdentityPath + <token> through Cloudflare and passes only when the
// answer is the HMAC of the token under a key that never leaves this
// process. Only tokens issued in the last IdentityTTL are answered, for
// any host; any other path under IdentityPath falls through to the site,
// so no site path is taken over.

// IdentityPath is the path prefix the proxy answers itself.
const IdentityPath = "/.well-known/nextserver-check/"

// IdentityTTL is how long an issued token is answered.
const IdentityTTL = 5 * time.Minute

// identity holds the key and the tokens issued; the zero value is ready
// (the key is made on first use).
type identity struct {
	once   sync.Once
	key    []byte
	mu     sync.Mutex
	tokens map[string]time.Time // token -> issued at
	now    func() time.Time     // tests
}

func (id *identity) init() {
	id.once.Do(func() {
		id.key = make([]byte, 32)
		if _, err := rand.Read(id.key); err != nil {
			panic("proxy: no random key: " + err.Error())
		}
		id.tokens = map[string]time.Time{}
		if id.now == nil {
			id.now = time.Now
		}
	})
}

func (id *identity) sum(token string) string {
	h := hmac.New(sha256.New, id.key)
	h.Write([]byte(token))
	return hex.EncodeToString(h.Sum(nil))
}

// issue returns a new token (32 random bytes, hex) and the reply.
func (id *identity) issue() (token, want string) {
	id.init()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("proxy: no random token: " + err.Error())
	}
	token = hex.EncodeToString(b)
	now := id.now()
	id.mu.Lock()
	for t, at := range id.tokens {
		if now.Sub(at) > IdentityTTL {
			delete(id.tokens, t)
		}
	}
	id.tokens[token] = now
	id.mu.Unlock()
	return token, id.sum(token)
}

// valid reports whether token was issued in the last IdentityTTL.
func (id *identity) valid(token string) bool {
	id.init()
	id.mu.Lock()
	defer id.mu.Unlock()
	at, ok := id.tokens[token]
	return ok && id.now().Sub(at) <= IdentityTTL
}

// serve answers an identity request and reports whether it did.
func (id *identity) serve(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	token, ok := strings.CutPrefix(r.URL.Path, IdentityPath)
	if !ok || token == "" || !id.valid(token) {
		return false
	}
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		w.Write([]byte(id.sum(token)))
	}
	return true
}

// IssueCheckToken returns a new identity-check token and the exact body
// the proxy answers GET IdentityPath+token with, for any host, during the
// next IdentityTTL.
func (p *Proxy) IssueCheckToken() (token, want string) { return p.ident.issue() }
