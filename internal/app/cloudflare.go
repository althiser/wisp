//go:build windows

package app

import (
	"context"
	"errors"
	"net/http"

	"nextserver/internal/api"
	"nextserver/internal/engine"
	"nextserver/internal/tunnel"
)

// tunnelSites gives the tunnel manager each site's domains.
type tunnelSites struct{ a *App }

func (s tunnelSites) SiteDomains(ctx context.Context, site string) ([]string, error) {
	e := s.a.engine()
	if e == nil {
		return nil, errors.New("NextServer is stopping")
	}
	st, err := e.GetSite(ctx, site)
	var ee *engine.Error
	if errors.As(err, &ee) && ee.Code == engine.CodeNotFound {
		return nil, tunnel.ErrNoSite
	}
	if err != nil {
		return nil, err
	}
	return st.Domains, nil
}

func (s tunnelSites) AllDomains(ctx context.Context) (map[string][]string, error) {
	e := s.a.engine()
	if e == nil {
		return nil, errors.New("NextServer is stopping")
	}
	sites, err := e.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(sites))
	for _, st := range sites {
		out[st.Name] = st.Domains
	}
	return out, nil
}

// cfErr maps the tunnel manager's refusals to API errors.
func cfErr(err error) error {
	var te *tunnel.Error
	if !errors.As(err, &te) {
		return errOut(err)
	}
	switch te.Kind {
	case tunnel.KindInvalidInput:
		return api.ErrInvalidInput(te.Field, te.Message)
	case tunnel.KindInvalidState:
		return api.NewError(http.StatusConflict, api.CodeInvalidState, te.Message)
	case tunnel.KindNotFound:
		return api.ErrNotFound(te.Message)
	}
	return api.ErrCloudflare(te.Message)
}

func cfProblemOut(p *tunnel.Problem) *api.CloudflareProblem {
	if p == nil {
		return nil
	}
	return &api.CloudflareProblem{Code: p.Code, Message: p.Message, Details: strPtr(p.Details), Action: strPtr(p.Action), Domain: strPtr(p.Domain)}
}

func cfCheckOut(c tunnel.Check) api.CloudflareCheck {
	return api.CloudflareCheck{Result: c.Result, Detail: strPtr(c.Detail)}
}

func cfDiagnosticsOut(d tunnel.Diagnosis) api.CloudflareDiagnostics {
	out := api.CloudflareDiagnostics{CheckedAt: api.T(d.At), Method: strPtr(d.Method), State: d.State, Version: strPtr(d.Version),
		TunnelID: strPtr(d.TunnelID), TunnelAccountID: strPtr(d.TunnelAccount), LogFile: d.TunnelLog, Text: d.Text,
		Domains: []api.CloudflareDomainCheck{}}
	if d.Connections >= 0 {
		n := d.Connections
		out.Connections = &n
	}
	if d.Token != nil {
		c := cfCheckOut(*d.Token)
		out.Token = &c
	}
	for _, z := range d.Domains {
		out.Domains = append(out.Domains, api.CloudflareDomainCheck{Name: z.Name, ZoneID: z.ZoneID, CertZoneID: strPtr(z.CertZoneID),
			CertAccountID: strPtr(z.CertAccount), ZoneAccountID: strPtr(z.ZoneAccount), ZoneStatus: strPtr(z.ZoneStatus),
			SignedInAt: api.T(z.SignedInAt), CertIssuedAt: api.T(z.CertIssued), CertExpiresAt: api.T(z.CertExpires),
			SameAccount: cfCheckOut(z.SameAccount), ReadZone: cfCheckOut(z.ReadZone), ListRecords: cfCheckOut(z.ListRecords),
			EditRecords: cfCheckOut(z.EditRecords), SeesTunnel: cfCheckOut(z.SeesTunnel)})
	}
	return out
}

func cloudflareOut(s tunnel.Status) api.Cloudflare {
	out := api.Cloudflare{State: s.State, Method: strPtr(s.Method), Version: strPtr(s.Version), PinnedVersion: s.PinnedVersion,
		UpdateAvailable: s.UpdateAvailable(), Target: s.Target, ConnectedAt: api.T(s.ConnectedAt), Restarts: s.Restarts,
		Error: cfProblemOut(s.Error), Domains: []api.CloudflareDomain{}, Records: []api.CloudflareRecord{}, Leftovers: []api.CloudflareLeftover{}}
	if s.TunnelID != "" {
		out.Tunnel = &api.CloudflareTunnel{ID: s.TunnelID, Name: s.TunnelName}
	}
	for _, d := range s.Domains {
		out.Domains = append(out.Domains, api.CloudflareDomain{Name: d.Name, AddedAt: api.T(d.AddedAt)})
	}
	if p := s.Progress; p != nil {
		pp := &api.PostgresProgress{Step: p.Step}
		if p.Received >= 0 {
			pp.ReceivedBytes = &p.Received
		}
		if p.Total > 0 {
			pp.TotalBytes = &p.Total
		}
		out.Progress = pp
	}
	if si := s.SignIn; si != nil {
		out.SignIn = &api.CloudflareSignIn{URL: strPtr(si.URL), StartedAt: api.T(si.StartedAt), ExpiresAt: api.T(si.ExpiresAt), Adding: si.Adding,
			Domain: strPtr(si.Domain), Site: strPtr(si.Site), Hostname: strPtr(si.Hostname)}
	}
	if s.Connections >= 0 {
		n := s.Connections
		out.Connections = &n
	}
	if c := s.Crash; c != nil {
		code := c.ExitCode
		out.Crash = &api.Crash{ExitCode: &code, At: api.T(c.At), Count: c.Count, RetryAt: api.T(c.RetryAt)}
	}
	for _, r := range s.Records {
		out.Records = append(out.Records, api.CloudflareRecord{Hostname: r.Hostname, Site: r.Site, Domain: r.Domain})
	}
	out.Leftovers = leftoversOut(s.Leftovers)
	return out
}

func leftoversOut(ls []tunnel.Leftover) []api.CloudflareLeftover {
	out := make([]api.CloudflareLeftover, 0, len(ls))
	for _, l := range ls {
		out = append(out, api.CloudflareLeftover{Kind: l.Kind, Name: l.Name, Site: strPtr(l.Site), DashboardURL: l.DashboardURL})
	}
	return out
}

func publicHostOut(h tunnel.PublicHost) api.PublicHost {
	out := api.PublicHost{Hostname: h.Hostname, Domain: strPtr(h.Domain), State: h.State, CreatedAt: api.T(h.CreatedAt),
		CheckedAt: api.T(h.CheckedAt), Error: cfProblemOut(h.Error), HTTPSSettingsURL: strPtr(h.HTTPSSettingsURL), HTTPSTip: h.HTTPSTip,
		LiveTip: h.LiveTip}
	if c := h.CoveredBy; c != nil {
		out.CoveredBy = &api.CoveredBy{Name: c.Name, Wildcard: c.Wildcard, Type: c.Type, Content: c.Content, Proxied: c.Proxied,
			ThisTunnel: c.ThisTunnel, Tunnel: otherTunnelOut(c.Tunnel)}
	}
	if h.State == tunnel.HostConflict {
		out.Existing = []api.ExistingRecord{}
		for _, e := range h.Existing {
			x := api.ExistingRecord{Type: strPtr(e.Type), Content: strPtr(e.Content)}
			if e.Type != "" {
				p := e.Proxied
				x.Proxied = &p
			}
			out.Existing = append(out.Existing, x)
		}
		out.Confirm = strPtr(h.Confirm)
	}
	return out
}

func publicHostsOut(hs []tunnel.PublicHost) []api.PublicHost {
	out := make([]api.PublicHost, 0, len(hs))
	for _, h := range hs {
		out = append(out, publicHostOut(h))
	}
	return out
}

// ---- api.CloudflareBackend ----

func (b *backend) Cloudflare(context.Context) (api.Cloudflare, error) {
	return cloudflareOut(b.a.tun.Status()), nil
}

func (b *backend) cfStatus(s tunnel.Status, err error) (api.Cloudflare, error) {
	if err != nil {
		return api.Cloudflare{}, cfErr(err)
	}
	return cloudflareOut(s), nil
}

func (b *backend) ConnectCloudflare(ctx context.Context, req api.ConnectRequest) (api.Cloudflare, error) {
	return b.cfStatus(b.a.tun.Connect(ctx, tunnel.ConnectRequest{Domain: req.Domain, Site: req.Site, Hostname: req.Hostname}))
}

func (b *backend) CloudflareDiagnostics(ctx context.Context) (api.CloudflareDiagnostics, error) {
	return cfDiagnosticsOut(b.a.tun.Diagnose(ctx)), nil
}

func (b *backend) CancelCloudflareSignIn(ctx context.Context) (api.Cloudflare, error) {
	return b.cfStatus(b.a.tun.CancelSignIn(ctx))
}

func (b *backend) CloudflareToken(ctx context.Context, token string) (api.Cloudflare, error) {
	return b.cfStatus(b.a.tun.ConnectToken(ctx, token))
}

func (b *backend) RestartCloudflare(ctx context.Context) (api.Cloudflare, error) {
	return b.cfStatus(b.a.tun.Restart(ctx))
}

func (b *backend) UpdateCloudflare(ctx context.Context) (api.Cloudflare, error) {
	return b.cfStatus(b.a.tun.Update(ctx))
}

func (b *backend) DisconnectCloudflare(ctx context.Context) (api.DisconnectResult, error) {
	r, err := b.a.tun.Disconnect(ctx)
	if err != nil {
		return api.DisconnectResult{}, cfErr(err)
	}
	return api.DisconnectResult{Cloudflare: cloudflareOut(r.Status), Removed: append([]string{}, r.Removed...),
		Left: leftoversOut(r.Left), TunnelDeleted: r.TunnelDeleted}, nil
}

func (b *backend) DismissCloudflareLeftover(ctx context.Context, name string) error {
	if err := b.a.tun.DismissLeftover(ctx, name); err != nil {
		return cfErr(err)
	}
	return nil
}

func otherTunnelOut(t *tunnel.OtherTunnel) *api.OtherTunnel {
	if t == nil {
		return nil
	}
	return &api.OtherTunnel{ID: t.ID, Name: strPtr(t.Name), Service: strPtr(t.Service)}
}

func (b *backend) CloudflareRoutes(ctx context.Context) (api.CloudflareRoutes, error) {
	r, err := b.a.tun.Routes(ctx)
	if err != nil {
		return api.CloudflareRoutes{}, cfErr(err)
	}
	out := api.CloudflareRoutes{CheckedAt: api.T(r.CheckedAt), Tunnel: api.CloudflareTunnel{ID: r.TunnelID, Name: r.TunnelName},
		Names: []api.CloudflareRoute{}, Elsewhere: []api.CloudflareOther{}, Unreadable: []api.UnreadableDomain{}}
	for _, n := range r.Names {
		out.Names = append(out.Names, api.CloudflareRoute{Hostname: n.Hostname, Domain: n.Domain, Site: strPtr(n.Site),
			CreatedByNextServer: n.Ours, Missing: n.Missing})
	}
	for _, o := range r.Elsewhere {
		out.Elsewhere = append(out.Elsewhere, api.CloudflareOther{Hostname: o.Hostname, Domain: o.Domain, Type: o.Type,
			Content: o.Content, Wildcard: o.Wildcard, Tunnel: otherTunnelOut(o.Tunnel)})
	}
	for _, u := range r.Unreadable {
		out.Unreadable = append(out.Unreadable, api.UnreadableDomain{Domain: u.Domain, Message: u.Message})
	}
	return out, nil
}

func (b *backend) PublicHosts(ctx context.Context, site string) ([]api.PublicHost, error) {
	hs, err := b.a.tun.ReadPublicHosts(ctx, site)
	if err != nil {
		return nil, cfErr(err)
	}
	return publicHostsOut(hs), nil
}

func (b *backend) hostResult(h tunnel.PublicHost, err error) (api.PublicHost, error) {
	if err != nil {
		return api.PublicHost{}, cfErr(err)
	}
	return publicHostOut(h), nil
}

func (b *backend) MakePublic(ctx context.Context, site, hostname, confirm string) (api.PublicHost, error) {
	return b.hostResult(b.a.tun.MakePublic(ctx, site, hostname, confirm))
}

func (b *backend) RemovePublic(ctx context.Context, site, hostname string) (api.PublicHost, error) {
	return b.hostResult(b.a.tun.RemovePublic(ctx, site, hostname))
}

func (b *backend) CheckPublic(ctx context.Context, site, hostname string) (api.PublicHost, error) {
	return b.hostResult(b.a.tun.CheckPublic(ctx, site, hostname))
}

func (b *backend) PurgePublicCache(ctx context.Context, site, hostname string) error {
	if err := b.a.tun.PurgeHostCache(ctx, site, hostname); err != nil {
		return cfErr(err)
	}
	return nil
}
