package apitest

import (
	"context"
	"crypto/sha1"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"nextserver/internal/api"
)

// fhttps is the fake HTTPS on this server: off, with every domain on
// "none" until set. Port 443 is free; port 8443 is "held by IIS" so the UI's
// error path can be seen.
type fhttps struct {
	h        api.HTTPS
	certs    []api.ServerHTTPSCertificate
	domains  map[string]api.DomainHTTPS // by hostname
	redirect map[string]bool            // by site; absent = on
}

func (f *Fake) httpsLocked() *fhttps {
	if f.https == nil {
		f.https = &fhttps{domains: map[string]api.DomainHTTPS{}, redirect: map[string]bool{}, h: api.HTTPS{
			Port: 443, Addresses: []string{"10.0.0.5", "10.0.0.6"}, Firewall: api.HTTPSFirewall{State: "off"},
			ACME: api.HTTPSACME{CA: "Let's Encrypt"}}}
	}
	return f.https
}

func (f *Fake) httpsObjectLocked() api.HTTPS {
	x := f.httpsLocked()
	h := x.h
	h.Addresses = slices.Clone(h.Addresses)
	h.Certificates = []api.ServerHTTPSCertificate{}
	h.Domains, h.Sites, h.Alerts = []api.DomainHTTPS{}, []api.HTTPSSiteSetting{}, []api.HTTPSAlert{}
	for _, sc := range x.certs {
		sc.Domains = []string{}
		h.Certificates = append(h.Certificates, sc)
	}
	names := slices.Sorted(func(yield func(string) bool) {
		for n := range f.sites {
			if !yield(n) {
				return
			}
		}
	})
	for _, n := range names {
		on, set := x.redirect[n]
		h.Sites = append(h.Sites, api.HTTPSSiteSetting{Name: n, Redirect: on || !set})
		for _, d := range f.sites[n].site.Domains {
			dd, ok := x.domains[d]
			if !ok || dd.Site != n {
				dd = api.DomainHTTPS{Site: n, Hostname: d, Source: "none", State: "none", Line: "HTTPS: none"}
			}
			h.Domains = append(h.Domains, dd)
			if dd.State == "expiring" || dd.State == "expired" || dd.State == "missing" || dd.State == "failed" {
				a := api.HTTPSAlert{Site: n, Hostname: d, Code: dd.State}
				if dd.Problem != nil {
					a.Message = *dd.Problem
				}
				if dd.Certificate != nil {
					a.ExpiresAt = dd.Certificate.NotAfter
				}
				h.Alerts = append(h.Alerts, a)
			}
		}
	}
	return h
}

func (f *Fake) emitHTTPSLocked() { f.emitLocked(api.EventHTTPS, f.httpsObjectLocked()) }

func (f *Fake) HTTPS(context.Context) (api.HTTPS, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.httpsObjectLocked(), nil
}

func (f *Fake) UpdateHTTPS(_ context.Context, p api.HTTPSPatch) (api.HTTPS, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x := f.httpsLocked()
	h := x.h
	if p.Port != nil {
		h.Port = *p.Port
	}
	if p.Address != nil {
		if *p.Address == "" {
			h.Address = nil
		} else if !slices.Contains(h.Addresses, *p.Address) {
			return api.HTTPS{}, api.ErrInvalidInput("address", *p.Address+" isn't an address of this server.")
		} else {
			a := *p.Address
			h.Address = &a
		}
	}
	if p.Enabled != nil {
		h.Enabled = *p.Enabled
	}
	if h.Enabled && h.Port == 8443 {
		msg := "Port 8443 is used by IIS site Default Web Site. Remove its HTTPS binding in IIS Manager, or give NextServer its own IP address."
		return api.HTTPS{}, api.NewError(http.StatusConflict, api.CodePortInUse, msg).WithField("port", msg)
	}
	h.Listening = h.Enabled
	h.Firewall = api.HTTPSFirewall{State: "off"}
	if h.Enabled {
		h.Firewall.State = "added"
	}
	if a := p.ACME; a != nil {
		set := func(dst **string, v *string) {
			if v != nil {
				if *v == "" {
					*dst = nil
				} else {
					s := *v
					*dst = &s
				}
			}
		}
		set(&h.ACME.Email, a.Email)
		set(&h.ACME.DirectoryURL, a.DirectoryURL)
		set(&h.ACME.EABKeyID, a.EABKeyID)
		if a.Staging != nil {
			h.ACME.Staging = *a.Staging
		}
		if a.TrustedRoot != nil {
			if *a.TrustedRoot == "" {
				h.ACME.TrustedRoot = nil
			} else {
				s := "CN=Contoso Root CA"
				h.ACME.TrustedRoot = &s
			}
		}
		if a.EABHMAC != nil {
			h.ACME.EABSet = *a.EABHMAC != ""
		}
		switch {
		case h.ACME.DirectoryURL != nil:
			h.ACME.CA = strings.TrimPrefix(strings.SplitN(strings.TrimPrefix(*h.ACME.DirectoryURL, "https://"), "/", 2)[0], "www.")
		case h.ACME.Staging:
			h.ACME.CA = "Let's Encrypt staging"
		default:
			h.ACME.CA = "Let's Encrypt"
		}
	}
	x.h = h
	f.emitHTTPSLocked()
	return f.httpsObjectLocked(), nil
}

func fakeThumb(s string) string {
	sum := sha1.Sum([]byte(s))
	return strings.ToUpper(fmt.Sprintf("%x", sum))
}

func (f *Fake) fakeStoreCerts(host string) []api.HTTPSCertificate {
	now := time.Now().UTC().Truncate(time.Hour)
	parent := host
	if i := strings.Index(host, "."); i >= 0 {
		parent = host[i+1:]
	}
	name := func(s string) *string { return &s }
	return []api.HTTPSCertificate{
		{Thumbprint: fakeThumb(host + "2"), Subject: "CN=" + host, Issuer: "CN=Contoso Issuing CA,DC=contoso,DC=local",
			NotBefore: api.T(now.AddDate(0, -1, 0)), NotAfter: api.T(now.AddDate(1, 0, 0)), Names: []string{host}, FriendlyName: name(host + " 2026")},
		{Thumbprint: fakeThumb("*." + parent), Subject: "CN=*." + parent, Issuer: "CN=Sectigo RSA Domain Validation Secure Server CA,O=Sectigo Limited,C=GB",
			NotBefore: api.T(now.AddDate(0, -6, 0)), NotAfter: api.T(now.AddDate(0, 0, 15)), Names: []string{"*." + parent, parent}},
	}
}

func (f *Fake) StoreCertificates(_ context.Context, host string) ([]api.HTTPSCertificate, error) {
	if host == "" {
		host = "app.example.com"
	}
	return f.fakeStoreCerts(host), nil
}

func (f *Fake) AddServerCertificate(_ context.Context, in api.DomainHTTPSInput) (api.HTTPS, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x := f.httpsLocked()
	id := fmt.Sprintf("sc-%d", len(x.certs)+1)
	now := time.Now().UTC()
	c := api.HTTPSCertificate{
		Thumbprint: in.Thumbprint,
		Subject:    "CN=*.example.com",
		Issuer:     "CN=Contoso Issuing CA",
		NotBefore:  api.T(now.AddDate(0, -1, 0)),
		NotAfter:   api.T(now.AddDate(1, 0, 0)),
		Names:      []string{"*.example.com", "example.com"},
	}
	if c.Thumbprint == "" {
		c.Thumbprint = fakeThumb("server" + id)
	}
	x.certs = append(x.certs, api.ServerHTTPSCertificate{
		ID:             id,
		Source:         in.Source,
		FollowRenewals: in.FollowRenewals,
		Certificate:    &c,
		State:          "ok",
		Domains:        []string{},
	})
	f.emitHTTPSLocked()
	return f.httpsObjectLocked(), nil
}

func (f *Fake) RemoveServerCertificate(_ context.Context, id string) (api.HTTPS, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x := f.httpsLocked()
	next := make([]api.ServerHTTPSCertificate, 0, len(x.certs))
	found := false
	for _, sc := range x.certs {
		if sc.ID == id {
			found = true
			continue
		}
		next = append(next, sc)
	}
	if !found {
		return api.HTTPS{}, api.ErrNotFound("That certificate isn't configured.")
	}
	x.certs = next
	f.emitHTTPSLocked()
	return f.httpsObjectLocked(), nil
}

func (f *Fake) siteHTTPSLocked(name string) api.SiteHTTPS {
	h := f.httpsObjectLocked()
	out := api.SiteHTTPS{Site: name, Redirect: true, Enabled: h.Enabled, Listening: h.Listening, Port: h.Port, Domains: []api.DomainHTTPS{}, Alerts: []api.HTTPSAlert{}}
	for _, s := range h.Sites {
		if s.Name == name {
			out.Redirect = s.Redirect
		}
	}
	for _, d := range h.Domains {
		if d.Site == name {
			out.Domains = append(out.Domains, d)
		}
	}
	for _, a := range h.Alerts {
		if a.Site == name {
			out.Alerts = append(out.Alerts, a)
		}
	}
	return out
}

func (f *Fake) SiteHTTPS(_ context.Context, name string) (api.SiteHTTPS, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sites[name]; !ok {
		return api.SiteHTTPS{}, api.ErrSiteNotFound()
	}
	return f.siteHTTPSLocked(name), nil
}

func (f *Fake) UpdateSiteHTTPS(_ context.Context, name string, redirect bool) (api.SiteHTTPS, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sites[name]; !ok {
		return api.SiteHTTPS{}, api.ErrSiteNotFound()
	}
	f.httpsLocked().redirect[name] = redirect
	f.emitHTTPSLocked()
	return f.siteHTTPSLocked(name), nil
}

func (f *Fake) SetDomainHTTPS(_ context.Context, name, host string, in api.DomainHTTPSInput) (api.DomainHTTPS, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sites[name]
	if !ok {
		return api.DomainHTTPS{}, api.ErrSiteNotFound()
	}
	if !slices.Contains(s.site.Domains, host) {
		return api.DomainHTTPS{}, api.ErrNotFound(host + " isn't a domain of this site.")
	}
	x := f.httpsLocked()
	d := api.DomainHTTPS{Site: name, Hostname: host, Source: in.Source, State: "ok"}
	day := func(t api.Time) string { return t.Local().Format("2006-01-02") }
	switch in.Source {
	case "none":
		delete(x.domains, host)
		f.emitHTTPSLocked()
		return api.DomainHTTPS{Site: name, Hostname: host, Source: "none", State: "none", Line: "HTTPS: none"}, nil
	case "store":
		var pick *api.HTTPSCertificate
		for _, c := range f.fakeStoreCerts(host) {
			if strings.EqualFold(c.Thumbprint, in.Thumbprint) {
				c := c
				pick = &c
			}
		}
		if pick == nil {
			return api.DomainHTTPS{}, api.ErrInvalidInput("thumbprint", "This certificate isn't in the Windows certificate store (Local Computer, Personal).")
		}
		d.Certificate, d.FollowRenewals = pick, in.FollowRenewals
		d.Line = "HTTPS: Windows certificate store (" + pick.Subject + ", issued by " + strings.TrimPrefix(strings.Split(pick.Issuer, ",")[0], "CN=") + "), expires " + day(pick.NotAfter)
		if time.Until(pick.NotAfter.Time) < 21*24*time.Hour {
			d.State = "expiring"
			p := "The certificate for " + host + " expires on " + day(pick.NotAfter) + " and no newer one was found in the Windows certificate store."
			d.Problem = &p
		}
	case "file":
		if in.Password == "wrong" {
			return api.DomainHTTPS{}, api.ErrInvalidInput("password", "The password is wrong.")
		}
		now := time.Now().UTC()
		c := api.HTTPSCertificate{Thumbprint: fakeThumb("file" + host + now.String()), Subject: "CN=" + host, Issuer: "CN=R11,O=Let's Encrypt,C=US",
			NotBefore: api.T(now), NotAfter: api.T(now.AddDate(0, 3, 0)), Names: []string{host}}
		d.Certificate = &c
		d.Line = "HTTPS: certificate file (CN=" + host + ", issued by R11), expires " + day(c.NotAfter)
	case "acme":
		d.State = "pending"
		d.Line = "HTTPS: automatic (" + x.h.ACME.CA + "), getting a certificate…"
		go func() {
			time.Sleep(3 * time.Second)
			f.mu.Lock()
			defer f.mu.Unlock()
			cur, ok := x.domains[host]
			if !ok || cur.Source != "acme" {
				return
			}
			now := time.Now().UTC()
			c := api.HTTPSCertificate{Thumbprint: fakeThumb("acme" + host), Subject: "CN=" + host, Issuer: "CN=R11,O=Let's Encrypt,C=US",
				NotBefore: api.T(now), NotAfter: api.T(now.AddDate(0, 0, 90)), Names: []string{host}}
			cur.Certificate, cur.State, cur.RenewsAt = &c, "ok", api.T(now.AddDate(0, 0, 60))
			cur.Line = "HTTPS: automatic (" + x.h.ACME.CA + "), renews around " + day(cur.RenewsAt)
			x.domains[host] = cur
			f.emitHTTPSLocked()
		}()
	default:
		return api.DomainHTTPS{}, api.ErrInvalidInput("source", "Choose none, store, file or acme.")
	}
	x.domains[host] = d
	f.emitHTTPSLocked()
	return d, nil
}
