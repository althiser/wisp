package tunnel

import (
	"context"
	"fmt"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Check results in a Diagnosis.
const (
	CheckYes     = "yes"
	CheckNo      = "no"
	CheckUnknown = "unknown" // the check itself could not be made
	CheckSkipped = "skipped"
)

// Check is one yes/no question asked of Cloudflare. Detail is Cloudflare's
// own answer when it is not yes (never a token or certificate).
type Check struct {
	Result string
	Detail string
}

// Diagnosis is "Check connection": what NextServer knows and what
// Cloudflare answers, with no secret. Account and zone IDs show their
// first 6 characters only; the tunnel ID is public anyway (every record
// points at <id>.cfargotunnel.com). Text is the same as plain text to
// paste to support.
type Diagnosis struct {
	At            time.Time
	Method        string
	State         string
	Version       string
	TunnelID      string
	TunnelName    string
	TunnelAccount string
	TunnelDomain  string // the domain whose sign-in created the tunnel
	Connections   int    // -1 unknown
	Problem       string
	RunsAs        string // the account management commands run as
	Command       string // how "route dns" is run, minus secrets
	TunnelLog     string
	Token         *Check // API token: is it active
	Domains       []DomainDiagnosis
	Failures      []HostFailure
	Text          string
}

// DomainDiagnosis is one connected domain.
type DomainDiagnosis struct {
	Name        string
	ZoneID      string
	CertZoneID  string // the zone inside the stored certificate
	CertAccount string // the account inside the stored certificate
	ZoneAccount string // the account Cloudflare says the zone is in
	ZoneStatus  string
	SignedInAt  time.Time
	CertIssued  time.Time // zero: not in the certificate
	CertExpires time.Time
	SameAccount Check // the certificate's account is the tunnel's
	ReadZone    Check
	ListRecords Check
	EditRecords Check
	SeesTunnel  Check
}

// HostFailure is a hostname whose "Make public" failed (since NextServer
// started).
type HostFailure struct {
	Hostname string
	Message  string
	Details  string
}

// Diagnose answers "Check connection". It only reads: Cloudflare is asked
// about each domain with that domain's own credential, and cloudflared
// lists the tunnel with each sign-in certificate. It never changes
// anything (the DNS edit check posts a record Cloudflare must refuse).
func (m *Manager) Diagnose(ctx context.Context) Diagnosis {
	c := m.config()
	st := m.Status()
	d := Diagnosis{At: time.Now().UTC(), Method: c.Method, State: st.State, Version: c.Version, TunnelID: c.TunnelID,
		TunnelName: c.TunnelName, TunnelAccount: mask(c.AccountID), Connections: st.Connections, TunnelLog: m.o.Layout.TunnelLog()}
	if st.Error != nil {
		d.Problem = st.Error.Message
	}
	if u, err := user.Current(); err == nil {
		d.RunsAs = u.Username
	}
	if c.Method == MethodSignIn {
		d.TunnelDomain = c.tunnelZone().Name
		dir := filepath.Join(m.o.Layout.CloudflareDir(), "cmd-…")
		d.Command = "cloudflared tunnel --config " + filepath.Join(dir, "config.yml") + " --origincert " + filepath.Join(dir, "cert.pem") +
			" route dns " + c.TunnelID + " <hostname> (a fresh folder per command, deleted after it; the certificate is the stored one of the hostname's domain; HOME and USERPROFILE are that folder; no TUNNEL_* variable)"
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	var tokenAPI API
	if c.Method == MethodToken {
		api, err := m.apiFor(cctx, "")
		if err != nil {
			d.Token = &Check{Result: CheckUnknown, Detail: "NextServer couldn't read its saved token"}
		} else {
			tokenAPI = api
			ch := m.check(api.VerifyToken(cctx))
			d.Token = &ch
		}
	}
	var cf string
	if inst, ok := m.o.Tools.InstalledCloudflared(c.Version); ok {
		cf = inst.Exe
	}
	for _, z := range c.Zones {
		dd := DomainDiagnosis{Name: z.Name, ZoneID: mask(z.ID), SignedInAt: z.AddedAt}
		api := tokenAPI
		if c.Method == MethodSignIn {
			b, err := m.loadSecret(cctx, certKey(z.ID))
			var cert originCert
			if err == nil {
				cert, err = parseCert(b)
			}
			if err != nil {
				dd.SameAccount = Check{Result: CheckUnknown, Detail: "NextServer couldn't read the stored certificate"}
				skip := Check{Result: CheckSkipped}
				dd.ReadZone, dd.ListRecords, dd.EditRecords, dd.SeesTunnel = skip, skip, skip, skip
				d.Domains = append(d.Domains, dd)
				continue
			}
			dd.CertZoneID, dd.CertAccount = mask(cert.ZoneID), mask(cert.AccountID)
			if is, ex, ok := certDates(b); ok {
				dd.CertIssued, dd.CertExpires = is, ex
			}
			dd.SameAccount = Check{Result: CheckYes}
			if cert.AccountID != c.AccountID {
				dd.SameAccount = Check{Result: CheckNo, Detail: "the tunnel is in account " + mask(c.AccountID)}
			}
			api, err = m.newAPI(cert.APIToken)
			if err != nil {
				api = nil
			}
		}
		if api == nil {
			skip := Check{Result: CheckSkipped}
			dd.ReadZone, dd.ListRecords, dd.EditRecords = skip, skip, skip
		} else {
			zone, err := api.Zone(cctx, z.ID)
			dd.ReadZone = m.check(err)
			if err == nil {
				dd.ZoneAccount, dd.ZoneStatus = mask(zone.AccountID), zone.Status
				if c.Method == MethodToken {
					dd.SameAccount = Check{Result: CheckYes}
					if zone.AccountID != c.AccountID {
						dd.SameAccount = Check{Result: CheckNo, Detail: "the tunnel is in account " + mask(c.AccountID)}
					}
				}
			}
			_, err = api.Records(cctx, z.ID, "nextserver-check."+z.Name)
			dd.ListRecords = m.check(err)
			dd.EditRecords = m.check(api.CanEditDNS(cctx, z.ID))
		}
		switch {
		case c.TunnelID == "":
			dd.SeesTunnel = Check{Result: CheckSkipped}
		case c.Method == MethodToken:
			if api == nil {
				dd.SeesTunnel = Check{Result: CheckSkipped}
				break
			}
			ok, err := api.TunnelExists(cctx, c.AccountID, c.TunnelID)
			dd.SeesTunnel = m.seen(ok, err)
		case cf == "":
			dd.SeesTunnel = Check{Result: CheckUnknown, Detail: "the Cloudflare client isn't installed"}
		default:
			ok, err := m.cliSeesTunnel(cctx, cf, z.ID, c.TunnelID)
			dd.SeesTunnel = m.seen(ok, err)
		}
		d.Domains = append(d.Domains, dd)
	}
	m.mu.Lock()
	for h, r := range m.hosts {
		if r.err != nil && (r.state == HostFailed || r.state == HostNone) {
			d.Failures = append(d.Failures, HostFailure{Hostname: h, Message: r.err.Message, Details: r.err.Details})
		}
	}
	m.mu.Unlock()
	sort.Slice(d.Failures, func(i, j int) bool { return d.Failures[i].Hostname < d.Failures[j].Hostname })
	d.Text = d.text()
	return d
}

func (m *Manager) check(err error) Check {
	if err == nil {
		return Check{Result: CheckYes}
	}
	f := classify(err)
	switch f.Kind {
	case failNetwork:
		return Check{Result: CheckUnknown, Detail: m.detailsOf("no answer from Cloudflare: " + f.Raw)}
	case failRate:
		return Check{Result: CheckUnknown, Detail: m.detailsOf("Cloudflare is limiting requests: " + f.Raw)}
	}
	return Check{Result: CheckNo, Detail: m.detailsOf(f.Raw)}
}

func (m *Manager) seen(ok bool, err error) Check {
	if err != nil {
		c := m.check(err)
		if c.Result == CheckNo {
			c.Result = CheckUnknown // the listing itself was refused
		}
		return c
	}
	if !ok {
		return Check{Result: CheckNo, Detail: "the tunnel isn't in this credential's account (or was deleted)"}
	}
	return Check{Result: CheckYes}
}

func (c Check) String() string {
	if c.Detail == "" {
		return c.Result
	}
	return c.Result + " (" + strings.ReplaceAll(c.Detail, "\n", "; ") + ")"
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func day(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// text is the Diagnosis as plain text, one fact per line.
func (d Diagnosis) text() string {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	line("NextServer Cloudflare check, %s", d.At.Format("2006-01-02 15:04:05 UTC"))
	method := map[string]string{MethodSignIn: "browser sign-in", MethodToken: "API token"}[d.Method]
	line("Connected with: %s", orDash(method))
	line("Cloudflare client: %s", orDash(d.Version))
	if d.TunnelID != "" {
		line("Tunnel: %s (%s)", d.TunnelID, d.TunnelName)
		line("Tunnel's account: %s", orDash(d.TunnelAccount))
		if d.TunnelDomain != "" {
			line("Tunnel created with the sign-in of: %s", d.TunnelDomain)
		}
	} else {
		line("Tunnel: none")
	}
	conn := d.State
	if d.Connections >= 0 {
		conn += fmt.Sprintf(", %d connections", d.Connections)
	}
	line("Connector: %s", conn)
	if d.Problem != "" {
		line("Problem: %s", d.Problem)
	}
	if d.Token != nil {
		line("API token active: %s", d.Token)
	}
	for _, z := range d.Domains {
		line("")
		line("Domain %s", z.Name)
		line("  Zone ID: %s", z.ZoneID)
		if d.Method == MethodSignIn {
			line("  Certificate's zone ID: %s", orDash(z.CertZoneID))
			line("  Certificate's account: %s", orDash(z.CertAccount))
			if z.CertExpires.IsZero() {
				line("  Certificate dates: not in the certificate (its token is valid until revoked)")
			} else {
				line("  Certificate issued: %s, expires: %s", day(z.CertIssued), day(z.CertExpires))
			}
		}
		line("  Signed in / added: %s", day(z.SignedInAt))
		line("  Account Cloudflare says: %s", orDash(z.ZoneAccount))
		line("  Zone status: %s", orDash(z.ZoneStatus))
		line("  Same account as the tunnel: %s", z.SameAccount)
		line("  Can read the zone: %s", z.ReadZone)
		line("  Can list DNS records: %s", z.ListRecords)
		line("  Can create DNS records: %s", z.EditRecords)
		line("  Can see the tunnel: %s", z.SeesTunnel)
	}
	if len(d.Failures) > 0 {
		line("")
		line("Recent failures:")
		for _, f := range d.Failures {
			line("  %s: %s", f.Hostname, f.Message)
			if f.Details != "" {
				line("    %s", strings.ReplaceAll(f.Details, "\n", "\n    "))
			}
		}
	}
	line("")
	if d.Command != "" {
		line("Make public uses the API with the domain's sign-in token; if the API refuses it, it runs: %s", d.Command)
	}
	if d.RunsAs != "" {
		line("Cloudflare commands run as: %s", d.RunsAs)
	}
	line("Cloudflare client's log: %s", d.TunnelLog)
	return b.String()
}
