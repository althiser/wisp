// Package https is HTTPS on this server (SPEC section 17): the HTTPS
// listener's settings, the certificate of each site domain (Windows
// certificate store, an uploaded file, or automatic through ACME), the
// redirect from HTTP to HTTPS, Windows Firewall rules, and expiry alerts.
//
// The listener itself is proxy.TLSServer serving the proxy's routing; this
// package chooses the certificate for each handshake ([Manager]'s
// GetCertificate) and answers ACME HTTP-01 challenges and redirects through
// the proxy's pre-handler.
//
// Settings live in the store's settings table (https.enabled, https.port,
// https.address, https.acme); each domain's source in https_domains and
// each site's redirect switch in https_sites.
package https

import (
	"time"
)

// Certificate sources.
const (
	SourceNone  = "none"
	SourceStore = "store" // Windows certificate store, LocalMachine\My
	SourceFile  = "file"  // uploaded PFX or PEM
	SourceACME  = "acme"  // automatic
)

// Domain states.
const (
	StateNone     = "none"     // no HTTPS for this name
	StateOK       = "ok"       // a valid certificate is in use
	StatePending  = "pending"  // automatic: getting the first certificate
	StateExpiring = "expiring" // in use, expires within AlertDays with no replacement
	StateExpired  = "expired"  // in use but expired
	StateMissing  = "missing"  // the chosen certificate can't be found or used
	StateFailed   = "failed"   // automatic: the CA refused or could not be reached
)

// AlertDays is how long before expiry a certificate with no replacement
// raises an alert.
const AlertDays = 21

// Settings keys.
const (
	SettingEnabled = "https.enabled"
	SettingPort    = "https.port"
	SettingAddress = "https.address"
	SettingACME    = "https.acme"
	SettingCerts   = "https.certificates"
)

// DefaultPort is the HTTPS port.
const DefaultPort = 443

// Status is the HTTPS object (docs/api.md section 11a).
type Status struct {
	Enabled bool
	Port    int
	// Address is the one local IP address listened on; "" for all.
	Address string
	// Addresses are this server's IP addresses (choices for Address).
	Addresses []string
	Listening bool
	// Problem says why an enabled listener does not listen.
	Problem      *Problem
	Firewall     FirewallState
	ACME         ACMEStatus
	Certificates []ServerCertificate
	Domains      []Domain
	Sites        []SiteSetting
	Alerts       []Alert
}

// ServerCertificate is a server-level certificate (such as a wildcard in the
// Windows certificate store or an uploaded file) that automatically covers
// every matching site domain that does not have its own explicit setting.
type ServerCertificate struct {
	ID             string
	Source         string // store | file
	FollowRenewals bool
	Certificate    *CertInfo
	State          string // ok | expiring | expired | missing
	Problem        string
	Domains        []string
}

// Problem is a port that could not be bound, with what holds it.
type Problem struct {
	Code    string // in_use | not_allowed | failed
	Message string
	// HeldBy names the program ("nginx.exe", "Windows (IIS or another
	// system service)"), "" when unknown.
	HeldBy string
	// IISSites are the IIS sites with a binding on the port.
	IISSites []string
	// SSLBindings are HTTP.sys certificate bindings on the port.
	SSLBindings []string
}

// Firewall states.
const (
	FirewallOff    = "off"
	FirewallAdded  = "added"
	FirewallFailed = "failed"
)

// FirewallState is the state of the Windows Firewall rules.
type FirewallState struct {
	State   string
	Message string
}

// ACMEStatus is the automatic certificates' settings, without secrets.
type ACMEStatus struct {
	Email        string
	DirectoryURL string // "" = Let's Encrypt
	Staging      bool
	// TrustedRoot describes the extra root certificate ("CN=…"), "" if none.
	TrustedRoot string
	EABKeyID    string
	EABSet      bool
	// CA is the name shown to users: "Let's Encrypt", "Let's Encrypt
	// staging", or the directory's host.
	CA string
}

// CertInfo describes a certificate in use or offered.
type CertInfo struct {
	Thumbprint string
	Subject    string
	Issuer     string
	NotBefore  time.Time
	NotAfter   time.Time
	Names      []string
	// FriendlyName is the Windows store's friendly name.
	FriendlyName string
}

// Domain is one site domain's HTTPS.
type Domain struct {
	Site     string
	Hostname string
	Source   string
	// CertID is the ServerCertificate ID when this domain is covered
	// automatically by a server-level certificate; "" when configured per-domain.
	CertID string
	// FollowRenewals: store source only.
	FollowRenewals bool
	Certificate    *CertInfo
	// RenewsAt: automatic only, when renewal is due.
	RenewsAt time.Time
	State    string
	// Line is the one status line ("HTTPS: Windows certificate store
	// (CN=…, issued by …), expires 2027-03-03").
	Line    string
	Problem string
}

// SiteSetting is a site's HTTPS switch.
type SiteSetting struct {
	Name     string
	Redirect bool
}

// Alert is an expiring, expired or missing certificate.
type Alert struct {
	Site      string
	Hostname  string
	Code      string // expiring | expired | missing | failed
	Message   string
	ExpiresAt time.Time
}

// Patch changes settings; nil fields are unchanged.
type Patch struct {
	Enabled *bool
	Port    *int
	// Address: "" all addresses.
	Address *string
	ACME    *ACMEPatch
}

// ACMEPatch changes the automatic certificates' settings; nil fields are
// unchanged; "" clears.
type ACMEPatch struct {
	Email        *string
	DirectoryURL *string
	Staging      *bool
	// TrustedRoot is a PEM certificate ("" removes it).
	TrustedRoot *string
	EABKeyID    *string
	// EABHMAC is the base64url HMAC key ("" removes it). Never returned.
	EABHMAC *string
}

// DomainInput sets a domain's source.
type DomainInput struct {
	Source string
	// Store source.
	Thumbprint     string
	FollowRenewals bool
	// File source: a PFX with its password, or PEM certificate (with its
	// chain) and key.
	PFX            []byte
	Password       string
	CertificatePEM string
	KeyPEM         string
}

// Error kinds.
const (
	KindInvalidInput = "invalid_input"
	KindInvalidState = "invalid_state"
	KindNotFound     = "not_found"
	KindPortInUse    = "port_in_use"
)

// Error is a refusal with a plain sentence for the user.
type Error struct {
	Kind    string
	Field   string
	Message string
	Problem *Problem // port_in_use
}

func (e *Error) Error() string { return e.Message }

func invalid(field, msg string) *Error {
	return &Error{Kind: KindInvalidInput, Field: field, Message: msg}
}
