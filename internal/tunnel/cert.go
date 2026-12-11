package tunnel

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"time"
)

// originCert is what a sign-in certificate (cert.pem from "cloudflared
// tunnel login") holds: the PEM block "ARGO TUNNEL TOKEN" is JSON with the
// zone picked at sign-in, its account and an API token (spike S4, B5).
// The token is a secret; so is the whole file.
type originCert struct {
	ZoneID    string `json:"zoneID"`
	AccountID string `json:"accountID"`
	APIToken  string `json:"apiToken"`
}

// parseCert reads a sign-in certificate.
func parseCert(b []byte) (originCert, error) {
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			return originCert{}, errors.New("the sign-in certificate has no tunnel token")
		}
		if blk.Type != "ARGO TUNNEL TOKEN" {
			continue
		}
		var c originCert
		if err := json.Unmarshal(blk.Bytes, &c); err != nil {
			return originCert{}, errors.New("the sign-in certificate's tunnel token is unreadable")
		}
		if c.ZoneID == "" || c.AccountID == "" || c.APIToken == "" {
			return originCert{}, errors.New("the sign-in certificate's tunnel token is incomplete")
		}
		return c, nil
	}
}

// certDates returns the validity of the X.509 certificate in a sign-in
// certificate file, when it has one (files from older cloudflared logins
// do; current ones hold only the token, which is valid until revoked).
func certDates(b []byte) (issued, expires time.Time, ok bool) {
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			return time.Time{}, time.Time{}, false
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			continue
		}
		return c.NotBefore.UTC(), c.NotAfter.UTC(), true
	}
}
