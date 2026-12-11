package https

import (
	"context"

	"nextserver/internal/certstore"
	"nextserver/internal/proxy"
)

// What Import from IIS (SPEC section 18) uses of HTTPS on this server: the
// settings, a certificate looked up by thumbprint, and the holder of a
// port in section 17's words.

// Settings returns whether HTTPS is on and listening, and its port and
// address ("" all addresses).
func (m *Manager) Settings() (enabled, listening bool, port int, address string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled, m.listening, m.port, m.address
}

// StoreCertificate looks thumbprint up in the certificate store (Local
// Computer, Personal). usable says it is valid now with a private key;
// problem says why not. found is false when the store has no such
// certificate.
func (m *Manager) StoreCertificate(thumbprint string) (info CertInfo, usable bool, problem string, found bool, err error) {
	all, err := m.o.CertStore.List()
	if err != nil {
		return CertInfo{}, false, "", false, err
	}
	t := certstore.NormalizeThumbprint(thumbprint)
	now := m.o.Now()
	for _, c := range all {
		if c.Thumbprint != t {
			continue
		}
		info = CertInfo{Thumbprint: c.Thumbprint, Subject: c.Subject, Issuer: c.Issuer, NotBefore: c.NotBefore, NotAfter: c.NotAfter,
			Names: c.Names, FriendlyName: c.FriendlyName}
		switch {
		case !c.HasKey:
			return info, false, "Windows has no private key for this certificate.", true, nil
		case !c.Valid(now):
			return info, false, "This certificate isn't valid now (valid " + day(c.NotBefore) + " to " + day(c.NotAfter) + ").", true, nil
		}
		return info, true, "", true, nil
	}
	return CertInfo{}, false, "", false, nil
}

// StoreCertificateCovers reports whether the store certificate with
// thumbprint covers host.
func (m *Manager) StoreCertificateCovers(thumbprint, host string) bool {
	all, err := m.o.CertStore.List()
	if err != nil {
		return false
	}
	t := certstore.NormalizeThumbprint(thumbprint)
	for _, c := range all {
		if c.Thumbprint == t {
			return c.Covers(normHost(host))
		}
	}
	return false
}

// Holder says what holds port at address, as turning HTTPS on would say
// it ("Port 80 is used by IIS site Default Web Site. …"), or "" when the
// port can be bound now.
func (m *Manager) Holder(ctx context.Context, address string, port int) string {
	err := proxy.CheckPort(address, port)
	if err == nil {
		return ""
	}
	return m.describe(ctx, address, port, err).Message
}
