package https

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"software.sslmate.com/src/go-pkcs12"

	"nextserver/internal/certstore"
	"nextserver/internal/store"
)

// fileAAD binds sealed certificate files to their use.
var fileAAD = []byte("nextserver https certificate file")

// parseUpload reads an uploaded PFX (with its password) or PEM certificate
// and key, checks that it covers host and is valid now, and returns one
// PEM bundle: the certificates (leaf first) then the PKCS #8 key.
func parseUpload(host string, in DomainInput, now time.Time) ([]byte, error) {
	var chain []*x509.Certificate
	var key crypto.PrivateKey
	switch {
	case len(in.PFX) > 0:
		k, leaf, cas, err := pkcs12.DecodeChain(in.PFX, in.Password)
		if err != nil {
			if errors.Is(err, pkcs12.ErrIncorrectPassword) {
				return nil, invalid("password", "The password is wrong.")
			}
			return nil, invalid("pfx", "This isn't a PFX file NextServer can read.")
		}
		key, chain = k, append([]*x509.Certificate{leaf}, cas...)
	case strings.TrimSpace(in.CertificatePEM) != "":
		if strings.TrimSpace(in.KeyPEM) == "" {
			return nil, invalid("keyPem", "Paste the private key too.")
		}
		pair, err := tls.X509KeyPair([]byte(in.CertificatePEM), []byte(in.KeyPEM))
		if err != nil {
			msg := "The certificate and key don't match, or one of them isn't PEM."
			if strings.Contains(err.Error(), "ENCRYPTED") || strings.Contains(in.KeyPEM, "ENCRYPTED") {
				msg = "The key is encrypted. Paste an unencrypted key, or upload a PFX file with its password."
			}
			return nil, invalid("keyPem", msg)
		}
		key = pair.PrivateKey
		for _, der := range pair.Certificate {
			c, err := x509.ParseCertificate(der)
			if err != nil {
				return nil, invalid("certificatePem", "One of the certificates can't be read.")
			}
			chain = append(chain, c)
		}
	default:
		return nil, invalid("pfx", "Choose a PFX file, or paste a PEM certificate and key.")
	}
	switch key.(type) {
	case *rsa.PrivateKey, *ecdsa.PrivateKey, ed25519.PrivateKey:
	default:
		return nil, invalid("pfx", "The key type isn't supported. Use an RSA or ECDSA certificate.")
	}
	leaf := chain[0]
	if host != "" && !certstore.Covers(leaf, host) {
		return nil, invalid("pfx", fmt.Sprintf("This certificate is for %s, not %s.", joinAnd(certstore.Names(leaf)), host))
	}
	if host == "" && len(certstore.Names(leaf)) == 0 {
		return nil, invalid("pfx", "This certificate has no domain names.")
	}
	if !now.Before(leaf.NotAfter) {
		return nil, invalid("pfx", "This certificate expired on "+day(leaf.NotAfter)+".")
	}
	if now.Before(leaf.NotBefore) {
		return nil, invalid("pfx", "This certificate isn't valid until "+day(leaf.NotBefore)+".")
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, invalid("pfx", "The key can't be read.")
	}
	var b bytes.Buffer
	for _, c := range chain {
		if c != leaf && isSelfSigned(c) {
			continue // roots are not sent
		}
		pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
	}
	pem.Encode(&b, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
	clear(der)
	return b.Bytes(), nil
}

func isSelfSigned(c *x509.Certificate) bool {
	return bytes.Equal(c.RawIssuer, c.RawSubject) && c.CheckSignatureFrom(c) == nil
}

// openBundle turns a PEM bundle into a tls.Certificate.
func openBundle(b []byte) (*tls.Certificate, error) {
	cert, err := tls.X509KeyPair(b, b)
	if err != nil {
		return nil, err
	}
	return &cert, nil
}

func (m *Manager) seal(bundle []byte) ([]byte, error) {
	defer clear(bundle)
	return m.o.Secrets.Seal(bundle, fileAAD)
}

func (m *Manager) openFile(r store.HTTPSDomain) (*tls.Certificate, error) {
	return m.openSealed(r.File)
}

func (m *Manager) openSealed(sealed []byte) (*tls.Certificate, error) {
	b, err := m.o.Secrets.Open(sealed, fileAAD)
	if err != nil {
		return nil, err
	}
	defer clear(b)
	return openBundle(b)
}

// FileCert is an uploaded certificate with its key, for the secrets export
// (SPEC section 8). Bundle is a PEM bundle holding a private key: never log
// it.
type FileCert struct {
	Site     string
	Hostname string
	Bundle   []byte
}

// ExportFiles returns every uploaded certificate with its key.
func (m *Manager) ExportFiles(ctx context.Context) ([]FileCert, error) {
	rows, err := m.o.Store.ListHTTPSDomains(ctx)
	if err != nil {
		return nil, err
	}
	sites, err := m.o.Store.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	names := map[int64]string{}
	for _, s := range sites {
		names[s.ID] = s.Name
	}
	var out []FileCert
	for _, r := range rows {
		if r.Source != SourceFile || names[r.SiteID] == "" {
			continue
		}
		b, err := m.o.Secrets.Open(r.File, fileAAD)
		if err != nil {
			m.log.Warn("export: open an uploaded certificate", "host", r.Hostname, "err", err)
			continue
		}
		out = append(out, FileCert{Site: names[r.SiteID], Hostname: r.Hostname, Bundle: b})
	}
	return out, nil
}

// FileState says what importing an uploaded certificate would do: "add",
// "overwrite", "unchanged", or "skip" with a reason.
func (m *Manager) FileState(ctx context.Context, fc FileCert) (action, reason string) {
	host := normHost(fc.Hostname)
	s, err := m.siteDomain(ctx, fc.Site, host)
	if err != nil {
		var he *Error
		if errors.As(err, &he) {
			if _, serr := m.o.Store.GetSiteByName(ctx, fc.Site); serr != nil {
				return "skip", "There is no site " + fc.Site + " on this PC."
			}
			return "skip", fc.Site + " has no domain " + host + " on this PC."
		}
		return "skip", "It could not be read."
	}
	if _, err := openBundle(fc.Bundle); err != nil {
		return "skip", "The certificate in the file can't be read."
	}
	row, err := m.o.Store.GetHTTPSDomain(ctx, host)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.SiteID != s.ID) {
		return "add", ""
	}
	if err != nil {
		return "skip", "It could not be read."
	}
	if row.Source == SourceFile {
		if cur, err := m.o.Secrets.Open(row.File, fileAAD); err == nil {
			same := bytes.Equal(cur, fc.Bundle)
			clear(cur)
			if same {
				return "unchanged", ""
			}
		}
	}
	return "overwrite", ""
}

// ImportFile sets an imported certificate as the domain's source.
func (m *Manager) ImportFile(ctx context.Context, fc FileCert) error {
	host := normHost(fc.Hostname)
	s, err := m.siteDomain(ctx, fc.Site, host)
	if err != nil {
		return err
	}
	if _, err := openBundle(fc.Bundle); err != nil {
		return invalid("file", "The certificate in the file can't be read.")
	}
	sealed, err := m.o.Secrets.Seal(fc.Bundle, fileAAD)
	if err != nil {
		return err
	}
	if err := m.o.Store.PutHTTPSDomain(ctx, store.HTTPSDomain{Hostname: host, SiteID: s.ID, Source: SourceFile, File: sealed}); err != nil {
		return err
	}
	return m.Reconcile(ctx)
}
