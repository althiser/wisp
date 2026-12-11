package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

// HTTPSBackend is HTTPS on this server (docs/api.md section 11a). No method
// returns a private key, a PFX password or the EAB HMAC key.
type HTTPSBackend interface {
	HTTPS(ctx context.Context) (HTTPS, error)
	// UpdateHTTPS applies a settings change. Turning HTTPS on, or a new
	// port or address, binds first: a taken port is port_in_use with the
	// holder in the message, and nothing changes.
	UpdateHTTPS(ctx context.Context, p HTTPSPatch) (HTTPS, error)
	// StoreCertificates lists the Windows store certificates that can
	// serve hostname (valid, with a private key, covering the name), or
	// all valid certificates with a private key when hostname is "".
	StoreCertificates(ctx context.Context, hostname string) ([]HTTPSCertificate, error)
	// AddServerCertificate adds a server-level certificate (store or file)
	// that automatically covers every matching site domain.
	AddServerCertificate(ctx context.Context, in DomainHTTPSInput) (HTTPS, error)
	// RemoveServerCertificate removes a server-level certificate by ID.
	RemoveServerCertificate(ctx context.Context, id string) (HTTPS, error)
	SiteHTTPS(ctx context.Context, site string) (SiteHTTPS, error)
	UpdateSiteHTTPS(ctx context.Context, site string, redirect bool) (SiteHTTPS, error)
	// SetDomainHTTPS sets a site domain's certificate source; not_found when
	// the hostname is not one of the site's domains.
	SetDomainHTTPS(ctx context.Context, site, hostname string, in DomainHTTPSInput) (DomainHTTPS, error)
}

// EventHTTPS carries the HTTPS object on any change.
const EventHTTPS = "https"

// HTTPS is the HTTPS object (section 11a).
type HTTPS struct {
	Enabled   bool               `json:"enabled"`
	Port      int                `json:"port"`
	Address   *string            `json:"address"`
	Addresses []string           `json:"addresses"`
	Listening bool               `json:"listening"`
	Problem   *HTTPSProblem      `json:"problem"`
	Firewall  HTTPSFirewall      `json:"firewall"`
	ACME         HTTPSACME                `json:"acme"`
	Certificates []ServerHTTPSCertificate `json:"certificates"`
	Domains      []DomainHTTPS            `json:"domains"`
	Sites        []HTTPSSiteSetting       `json:"sites"`
	Alerts       []HTTPSAlert             `json:"alerts"`
}

// ServerHTTPSCertificate is a server-level certificate (e.g. a wildcard)
// that automatically covers matching site domains.
type ServerHTTPSCertificate struct {
	ID             string            `json:"id"`
	Source         string            `json:"source"` // store | file
	FollowRenewals bool              `json:"followRenewals"`
	Certificate    *HTTPSCertificate `json:"certificate"`
	State          string            `json:"state"` // ok | expiring | expired | missing
	Problem        *string           `json:"problem"`
	Domains        []string          `json:"domains"`
}

// HTTPSProblem is why an enabled listener does not listen.
type HTTPSProblem struct {
	Code        string   `json:"code"`
	Message     string   `json:"message"`
	HeldBy      *string  `json:"heldBy"`
	IISSites    []string `json:"iisSites"`
	SSLBindings []string `json:"sslBindings"`
}

// HTTPSFirewall is the Windows Firewall rules' state.
type HTTPSFirewall struct {
	State   string  `json:"state"` // off | added | failed
	Message *string `json:"message"`
}

// HTTPSACME is the automatic certificates' settings (never the HMAC key).
type HTTPSACME struct {
	CA           string  `json:"ca"`
	Email        *string `json:"email"`
	DirectoryURL *string `json:"directoryUrl"`
	Staging      bool    `json:"staging"`
	TrustedRoot  *string `json:"trustedRoot"`
	EABKeyID     *string `json:"eabKeyId"`
	EABSet       bool    `json:"eabSet"`
}

// HTTPSCertificate describes a certificate.
type HTTPSCertificate struct {
	Thumbprint   string   `json:"thumbprint"`
	Subject      string   `json:"subject"`
	Issuer       string   `json:"issuer"`
	NotBefore    Time     `json:"notBefore"`
	NotAfter     Time     `json:"notAfter"`
	Names        []string `json:"names"`
	FriendlyName *string  `json:"friendlyName"`
}

// DomainHTTPS is one site domain's HTTPS.
type DomainHTTPS struct {
	Site           string            `json:"site"`
	Hostname       string            `json:"hostname"`
	Source         string            `json:"source"` // none | store | file | acme
	CertID         *string           `json:"certId,omitempty"`
	FollowRenewals bool              `json:"followRenewals"`
	Certificate    *HTTPSCertificate `json:"certificate"`
	RenewsAt       Time              `json:"renewsAt"`
	State          string            `json:"state"` // none | ok | pending | expiring | expired | missing | failed
	Line           string            `json:"line"`
	Problem        *string           `json:"problem"`
}

// HTTPSSiteSetting is a site's redirect switch.
type HTTPSSiteSetting struct {
	Name     string `json:"name"`
	Redirect bool   `json:"redirect"`
}

// HTTPSAlert is an expiring, expired or missing certificate.
type HTTPSAlert struct {
	Site      string `json:"site"`
	Hostname  string `json:"hostname"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	ExpiresAt Time   `json:"expiresAt"`
}

// SiteHTTPS is GET /api/sites/{name}/https.
type SiteHTTPS struct {
	Site      string        `json:"site"`
	Redirect  bool          `json:"redirect"`
	Enabled   bool          `json:"enabled"`
	Listening bool          `json:"listening"`
	Port      int           `json:"port"`
	Domains   []DomainHTTPS `json:"domains"`
	Alerts    []HTTPSAlert  `json:"alerts"`
}

// HTTPSPatch is a validated PATCH /api/https body; nil is unchanged.
type HTTPSPatch struct {
	Enabled *bool
	Port    *int
	// Address: "" all addresses.
	Address *string
	ACME    *HTTPSACMEPatch
}

// HTTPSACMEPatch changes the automatic certificates' settings.
type HTTPSACMEPatch struct {
	Email        *string
	DirectoryURL *string
	Staging      *bool
	TrustedRoot  *string
	EABKeyID     *string
	EABHMAC      *string
}

// DomainHTTPSInput is a validated PUT /api/sites/{name}/https/{hostname}.
type DomainHTTPSInput struct {
	Source         string
	Thumbprint     string
	FollowRenewals bool
	PFX            []byte
	Password       string
	CertificatePEM string
	KeyPEM         string
}

func (s *Server) httpsRoutes() {
	s.handle("GET /api/https", requireSession, s.getHTTPS)
	s.handle("PATCH /api/https", requireSession, s.patchHTTPS)
	s.handle("GET /api/https/store-certificates", requireSession, s.storeCertificates)
	s.handle("POST /api/https/certificates", requireSession, s.addServerCertificate)
	s.handle("DELETE /api/https/certificates/{id}", requireSession, s.removeServerCertificate)
	s.handle("GET /api/sites/{name}/https", requireSession, s.site(s.getSiteHTTPS))
	s.handle("PATCH /api/sites/{name}/https", requireSession, s.site(s.patchSiteHTTPS))
	s.handle("PUT /api/sites/{name}/https/{hostname}", requireSession, s.site(s.putDomainHTTPS))
}

func (s *Server) getHTTPS(w http.ResponseWriter, r *http.Request) error {
	v, err := s.backend.HTTPS(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

type httpsBody struct {
	Enabled *bool `json:"enabled"`
	Port    *int  `json:"port"`
	// Address is raw so "address": null (all addresses) differs from
	// absent (unchanged).
	Address json.RawMessage `json:"address"`
	ACME    *httpsACMEBody  `json:"acme"`
}

type httpsACMEBody struct {
	Email        *string `json:"email"`
	DirectoryURL *string `json:"directoryUrl"`
	Staging      *bool   `json:"staging"`
	TrustedRoot  *string `json:"trustedRoot"`
	EABKeyID     *string `json:"eabKeyId"`
	EABHMAC      *string `json:"eabHmac"`
}

func (s *Server) patchHTTPS(w http.ResponseWriter, r *http.Request) error {
	var b httpsBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Port != nil && (*b.Port < 1 || *b.Port > 65535) {
		return ErrInvalidInput("port", "Use a port from 1 to 65535.")
	}
	p := HTTPSPatch{Enabled: b.Enabled, Port: b.Port}
	if len(b.Address) > 0 {
		addr := ""
		if string(b.Address) != "null" {
			if err := json.Unmarshal(b.Address, &addr); err != nil {
				return ErrInvalidInput("address", "Enter an IP address of this server, or null for all addresses.")
			}
		}
		p.Address = &addr
	}
	if a := b.ACME; a != nil {
		p.ACME = &HTTPSACMEPatch{Email: a.Email, DirectoryURL: a.DirectoryURL, Staging: a.Staging, TrustedRoot: a.TrustedRoot,
			EABKeyID: a.EABKeyID, EABHMAC: a.EABHMAC}
	}
	v, err := s.backend.UpdateHTTPS(r.Context(), p)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (s *Server) storeCertificates(w http.ResponseWriter, r *http.Request) error {
	host := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hostname")))
	v, err := s.backend.StoreCertificates(r.Context(), host)
	if err != nil {
		return err
	}
	if v == nil {
		v = []HTTPSCertificate{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"hostname": host, "certificates": v})
	return nil
}

func (s *Server) addServerCertificate(w http.ResponseWriter, r *http.Request) error {
	var b domainHTTPSBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	in, err := decodeDomainHTTPSBody(b, false)
	if err != nil {
		return err
	}
	v, err := s.backend.AddServerCertificate(r.Context(), in)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (s *Server) removeServerCertificate(w http.ResponseWriter, r *http.Request) error {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		return ErrInvalidInput("id", "Name the certificate.")
	}
	v, err := s.backend.RemoveServerCertificate(r.Context(), id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (s *Server) getSiteHTTPS(w http.ResponseWriter, r *http.Request, name string) error {
	v, err := s.backend.SiteHTTPS(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (s *Server) patchSiteHTTPS(w http.ResponseWriter, r *http.Request, name string) error {
	var b struct {
		Redirect *bool `json:"redirect"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Redirect == nil {
		return ErrInvalidInput("redirect", "Say whether to redirect HTTP to HTTPS.")
	}
	v, err := s.backend.UpdateSiteHTTPS(r.Context(), name, *b.Redirect)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

type domainHTTPSBody struct {
	Source         string `json:"source"`
	Thumbprint     string `json:"thumbprint"`
	FollowRenewals *bool  `json:"followRenewals"`
	PFX            string `json:"pfx"`
	Password       string `json:"password"`
	CertificatePEM string `json:"certificatePem"`
	KeyPEM         string `json:"keyPem"`
}

func decodeDomainHTTPSBody(b domainHTTPSBody, allowNoneAndACME bool) (DomainHTTPSInput, error) {
	in := DomainHTTPSInput{Source: b.Source, Thumbprint: b.Thumbprint, FollowRenewals: true, Password: b.Password,
		CertificatePEM: b.CertificatePEM, KeyPEM: b.KeyPEM}
	if b.FollowRenewals != nil {
		in.FollowRenewals = *b.FollowRenewals
	}
	switch b.Source {
	case "none", "acme":
		if !allowNoneAndACME {
			return DomainHTTPSInput{}, ErrInvalidInput("source", "Choose store or file.")
		}
	case "store":
		if strings.TrimSpace(b.Thumbprint) == "" {
			return DomainHTTPSInput{}, ErrInvalidInput("thumbprint", "Choose a certificate.")
		}
	case "file":
		if b.PFX != "" {
			data := b.PFX
			if i := strings.Index(data, ";base64,"); strings.HasPrefix(data, "data:") && i >= 0 {
				data = data[i+len(";base64,"):]
			}
			pfx, err := base64.StdEncoding.DecodeString(strings.TrimSpace(data))
			if err != nil {
				return DomainHTTPSInput{}, ErrInvalidInput("pfx", "The file must be sent in base64.")
			}
			in.PFX = pfx
		} else if strings.TrimSpace(b.CertificatePEM) == "" {
			return DomainHTTPSInput{}, ErrInvalidInput("pfx", "Choose a PFX file, or paste a PEM certificate and key.")
		}
	default:
		if allowNoneAndACME {
			return DomainHTTPSInput{}, ErrInvalidInput("source", "Choose none, store, file or acme.")
		}
		return DomainHTTPSInput{}, ErrInvalidInput("source", "Choose store or file.")
	}
	return in, nil
}

func (s *Server) putDomainHTTPS(w http.ResponseWriter, r *http.Request, name string) error {
	host := strings.ToLower(strings.TrimSpace(r.PathValue("hostname")))
	var b domainHTTPSBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	in, err := decodeDomainHTTPSBody(b, true)
	if err != nil {
		return err
	}
	v, err := s.backend.SetDomainHTTPS(r.Context(), name, host, in)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}
