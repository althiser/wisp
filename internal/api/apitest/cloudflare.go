package apitest

import (
	"context"
	"slices"
	"strings"
	"time"

	"nextserver/internal/api"
)

// fcf is the fake Cloudflare connection: off until a token or a sign-in
// (which completes at once in the fake) connects example.com.
type fcf struct {
	c       api.Cloudflare
	records map[string]string // hostname -> site
	checks  map[string]string // hostname -> state for hostnames being made public
}

func (f *Fake) cfLocked() api.Cloudflare {
	if f.cf == nil {
		f.cf = &fcf{records: map[string]string{}, checks: map[string]string{}, c: api.Cloudflare{
			State: "off", PinnedVersion: "2026.11.0", Target: "http://127.0.0.1:80",
		}}
	}
	c := f.cf.c
	c.Target = "http://127.0.0.1:" + itoa(f.settings.ProxyPort)
	c.Records = []api.CloudflareRecord{}
	for h, s := range f.cf.records {
		c.Records = append(c.Records, api.CloudflareRecord{Hostname: h, Site: s, Domain: "example.com"})
	}
	slices.SortFunc(c.Records, func(a, b api.CloudflareRecord) int { return strings.Compare(a.Hostname, b.Hostname) })
	c.Domains = slices.Clone(c.Domains)
	c.Leftovers = slices.Clone(c.Leftovers)
	return c
}

func (f *Fake) emitCloudflareLocked() { f.emitLocked(api.EventCloudflare, f.cfLocked()) }

func (f *Fake) connectLocked(method string) {
	f.cfLocked()
	m, v := method, "2026.11.0"
	n := 4
	f.cf.c.State, f.cf.c.Method, f.cf.c.Version, f.cf.c.Connections = "connected", &m, &v, &n
	f.cf.c.Tunnel = &api.CloudflareTunnel{ID: "6f1c0e9a-0000-4000-8000-000000000001", Name: "nextserver-fake-1a2b"}
	f.cf.c.Domains = []api.CloudflareDomain{{Name: "example.com", AddedAt: api.T(time.Now())}}
	f.cf.c.SignIn, f.cf.c.Error, f.cf.c.ConnectedAt = nil, nil, api.T(time.Now())
}

// Cloudflare implements api.Backend.
func (f *Fake) Cloudflare(context.Context) (api.Cloudflare, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfLocked(), nil
}

// CloudflareDiagnostics implements api.Backend: a fixed report.
func (f *Fake) CloudflareDiagnostics(context.Context) (api.CloudflareDiagnostics, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.cfLocked()
	d := api.CloudflareDiagnostics{CheckedAt: api.T(time.Now()), Method: c.Method, State: c.State, Version: c.Version,
		Connections: c.Connections, Domains: []api.CloudflareDomainCheck{}, LogFile: `C:\NextServer\logs\cloudflare\tunnel.log`}
	yes := api.CloudflareCheck{Result: "yes"}
	text := "NextServer Cloudflare check\nConnector: " + c.State + "\n"
	if c.Tunnel != nil {
		id, acct := c.Tunnel.ID, "3b8f1d…"
		d.TunnelID, d.TunnelAccountID = &id, &acct
		for _, z := range c.Domains {
			zid := "zone01…"
			d.Domains = append(d.Domains, api.CloudflareDomainCheck{Name: z.Name, ZoneID: zid, CertAccountID: &acct, ZoneAccountID: &acct,
				SameAccount: yes, ReadZone: yes, ListRecords: yes, EditRecords: yes, SeesTunnel: yes})
			text += "Domain " + z.Name + "\n  Can see the tunnel: yes\n"
		}
	}
	d.Text = text
	return d, nil
}

// ConnectCloudflare implements api.Backend: the fake's sign-in shows a link
// and completes on the next call of ConnectCloudflare.
func (f *Fake) ConnectCloudflare(_ context.Context, req api.ConnectRequest) (api.Cloudflare, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.cfLocked()
	switch {
	case c.State == "signing_in":
		f.connectLocked("signin")
	case c.Method == nil && (c.State == "off" || c.State == "failed"):
		u := "https://dash.cloudflare.com/argotunnel?aud=&callback=https%3A%2F%2Flogin.cloudflareaccess.org%2Ffake"
		now := time.Now()
		f.cf.c.State = "signing_in"
		f.cf.c.SignIn = &api.CloudflareSignIn{URL: &u, StartedAt: api.T(now), ExpiresAt: api.T(now.Add(10 * time.Minute))}
	default:
		return c, api.ErrInvalidState("Wait until NextServer has finished connecting.")
	}
	f.emitCloudflareLocked()
	return f.cfLocked(), nil
}

// CancelCloudflareSignIn implements api.Backend.
func (f *Fake) CancelCloudflareSignIn(context.Context) (api.Cloudflare, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cfLocked().SignIn == nil {
		return f.cfLocked(), api.ErrInvalidState("No sign-in is running.")
	}
	f.cf.c.SignIn = nil
	if f.cf.c.State == "signing_in" {
		f.cf.c.State = "off"
	}
	f.emitCloudflareLocked()
	return f.cfLocked(), nil
}

// CloudflareToken implements api.Backend: a token containing "bad" lacks
// DNS: Edit, "down" makes Cloudflare unreachable; anything else connects.
func (f *Fake) CloudflareToken(_ context.Context, token string) (api.Cloudflare, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.cfLocked()
	if c.Method != nil {
		return c, api.ErrInvalidState("Disconnect Cloudflare first.")
	}
	switch {
	case strings.Contains(token, "bad"):
		return c, api.ErrInvalidInput("token", "This token can't change DNS records. Give it DNS: Edit.")
	case strings.Contains(token, "down"):
		return c, api.ErrCloudflare("NextServer can't reach Cloudflare. Check the internet connection and try again.")
	}
	f.connectLocked("token")
	f.emitCloudflareLocked()
	return f.cfLocked(), nil
}

// RestartCloudflare implements api.Backend.
func (f *Fake) RestartCloudflare(context.Context) (api.Cloudflare, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cfLocked().Tunnel == nil {
		return f.cfLocked(), api.ErrInvalidState("There's no tunnel to restart.")
	}
	f.cf.c.State, f.cf.c.Crash, f.cf.c.Restarts = "connected", nil, 0
	f.emitCloudflareLocked()
	return f.cfLocked(), nil
}

// UpdateCloudflare implements api.Backend.
func (f *Fake) UpdateCloudflare(context.Context) (api.Cloudflare, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.cfLocked().UpdateAvailable {
		return f.cfLocked(), api.ErrInvalidState("The Cloudflare client is up to date.")
	}
	return f.cfLocked(), nil
}

// DisconnectCloudflare implements api.Backend.
func (f *Fake) DisconnectCloudflare(context.Context) (api.DisconnectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.cfLocked()
	if c.Method == nil {
		return api.DisconnectResult{Cloudflare: c}, api.ErrInvalidState("Cloudflare isn't connected.")
	}
	res := api.DisconnectResult{Removed: []string{}, Left: []api.CloudflareLeftover{}, TunnelDeleted: true}
	for _, r := range c.Records {
		res.Removed = append(res.Removed, r.Hostname)
	}
	f.cf.records, f.cf.checks = map[string]string{}, map[string]string{}
	f.cf.c = api.Cloudflare{State: "off", PinnedVersion: c.PinnedVersion, Leftovers: c.Leftovers}
	f.emitCloudflareLocked()
	res.Cloudflare = f.cfLocked()
	return res, nil
}

// DismissCloudflareLeftover implements api.Backend.
func (f *Fake) DismissCloudflareLeftover(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfLocked()
	i := slices.IndexFunc(f.cf.c.Leftovers, func(l api.CloudflareLeftover) bool { return l.Name == name })
	if i < 0 {
		return api.ErrNotFound("There's nothing by that name to remove.")
	}
	f.cf.c.Leftovers = slices.Delete(f.cf.c.Leftovers, i, i+1)
	f.emitCloudflareLocked()
	return nil
}

func (f *Fake) hostLocked(site, h string) api.PublicHost {
	c := f.cfLocked()
	out := api.PublicHost{Hostname: h, State: "none"}
	if c.Method != nil && (h == "example.com" || strings.HasSuffix(h, ".example.com")) {
		d := "example.com"
		out.Domain, out.State = &d, "available"
	}
	if f.cf.records[h] == site {
		out.State = "public"
	}
	if st := f.cf.checks[h]; st == "conflict" {
		t, content, proxied, key := "A", "203.0.113.7", false, "k1"
		out.State, out.Existing, out.Confirm = st, []api.ExistingRecord{{Type: &t, Content: &content, Proxied: &proxied}}, &key
	}
	return out
}

func (f *Fake) publicLocked(site string) ([]api.PublicHost, error) {
	s, ok := f.sites[site]
	if !ok {
		return nil, api.ErrSiteNotFound()
	}
	out := []api.PublicHost{}
	for _, d := range s.site.Domains {
		out = append(out, f.hostLocked(site, d))
	}
	return out, nil
}

func (f *Fake) emitPublicLocked(site string) {
	if hs, err := f.publicLocked(site); err == nil {
		f.emitLocked(api.EventPublic, api.PublicEvent{Site: site, Hostnames: hs})
	}
}

// PublicHosts implements api.Backend.
func (f *Fake) PublicHosts(_ context.Context, site string) ([]api.PublicHost, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.publicLocked(site)
}

// MakePublic implements api.Backend: a hostname starting with "taken."
// has an existing A record and needs confirm "k1".
func (f *Fake) MakePublic(_ context.Context, site, h, confirm string) (api.PublicHost, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sites[site]
	if !ok {
		return api.PublicHost{}, api.ErrSiteNotFound()
	}
	if !slices.Contains(s.site.Domains, h) {
		return api.PublicHost{}, api.ErrNotFound("This site has no domain " + h + ".")
	}
	cur := f.hostLocked(site, h)
	if cur.State == "none" || cur.State == "public" {
		return cur, api.ErrInvalidState("This name can't be made public.")
	}
	if strings.HasPrefix(h, "taken.") && confirm != "k1" {
		f.cf.checks[h] = "conflict"
		f.emitPublicLocked(site)
		return f.hostLocked(site, h), nil
	}
	delete(f.cf.checks, h)
	f.cf.records[h] = site
	f.emitPublicLocked(site)
	f.emitCloudflareLocked()
	return f.hostLocked(site, h), nil
}

// RemovePublic implements api.Backend.
func (f *Fake) RemovePublic(_ context.Context, site, h string) (api.PublicHost, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sites[site]; !ok {
		return api.PublicHost{}, api.ErrSiteNotFound()
	}
	if f.cfLocked(); f.cf.records[h] != site {
		return f.hostLocked(site, h), api.ErrInvalidState("NextServer didn't make this name public.")
	}
	delete(f.cf.records, h)
	f.emitPublicLocked(site)
	f.emitCloudflareLocked()
	return f.hostLocked(site, h), nil
}

// CheckPublic implements api.Backend.
func (f *Fake) CheckPublic(_ context.Context, site, h string) (api.PublicHost, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sites[site]; !ok {
		return api.PublicHost{}, api.ErrSiteNotFound()
	}
	if f.cfLocked(); f.cf.records[h] != site {
		return f.hostLocked(site, h), api.ErrInvalidState("NextServer didn't make this name public.")
	}
	return f.hostLocked(site, h), nil
}

func (f *Fake) PurgePublicCache(_ context.Context, site, hostname string) error {
	h := strings.ToLower(strings.TrimSpace(hostname))
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.sites[site]
	if !ok {
		return api.ErrSiteNotFound()
	}
	found := false
	for _, d := range st.site.Domains {
		if strings.EqualFold(d, h) {
			found = true
			break
		}
	}
	if !found {
		return api.ErrNotFound("This site has no domain " + h + ".")
	}
	if f.cfLocked(); f.cf.records[h] != site {
		return api.ErrInvalidState(h + " isn't under a domain connected to Cloudflare yet.")
	}
	return nil
}

// CloudflareRoutes implements api.Backend: NextServer's records, plus one
// wildcard to another tunnel.
func (f *Fake) CloudflareRoutes(context.Context) (api.CloudflareRoutes, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.cfLocked()
	if c.Method == nil || c.Tunnel == nil {
		return api.CloudflareRoutes{}, api.ErrInvalidState("Cloudflare isn't connected.")
	}
	out := api.CloudflareRoutes{CheckedAt: api.T(time.Now()), Tunnel: *c.Tunnel, Names: []api.CloudflareRoute{}, Unreadable: []api.UnreadableDomain{}}
	for _, r := range c.Records {
		site := r.Site
		out.Names = append(out.Names, api.CloudflareRoute{Hostname: r.Hostname, Domain: r.Domain, Site: &site, CreatedByNextServer: true})
	}
	name := "ARO-01 Server"
	out.Elsewhere = []api.CloudflareOther{{Hostname: "*.example.com", Domain: "example.com", Type: "CNAME",
		Content: "0b5e7c1a-9d3f-4e2a-8b6c-1f2e3d4c5b6a.cfargotunnel.com", Wildcard: true,
		Tunnel: &api.OtherTunnel{ID: "0b5e7c1a-9d3f-4e2a-8b6c-1f2e3d4c5b6a", Name: &name}}}
	return out, nil
}
