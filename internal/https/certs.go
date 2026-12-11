package https

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"nextserver/internal/certstore"
	"nextserver/internal/proxy"
	"nextserver/internal/store"
)

// storeConfig is https_domains.config for the store source.
type storeConfig struct {
	Thumbprint     string `json:"thumbprint"`
	Subject        string `json:"subject"`
	Issuer         string `json:"issuer"`
	FollowRenewals bool   `json:"followRenewals"`
}

// serverCertRecord is one entry stored in settings[SettingCerts].
type serverCertRecord struct {
	ID             string    `json:"id"`
	Source         string    `json:"source"` // store | file
	Thumbprint     string    `json:"thumbprint,omitempty"`
	Subject        string    `json:"subject,omitempty"`
	Issuer         string    `json:"issuer,omitempty"`
	Names          []string  `json:"names,omitempty"`
	FollowRenewals bool      `json:"followRenewals,omitempty"`
	SealedFile     []byte    `json:"sealedFile,omitempty"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// serverCertEntry is one server-level certificate at run time.
type serverCertEntry struct {
	rec     serverCertRecord
	cert    *tls.Certificate
	info    *CertInfo
	problem string
}

// entry is one domain's certificate at run time.
type entry struct {
	site     string
	siteID   int64
	host     string
	source   string
	certID   string // non-empty when auto-attached from a serverCertEntry
	redirect bool
	cert     *tls.Certificate // store and file
	info     *CertInfo
	problem  string
	cfg      storeConfig
	stamp    time.Time // file: the row's UpdatedAt the cert was read at
}

// serving reports whether the name has a certificate to serve.
func (e *entry) serving(m *Manager) bool {
	switch e.source {
	case SourceStore, SourceFile:
		return e.cert != nil
	case SourceACME:
		a := m.acme.Load()
		return a != nil && a.leaf(e.host) != nil
	}
	return false
}

func infoOf(leaf *x509.Certificate, friendly string) *CertInfo {
	c := certstore.Describe(leaf)
	return &CertInfo{Thumbprint: c.Thumbprint, Subject: c.Subject, Issuer: c.Issuer, NotBefore: c.NotBefore, NotAfter: c.NotAfter,
		Names: c.Names, FriendlyName: friendly}
}

func normHost(h string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".") }

var errNoCert = errors.New("no certificate for this name")

// GetCertificate chooses the certificate for a handshake: the name's
// source, or the ACME challenge certificate for a TLS-ALPN-01 check. A name
// with no certificate fails the handshake.
func (m *Manager) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if slices.Contains(hello.SupportedProtos, proxy.ALPNACME) {
		if a := m.acme.Load(); a != nil {
			return a.cfg.GetCertificate(hello)
		}
		return nil, errNoCert
	}
	e := (*m.entries.Load())[normHost(hello.ServerName)]
	if e == nil {
		return nil, errNoCert
	}
	switch e.source {
	case SourceStore, SourceFile:
		if e.cert != nil {
			return e.cert, nil
		}
	case SourceACME:
		if a := m.acme.Load(); a != nil {
			return a.cfg.GetCertificate(hello)
		}
	}
	return nil, errNoCert
}

// Reconcile reads every domain's source again: domains a site no longer
// has lose their setting, store certificates are re-read (switching to a
// renewal when Follow renewals is on), uploaded files are opened, and the
// automatic names are handed to ACME. It runs at start, every hour and
// after each change.
func (m *Manager) Reconcile(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	sites, err := m.o.Store.ListSites(ctx)
	if err != nil {
		return err
	}
	names := map[int64]string{}
	for _, s := range sites {
		names[s.ID] = s.Name
	}
	doms, err := m.o.Store.ListAllDomains(ctx)
	if err != nil {
		return err
	}
	owner := map[string]int64{}
	for _, d := range doms {
		owner[d.Hostname] = d.SiteID
	}
	rows, err := m.o.Store.ListHTTPSDomains(ctx)
	if err != nil {
		return err
	}
	redirects, err := m.o.Store.HTTPSRedirects(ctx)
	if err != nil {
		return err
	}
	old := *m.entries.Load()
	oldServer := *m.serverCerts.Load()
	oldServerByID := map[string]*serverCertEntry{}
	for _, sc := range oldServer {
		oldServerByID[sc.rec.ID] = sc
	}
	next := map[string]*entry{}
	var storeCerts []certstore.Cert
	listed := false
	listStore := func() {
		if listed {
			return
		}
		storeCerts, err = m.o.CertStore.List()
		listed = true
		if err != nil {
			m.log.Warn("read the Windows certificate store", "err", err)
		}
	}
	var acmeNames []string
	now := m.o.Now()

	// Reconcile server-level certificates first (e.g. wildcard certs).
	serverRecs, err := m.loadServerCertRecords(ctx)
	if err != nil {
		return err
	}
	serverRecsDirty := false
	nextServer := make([]*serverCertEntry, 0, len(serverRecs))
	for i := range serverRecs {
		rec := serverRecs[i]
		sc := &serverCertEntry{rec: rec}
		prev := oldServerByID[rec.ID]
		switch rec.Source {
		case SourceStore:
			if rec.FollowRenewals {
				listStore()
				if c, ok := m.renewServerCert(storeCerts, rec, now); ok && c.Thumbprint != rec.Thumbprint && m.newer(c, storeCerts, rec.Thumbprint) {
					m.log.Info("switching server certificate to a renewal", "id", rec.ID, "from", rec.Thumbprint, "to", c.Thumbprint, "expires", c.NotAfter)
					rec.Thumbprint = c.Thumbprint
					rec.Names = c.Names
					rec.UpdatedAt = now
					serverRecs[i] = rec
					sc.rec = rec
					serverRecsDirty = true
				}
			}
			if prev != nil && prev.rec.Source == SourceStore && prev.cert != nil && prev.rec.Thumbprint == rec.Thumbprint {
				sc.cert, sc.info = prev.cert, prev.info
			} else {
				cert, lerr := m.o.CertStore.Load(rec.Thumbprint)
				if lerr != nil {
					if errors.Is(lerr, certstore.ErrNotFound) {
						sc.problem = "This certificate is no longer in the Windows certificate store."
					} else {
						sc.problem = fmt.Sprintf("NextServer couldn't use this certificate: %v.", strings.TrimSuffix(lerr.Error(), "."))
					}
					m.log.Warn("load a server certificate from the store", "id", rec.ID, "thumbprint", rec.Thumbprint, "err", lerr)
				} else {
					sc.cert = cert
					friendly := ""
					for _, c := range storeCerts {
						if c.Thumbprint == rec.Thumbprint {
							friendly = c.FriendlyName
						}
					}
					sc.info = infoOf(cert.Leaf, friendly)
				}
			}
		case SourceFile:
			if prev != nil && prev.rec.Source == SourceFile && prev.cert != nil && prev.rec.UpdatedAt.Equal(rec.UpdatedAt) {
				sc.cert, sc.info = prev.cert, prev.info
			} else {
				cert, lerr := m.openSealed(rec.SealedFile)
				if lerr != nil {
					sc.problem = "NextServer couldn't read this certificate file. Upload it again."
					m.log.Warn("open an uploaded server certificate", "id", rec.ID, "err", lerr)
				} else {
					sc.cert, sc.info = cert, infoOf(cert.Leaf, "")
				}
			}
		}
		nextServer = append(nextServer, sc)
	}
	if serverRecsDirty {
		if err := m.saveServerCertRecords(ctx, serverRecs); err != nil {
			m.log.Warn("save renewed server certificates", "err", err)
		}
	}

	for _, r := range rows {
		sid, ok := owner[r.Hostname]
		if !ok || sid != r.SiteID {
			// The domain was removed from its site (or moved): its
			// setting goes with it.
			if err := m.o.Store.DeleteHTTPSDomain(ctx, r.Hostname); err != nil {
				m.log.Warn("forget HTTPS of a removed domain", "host", r.Hostname, "err", err)
			}
			continue
		}
		redirect, set := redirects[sid]
		e := &entry{site: names[sid], siteID: sid, host: r.Hostname, source: r.Source, redirect: redirect || !set}
		prev := old[r.Hostname]
		switch r.Source {
		case SourceStore:
			json.Unmarshal([]byte(r.Config), &e.cfg)
			if e.cfg.FollowRenewals {
				listStore()
				if c, ok := certstore.Renewal(storeCerts, e.cfg.Subject, e.cfg.Issuer, r.Hostname, now); ok && c.Thumbprint != e.cfg.Thumbprint && m.newer(c, storeCerts, e.cfg.Thumbprint) {
					m.log.Info("switching to a renewed certificate", "host", r.Hostname, "from", e.cfg.Thumbprint, "to", c.Thumbprint, "expires", c.NotAfter)
					e.cfg.Thumbprint = c.Thumbprint
					r.Config = mustJSON(e.cfg)
					if err := m.o.Store.PutHTTPSDomain(ctx, r); err != nil {
						m.log.Warn("save the renewed certificate", "host", r.Hostname, "err", err)
					}
					m.event(ctx, sid, "info", fmt.Sprintf("HTTPS for %s now uses the renewed certificate from the Windows certificate store (expires %s).", r.Hostname, day(c.NotAfter)))
				}
			}
			if prev != nil && prev.source == SourceStore && prev.cert != nil && prev.cfg.Thumbprint == e.cfg.Thumbprint {
				e.cert, e.info = prev.cert, prev.info
				break
			}
			cert, err := m.o.CertStore.Load(e.cfg.Thumbprint)
			if err != nil {
				if errors.Is(err, certstore.ErrNotFound) {
					e.problem = fmt.Sprintf("The certificate for %s is no longer in the Windows certificate store. Choose another one.", r.Hostname)
				} else {
					e.problem = fmt.Sprintf("NextServer couldn't use the certificate for %s: %v.", r.Hostname, strings.TrimSuffix(err.Error(), "."))
				}
				m.log.Warn("load a certificate from the store", "host", r.Hostname, "thumbprint", e.cfg.Thumbprint, "err", err)
				break
			}
			e.cert = cert
			friendly := ""
			for _, c := range storeCerts {
				if c.Thumbprint == e.cfg.Thumbprint {
					friendly = c.FriendlyName
				}
			}
			e.info = infoOf(cert.Leaf, friendly)
		case SourceFile:
			if prev != nil && prev.source == SourceFile && prev.cert != nil && prev.stamp.Equal(r.UpdatedAt) {
				e.cert, e.info, e.stamp = prev.cert, prev.info, prev.stamp
				break
			}
			cert, err := m.openFile(r)
			if err != nil {
				e.problem = fmt.Sprintf("NextServer couldn't read the certificate file for %s. Upload it again.", r.Hostname)
				m.log.Warn("open an uploaded certificate", "host", r.Hostname, "err", err)
				break
			}
			e.cert, e.info, e.stamp = cert, infoOf(cert.Leaf, ""), r.UpdatedAt
		case SourceACME:
			acmeNames = append(acmeNames, r.Hostname)
		}
		next[r.Hostname] = e
	}

	// Auto-attach uncovered site domains to matching server-level certificates.
	for _, d := range doms {
		if _, explicit := next[d.Hostname]; explicit {
			continue
		}
		for _, sc := range nextServer {
			if !serverCertCovers(sc, d.Hostname) {
				continue
			}
			redirect, set := redirects[d.SiteID]
			next[d.Hostname] = &entry{
				site:     names[d.SiteID],
				siteID:   d.SiteID,
				host:     d.Hostname,
				source:   sc.rec.Source,
				certID:   sc.rec.ID,
				redirect: redirect || !set,
				cert:     sc.cert,
				info:     sc.info,
				problem:  sc.problem,
				cfg: storeConfig{
					Thumbprint:     sc.rec.Thumbprint,
					Subject:        sc.rec.Subject,
					Issuer:         sc.rec.Issuer,
					FollowRenewals: sc.rec.FollowRenewals,
				},
			}
			break
		}
	}

	m.serverCerts.Store(&nextServer)
	m.entries.Store(&next)
	m.syncACMELocked(ctx, acmeNames)
	if m.enabled {
		m.ensureFirewallLocked(ctx)
	}
	m.changed()
	return nil
}

// newer reports whether c is at least as new as the certificate with
// thumbprint cur (so a store holding an older copy never switches back).
func (m *Manager) newer(c certstore.Cert, all []certstore.Cert, cur string) bool {
	for _, x := range all {
		if x.Thumbprint == cur {
			return c.NotBefore.After(x.NotBefore) || (c.NotBefore.Equal(x.NotBefore) && c.NotAfter.After(x.NotAfter))
		}
	}
	return true // the current one is gone
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func day(t time.Time) string { return t.Local().Format("2006-01-02") }

// event records a site event in the store (the site's event list).
func (m *Manager) event(ctx context.Context, siteID int64, level, msg string) {
	if _, err := m.o.Store.AddEvent(ctx, store.Event{SiteID: siteID, Level: level, Kind: "https", Message: msg}); err != nil {
		m.log.Warn("record an HTTPS event", "err", err)
	}
}

// ---- status ----------------------------------------------------------------

// Status returns the HTTPS object.
func (m *Manager) Status(ctx context.Context) (Status, error) {
	m.mu.Lock()
	st := Status{Enabled: m.enabled, Port: m.port, Address: m.address, Listening: m.listening, Firewall: m.fwState}
	if m.problem != nil && m.enabled {
		p := *m.problem
		st.Problem = &p
	}
	m.mu.Unlock()
	st.Addresses = m.o.Addresses()
	if st.Addresses == nil {
		st.Addresses = []string{}
	}
	acme, err := m.loadACME(ctx)
	if err != nil {
		return st, err
	}
	st.ACME = acme.status()
	sites, err := m.o.Store.ListSites(ctx)
	if err != nil {
		return st, err
	}
	names := map[int64]string{}
	for _, s := range sites {
		names[s.ID] = s.Name
	}
	doms, err := m.o.Store.ListAllDomains(ctx)
	if err != nil {
		return st, err
	}
	sort.SliceStable(doms, func(i, j int) bool {
		a, b := names[doms[i].SiteID], names[doms[j].SiteID]
		if a != b {
			return a < b
		}
		return doms[i].ID < doms[j].ID
	})
	redirects, err := m.o.Store.HTTPSRedirects(ctx)
	if err != nil {
		return st, err
	}
	entries := *m.entries.Load()
	serverCerts := *m.serverCerts.Load()
	now := m.o.Now()
	st.Certificates, st.Domains, st.Alerts, st.Sites = []ServerCertificate{}, []Domain{}, []Alert{}, []SiteSetting{}
	coveredByCert := map[string][]string{}
	for _, d := range doms {
		e := entries[d.Hostname]
		dd := m.domainStatus(names[d.SiteID], d.Hostname, e, st.ACME.CA, now)
		st.Domains = append(st.Domains, dd)
		if dd.CertID != "" {
			coveredByCert[dd.CertID] = append(coveredByCert[dd.CertID], dd.Hostname)
		}
		if a, ok := alertOf(dd); ok {
			st.Alerts = append(st.Alerts, a)
		}
	}
	for _, sc := range serverCerts {
		st.Certificates = append(st.Certificates, serverCertStatus(sc, coveredByCert[sc.rec.ID], now))
	}
	for _, s := range sites {
		on, set := redirects[s.ID]
		st.Sites = append(st.Sites, SiteSetting{Name: s.Name, Redirect: on || !set})
	}
	sort.Slice(st.Sites, func(i, j int) bool { return st.Sites[i].Name < st.Sites[j].Name })
	return st, nil
}

func serverCertStatus(sc *serverCertEntry, doms []string, now time.Time) ServerCertificate {
	if doms == nil {
		doms = []string{}
	}
	out := ServerCertificate{
		ID:             sc.rec.ID,
		Source:         sc.rec.Source,
		FollowRenewals: sc.rec.Source == SourceStore && sc.rec.FollowRenewals,
		Domains:        doms,
	}
	if sc.info == nil {
		out.State = StateMissing
		out.Problem = sc.problem
		return out
	}
	c := *sc.info
	out.Certificate = &c
	switch {
	case !now.Before(c.NotAfter):
		out.State = StateExpired
		out.Problem = fmt.Sprintf("This certificate expired on %s.", day(c.NotAfter))
	case c.NotAfter.Sub(now) <= AlertDays*24*time.Hour:
		out.State = StateExpiring
		out.Problem = fmt.Sprintf("This certificate expires on %s.", day(c.NotAfter))
	default:
		out.State = StateOK
	}
	if sc.problem != "" && out.Problem == "" {
		out.Problem = sc.problem
	}
	return out
}

func describeCert(c *CertInfo) string {
	return fmt.Sprintf("CN=%s, issued by %s", commonName(c.Subject), commonName(c.Issuer))
}

// commonName is the CN of a distinguished name as Go prints it, or the
// whole name when it has none.
func commonName(dn string) string {
	for _, part := range strings.Split(dn, ",") {
		if p := strings.TrimSpace(part); len(p) > 3 && strings.EqualFold(p[:3], "CN=") {
			return p[3:]
		}
	}
	return dn
}

func (m *Manager) domainStatus(site, host string, e *entry, ca string, now time.Time) Domain {
	d := Domain{Site: site, Hostname: host, Source: SourceNone, State: StateNone, Line: "HTTPS: none"}
	if e == nil {
		return d
	}
	d.Source, d.CertID, d.FollowRenewals = e.source, e.certID, e.source == SourceStore && e.cfg.FollowRenewals
	switch e.source {
	case SourceStore, SourceFile:
		label := "Windows certificate store"
		if e.source == SourceFile {
			label = "certificate file"
		}
		if e.info == nil {
			d.State, d.Problem = StateMissing, e.problem
			d.Line = "HTTPS: " + e.problem
			return d
		}
		c := *e.info
		d.Certificate = &c
		d.Line = fmt.Sprintf("HTTPS: %s (%s), expires %s", label, describeCert(&c), day(c.NotAfter))
		switch {
		case !now.Before(c.NotAfter):
			d.State, d.Problem = StateExpired, fmt.Sprintf("The certificate for %s expired on %s.", host, day(c.NotAfter))
		case c.NotAfter.Sub(now) <= AlertDays*24*time.Hour:
			d.State = StateExpiring
			switch {
			case e.source == SourceFile:
				d.Problem = fmt.Sprintf("The certificate for %s expires on %s. Upload a new one.", host, day(c.NotAfter))
			case e.cfg.FollowRenewals:
				d.Problem = fmt.Sprintf("The certificate for %s expires on %s and no newer one was found in the Windows certificate store.", host, day(c.NotAfter))
			default:
				d.Problem = fmt.Sprintf("The certificate for %s expires on %s. Choose a newer one.", host, day(c.NotAfter))
			}
		default:
			d.State = StateOK
		}
		if e.problem != "" && d.Problem == "" {
			d.Problem = e.problem
		}
	case SourceACME:
		a := m.acme.Load()
		var leaf *x509.Certificate
		if a != nil {
			leaf = a.leaf(host)
		}
		failure := m.acmeFailure(host)
		if leaf == nil {
			if failure != "" {
				d.State, d.Problem = StateFailed, fmt.Sprintf("NextServer couldn't get a certificate for %s: %s", host, failure)
				d.Line = "HTTPS: " + d.Problem
				return d
			}
			d.State, d.Line = StatePending, fmt.Sprintf("HTTPS: automatic (%s), getting a certificate…", ca)
			return d
		}
		c := infoOf(leaf, "")
		d.Certificate = c
		d.RenewsAt = c.NotAfter.Add(-c.NotAfter.Sub(c.NotBefore) / 3)
		d.Line = fmt.Sprintf("HTTPS: automatic (%s), renews around %s", ca, day(d.RenewsAt))
		switch {
		case !now.Before(c.NotAfter):
			d.State, d.Problem = StateExpired, fmt.Sprintf("The certificate for %s expired on %s.", host, day(c.NotAfter))
		case c.NotAfter.Sub(now) <= AlertDays*24*time.Hour:
			d.State = StateExpiring
			d.Problem = fmt.Sprintf("The certificate for %s expires on %s and could not be renewed yet.", host, day(c.NotAfter))
			if failure != "" {
				d.Problem = fmt.Sprintf("The certificate for %s expires on %s and could not be renewed: %s", host, day(c.NotAfter), failure)
			}
		default:
			d.State = StateOK
		}
	}
	if d.State == StateExpired || d.State == StateExpiring {
		d.Line += " (" + strings.TrimSuffix(d.Problem, ".") + ")"
		if d.State == StateExpired {
			d.Line = fmt.Sprintf("HTTPS: the certificate expired on %s", day(d.Certificate.NotAfter))
		}
	}
	return d
}

func alertOf(d Domain) (Alert, bool) {
	switch d.State {
	case StateExpiring, StateExpired, StateMissing, StateFailed:
	default:
		return Alert{}, false
	}
	a := Alert{Site: d.Site, Hostname: d.Hostname, Code: d.State, Message: d.Problem}
	if d.Certificate != nil {
		a.ExpiresAt = d.Certificate.NotAfter
	}
	return a, true
}

// ---- domain settings ---------------------------------------------------------

// siteDomain checks that host is one of site's domains.
func (m *Manager) siteDomain(ctx context.Context, site, host string) (store.Site, error) {
	s, err := m.o.Store.GetSiteByName(ctx, site)
	if errors.Is(err, store.ErrNotFound) {
		return s, &Error{Kind: KindNotFound, Message: "There is no site with that name."}
	}
	if err != nil {
		return s, err
	}
	ds, err := m.o.Store.ListDomains(ctx, s.ID)
	if err != nil {
		return s, err
	}
	for _, d := range ds {
		if d.Hostname == host {
			return s, nil
		}
	}
	return s, &Error{Kind: KindNotFound, Message: host + " isn't a domain of this site."}
}

// Domain returns one domain's HTTPS.
func (m *Manager) Domain(ctx context.Context, site, host string) (Domain, error) {
	host = normHost(host)
	if _, err := m.siteDomain(ctx, site, host); err != nil {
		return Domain{}, err
	}
	st, err := m.Status(ctx)
	if err != nil {
		return Domain{}, err
	}
	for _, d := range st.Domains {
		if d.Hostname == host {
			return d, nil
		}
	}
	return Domain{Site: site, Hostname: host, Source: SourceNone, State: StateNone, Line: "HTTPS: none"}, nil
}

// SetDomain sets a domain's certificate source.
func (m *Manager) SetDomain(ctx context.Context, site, host string, in DomainInput) (Domain, error) {
	host = normHost(host)
	s, err := m.siteDomain(ctx, site, host)
	if err != nil {
		return Domain{}, err
	}
	row := store.HTTPSDomain{Hostname: host, SiteID: s.ID, Source: in.Source}
	switch in.Source {
	case SourceNone:
		if err := m.o.Store.DeleteHTTPSDomain(ctx, host); err != nil {
			return Domain{}, err
		}
	case SourceStore:
		cfg, err := m.checkStoreCert(host, in.Thumbprint)
		if err != nil {
			return Domain{}, err
		}
		cfg.FollowRenewals = in.FollowRenewals
		row.Config = mustJSON(cfg)
	case SourceFile:
		bundle, err := parseUpload(host, in, m.o.Now())
		if err != nil {
			return Domain{}, err
		}
		if row.File, err = m.seal(bundle); err != nil {
			return Domain{}, err
		}
	case SourceACME:
		if err := checkACMEName(host); err != nil {
			return Domain{}, err
		}
	default:
		return Domain{}, invalid("source", "Choose none, store, file or acme.")
	}
	if in.Source != SourceNone {
		if err := m.o.Store.PutHTTPSDomain(ctx, row); err != nil {
			return Domain{}, err
		}
	}
	m.log.Info("HTTPS source set", "site", site, "host", host, "source", in.Source)
	if err := m.Reconcile(ctx); err != nil {
		return Domain{}, err
	}
	return m.Domain(ctx, site, host)
}

func (m *Manager) checkStoreCert(host, thumbprint string) (storeConfig, error) {
	t := certstore.NormalizeThumbprint(thumbprint)
	if len(t) != 40 {
		return storeConfig{}, invalid("thumbprint", "Choose a certificate.")
	}
	all, err := m.o.CertStore.List()
	if err != nil {
		return storeConfig{}, &Error{Kind: KindInvalidState, Message: "NextServer couldn't read the Windows certificate store: " + err.Error()}
	}
	now := m.o.Now()
	for _, c := range all {
		if c.Thumbprint != t {
			continue
		}
		switch {
		case !c.HasKey:
			return storeConfig{}, invalid("thumbprint", "Windows has no private key for this certificate. Import it with its key.")
		case !c.Valid(now):
			return storeConfig{}, invalid("thumbprint", "This certificate isn't valid now (valid "+day(c.NotBefore)+" to "+day(c.NotAfter)+").")
		case host != "" && !c.Covers(host):
			return storeConfig{}, invalid("thumbprint", fmt.Sprintf("This certificate is for %s, not %s.", joinAnd(c.Names), host))
		}
		if _, err := m.o.CertStore.Load(t); err != nil {
			return storeConfig{}, invalid("thumbprint", "NextServer can't use this certificate's private key: "+err.Error())
		}
		return storeConfig{Thumbprint: t, Subject: c.Subject, Issuer: c.Issuer}, nil
	}
	return storeConfig{}, invalid("thumbprint", "This certificate isn't in the Windows certificate store (Local Computer, Personal).")
}

// ---- server-level certificates (wildcard / shared) --------------------------

func (m *Manager) loadServerCertRecords(ctx context.Context) ([]serverCertRecord, error) {
	raw, err := m.o.Store.GetSetting(ctx, SettingCerts)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []serverCertRecord
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("parse %s: %w", SettingCerts, err)
	}
	return out, nil
}

func (m *Manager) saveServerCertRecords(ctx context.Context, recs []serverCertRecord) error {
	if len(recs) == 0 {
		return m.o.Store.SetSetting(ctx, SettingCerts, "[]")
	}
	return m.o.Store.SetSetting(ctx, SettingCerts, mustJSON(recs))
}

func serverCertCovers(sc *serverCertEntry, host string) bool {
	if sc.cert != nil && sc.cert.Leaf != nil {
		return certstore.Covers(sc.cert.Leaf, host)
	}
	for _, n := range sc.rec.Names {
		if certstore.MatchName(n, host) {
			return true
		}
	}
	return false
}

func (m *Manager) renewServerCert(storeCerts []certstore.Cert, rec serverCertRecord, now time.Time) (certstore.Cert, bool) {
	for _, c := range certstore.Usable(storeCerts, "", now) {
		if c.Subject != rec.Subject || c.Issuer != rec.Issuer {
			continue
		}
		if len(rec.Names) == 0 {
			return c, true
		}
		// Match any recorded DNS name (exact match on pattern, e.g. "*.company.internal").
		for _, rn := range rec.Names {
			for _, cn := range c.Names {
				if strings.EqualFold(rn, cn) {
					return c, true
				}
			}
		}
	}
	return certstore.Cert{}, false
}

func newCertID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// AddServerCertificate adds a server-level certificate (store or file) that
// automatically covers every matching site domain without an explicit override.
func (m *Manager) AddServerCertificate(ctx context.Context, in DomainInput) (Status, error) {
	rec := serverCertRecord{ID: newCertID(), Source: in.Source, UpdatedAt: m.o.Now()}
	switch in.Source {
	case SourceStore:
		cfg, err := m.checkStoreCert("", in.Thumbprint)
		if err != nil {
			return Status{}, err
		}
		rec.Thumbprint = cfg.Thumbprint
		rec.Subject = cfg.Subject
		rec.Issuer = cfg.Issuer
		rec.FollowRenewals = in.FollowRenewals
		if cert, err := m.o.CertStore.Load(cfg.Thumbprint); err == nil && cert.Leaf != nil {
			rec.Names = certstore.Names(cert.Leaf)
		}
	case SourceFile:
		bundle, err := parseUpload("", in, m.o.Now())
		if err != nil {
			return Status{}, err
		}
		if cert, err := openBundle(bundle); err == nil && cert.Leaf != nil {
			rec.Names = certstore.Names(cert.Leaf)
			rec.Thumbprint = certstore.Thumbprint(cert.Leaf.Raw)
			rec.Subject = cert.Leaf.Subject.String()
			rec.Issuer = cert.Leaf.Issuer.String()
		}
		sealed, err := m.seal(bundle)
		if err != nil {
			return Status{}, err
		}
		rec.SealedFile = sealed
	default:
		return Status{}, invalid("source", "Choose store or file.")
	}
	m.mu.Lock()
	recs, err := m.loadServerCertRecords(ctx)
	if err != nil {
		m.mu.Unlock()
		return Status{}, err
	}
	// Replace an existing server cert with the same thumbprint rather than duplicating.
	replaced := false
	for i := range recs {
		if recs[i].Thumbprint != "" && recs[i].Thumbprint == rec.Thumbprint {
			rec.ID = recs[i].ID
			recs[i] = rec
			replaced = true
			break
		}
	}
	if !replaced {
		recs = append(recs, rec)
	}
	if err := m.saveServerCertRecords(ctx, recs); err != nil {
		m.mu.Unlock()
		return Status{}, err
	}
	m.mu.Unlock()
	m.log.Info("server HTTPS certificate added", "id", rec.ID, "source", rec.Source, "names", rec.Names)
	if err := m.Reconcile(ctx); err != nil {
		return Status{}, err
	}
	return m.Status(ctx)
}

// RemoveServerCertificate removes a server-level certificate by ID.
func (m *Manager) RemoveServerCertificate(ctx context.Context, id string) (Status, error) {
	m.mu.Lock()
	recs, err := m.loadServerCertRecords(ctx)
	if err != nil {
		m.mu.Unlock()
		return Status{}, err
	}
	next := make([]serverCertRecord, 0, len(recs))
	found := false
	for _, r := range recs {
		if r.ID == id {
			found = true
			continue
		}
		next = append(next, r)
	}
	if !found {
		m.mu.Unlock()
		return Status{}, &Error{Kind: KindNotFound, Message: "That certificate isn't configured."}
	}
	if err := m.saveServerCertRecords(ctx, next); err != nil {
		m.mu.Unlock()
		return Status{}, err
	}
	m.mu.Unlock()
	m.log.Info("server HTTPS certificate removed", "id", id)
	if err := m.Reconcile(ctx); err != nil {
		return Status{}, err
	}
	return m.Status(ctx)
}

// StoreCertificates lists the certificates in the store a domain can use:
// valid now, with a private key, covering host; newest first.
func (m *Manager) StoreCertificates(host string) ([]CertInfo, error) {
	all, err := m.o.CertStore.List()
	if err != nil {
		return nil, &Error{Kind: KindInvalidState, Message: "NextServer couldn't read the Windows certificate store: " + err.Error()}
	}
	out := []CertInfo{}
	for _, c := range certstore.Usable(all, normHost(host), m.o.Now()) {
		out = append(out, *infoOf(c.Leaf, c.FriendlyName))
	}
	return out, nil
}

// SetRedirect sets a site's "Redirect HTTP to HTTPS".
func (m *Manager) SetRedirect(ctx context.Context, site string, on bool) error {
	s, err := m.o.Store.GetSiteByName(ctx, site)
	if errors.Is(err, store.ErrNotFound) {
		return &Error{Kind: KindNotFound, Message: "There is no site with that name."}
	}
	if err != nil {
		return err
	}
	if err := m.o.Store.SetHTTPSRedirect(ctx, s.ID, on); err != nil {
		return err
	}
	return m.Reconcile(ctx)
}
