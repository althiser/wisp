package https

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/caddyserver/certmagic"
	"github.com/mholt/acmez/v3/acme"
	"go.uber.org/zap"
)

// acmeSettings is the https.acme setting. The EAB HMAC key is sealed.
type acmeSettings struct {
	Email        string `json:"email,omitempty"`
	DirectoryURL string `json:"directoryUrl,omitempty"`
	Staging      bool   `json:"staging,omitempty"`
	TrustedRoot  string `json:"trustedRoot,omitempty"` // PEM
	EABKeyID     string `json:"eabKeyId,omitempty"`
	EABHMAC      []byte `json:"eabHmac,omitempty"` // sealed
}

var eabAAD = []byte("nextserver acme eab hmac")

func (s acmeSettings) ca() string {
	switch {
	case s.DirectoryURL != "":
		return s.DirectoryURL
	case s.Staging:
		return certmagic.LetsEncryptStagingCA
	}
	return certmagic.LetsEncryptProductionCA
}

func (s acmeSettings) status() ACMEStatus {
	st := ACMEStatus{Email: s.Email, DirectoryURL: s.DirectoryURL, Staging: s.Staging, EABKeyID: s.EABKeyID, EABSet: len(s.EABHMAC) > 0}
	if c := parseRoot(s.TrustedRoot); c != nil {
		st.TrustedRoot = c.Subject.String()
	}
	switch {
	case s.DirectoryURL != "":
		st.CA = s.DirectoryURL
		if u, err := url.Parse(s.DirectoryURL); err == nil && u.Host != "" {
			st.CA = u.Hostname()
		}
	case s.Staging:
		st.CA = "Let's Encrypt staging"
	default:
		st.CA = "Let's Encrypt"
	}
	return st
}

func parseRoot(p string) *x509.Certificate {
	b, _ := pem.Decode([]byte(p))
	if b == nil || b.Type != "CERTIFICATE" {
		return nil
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil
	}
	return c
}

func (m *Manager) loadACME(ctx context.Context) (acmeSettings, error) {
	var s acmeSettings
	v, err := m.o.Store.GetSetting(ctx, SettingACME)
	if err != nil || v == "" {
		return s, nil
	}
	if err := json.Unmarshal([]byte(v), &s); err != nil {
		m.log.Warn("ACME settings can't be read; using the defaults", "err", err)
		return acmeSettings{}, nil
	}
	return s, nil
}

// updateACME validates and saves a change of the automatic certificates'
// settings. Reconcile applies it.
func (m *Manager) updateACME(ctx context.Context, p ACMEPatch) error {
	s, err := m.loadACME(ctx)
	if err != nil {
		return err
	}
	if p.Email != nil {
		e := strings.TrimSpace(*p.Email)
		if e != "" && (!strings.Contains(e, "@") || strings.ContainsAny(e, " <>")) {
			return invalid("acme.email", "Enter an email address, or leave it empty.")
		}
		s.Email = e
	}
	if p.DirectoryURL != nil {
		d := strings.TrimSpace(*p.DirectoryURL)
		if d != "" {
			u, err := url.Parse(d)
			if err != nil || u.Scheme != "https" || u.Host == "" {
				return invalid("acme.directoryUrl", "Enter the CA's ACME directory address, starting with https://.")
			}
		}
		s.DirectoryURL = d
	}
	if p.Staging != nil {
		s.Staging = *p.Staging
	}
	if p.TrustedRoot != nil {
		r := strings.TrimSpace(*p.TrustedRoot)
		if r != "" && parseRoot(r) == nil {
			return invalid("acme.trustedRoot", "Paste the root certificate in PEM form (-----BEGIN CERTIFICATE-----).")
		}
		s.TrustedRoot = r
	}
	if p.EABKeyID != nil {
		s.EABKeyID = strings.TrimSpace(*p.EABKeyID)
	}
	if p.EABHMAC != nil {
		h := strings.TrimSpace(*p.EABHMAC)
		if h == "" {
			s.EABHMAC = nil
		} else {
			if _, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(h, "=")); err != nil {
				return invalid("acme.eabHmac", "The HMAC key is base64url text, as the CA shows it.")
			}
			sealed, err := m.o.Secrets.Seal([]byte(h), eabAAD)
			if err != nil {
				return err
			}
			s.EABHMAC = sealed
		}
	}
	if (s.EABKeyID == "") != (len(s.EABHMAC) == 0) {
		field := "acme.eabHmac"
		if s.EABKeyID == "" {
			field = "acme.eabKeyId"
		}
		return invalid(field, "External account binding needs both the key ID and the HMAC key.")
	}
	b, _ := json.Marshal(s)
	return m.o.Store.SetSetting(ctx, SettingACME, string(b))
}

// checkACMEName refuses names a public CA can never issue for.
func checkACMEName(host string) error {
	if net.ParseIP(host) != nil {
		return invalid("source", "Automatic certificates need a domain name, not an IP address.")
	}
	if !strings.Contains(host, ".") {
		return invalid("source", "Automatic certificates need a full domain name such as www.example.com.")
	}
	return nil
}

// acmeRunner is certmagic set up for the current settings.
type acmeRunner struct {
	key    string
	cache  *certmagic.Cache
	cfg    *certmagic.Config
	issuer *certmagic.ACMEIssuer
	names  map[string]bool
	ctx    context.Context
	cancel context.CancelFunc
}

func (a *acmeRunner) close() {
	a.cancel()
	a.cache.Stop()
}

// leaf is the certificate certmagic holds for host, or nil.
func (a *acmeRunner) leaf(host string) *x509.Certificate {
	var best *x509.Certificate
	for _, c := range a.cache.AllMatchingCertificates(host) {
		if c.Leaf != nil && (best == nil || c.Leaf.NotAfter.After(best.NotAfter)) {
			best = c.Leaf
		}
	}
	return best
}

func (m *Manager) acmeFailure(host string) string {
	m.acmeMu.Lock()
	defer m.acmeMu.Unlock()
	return m.acmeErr[host]
}

func (m *Manager) setACMEFailure(host, msg string) {
	m.acmeMu.Lock()
	if msg == "" {
		delete(m.acmeErr, host)
	} else {
		m.acmeErr[host] = msg
	}
	m.acmeMu.Unlock()
	m.changed()
}

// onACMEEvent records certmagic's results for status lines and the log.
func (m *Manager) onACMEEvent(_ context.Context, event string, data map[string]any) error {
	host, _ := data["identifier"].(string)
	switch event {
	case "cert_obtained":
		m.log.Info("automatic certificate obtained", "host", host, "renewal", data["renewal"])
		m.setACMEFailure(host, "")
	case "cert_failed":
		msg := "the certificate authority could not be reached or refused."
		if err, ok := data["error"].(error); ok {
			msg = acmeMessage(err)
			m.log.Warn("automatic certificate failed", "host", host, "renewal", data["renewal"], "err", err)
		}
		m.setACMEFailure(host, msg)
	case "cached_managed_cert":
		m.changed()
	}
	return nil
}

// acmeMessage turns a CA or network error into a short sentence.
func acmeMessage(err error) string {
	var p acme.Problem
	if errors.As(err, &p) && p.Detail != "" {
		return strings.TrimSuffix(p.Detail, ".") + "."
	}
	s := err.Error()
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return strings.TrimSuffix(s, ".") + "."
}

// syncACMELocked manages exactly names with certmagic, rebuilding it when
// the settings or ports changed.
func (m *Manager) syncACMELocked(ctx context.Context, names []string) {
	cur := m.acme.Load()
	if len(names) == 0 {
		if cur != nil {
			m.acme.Store(nil)
			cur.close()
		}
		return
	}
	s, _ := m.loadACME(ctx)
	hmac := ""
	if len(s.EABHMAC) > 0 {
		if b, err := m.o.Secrets.Open(s.EABHMAC, eabAAD); err == nil {
			hmac = string(b)
		} else {
			m.log.Warn("ACME: the HMAC key can't be read", "err", err)
		}
	}
	keyb, _ := json.Marshal([]any{s.ca(), s.Email, s.TrustedRoot, s.EABKeyID, hmac, m.port, m.o.SitesPort(), m.address, m.certsDir()})
	sum := sha256.Sum256(keyb)
	key := hex.EncodeToString(sum[:])
	if cur != nil && cur.key != key {
		m.acme.Store(nil)
		cur.close()
		cur = nil
	}
	if cur == nil {
		r, err := m.newACME(s, hmac, key)
		if err != nil {
			m.log.Warn("automatic certificates can't start", "err", err)
			for _, n := range names {
				m.acmeMu.Lock()
				m.acmeErr[n] = err.Error()
				m.acmeMu.Unlock()
			}
			return
		}
		cur = r
		m.acme.Store(r)
	}
	var add []string
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
		if !cur.names[n] {
			add = append(add, n)
		}
	}
	var remove []certmagic.SubjectIssuer
	for n := range cur.names {
		if !want[n] {
			remove = append(remove, certmagic.SubjectIssuer{Subject: n})
			delete(cur.names, n)
			m.setACMEFailure(n, "")
		}
	}
	if len(remove) > 0 {
		cur.cache.RemoveManaged(remove)
	}
	if len(add) > 0 {
		for _, n := range add {
			cur.names[n] = true
		}
		if err := cur.cfg.ManageAsync(cur.ctx, add); err != nil {
			m.log.Warn("automatic certificates", "names", add, "err", err)
			for _, n := range add {
				m.setACMEFailure(n, acmeMessage(err))
			}
		}
	}
}

func (m *Manager) newACME(s acmeSettings, hmac, key string) (*acmeRunner, error) {
	nop := zap.NewNop()
	r := &acmeRunner{key: key, names: map[string]bool{}}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.cache = certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return r.cfg, nil },
		Logger:           nop,
	})
	r.cfg = certmagic.New(r.cache, certmagic.Config{
		Storage: &certmagic.FileStorage{Path: m.certsDir()},
		Logger:  nop,
		OnEvent: m.onACMEEvent,
	})
	tmpl := certmagic.ACMEIssuer{
		CA:     s.ca(),
		Email:  s.Email,
		Agreed: true,
		// Our own listeners hold these ports: certmagic finds them taken
		// and leaves the challenges to the proxy's pre-handler (HTTP-01)
		// and GetCertificate (TLS-ALPN-01).
		AltHTTPPort:    m.o.SitesPort(),
		AltTLSALPNPort: m.port,
		ListenHost:     m.address,
		Logger:         nop,
	}
	if s.EABKeyID != "" && hmac != "" {
		tmpl.ExternalAccount = &acme.EAB{KeyID: s.EABKeyID, MACKey: strings.TrimRight(hmac, "=")}
	}
	if root := parseRoot(s.TrustedRoot); root != nil {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		pool.AddCert(root)
		tmpl.TrustedRoots = pool
	}
	r.issuer = certmagic.NewACMEIssuer(r.cfg, tmpl)
	r.cfg.Issuers = []certmagic.Issuer{r.issuer}
	if r.issuer == nil {
		r.close()
		return nil, fmt.Errorf("no ACME issuer")
	}
	return r, nil
}
