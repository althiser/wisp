package tunnel

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// Where a name goes at Cloudflare right now (SPEC section 16). Everything
// here only reads: records are listed with the credential NextServer uses
// for that domain, other tunnels are read through the tunnel API of the
// tunnel's account. Any read may fail; the answer then says less, never
// an error.

// coverTTL is how long what answers for a name is remembered.
const coverTTL = time.Minute

// CoveredBy is the record that answers for a name NextServer has no
// record for: an exact record, or the closest wildcard above it.
type CoveredBy struct {
	// Name is the record's name: the hostname itself or "*.<parent>".
	Name     string
	Wildcard bool
	Type     string
	Content  string
	Proxied  bool
	// ThisTunnel: the record is a CNAME to NextServer's own tunnel.
	ThisTunnel bool
	// Tunnel is set when the record is a CNAME to another tunnel.
	Tunnel *OtherTunnel
}

// OtherTunnel is a Cloudflare tunnel that is not NextServer's. Name and
// Service are "" when they could not be read; Service is the ingress
// rule's service for the name (remotely-managed tunnels only).
type OtherTunnel struct {
	ID      string
	Name    string
	Service string
}

// coverCache remembers lookups (by hostname) and other tunnels (by ID).
type coverCache struct {
	mu      sync.Mutex
	hosts   map[string]coverEntry
	tunnels map[string]tunnelEntry
}

type coverEntry struct {
	at time.Time
	c  *CoveredBy
}

type tunnelEntry struct {
	at      time.Time
	info    TunnelInfo
	ingress []IngressRule
}

func (cc *coverCache) host(h string) (coverEntry, bool) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	e, ok := cc.hosts[h]
	return e, ok
}

func (cc *coverCache) setHost(h string, c *CoveredBy) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if cc.hosts == nil {
		cc.hosts = map[string]coverEntry{}
	}
	cc.hosts[h] = coverEntry{at: time.Now(), c: c}
}

// forget drops what was remembered about hostnames (their records
// changed).
func (cc *coverCache) forget(hosts ...string) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	for _, h := range hosts {
		delete(cc.hosts, h)
	}
}

func cloneCover(c *CoveredBy) *CoveredBy {
	if c == nil {
		return nil
	}
	x := *c
	if c.Tunnel != nil {
		t := *c.Tunnel
		x.Tunnel = &t
	}
	return &x
}

// parentName drops the first label ("a.b.c" -> "b.c"), "" for one label.
func parentName(h string) string {
	i := strings.IndexByte(h, '.')
	if i < 0 {
		return ""
	}
	return h[i+1:]
}

// tunnelTarget returns the tunnel ID of a CNAME to <id>.cfargotunnel.com.
func tunnelTarget(r DNSRecord) (string, bool) {
	if !strings.EqualFold(r.Type, "CNAME") {
		return "", false
	}
	t := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(r.Content), "."))
	if !strings.HasSuffix(t, tunnelSuffix) {
		return "", false
	}
	return strings.TrimSuffix(t, tunnelSuffix), true
}

// pickRecord chooses the record that answers for a name: a CNAME if
// there is one, else the first address record, else the first record.
func pickRecord(recs []DNSRecord) DNSRecord {
	for _, r := range recs {
		if strings.EqualFold(r.Type, "CNAME") {
			return r
		}
	}
	for _, r := range recs {
		if strings.EqualFold(r.Type, "A") || strings.EqualFold(r.Type, "AAAA") {
			return r
		}
	}
	return recs[0]
}

// hostMatches reports whether an ingress rule's hostname (possibly
// "*.example.com") matches name. A name that is itself a wildcard matches
// only the same pattern.
func hostMatches(pattern, name string) bool {
	pattern, name = normHost(pattern), normHost(name)
	if pattern == "" || pattern == "*" || pattern == name {
		return true
	}
	if strings.HasPrefix(pattern, "*.") && !strings.HasPrefix(name, "*.") {
		return strings.HasSuffix(name, pattern[1:])
	}
	return false
}

// ingressService returns the service of the first rule that matches name
// (rules with a path are skipped: they match only some requests).
func ingressService(rules []IngressRule, name string) string {
	for _, r := range rules {
		if r.Path != "" {
			continue
		}
		if hostMatches(r.Hostname, name) {
			return r.Service
		}
	}
	return ""
}

// describeTunnel reads another tunnel's name and, when Cloudflare manages
// its configuration, the service its rules send name to. Failures leave
// fields empty; answers are cached for coverTTL.
func (m *Manager) describeTunnel(ctx context.Context, api API, accountID, tunnelID, name string) *OtherTunnel {
	ot := &OtherTunnel{ID: tunnelID}
	if accountID == "" || api == nil {
		return ot
	}
	m.cover.mu.Lock()
	e, ok := m.cover.tunnels[tunnelID]
	m.cover.mu.Unlock()
	if !ok || time.Since(e.at) > coverTTL {
		e = tunnelEntry{at: time.Now()}
		info, err := api.Tunnel(ctx, accountID, tunnelID)
		if err != nil {
			m.log.Debug("read another tunnel", "tunnel", tunnelID, "err", err)
		} else {
			e.info = info
			if info.Remote {
				rules, err := api.TunnelIngress(ctx, accountID, tunnelID)
				if err != nil {
					m.log.Debug("read another tunnel's rules", "tunnel", tunnelID, "err", err)
				}
				e.ingress = rules
			}
		}
		m.cover.mu.Lock()
		if m.cover.tunnels == nil {
			m.cover.tunnels = map[string]tunnelEntry{}
		}
		m.cover.tunnels[tunnelID] = e
		m.cover.mu.Unlock()
	}
	ot.Name = e.info.Name
	ot.Service = ingressService(e.ingress, name)
	return ot
}

// lookupCover reads what answers for hostname in zone z: the exact
// record, else the closest wildcard up to the zone. known is false when
// the records could not be read.
func (m *Manager) lookupCover(ctx context.Context, c config, z zoneConf, hostname string) (cb *CoveredBy, known bool) {
	api, err := m.apiFor(ctx, z.ID)
	if err != nil {
		return nil, false
	}
	recs, err := api.Records(ctx, z.ID, hostname)
	if err != nil {
		m.log.Debug("read what answers for a name", "hostname", hostname, "err", err)
		return nil, false
	}
	name := hostname
	if len(recs) == 0 {
		for p := parentName(hostname); p != "" && (p == z.Name || strings.HasSuffix(p, "."+z.Name)); p = parentName(p) {
			wr, err := api.Records(ctx, z.ID, "*."+p)
			if err != nil {
				m.log.Debug("read a wildcard record", "name", "*."+p, "err", err)
				return nil, false
			}
			if len(wr) > 0 {
				recs, name = wr, "*."+p
				break
			}
			if p == z.Name {
				break
			}
		}
	}
	if len(recs) == 0 {
		return nil, true
	}
	r := pickRecord(recs)
	cb = &CoveredBy{Name: name, Wildcard: name != hostname, Type: strings.ToUpper(r.Type), Content: strings.TrimSuffix(r.Content, "."), Proxied: r.Proxied}
	if id, ok := tunnelTarget(r); ok {
		if strings.EqualFold(id, c.TunnelID) {
			cb.ThisTunnel = true
		} else {
			cb.Tunnel = m.describeTunnel(ctx, api, c.AccountID, id, hostname)
		}
	}
	return cb, true
}

// refreshCover reads, for each hostname that is under a connected domain
// and has no record of NextServer's, what answers for it, unless that was
// read less than coverTTL ago.
func (m *Manager) refreshCover(ctx context.Context, hostnames []string) {
	c := m.config()
	if c.Method == "" || c.TunnelID == "" {
		return
	}
	for _, h := range hostnames {
		h = normHost(h)
		if v := m.view(h); v.State != HostAvailable {
			continue
		}
		if e, ok := m.cover.host(h); ok && time.Since(e.at) < coverTTL {
			continue
		}
		z, ok := zoneFor(c, h)
		if !ok {
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		cb, known := m.lookupCover(lctx, c, z, h)
		cancel()
		if !known {
			// Keep what an earlier read said, but try again only after a
			// while.
			if e, ok := m.cover.host(h); ok {
				cb = e.c
			}
		}
		m.cover.setHost(h, cb)
	}
}

// ReadPublicHosts is PublicHosts for the site page: it first reads (at
// most once a minute per name) what answers at Cloudflare for each name
// NextServer has no record for, so the page can say where it goes.
func (m *Manager) ReadPublicHosts(ctx context.Context, site string) ([]PublicHost, error) {
	domains, err := m.siteDomains(ctx, site)
	if err != nil {
		return nil, err
	}
	m.refreshCover(ctx, domains)
	return m.PublicHosts(ctx, site)
}

// ---- names on this tunnel ----------------------------------------------------

// Routes is every name in the connected domains that goes to this
// tunnel, and the names that go elsewhere (wildcards and other tunnels).
type Routes struct {
	CheckedAt  time.Time
	TunnelID   string
	TunnelName string
	Names      []Route
	Elsewhere  []OtherRoute
	Unreadable []UnreadableDomain
}

// Route is a record whose content is this tunnel. Site is the site that
// has the name ("" if none); Ours marks a record NextServer created;
// Missing marks one NextServer created that Cloudflare no longer has.
type Route struct {
	Hostname string
	Domain   string
	Site     string
	Ours     bool
	Missing  bool
}

// OtherRoute is a wildcard record or a CNAME to another tunnel.
type OtherRoute struct {
	Hostname string
	Domain   string
	Type     string
	Content  string
	Wildcard bool
	Tunnel   *OtherTunnel
}

// UnreadableDomain is a connected domain whose records could not be read.
type UnreadableDomain struct {
	Domain  string
	Message string
}

// Routes lists the records in each connected domain that send names to
// this tunnel, NextServer's own records that are gone, and the names that
// go elsewhere. Read-only.
func (m *Manager) Routes(ctx context.Context) (Routes, error) {
	c := m.config()
	if c.Method == "" || c.TunnelID == "" {
		return Routes{}, invalidState("Cloudflare isn't connected.")
	}
	out := Routes{CheckedAt: time.Now().UTC(), TunnelID: c.TunnelID, TunnelName: c.TunnelName}
	hostSite := map[string]string{}
	if all, err := m.o.Sites.AllDomains(ctx); err == nil {
		for site, ds := range all {
			for _, d := range ds {
				hostSite[normHost(d)] = site
			}
		}
	}
	for _, z := range c.Zones {
		seen := map[string]bool{}
		api, err := m.apiFor(ctx, z.ID)
		var recs []DNSRecord
		if err == nil {
			recs, err = api.ZoneRecords(ctx, z.ID)
		}
		if err != nil {
			m.log.Info("list a domain's records", "zone", z.Name, "err", err)
			out.Unreadable = append(out.Unreadable, UnreadableDomain{Domain: z.Name,
				Message: "NextServer couldn't read the DNS records of " + z.Name + "."})
			for _, r := range c.Records {
				if r.ZoneID == z.ID {
					out.Names = append(out.Names, Route{Hostname: r.Hostname, Domain: z.Name, Site: r.Site, Ours: true})
				}
			}
			continue
		}
		for _, r := range recs {
			name := normHost(r.Name)
			id, toTunnel := tunnelTarget(r)
			switch {
			case toTunnel && strings.EqualFold(id, c.TunnelID):
				if seen[name] {
					continue
				}
				seen[name] = true
				rt := Route{Hostname: name, Domain: z.Name, Site: hostSite[name]}
				if own, ok := findRecord(c, name); ok {
					rt.Ours = true
					if rt.Site == "" {
						rt.Site = own.Site
					}
				}
				out.Names = append(out.Names, rt)
			case toTunnel || strings.HasPrefix(name, "*."):
				or := OtherRoute{Hostname: name, Domain: z.Name, Type: strings.ToUpper(r.Type),
					Content: strings.TrimSuffix(r.Content, "."), Wildcard: strings.HasPrefix(name, "*.")}
				if toTunnel {
					or.Tunnel = m.describeTunnel(ctx, api, c.AccountID, id, name)
				}
				out.Elsewhere = append(out.Elsewhere, or)
			}
		}
		for _, r := range c.Records {
			if r.ZoneID == z.ID && !seen[r.Hostname] {
				out.Names = append(out.Names, Route{Hostname: r.Hostname, Domain: z.Name, Site: r.Site, Ours: true, Missing: true})
			}
		}
	}
	sort.SliceStable(out.Names, func(i, j int) bool { return out.Names[i].Hostname < out.Names[j].Hostname })
	sort.SliceStable(out.Elsewhere, func(i, j int) bool { return out.Elsewhere[i].Hostname < out.Elsewhere[j].Hostname })
	return out, nil
}

// ownRecordGone reports whether NextServer's record for hostname is no
// longer at Cloudflare (it can then be created again). It is false when
// that can't be told.
func (m *Manager) ownRecordGone(ctx context.Context, c config, z zoneConf, hostname string) bool {
	api, err := m.apiFor(ctx, z.ID)
	if err != nil {
		return false
	}
	recs, err := api.Records(ctx, z.ID, hostname)
	if err != nil {
		return false
	}
	for _, r := range recs {
		if id, ok := tunnelTarget(r); ok && strings.EqualFold(id, c.TunnelID) {
			return false
		}
	}
	return true
}
