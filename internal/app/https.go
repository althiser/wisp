//go:build windows

package app

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/engine"
	"nextserver/internal/https"
	"nextserver/internal/proc"
)

// startHTTPS creates and starts HTTPS on this server (SPEC section 17) over
// the engine's proxy. A taken port is reported in its status, not here.
func (a *App) startHTTPS(ctx context.Context, eng *engine.Engine) (*https.Manager, error) {
	hm, err := https.New(https.Options{Store: a.st, Secrets: a.box, Proxy: eng.RoutingProxy(),
		CertsDir: filepath.Join(a.layout.DataDir(), "certs"),
		Commands: proc.NewDirect(a.log.With("component", "https")), SitesPort: eng.ProxyPort,
		Logger: a.log.With("component", "https")})
	if err != nil {
		return nil, err
	}
	if err := hm.Start(ctx); err != nil {
		return nil, err
	}
	go followSitesForHTTPS(eng, hm)
	return hm, nil
}

// followSitesForHTTPS reconciles certificates when sites or their domains
// change (a removed domain loses its HTTPS setting) and when the sites
// port moves (its firewall rule follows), at most every few seconds.
func followSitesForHTTPS(eng *engine.Engine, hm *https.Manager) {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		sub := eng.Subscribe(256)
		for ev := range sub.C() {
			switch ev.Kind {
			case engine.EventSite, engine.EventSiteDeleted, engine.EventSystem:
			default:
				continue
			}
			if timer == nil {
				timer = time.AfterFunc(2*time.Second, func() {
					ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
					defer cancel()
					hm.Reconcile(ctx)
				})
			} else {
				timer.Reset(2 * time.Second)
			}
		}
		if !sub.Dropped() {
			return // the engine closed
		}
		sub.Close()
	}
}

// httpsErr maps the HTTPS manager's refusals to API errors.
func httpsErr(err error) error {
	var he *https.Error
	if !errors.As(err, &he) {
		return errOut(err)
	}
	switch he.Kind {
	case https.KindInvalidInput:
		return api.ErrInvalidInput(he.Field, he.Message)
	case https.KindNotFound:
		return api.ErrNotFound(he.Message)
	case https.KindPortInUse:
		return api.NewError(http.StatusConflict, api.CodePortInUse, he.Message).WithField(he.Field, he.Message)
	}
	return api.NewError(http.StatusConflict, api.CodeInvalidState, he.Message)
}

func certOut(c *https.CertInfo) *api.HTTPSCertificate {
	if c == nil {
		return nil
	}
	names := c.Names
	if names == nil {
		names = []string{}
	}
	return &api.HTTPSCertificate{Thumbprint: c.Thumbprint, Subject: c.Subject, Issuer: c.Issuer, NotBefore: api.T(c.NotBefore),
		NotAfter: api.T(c.NotAfter), Names: names, FriendlyName: strPtr(c.FriendlyName)}
}

func domainHTTPSOut(d https.Domain) api.DomainHTTPS {
	return api.DomainHTTPS{Site: d.Site, Hostname: d.Hostname, Source: d.Source, CertID: strPtr(d.CertID), FollowRenewals: d.FollowRenewals,
		Certificate: certOut(d.Certificate), RenewsAt: api.T(d.RenewsAt), State: d.State, Line: d.Line, Problem: strPtr(d.Problem)}
}

func serverCertOut(c https.ServerCertificate) api.ServerHTTPSCertificate {
	doms := c.Domains
	if doms == nil {
		doms = []string{}
	}
	return api.ServerHTTPSCertificate{
		ID:             c.ID,
		Source:         c.Source,
		FollowRenewals: c.FollowRenewals,
		Certificate:    certOut(c.Certificate),
		State:          c.State,
		Problem:        strPtr(c.Problem),
		Domains:        doms,
	}
}

func httpsOut(s https.Status) api.HTTPS {
	out := api.HTTPS{Enabled: s.Enabled, Port: s.Port, Address: strPtr(s.Address), Addresses: s.Addresses, Listening: s.Listening,
		Firewall: api.HTTPSFirewall{State: s.Firewall.State, Message: strPtr(s.Firewall.Message)},
		ACME: api.HTTPSACME{CA: s.ACME.CA, Email: strPtr(s.ACME.Email), DirectoryURL: strPtr(s.ACME.DirectoryURL), Staging: s.ACME.Staging,
			TrustedRoot: strPtr(s.ACME.TrustedRoot), EABKeyID: strPtr(s.ACME.EABKeyID), EABSet: s.ACME.EABSet},
		Certificates: []api.ServerHTTPSCertificate{}, Domains: []api.DomainHTTPS{}, Sites: []api.HTTPSSiteSetting{}, Alerts: []api.HTTPSAlert{}}
	if out.Addresses == nil {
		out.Addresses = []string{}
	}
	if p := s.Problem; p != nil {
		out.Problem = &api.HTTPSProblem{Code: p.Code, Message: p.Message, HeldBy: strPtr(p.HeldBy), IISSites: p.IISSites, SSLBindings: p.SSLBindings}
		if out.Problem.IISSites == nil {
			out.Problem.IISSites = []string{}
		}
		if out.Problem.SSLBindings == nil {
			out.Problem.SSLBindings = []string{}
		}
	}
	for _, c := range s.Certificates {
		out.Certificates = append(out.Certificates, serverCertOut(c))
	}
	for _, d := range s.Domains {
		out.Domains = append(out.Domains, domainHTTPSOut(d))
	}
	for _, x := range s.Sites {
		out.Sites = append(out.Sites, api.HTTPSSiteSetting{Name: x.Name, Redirect: x.Redirect})
	}
	for _, al := range s.Alerts {
		out.Alerts = append(out.Alerts, api.HTTPSAlert{Site: al.Site, Hostname: al.Hostname, Code: al.Code, Message: al.Message, ExpiresAt: api.T(al.ExpiresAt)})
	}
	return out
}

func siteHTTPSOut(h api.HTTPS, site string) api.SiteHTTPS {
	out := api.SiteHTTPS{Site: site, Redirect: true, Enabled: h.Enabled, Listening: h.Listening, Port: h.Port, Domains: []api.DomainHTTPS{}, Alerts: []api.HTTPSAlert{}}
	for _, s := range h.Sites {
		if s.Name == site {
			out.Redirect = s.Redirect
		}
	}
	for _, d := range h.Domains {
		if d.Site == site {
			out.Domains = append(out.Domains, d)
		}
	}
	for _, al := range h.Alerts {
		if al.Site == site {
			out.Alerts = append(out.Alerts, al)
		}
	}
	return out
}

func (b *backend) HTTPS(ctx context.Context) (api.HTTPS, error) {
	s, err := b.a.hm.Status(ctx)
	if err != nil {
		return api.HTTPS{}, httpsErr(err)
	}
	return httpsOut(s), nil
}

func (b *backend) UpdateHTTPS(ctx context.Context, p api.HTTPSPatch) (api.HTTPS, error) {
	hp := https.Patch{Enabled: p.Enabled, Port: p.Port, Address: p.Address}
	if a := p.ACME; a != nil {
		hp.ACME = &https.ACMEPatch{Email: a.Email, DirectoryURL: a.DirectoryURL, Staging: a.Staging, TrustedRoot: a.TrustedRoot,
			EABKeyID: a.EABKeyID, EABHMAC: a.EABHMAC}
	}
	s, err := b.a.hm.Update(ctx, hp)
	if err != nil {
		return api.HTTPS{}, httpsErr(err)
	}
	return httpsOut(s), nil
}

func (b *backend) StoreCertificates(ctx context.Context, host string) ([]api.HTTPSCertificate, error) {
	cs, err := b.a.hm.StoreCertificates(host)
	if err != nil {
		return nil, httpsErr(err)
	}
	out := make([]api.HTTPSCertificate, 0, len(cs))
	for i := range cs {
		out = append(out, *certOut(&cs[i]))
	}
	return out, nil
}

func (b *backend) AddServerCertificate(ctx context.Context, in api.DomainHTTPSInput) (api.HTTPS, error) {
	s, err := b.a.hm.AddServerCertificate(ctx, https.DomainInput{Source: in.Source, Thumbprint: in.Thumbprint, FollowRenewals: in.FollowRenewals,
		PFX: in.PFX, Password: in.Password, CertificatePEM: in.CertificatePEM, KeyPEM: in.KeyPEM})
	clear(in.PFX)
	if err != nil {
		return api.HTTPS{}, httpsErr(err)
	}
	return httpsOut(s), nil
}

func (b *backend) RemoveServerCertificate(ctx context.Context, id string) (api.HTTPS, error) {
	s, err := b.a.hm.RemoveServerCertificate(ctx, id)
	if err != nil {
		return api.HTTPS{}, httpsErr(err)
	}
	return httpsOut(s), nil
}

func (b *backend) SiteHTTPS(ctx context.Context, site string) (api.SiteHTTPS, error) {
	if _, err := b.e.GetSite(ctx, site); err != nil {
		return api.SiteHTTPS{}, errOut(err)
	}
	h, err := b.HTTPS(ctx)
	if err != nil {
		return api.SiteHTTPS{}, err
	}
	return siteHTTPSOut(h, site), nil
}

func (b *backend) UpdateSiteHTTPS(ctx context.Context, site string, redirect bool) (api.SiteHTTPS, error) {
	if err := b.a.hm.SetRedirect(ctx, site, redirect); err != nil {
		return api.SiteHTTPS{}, httpsErr(err)
	}
	return b.SiteHTTPS(ctx, site)
}

func (b *backend) SetDomainHTTPS(ctx context.Context, site, host string, in api.DomainHTTPSInput) (api.DomainHTTPS, error) {
	d, err := b.a.hm.SetDomain(ctx, site, host, https.DomainInput{Source: in.Source, Thumbprint: in.Thumbprint, FollowRenewals: in.FollowRenewals,
		PFX: in.PFX, Password: in.Password, CertificatePEM: in.CertificatePEM, KeyPEM: in.KeyPEM})
	clear(in.PFX)
	if err != nil {
		return api.DomainHTTPS{}, httpsErr(err)
	}
	return domainHTTPSOut(d), nil
}
