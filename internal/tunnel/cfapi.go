package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OfficialAPI is Cloudflare's API. Every API call NextServer makes goes
// there, over HTTPS with certificate verification.
const OfficialAPI = "https://api.cloudflare.com/client/v4"

// API is the part of Cloudflare's API NextServer uses, with one token (an
// API token, or the token inside a sign-in certificate). Tests use a fake
// server through NewClient.
type API interface {
	// VerifyToken checks a user-owned token (GET /user/tokens/verify).
	VerifyToken(ctx context.Context) error
	// Zones lists the zones the token can read.
	Zones(ctx context.Context) ([]Zone, error)
	// Zone returns one zone.
	Zone(ctx context.Context, zoneID string) (Zone, error)
	// Records lists the DNS records named exactly name.
	Records(ctx context.Context, zoneID, name string) ([]DNSRecord, error)
	// CreateCNAME creates a proxied CNAME name -> target.
	CreateCNAME(ctx context.Context, zoneID, name, target string) (DNSRecord, error)
	// DeleteRecord deletes one record by ID.
	DeleteRecord(ctx context.Context, zoneID, recordID string) error
	// CanEditDNS reports a missing DNS: Edit permission on the zone with
	// ErrPermission, without changing anything.
	CanEditDNS(ctx context.Context, zoneID string) error
	// CreateTunnel creates a remotely-managed tunnel and returns its run
	// token.
	CreateTunnel(ctx context.Context, accountID, name string) (CreatedTunnel, error)
	// PutIngress sets the tunnel's one catch-all rule to service.
	PutIngress(ctx context.Context, accountID, tunnelID, service string) error
	// DeleteTunnel removes the tunnel's connections, then the tunnel.
	DeleteTunnel(ctx context.Context, accountID, tunnelID string) error
	// TunnelExists reports whether the token sees the tunnel (not
	// deleted) in accountID; a 404 is (false, nil).
	TunnelExists(ctx context.Context, accountID, tunnelID string) (bool, error)
	// ZoneRecords lists every DNS record of the zone (read-only; see
	// cfroutes.go).
	ZoneRecords(ctx context.Context, zoneID string) ([]DNSRecord, error)
	// Tunnel reads one tunnel's name and whether Cloudflare manages its
	// configuration.
	Tunnel(ctx context.Context, accountID, tunnelID string) (TunnelInfo, error)
	// TunnelIngress reads a remotely-managed tunnel's ingress rules.
	TunnelIngress(ctx context.Context, accountID, tunnelID string) ([]IngressRule, error)
	// PurgeCache purges Cloudflare's edge cache for specific hostnames in a zone.
	PurgeCache(ctx context.Context, zoneID string, hosts []string) error
}

// Zone is a Cloudflare zone (a domain). Status is Cloudflare's ("active",
// "pending", …), "" when not given.
type Zone struct {
	ID        string
	Name      string
	AccountID string
	Status    string
}

// DNSRecord is a DNS record.
type DNSRecord struct {
	ID      string
	Type    string
	Name    string
	Content string
	Proxied bool
}

// CreatedTunnel is a new tunnel. Token is its run token: a secret.
type CreatedTunnel struct {
	ID    string
	Name  string
	Token string
}

// ErrPermission is a request the token is not allowed to make.
var ErrPermission = errors.New("the token is not allowed to do this")

// APIError is a refusal from Cloudflare's API.
type APIError struct {
	Status  int
	Code    int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("cloudflare API: HTTP %d, code %d: %s", e.Status, e.Code, e.Message)
}

// Is makes a permission refusal match ErrPermission: HTTP 403, or code
// 10000 (authentication error) or 9109 (unauthorized to access).
func (e *APIError) Is(target error) bool {
	return target == ErrPermission && (e.Status == http.StatusForbidden || e.Code == 10000 || e.Code == 9109)
}

// NetError is a request that never got an answer from Cloudflare.
type NetError struct{ Err error }

func (e *NetError) Error() string { return "cloudflare API unreachable: " + e.Err.Error() }
func (e *NetError) Unwrap() error { return e.Err }

// Client is the real API client. The token is sent only in the
// Authorization header and never logged or included in an error.
type Client struct {
	base  string
	token string
	hc    *http.Client
}

// NewClient returns a client for base, which must be OfficialAPI; an
// http:// address on the loopback interface is allowed for tests only.
// hc nil means a client with sane timeouts and the system's certificate
// verification.
func NewClient(base, token string, hc *http.Client) (*Client, error) {
	base = strings.TrimRight(base, "/")
	if base != OfficialAPI {
		u, err := url.Parse(base)
		if err != nil || u.Scheme != "http" || !isLoopback(u.Hostname()) {
			return nil, fmt.Errorf("refusing Cloudflare API address %q: only %s (or a local test server) is allowed", base, OfficialAPI)
		}
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			ForceAttemptHTTP2:     true,
		}}
	}
	return &Client{base: base, token: token, hc: hc}, nil
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type envelope struct {
	Success bool            `json:"success"`
	Errors  []apiMessage    `json:"errors"`
	Result  json.RawMessage `json:"result"`
	Info    *struct {
		Page       int `json:"page"`
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

type apiMessage struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// do sends one request and decodes result into out (nil skips it).
func (c *Client) do(ctx context.Context, method, path string, body, out any) (*envelope, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// url.Error repeats the URL only; the token is in a header.
		return nil, &NetError{Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, &NetError{Err: err}
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		if resp.StatusCode >= 300 {
			return nil, &APIError{Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
		}
		return nil, fmt.Errorf("cloudflare API: unreadable answer to %s %s", method, path)
	}
	if resp.StatusCode >= 300 || !env.Success {
		e := &APIError{Status: resp.StatusCode}
		if len(env.Errors) > 0 {
			e.Code, e.Message = env.Errors[0].Code, env.Errors[0].Message
		}
		return &env, e
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return &env, fmt.Errorf("cloudflare API: unreadable result of %s %s: %w", method, path, err)
		}
	}
	return &env, nil
}

// VerifyToken implements API.
func (c *Client) VerifyToken(ctx context.Context) error {
	var r struct {
		Status string `json:"status"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/user/tokens/verify", nil, &r); err != nil {
		return err
	}
	if r.Status != "active" {
		return &APIError{Status: http.StatusOK, Message: "token status " + r.Status}
	}
	return nil
}

type zoneJSON struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Account struct {
		ID string `json:"id"`
	} `json:"account"`
}

func (z zoneJSON) zone() Zone {
	return Zone{ID: z.ID, Name: z.Name, AccountID: z.Account.ID, Status: z.Status}
}

// Zones implements API.
func (c *Client) Zones(ctx context.Context) ([]Zone, error) {
	var out []Zone
	for page := 1; page <= 20; page++ {
		var zs []zoneJSON
		env, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/zones?per_page=50&page=%d", page), nil, &zs)
		if err != nil {
			return nil, err
		}
		for _, z := range zs {
			out = append(out, z.zone())
		}
		if env.Info == nil || page >= env.Info.TotalPages {
			break
		}
	}
	return out, nil
}

// Zone implements API.
func (c *Client) Zone(ctx context.Context, zoneID string) (Zone, error) {
	var z zoneJSON
	if _, err := c.do(ctx, http.MethodGet, "/zones/"+url.PathEscape(zoneID), nil, &z); err != nil {
		return Zone{}, err
	}
	return z.zone(), nil
}

type recordJSON struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
}

// isHostRecord reports whether typ is an address or alias record (A, AAAA,
// CNAME) that routes traffic for a hostname and conflicts with a tunnel
// CNAME. Other record types at the same name (such as MX, TXT, CAA, NS or
// SRV at a zone apex) coexist with a flattened CNAME in Cloudflare and must
// never be treated as conflicts or deleted.
func isHostRecord(typ string) bool {
	switch strings.ToUpper(strings.TrimSpace(typ)) {
	case "A", "AAAA", "CNAME":
		return true
	default:
		return false
	}
}

// Records implements API.
func (c *Client) Records(ctx context.Context, zoneID, name string) ([]DNSRecord, error) {
	var rs []recordJSON
	if _, err := c.do(ctx, http.MethodGet, "/zones/"+url.PathEscape(zoneID)+"/dns_records?per_page=100&name="+url.QueryEscape(name), nil, &rs); err != nil {
		return nil, err
	}
	out := make([]DNSRecord, 0, len(rs))
	for _, r := range rs {
		if strings.EqualFold(strings.TrimSuffix(r.Name, "."), name) && isHostRecord(r.Type) {
			out = append(out, DNSRecord(r))
		}
	}
	return out, nil
}

// CreateCNAME implements API.
func (c *Client) CreateCNAME(ctx context.Context, zoneID, name, target string) (DNSRecord, error) {
	var r recordJSON
	_, err := c.do(ctx, http.MethodPost, "/zones/"+url.PathEscape(zoneID)+"/dns_records", map[string]any{
		"type": "CNAME", "name": name, "content": target, "proxied": true, "ttl": 1, "comment": RecordComment,
	}, &r)
	return DNSRecord(r), err
}

// RecordComment marks the records NextServer creates (for people looking
// at the zone; ownership is decided by the stored record ID, not this).
const RecordComment = "managed by NextServer"

// DeleteRecord implements API.
func (c *Client) DeleteRecord(ctx context.Context, zoneID, recordID string) error {
	_, err := c.do(ctx, http.MethodDelete, "/zones/"+url.PathEscape(zoneID)+"/dns_records/"+url.PathEscape(recordID), nil, nil)
	return err
}

// CanEditDNS implements API: it posts a record of a type that does not
// exist. Cloudflare checks the permission before the body, so a token
// without DNS: Edit is refused (403) and one with it gets a validation
// error (400); nothing is ever created.
func (c *Client) CanEditDNS(ctx context.Context, zoneID string) error {
	_, err := c.do(ctx, http.MethodPost, "/zones/"+url.PathEscape(zoneID)+"/dns_records", map[string]any{
		"type": "NEXTSERVER-PERMISSION-CHECK", "name": "", "content": "",
	}, nil)
	var ae *APIError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrPermission):
		return err
	case errors.As(err, &ae) && ae.Status == http.StatusBadRequest:
		return nil
	}
	return err
}

// CreateTunnel implements API.
func (c *Client) CreateTunnel(ctx context.Context, accountID, name string) (CreatedTunnel, error) {
	var r struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Token string `json:"token"`
	}
	if _, err := c.do(ctx, http.MethodPost, "/accounts/"+url.PathEscape(accountID)+"/cfd_tunnel",
		map[string]any{"name": name, "config_src": "cloudflare"}, &r); err != nil {
		return CreatedTunnel{}, err
	}
	if r.ID == "" || r.Token == "" {
		return CreatedTunnel{}, errors.New("cloudflare API: the new tunnel came without an ID or token")
	}
	return CreatedTunnel{ID: r.ID, Name: r.Name, Token: r.Token}, nil
}

// PutIngress implements API.
func (c *Client) PutIngress(ctx context.Context, accountID, tunnelID, service string) error {
	_, err := c.do(ctx, http.MethodPut, "/accounts/"+url.PathEscape(accountID)+"/cfd_tunnel/"+url.PathEscape(tunnelID)+"/configurations",
		map[string]any{"config": map[string]any{"ingress": []map[string]string{{"service": service}}}}, nil)
	return err
}

// DeleteTunnel implements API. Cloudflare refuses to delete a tunnel with
// connections (code 1022) even right after its client stopped, so the
// connections go first (spike S4), with a few retries.
func (c *Client) DeleteTunnel(ctx context.Context, accountID, tunnelID string) error {
	p := "/accounts/" + url.PathEscape(accountID) + "/cfd_tunnel/" + url.PathEscape(tunnelID)
	var err error
	for i := 0; i < 4; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		if _, cerr := c.do(ctx, http.MethodDelete, p+"/connections", nil, nil); cerr != nil && !isNotFound(cerr) {
			err = cerr
			continue
		}
		_, err = c.do(ctx, http.MethodDelete, p, nil, nil)
		if err == nil || isNotFound(err) {
			return nil
		}
	}
	return err
}

// TunnelExists implements API.
func (c *Client) TunnelExists(ctx context.Context, accountID, tunnelID string) (bool, error) {
	var r struct {
		ID        string  `json:"id"`
		DeletedAt *string `json:"deleted_at"`
	}
	_, err := c.do(ctx, http.MethodGet, "/accounts/"+url.PathEscape(accountID)+"/cfd_tunnel/"+url.PathEscape(tunnelID), nil, &r)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return r.ID != "" && (r.DeletedAt == nil || *r.DeletedAt == ""), nil
}

// PurgeCache implements API: purges cached content only for the given
// hostnames (e.g. ["d.logician.dev"]) without affecting other hostnames in
// the same zone.
func (c *Client) PurgeCache(ctx context.Context, zoneID string, hosts []string) error {
	_, err := c.do(ctx, http.MethodPost, "/zones/"+url.PathEscape(zoneID)+"/purge_cache", map[string]any{
		"hosts": hosts,
	}, nil)
	return err
}

func isNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}
