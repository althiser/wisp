package tunnel

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// Read-only calls used to show where names go (SPEC section 16): every
// record of a zone, and another tunnel's name and ingress rules.

// TunnelInfo is a tunnel as Cloudflare's tunnel API describes it. Remote
// is true when Cloudflare holds its configuration (a "remotely-managed"
// tunnel, set up in the dashboard), so its ingress rules can be read.
type TunnelInfo struct {
	ID     string
	Name   string
	Remote bool
}

// IngressRule is one rule of a remotely-managed tunnel. Hostname "" is
// the catch-all rule.
type IngressRule struct {
	Hostname string
	Path     string
	Service  string
}

// ZoneRecords implements API.
func (c *Client) ZoneRecords(ctx context.Context, zoneID string) ([]DNSRecord, error) {
	var out []DNSRecord
	for page := 1; page <= 50; page++ {
		var rs []recordJSON
		env, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/zones/%s/dns_records?per_page=100&page=%d", url.PathEscape(zoneID), page), nil, &rs)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			if isHostRecord(r.Type) {
				out = append(out, DNSRecord(r))
			}
		}
		if env.Info == nil || page >= env.Info.TotalPages {
			break
		}
	}
	return out, nil
}

// Tunnel implements API.
func (c *Client) Tunnel(ctx context.Context, accountID, tunnelID string) (TunnelInfo, error) {
	var r struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		RemoteConfig bool   `json:"remote_config"`
		ConfigSrc    string `json:"config_src"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/accounts/"+url.PathEscape(accountID)+"/cfd_tunnel/"+url.PathEscape(tunnelID), nil, &r); err != nil {
		return TunnelInfo{}, err
	}
	return TunnelInfo{ID: r.ID, Name: r.Name, Remote: r.RemoteConfig || r.ConfigSrc == "cloudflare"}, nil
}

// TunnelIngress implements API.
func (c *Client) TunnelIngress(ctx context.Context, accountID, tunnelID string) ([]IngressRule, error) {
	var r struct {
		Config struct {
			Ingress []struct {
				Hostname string `json:"hostname"`
				Path     string `json:"path"`
				Service  string `json:"service"`
			} `json:"ingress"`
		} `json:"config"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/accounts/"+url.PathEscape(accountID)+"/cfd_tunnel/"+url.PathEscape(tunnelID)+"/configurations", nil, &r); err != nil {
		return nil, err
	}
	out := make([]IngressRule, 0, len(r.Config.Ingress))
	for _, x := range r.Config.Ingress {
		out = append(out, IngressRule(x))
	}
	return out, nil
}
