package tunnel

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Moving a hostname from another Cloudflare tunnel to NextServer's and
// back (SPEC section 14, "Switch over", step 5; Switch back). Only a
// domain NextServer is connected to is touched, so NextServer is signed in
// to the account that holds the record.

const tunnelSuffix = ".cfargotunnel.com"

// foreignRecord lists hostname's records and returns the one CNAME to
// another tunnel, if that is all there is.
func (m *Manager) foreignRecord(ctx context.Context, hostname string) (rec DNSRecord, z zoneConf, api API, all []DNSRecord, ok bool, err error) {
	c := m.config()
	if c.Method == "" || c.TunnelID == "" {
		return DNSRecord{}, zoneConf{}, nil, nil, false, nil
	}
	z, inZone := zoneFor(c, hostname)
	if !inZone {
		return DNSRecord{}, zoneConf{}, nil, nil, false, nil
	}
	api, err = m.apiFor(ctx, z.ID)
	if err != nil {
		return DNSRecord{}, z, nil, nil, false, err
	}
	all, err = api.Records(ctx, z.ID, hostname)
	if err != nil {
		return DNSRecord{}, z, api, nil, false, err
	}
	if len(all) != 1 || !strings.EqualFold(all[0].Type, "CNAME") {
		return DNSRecord{}, z, api, all, false, nil
	}
	target := strings.ToLower(strings.TrimSuffix(all[0].Content, "."))
	if !strings.HasSuffix(target, tunnelSuffix) || target == strings.ToLower(c.TunnelID)+tunnelSuffix {
		return DNSRecord{}, z, api, all, false, nil
	}
	return all[0], z, api, all, true, nil
}

// ForeignTunnelRecord reports whether hostname's only DNS record is a
// CNAME to another Cloudflare tunnel (<id>.cfargotunnel.com that is not
// NextServer's) in a domain NextServer is connected to, and its target.
// Without a connection, outside the connected domains, or when the
// records can't be listed, ok is false.
func (m *Manager) ForeignTunnelRecord(ctx context.Context, hostname string) (target string, ok bool, err error) {
	hostname = normHost(hostname)
	m.pubMu.Lock()
	defer m.pubMu.Unlock()
	rec, _, _, _, ok, err := m.foreignRecord(ctx, hostname)
	if !ok {
		return "", false, err
	}
	return strings.TrimSuffix(rec.Content, "."), true, nil
}

// RepointForeign replaces hostname's CNAME to target (another tunnel) with
// NextServer's own record for site, exactly as MakePublic does after the
// user confirmed replacing it. Nothing changes when the record no longer
// points at target.
func (m *Manager) RepointForeign(ctx context.Context, site, hostname, target string) error {
	hostname = normHost(hostname)
	m.pubMu.Lock()
	rec, _, _, all, ok, err := m.foreignRecord(ctx, hostname)
	m.pubMu.Unlock()
	if err != nil {
		return err
	}
	if c := m.config(); c.TunnelID != "" {
		if own, mine := findRecord(c, hostname); mine && own.Site == site {
			return nil // done already
		}
	}
	if !ok || !strings.EqualFold(strings.TrimSuffix(rec.Content, "."), strings.TrimSuffix(target, ".")) {
		return invalidState("The DNS record of " + hostname + " changed; it no longer points at " + target + ".")
	}
	h, err := m.MakePublic(ctx, site, hostname, confirmKey(all))
	if err != nil {
		return err
	}
	switch h.State {
	case HostChecking, HostPublic, HostUnreachable:
		m.log.Info("moved a hostname from another tunnel", "site", site, "hostname", hostname, "from", target)
		return nil
	}
	if h.Error != nil {
		return &Error{Kind: KindCloudflare, Message: h.Error.Message}
	}
	return &Error{Kind: KindCloudflare, Message: "Cloudflare didn't accept the new record for " + hostname + "."}
}

// RestoreForeign removes NextServer's record for hostname (made for site)
// and puts back a proxied CNAME to target. A CNAME to target that is
// already there is kept.
func (m *Manager) RestoreForeign(ctx context.Context, site, hostname, target string) error {
	hostname = normHost(hostname)
	target = strings.TrimSuffix(target, ".")
	if own, mine := findRecord(m.config(), hostname); mine && own.Site == site {
		if _, err := m.RemovePublic(ctx, site, hostname); err != nil {
			return err
		}
		if _, still := findRecord(m.config(), hostname); still {
			return &Error{Kind: KindCloudflare, Message: "NextServer couldn't remove its record for " + hostname + "."}
		}
	}
	m.pubMu.Lock()
	defer m.pubMu.Unlock()
	c := m.config()
	z, inZone := zoneFor(c, hostname)
	if !inZone {
		return invalidState(hostname + " isn't under a domain connected to Cloudflare any more, so its record can't be put back.")
	}
	api, err := m.apiFor(ctx, z.ID)
	if err != nil {
		return err
	}
	recs, err := api.Records(ctx, z.ID, hostname)
	if err != nil {
		return err
	}
	for _, r := range recs {
		if strings.EqualFold(r.Type, "CNAME") && strings.EqualFold(strings.TrimSuffix(r.Content, "."), target) {
			return nil
		}
	}
	if len(recs) > 0 {
		return invalidState("Another DNS record for " + hostname + " exists now, so the old one wasn't put back.")
	}
	if _, err := api.CreateCNAME(ctx, z.ID, hostname, target); err != nil {
		if errors.Is(err, ErrPermission) {
			return &Error{Kind: KindCloudflare, Message: "Cloudflare didn't allow NextServer to put back the record for " + hostname + "."}
		}
		return err
	}
	m.log.Info("put a hostname back on its old tunnel", "site", site, "hostname", hostname, "to", target)
	return nil
}

// ---- names caught by a wildcard (SPEC section 19) ---------------------------

// Connected reports whether hostname is under a domain connected to
// Cloudflare with NextServer's tunnel, so it can be routed and checked.
func (m *Manager) Connected(hostname string) bool {
	c := m.config()
	if c.Method == "" || c.TunnelID == "" {
		return false
	}
	_, ok := zoneFor(c, normHost(hostname))
	return ok
}

// WildcardOnly reports whether hostname, under a connected domain, has no
// DNS record of its own (and none of NextServer's) while a wildcard record
// ("*.<parent>") answers for it that does not already send it to
// NextServer's tunnel. It returns the wildcard's name and content. It only
// reads; the wildcard is never changed.
func (m *Manager) WildcardOnly(ctx context.Context, hostname string) (wildcard, content string, ok bool, err error) {
	hostname = normHost(hostname)
	m.pubMu.Lock()
	defer m.pubMu.Unlock()
	c := m.config()
	if c.Method == "" || c.TunnelID == "" {
		return "", "", false, nil
	}
	z, inZone := zoneFor(c, hostname)
	if !inZone {
		return "", "", false, nil
	}
	if _, own := findRecord(c, hostname); own {
		return "", "", false, nil
	}
	cb, known := m.lookupCover(ctx, c, z, hostname)
	if !known {
		return "", "", false, &Error{Kind: KindCloudflare, Message: "NextServer couldn't read the DNS records of " + hostname + "."}
	}
	m.cover.setHost(hostname, cb)
	if cb == nil || !cb.Wildcard || cb.ThisTunnel {
		return "", "", false, nil
	}
	return cb.Name, cb.Content, true, nil
}

// RouteName creates NextServer's record for hostname (one of site's
// domains) on its tunnel, as Route through Cloudflare does. A record of
// that name that exists is never replaced: that is an error. Done already
// (NextServer's record for site exists) is not.
func (m *Manager) RouteName(ctx context.Context, site, hostname string) error {
	hostname = normHost(hostname)
	if own, mine := findRecord(m.config(), hostname); mine && own.Site == site {
		return nil
	}
	h, err := m.MakePublic(ctx, site, hostname, "")
	if err != nil {
		return err
	}
	switch h.State {
	case HostChecking, HostPublic, HostUnreachable:
		m.log.Info("routed a name a wildcard caught", "site", site, "hostname", hostname)
		return nil
	case HostConflict:
		return invalidState("A DNS record for " + hostname + " exists now, so NextServer didn't add its own.")
	}
	if h.Error != nil {
		return &Error{Kind: KindCloudflare, Message: h.Error.Message}
	}
	return &Error{Kind: KindCloudflare, Message: "Cloudflare didn't accept the new record for " + hostname + "."}
}

// UnrouteName removes the record NextServer made for hostname for site.
// Nothing else is touched (a wildcard that covered the name stays).
func (m *Manager) UnrouteName(ctx context.Context, site, hostname string) error {
	hostname = normHost(hostname)
	own, mine := findRecord(m.config(), hostname)
	if !mine || own.Site != site {
		return nil
	}
	if _, err := m.RemovePublic(ctx, site, hostname); err != nil {
		return err
	}
	if _, still := findRecord(m.config(), hostname); still {
		return &Error{Kind: KindCloudflare, Message: "NextServer couldn't remove its record for " + hostname + "."}
	}
	return nil
}

// CheckName fetches hostname's identity path through Cloudflare once
// (section 16): nil when this NextServer answered, else why not.
func (m *Manager) CheckName(ctx context.Context, hostname string) *Problem {
	hostname = normHost(hostname)
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := m.o.Checker.Check(cctx, hostname); err != nil {
		zone := ""
		if z, ok := zoneFor(m.config(), hostname); ok {
			zone = z.Name
		}
		return checkProblemFor(err, hostname, zone)
	}
	return nil
}
