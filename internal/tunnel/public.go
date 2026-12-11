package tunnel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"
)

// unknownConfirm confirms replacing a record Cloudflare did not describe
// (browser sign-in when listing records through the certificate's token
// does not work).
const unknownConfirm = "unknown"

func normHost(h string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".") }

// zoneFor returns the connected zone hostname falls under (the longest
// match).
func zoneFor(c config, hostname string) (zoneConf, bool) {
	var best zoneConf
	for _, z := range c.Zones {
		if (hostname == z.Name || strings.HasSuffix(hostname, "."+z.Name)) && len(z.Name) > len(best.Name) {
			best = z
		}
	}
	return best, best.ID != ""
}

func findRecord(c config, hostname string) (record, bool) {
	for _, r := range c.Records {
		if r.Hostname == hostname {
			return r, true
		}
	}
	return record{}, false
}

// hostView is a hostname's PublicHost. The caller holds mu.
func (m *Manager) hostViewLocked(hostname string) PublicHost {
	c := m.cfg
	v := PublicHost{Hostname: hostname, State: HostNone}
	z, inZone := zoneFor(c, hostname)
	if inZone && c.TunnelID != "" {
		v.Domain, v.State = z.Name, HostAvailable
	}
	rec, own := findRecord(c, hostname)
	if own {
		v.Domain, v.State, v.CreatedAt = rec.Zone, HostPublic, rec.CreatedAt
		v.HTTPSSettingsURL = sslDashboard(c.AccountID, rec.Zone)
		v.HTTPSTip = true
		for _, r := range c.Records {
			if r.Zone == rec.Zone && (r.CreatedAt.Before(rec.CreatedAt) || (r.CreatedAt.Equal(rec.CreatedAt) && r.Hostname < rec.Hostname)) {
				v.HTTPSTip = false
			}
		}
	}
	if h := m.hosts[hostname]; h != nil && h.state == HostNone {
		// A sign-in started from this hostname ended without making it
		// public: its message stays until the hostname is under a domain.
		if !(inZone && c.TunnelID != "") && h.err != nil {
			e := *h.err
			v.Error = &e
		}
	} else if h != nil {
		v.State, v.CheckedAt = h.state, h.checkedAt
		if h.err != nil {
			e := *h.err
			v.Error = &e
		}
		if h.state == HostConflict {
			v.Existing = append([]ExistingRecord{}, h.existing...)
			v.Confirm = h.confirm
		}
		if !own && (h.state == HostPublic || h.state == HostChecking || h.state == HostUnreachable) {
			v.State = HostAvailable // the record went away
		}
		v.LiveTip = h.liveTip && v.State == HostPublic
	}
	if v.State == HostAvailable && (!inZone || c.TunnelID == "") {
		v.State = HostNone
	}
	if v.State == HostAvailable {
		if e, ok := m.cover.host(hostname); ok {
			v.CoveredBy = cloneCover(e.c)
		}
	}
	return v
}

// PublicHosts returns one PublicHost per domain of the site, in its order.
func (m *Manager) PublicHosts(ctx context.Context, site string) ([]PublicHost, error) {
	domains, err := m.siteDomains(ctx, site)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PublicHost, 0, len(domains))
	for _, d := range domains {
		out = append(out, m.hostViewLocked(normHost(d)))
	}
	return out, nil
}

func (m *Manager) siteDomains(ctx context.Context, site string) ([]string, error) {
	d, err := m.o.Sites.SiteDomains(ctx, site)
	if errors.Is(err, ErrNoSite) {
		return nil, &Error{Kind: KindNotFound, Message: "There's no site with that name."}
	}
	return d, err
}

// publishPublic sends a site's hostnames.
func (m *Manager) publishPublic(ctx context.Context, site string) {
	hosts, err := m.PublicHosts(ctx, site)
	if err != nil {
		return
	}
	m.mu.Lock()
	m.publishLocked(Event{Kind: EventPublic, Site: site, Hosts: hosts})
	m.mu.Unlock()
}

// publishAllPublic sends every site's hostnames (after the connected
// domains changed).
func (m *Manager) publishAllPublic(ctx context.Context) {
	all, err := m.o.Sites.AllDomains(ctx)
	if err != nil {
		return
	}
	for site, d := range all {
		if len(d) > 0 {
			m.publishPublic(ctx, site)
		}
	}
	m.publishStatus()
}

func (m *Manager) setHost(hostname string, fn func(h *hostRun)) {
	m.mu.Lock()
	h := m.hosts[hostname]
	if h == nil {
		h = &hostRun{}
		m.hosts[hostname] = h
	}
	fn(h)
	m.mu.Unlock()
}

func (m *Manager) view(hostname string) PublicHost {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hostViewLocked(hostname)
}

// confirmKey names a set of existing records, so a confirmation replaces
// exactly the records the user saw.
func confirmKey(recs []DNSRecord) string {
	ids := make([]string, 0, len(recs))
	for _, r := range recs {
		ids = append(ids, r.ID)
	}
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	return hex.EncodeToString(sum[:8])
}

// MakePublic creates the one proxied CNAME that puts hostname (one of the
// site's domains) on the internet through the tunnel. It never looks the
// name up in DNS first. A record of that name that already exists is never
// replaced unless confirm equals the key the conflict answer gave for
// exactly those records.
//
// With browser sign-in the record is created through the API with the
// domain's certificate token when that token can list the zone's records
// (the same call as with an API token); "cloudflared tunnel route dns" is
// the fallback when the API refuses the token. Before either, a cheap
// check (stored account IDs, the zone through the API) turns the common
// refusals into a specific sentence.
func (m *Manager) MakePublic(ctx context.Context, site, hostname, confirm string) (PublicHost, error) {
	hostname = normHost(hostname)
	domains, err := m.siteDomains(ctx, site)
	if err != nil {
		return PublicHost{}, err
	}
	if !containsHost(domains, hostname) {
		return PublicHost{}, &Error{Kind: KindNotFound, Message: "This site has no domain " + hostname + "."}
	}
	m.pubMu.Lock()
	defer m.pubMu.Unlock()
	c := m.config()
	if c.Method == "" || c.TunnelID == "" {
		return m.view(hostname), invalidState(hostname + " isn't under a domain connected to Cloudflare yet.")
	}
	z, ok := zoneFor(c, hostname)
	if !ok {
		return m.view(hostname), invalidState(hostname + " isn't under a domain connected to Cloudflare yet.")
	}
	if _, own := findRecord(c, hostname); own {
		if !m.ownRecordGone(ctx, c, z, hostname) {
			return m.view(hostname), invalidState("This name is already public.")
		}
		// NextServer's record is no longer at Cloudflare: route it again.
		m.log.Info("NextServer's record is missing at Cloudflare; creating it again", "hostname", hostname)
		if err := m.editConfig(ctx, func(c *config) {
			kept := c.Records[:0]
			for _, r := range c.Records {
				if r.Hostname != hostname {
					kept = append(kept, r)
				}
			}
			c.Records = kept
		}); err != nil {
			return m.view(hostname), err
		}
		c = m.config()
	}
	m.cover.forget(hostname)
	m.setHost(hostname, func(h *hostRun) { *h = hostRun{state: HostCreating} })
	m.publishPublic(ctx, site)
	failP := func(p *Problem, err error) (PublicHost, error) {
		m.log.Warn("make a hostname public", "hostname", hostname, "zone", z.Name, "problem", p.Code, "err", err)
		m.setHost(hostname, func(h *hostRun) { *h = hostRun{state: HostFailed, err: p} })
		m.publishPublic(ctx, site)
		return m.view(hostname), nil
	}
	fail := func(msg string, err error) (PublicHost, error) {
		return failP(&Problem{Code: ProblemRecord, Message: msg, Details: m.detailsOf(errText(err))}, err)
	}
	conflict := func(existing []ExistingRecord, key string) (PublicHost, error) {
		m.setHost(hostname, func(h *hostRun) { *h = hostRun{state: HostConflict, existing: existing, confirm: key} })
		m.publishPublic(ctx, site)
		return m.view(hostname), nil
	}
	refused := func(err error) (PublicHost, error) {
		f := classify(err)
		p := recordProblem(c.Method, z.Name, f)
		p.Details = m.detailsOf(f.Raw)
		return failP(p, err)
	}
	api, err := m.apiFor(ctx, z.ID)
	if err != nil {
		p := refusedProblem(c.Method, z.Name)
		p.Message = "NextServer couldn't read its Cloudflare sign-in for " + z.Name + ". Connect " + z.Name + " again in Settings, Internet."
		if c.Method == MethodToken {
			p.Message = "NextServer couldn't read its Cloudflare token. Disconnect and connect again in Settings, Internet."
		}
		p.Details = m.detailsOf(err.Error())
		return failP(p, err)
	}
	var inactive bool
	if c.Method == MethodSignIn {
		var p *Problem
		p, inactive, err = m.precheck(ctx, c, z, api)
		if p != nil {
			return failP(p, err)
		}
	}
	target := c.TunnelID + ".cfargotunnel.com"
	existing, listErr := api.Records(ctx, z.ID, hostname)
	if listErr != nil && c.Method == MethodToken {
		return refused(listErr)
	}
	if listErr != nil {
		m.log.Info("the sign-in token can't list DNS records; using cloudflared", "zone", z.Name, "err", listErr)
	}
	var cf string
	if c.Method == MethodSignIn {
		inst, ok := m.o.Tools.InstalledCloudflared(c.Version)
		if !ok {
			return fail("Wait until the Cloudflare client is installed, then try again.", errors.New("cloudflared not installed"))
		}
		cf = inst.Exe
	}
	rec := record{Hostname: hostname, Site: site, ZoneID: z.ID, Zone: z.Name, CreatedAt: time.Now().UTC()}
	// routeDNS runs cloudflared; done is true when it ended the call.
	routeDNS := func(overwrite bool) (h PublicHost, err error, done bool) {
		rerr := m.cliRouteDNS(ctx, cf, z.ID, c.TunnelID, hostname, overwrite)
		if errors.Is(rerr, errRecordExists) {
			h, err = conflict([]ExistingRecord{}, unknownConfirm)
			return h, err, true
		}
		if rerr != nil {
			h, err = failP(m.routeProblem(ctx, c, z, cf, rerr, inactive), rerr)
			return h, err, true
		}
		return PublicHost{}, nil, false
	}
	switch {
	case listErr == nil:
		// Filter strictly to address/alias records (A, AAAA, CNAME) so MX,
		// TXT, CAA, NS, etc. at a zone apex are never shown or deleted.
		filtered := existing[:0]
		for _, r := range existing {
			if isHostRecord(r.Type) {
				filtered = append(filtered, r)
			}
		}
		existing = filtered
		if len(existing) == 1 && strings.EqualFold(existing[0].Type, "CNAME") &&
			strings.EqualFold(strings.TrimSuffix(existing[0].Content, "."), target) && existing[0].Proxied {
			rec.RecordID = existing[0].ID
			break
		}
		if len(existing) > 0 {
			key := confirmKey(existing)
			if confirm != key {
				ex := make([]ExistingRecord, 0, len(existing))
				for _, r := range existing {
					ex = append(ex, ExistingRecord{Type: r.Type, Content: r.Content, Proxied: r.Proxied})
				}
				return conflict(ex, key)
			}
			for _, r := range existing {
				if err := api.DeleteRecord(ctx, z.ID, r.ID); err != nil && !isNotFound(err) {
					f := classify(err)
					p := recordProblem(c.Method, z.Name, f)
					if p.Code == ProblemRecord {
						p.Message = "NextServer couldn't remove the old record. Remove it in Cloudflare, then try again."
					}
					p.Details = m.detailsOf(f.Raw)
					return failP(p, err)
				}
				m.log.Info("replaced a DNS record after confirmation", "hostname", hostname, "type", r.Type)
			}
		}
		r, err := api.CreateCNAME(ctx, z.ID, hostname, target)
		if err == nil {
			rec.RecordID = r.ID
			break
		}
		if c.Method == MethodToken || !errors.Is(err, ErrPermission) {
			if classify(err).Kind == failExists {
				return conflict([]ExistingRecord{}, unknownConfirm)
			}
			return refused(err)
		}
		// The sign-in token may read records but not create them through
		// the API: cloudflared's documented way.
		m.log.Info("the sign-in token can't create the record through the API; using cloudflared", "zone", z.Name, "err", err)
		if h, e, done := routeDNS(false); done {
			return h, e
		}
		rec.RecordID = m.lookupOwnRecord(ctx, api, z.ID, hostname, target)
	default:
		// Browser sign-in, and the certificate's token cannot list records:
		// cloudflared refuses to replace a record unless told to.
		if h, e, done := routeDNS(confirm == unknownConfirm); done {
			return h, e
		}
	}
	if err := m.editConfig(ctx, func(c *config) { c.Records = append(c.Records, rec) }); err != nil {
		return fail("NextServer couldn't save the record.", err)
	}
	m.log.Info("made a hostname public", "site", site, "hostname", hostname)
	m.publishStatus()
	m.startCheck(site, hostname, true)
	return m.view(hostname), nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// zoneAccount is the account a connected domain's certificate is for:
// recorded at sign-in, or (settings saved before that) read from the
// stored certificate.
func (m *Manager) zoneAccount(ctx context.Context, z zoneConf) string {
	if z.AccountID != "" {
		return z.AccountID
	}
	b, err := m.loadSecret(ctx, certKey(z.ID))
	if err != nil {
		return ""
	}
	cert, err := parseCert(b)
	if err != nil {
		return ""
	}
	return cert.AccountID
}

// precheck runs before a record is created with browser sign-in: the
// domain's certificate must be for the tunnel's account, and its token
// must still be accepted for the zone. It never blocks on a check that
// could not be made. inactive reports a zone Cloudflare calls not active.
func (m *Manager) precheck(ctx context.Context, c config, z zoneConf, api API) (p *Problem, inactive bool, err error) {
	if acct := m.zoneAccount(ctx, z); acct != "" && c.AccountID != "" && acct != c.AccountID {
		p := otherAccountProblem(z.Name)
		p.Details = "tunnel account " + mask(c.AccountID) + ", the certificate of " + z.Name + " is for account " + mask(acct)
		return p, false, errors.New("the domain's certificate is for another account")
	}
	zone, err := api.Zone(ctx, z.ID)
	if err != nil {
		f := classify(err)
		switch f.Kind {
		case failAuth, failNetwork, failRate:
			p := recordProblem(MethodSignIn, z.Name, f)
			p.Details = m.detailsOf("reading the domain with its sign-in: " + f.Raw)
			return p, false, err
		}
		m.log.Info("check the domain before creating its record", "zone", z.Name, "err", err)
		return nil, false, nil
	}
	if zone.AccountID != "" && c.AccountID != "" && zone.AccountID != c.AccountID {
		p := otherAccountProblem(z.Name)
		p.Details = "tunnel account " + mask(c.AccountID) + ", " + z.Name + " is in account " + mask(zone.AccountID)
		return p, false, errors.New("the domain is in another account")
	}
	return nil, zone.Status != "" && zone.Status != "active", nil
}

// routeProblem explains a failed "tunnel route dns". An authentication
// error is narrowed down by asking cloudflared, with the same certificate,
// whether it sees the tunnel: if not, and the certificate that created
// the tunnel does, the domain is in another account; if neither does, the
// tunnel is gone.
func (m *Manager) routeProblem(ctx context.Context, c config, z zoneConf, cf string, err error, inactive bool) *Problem {
	f := classify(err)
	if inactive && f.Kind != failNetwork && f.Kind != failRate {
		f.Kind = failInactive
	}
	p := recordProblem(MethodSignIn, z.Name, f)
	details := []string{"cloudflared tunnel route dns: " + f.Raw}
	if f.Kind == failAuth {
		with := "cloudflared tunnel list with the sign-in of " + z.Name + ": "
		seen, lerr := m.cliSeesTunnel(ctx, cf, z.ID, c.TunnelID)
		switch {
		case lerr != nil:
			details = append(details, with+classify(lerr).Raw)
		case seen:
			details = append(details, with+"sees the tunnel")
		default:
			details = append(details, with+"does not see the tunnel")
			p = tunnelGoneProblem()
			if tz := c.tunnelZone(); tz.ID != "" && tz.ID != z.ID {
				if seen2, err2 := m.cliSeesTunnel(ctx, cf, tz.ID, c.TunnelID); err2 == nil && seen2 {
					details = append(details, "the sign-in of "+tz.Name+" sees the tunnel")
					p = otherAccountProblem(z.Name)
				}
			}
		}
	}
	p.Details = m.detailsOf(details...)
	return p
}

func containsHost(domains []string, h string) bool {
	for _, d := range domains {
		if normHost(d) == h {
			return true
		}
	}
	return false
}

// lookupOwnRecord finds the ID of the CNAME just created for hostname
// (pointing at this tunnel), "" if Cloudflare will not say.
func (m *Manager) lookupOwnRecord(ctx context.Context, api API, zoneID, hostname, target string) string {
	recs, err := api.Records(ctx, zoneID, hostname)
	if err != nil {
		return ""
	}
	for _, r := range recs {
		if strings.EqualFold(r.Type, "CNAME") && strings.EqualFold(strings.TrimSuffix(r.Content, "."), target) {
			return r.ID
		}
	}
	return ""
}

// removeRecord deletes a record NextServer created: by its stored ID, or
// when none was stored the CNAME of that name pointing at this tunnel.
// Nothing else is ever deleted. A record already gone is a success.
func (m *Manager) removeRecord(ctx context.Context, c config, r record) error {
	api, err := m.apiFor(ctx, r.ZoneID)
	if err != nil {
		return err
	}
	id := r.RecordID
	if id == "" {
		recs, err := api.Records(ctx, r.ZoneID, r.Hostname)
		if err != nil {
			return err
		}
		target := c.TunnelID + ".cfargotunnel.com"
		for _, x := range recs {
			if strings.EqualFold(x.Type, "CNAME") && strings.EqualFold(strings.TrimSuffix(x.Content, "."), target) {
				id = x.ID
			}
		}
		if id == "" {
			return nil // nothing of ours is there
		}
	}
	if err := api.DeleteRecord(ctx, r.ZoneID, id); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

// RemovePublic removes the record NextServer created for one of the
// site's hostnames. A failed removal keeps the record as a leftover with
// a link to the zone's DNS page.
func (m *Manager) RemovePublic(ctx context.Context, site, hostname string) (PublicHost, error) {
	hostname = normHost(hostname)
	if _, err := m.siteDomains(ctx, site); err != nil {
		return PublicHost{}, err
	}
	m.pubMu.Lock()
	defer m.pubMu.Unlock()
	c := m.config()
	rec, own := findRecord(c, hostname)
	if !own || rec.Site != site {
		m.mu.Lock()
		h := m.hosts[hostname]
		if h != nil && (h.state == HostConflict || h.state == HostFailed || h.state == HostNone) {
			delete(m.hosts, hostname)
			m.mu.Unlock()
			m.publishPublic(ctx, site)
			return m.view(hostname), nil
		}
		m.mu.Unlock()
		return m.view(hostname), invalidState("NextServer didn't make this name public.")
	}
	m.setHost(hostname, func(h *hostRun) {
		if h.cancel != nil {
			h.cancel()
		}
		*h = hostRun{state: HostRemoving}
	})
	m.publishPublic(ctx, site)
	m.dropRecords(ctx, c, []record{rec})
	m.publishPublic(ctx, site)
	return m.view(hostname), nil
}

// dropRecords removes records at Cloudflare and forgets them; failures
// become leftovers. The caller holds pubMu.
func (m *Manager) dropRecords(ctx context.Context, c config, recs []record) {
	if len(recs) == 0 {
		return
	}
	var left []leftover
	gone := map[string]bool{}
	for _, r := range recs {
		gone[r.Hostname] = true
		if err := m.removeRecord(ctx, c, r); err != nil {
			m.log.Warn("remove a DNS record", "hostname", r.Hostname, "err", err)
			left = append(left, leftover{Kind: LeftoverRecord, Name: r.Hostname, Site: r.Site, DashboardURL: dnsDashboard(c.AccountID, r.Zone), At: time.Now().UTC()})
			continue
		}
		m.log.Info("removed a DNS record", "site", r.Site, "hostname", r.Hostname)
	}
	err := m.editConfig(ctx, func(c *config) {
		kept := c.Records[:0]
		for _, r := range c.Records {
			if !gone[r.Hostname] {
				kept = append(kept, r)
			}
		}
		c.Records = kept
		c.Leftovers = append(c.Leftovers, left...)
	})
	if err != nil {
		m.log.Warn("save the DNS records", "err", err)
	}
	for h := range gone {
		m.cover.forget(h)
	}
	m.mu.Lock()
	for h := range gone {
		if hr := m.hosts[h]; hr != nil && hr.cancel != nil {
			hr.cancel()
		}
		delete(m.hosts, h)
	}
	m.mu.Unlock()
	m.publishStatus()
}

// CheckPublic checks a public hostname again.
func (m *Manager) CheckPublic(ctx context.Context, site, hostname string) (PublicHost, error) {
	hostname = normHost(hostname)
	if _, err := m.siteDomains(ctx, site); err != nil {
		return PublicHost{}, err
	}
	rec, own := findRecord(m.config(), hostname)
	if !own || rec.Site != site {
		return m.view(hostname), invalidState("NextServer didn't make this name public.")
	}
	v := m.view(hostname)
	if v.State == HostChecking || v.State == HostRemoving {
		return v, invalidState("Wait for the check that is running.")
	}
	m.startCheck(site, hostname, v.State != HostPublic)
	return m.view(hostname), nil
}

// PurgeHostCache purges Cloudflare's edge cache for one hostname of a site
// (using Cloudflare's Purge by Hostname API so other subdomains in the same
// zone are unaffected).
func (m *Manager) PurgeHostCache(ctx context.Context, site, hostname string) error {
	hostname = normHost(hostname)
	domains, err := m.siteDomains(ctx, site)
	if err != nil {
		return err
	}
	if !containsHost(domains, hostname) {
		return &Error{Kind: KindNotFound, Message: "This site has no domain " + hostname + "."}
	}
	c := m.config()
	if c.Method == "" || c.TunnelID == "" {
		return invalidState(hostname + " isn't under a domain connected to Cloudflare yet.")
	}
	z, ok := zoneFor(c, hostname)
	if !ok {
		return invalidState(hostname + " isn't under a domain connected to Cloudflare yet.")
	}
	api, err := m.apiFor(ctx, z.ID)
	if err != nil {
		if c.Method == MethodToken {
			return &Error{Kind: KindCloudflare, Message: "NextServer couldn't read its Cloudflare token. Reconnect in Settings → Internet."}
		}
		return &Error{Kind: KindCloudflare, Message: "NextServer couldn't read its Cloudflare sign-in for " + z.Name + ". Reconnect in Settings → Internet."}
	}
	if err := api.PurgeCache(ctx, z.ID, []string{hostname}); err != nil {
		m.log.Warn("purge Cloudflare cache", "site", site, "hostname", hostname, "zone", z.Name, "err", err)
		if errors.Is(err, ErrPermission) {
			if c.Method == MethodSignIn {
				return &Error{Kind: KindCloudflare, Message: "Cloudflare browser sign-in doesn't include Cache Purge permission. Connect with an API token that includes Zone → Cache Purge: Purge (Settings → Internet), or purge the cache in Cloudflare's dashboard."}
			}
			return &Error{Kind: KindCloudflare, Message: "Your Cloudflare API token doesn't have Cache Purge permission. Add Zone → Cache Purge: Purge to the token in Cloudflare, then reconnect in Settings → Internet."}
		}
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == 429 {
			return &Error{Kind: KindCloudflare, Message: "Cloudflare rate-limited the cache purge (Free plans allow 5 hostname purges per minute). Wait a moment and try again."}
		}
		return &Error{Kind: KindCloudflare, Message: "Cloudflare couldn't purge the cache for " + hostname + ": " + err.Error()}
	}
	m.log.Info("purged Cloudflare cache for hostname", "site", site, "hostname", hostname, "zone", z.Name)
	return nil
}

// startCheck checks, in the background and only after the record exists,
// that hostname answers through the tunnel: through Cloudflare's public
// resolver over HTTPS, never the PC's resolver (a lookup before the record
// existed can be cached as "not found" for up to 30 minutes, spike S4).
func (m *Manager) startCheck(site, hostname string, first bool) {
	ctx, cancel := context.WithCancel(m.bgCtx)
	m.setHost(hostname, func(h *hostRun) {
		if h.cancel != nil {
			h.cancel()
		}
		*h = hostRun{state: HostChecking, cancel: cancel, first: first}
	})
	m.publishPublic(ctx, site)
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		defer cancel()
		c := m.config()
		zone := ""
		if rec, ok := findRecord(c, hostname); ok {
			zone = rec.Zone
		} else if z, ok := zoneFor(c, hostname); ok {
			zone = z.Name
		}
		deep := isDeepSubdomain(hostname, zone)
		tlsFails := 0
		deadline := time.Now().Add(m.o.CheckFor)
		wait := m.o.CheckDelay
		var last error
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			cctx, ccancel := context.WithTimeout(ctx, 20*time.Second)
			last = m.o.Checker.Check(cctx, hostname)
			ccancel()
			if ctx.Err() != nil {
				return
			}
			if last == nil {
				m.finishCheck(site, hostname, cancel, HostPublic, nil)
				return
			}
			if deep && isTLSError(last) {
				tlsFails++
			} else {
				tlsFails = 0
			}
			if time.Now().After(deadline) || (deep && tlsFails >= 2) {
				m.log.Info("public hostname not answering yet", "hostname", hostname, "err", last)
				m.finishCheck(site, hostname, cancel, HostUnreachable, checkProblemFor(last, hostname, zone))
				return
			}
			wait = m.o.CheckEvery
		}
	}()
}

func (m *Manager) finishCheck(site, hostname string, cancel context.CancelFunc, state string, p *Problem) {
	m.mu.Lock()
	h := m.hosts[hostname]
	if h == nil || h.state != HostChecking {
		m.mu.Unlock()
		return
	}
	h.state, h.err, h.checkedAt, h.cancel = state, p, time.Now().UTC(), nil
	h.liveTip = state == HostPublic && h.first
	m.mu.Unlock()
	m.publishPublic(m.bgCtx, site)
	m.publishStatus()
}

// SiteChanged is called after a site's domains changed: records of
// hostnames the site no longer has are removed (in the background).
func (m *Manager) SiteChanged(site string, domains []string) {
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		m.pruneSite(m.bgCtx, site, domains, true)
	}()
}

// SiteDeleted is called after a site was deleted: its records are removed
// (in the background).
func (m *Manager) SiteDeleted(site string) {
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		m.pruneSite(m.bgCtx, site, nil, false)
	}()
}

func (m *Manager) pruneSite(ctx context.Context, site string, domains []string, publish bool) {
	m.pubMu.Lock()
	c := m.config()
	var drop []record
	for _, r := range c.Records {
		if r.Site == site && !containsHost(domains, r.Hostname) {
			drop = append(drop, r)
		}
	}
	m.mu.Lock()
	for h := range m.hosts {
		if !containsHost(domains, h) {
			if _, own := findRecord(c, h); !own {
				delete(m.hosts, h)
			}
		}
	}
	m.mu.Unlock()
	m.dropRecords(ctx, c, drop)
	m.pubMu.Unlock()
	if publish {
		m.publishPublic(ctx, site)
	}
}

// reconcile removes records of hostnames that no site has any more.
func (m *Manager) reconcile(ctx context.Context) {
	all, err := m.o.Sites.AllDomains(ctx)
	if err != nil {
		m.log.Warn("check the public hostnames against the sites", "err", err)
		return
	}
	m.pubMu.Lock()
	defer m.pubMu.Unlock()
	c := m.config()
	var drop []record
	for _, r := range c.Records {
		d, ok := all[r.Site]
		if !ok || !containsHost(d, r.Hostname) {
			drop = append(drop, r)
		}
	}
	m.dropRecords(ctx, c, drop)
}
