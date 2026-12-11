package tunnel

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// DoHURL is Cloudflare's public resolver over HTTPS (JSON API). The check
// asks it instead of the PC's resolver, which may be the home router
// caching an earlier "not found" (spike S4).
const DoHURL = "https://1.1.1.1/dns-query"

// CheckPath is where the proxy answers NextServer's identity check
// (package proxy, identity.go): GET CheckPath + token.
const CheckPath = "/.well-known/nextserver-check/"

// Identity issues one-time check tokens and the reply the proxy will
// give for each (normally the engine's proxy).
type Identity interface {
	// IssueCheckToken returns a new token and the exact body the proxy
	// answers with for it.
	IssueCheckToken() (token, want string)
}

// CheckError is a check that got an answer, but not NextServer's: Code is
// one of ProblemTunnelDown, ProblemOtherServer, ProblemNotNextServer.
type CheckError struct {
	Code    string
	Message string
	Details string
}

func (e *CheckError) Error() string { return e.Code + ": " + e.Message + " (" + e.Details + ")" }

// The sentences for each reason (SPEC section 16).
const (
	msgTunnelDown    = "Cloudflare reached this name, but the tunnel isn't connected."
	msgOtherServer   = "This name reaches a different server, not NextServer."
	msgNotNextServer = "Something other than NextServer answered for this name."
	msgNoAnswer      = "It doesn't answer yet. This can take a few minutes, longer if you opened it before it was public."
	msgTLS           = "Cloudflare couldn't complete HTTPS for this name (SSL/TLS handshake failed). Check SSL/TLS settings in Cloudflare, then try again."
)

// isDeepSubdomain reports whether hostname is two or more levels below zone
// (e.g. western.dax.logician.dev under logician.dev). Cloudflare's free
// Universal SSL covers only the zone apex and first-level subdomains (*.zone).
func isDeepSubdomain(hostname, zone string) bool {
	if zone == "" {
		return false
	}
	sub, ok := strings.CutSuffix(hostname, "."+zone)
	return ok && strings.Contains(sub, ".")
}

func suggestedSingleLevel(hostname, zone string) string {
	sub, ok := strings.CutSuffix(hostname, "."+zone)
	if !ok {
		return hostname
	}
	return strings.ReplaceAll(sub, ".", "-") + "." + zone
}

// isTLSError reports whether err is a TLS handshake or certificate error
// (e.g. Cloudflare returning a handshake_failure alert because Universal SSL
// does not cover a multi-level subdomain).
func isTLSError(err error) bool {
	if err == nil {
		return false
	}
	var alert tls.AlertError
	if errors.As(err, &alert) {
		return true
	}
	var recErr tls.RecordHeaderError
	if errors.As(err, &recErr) {
		return true
	}
	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &verifyErr) {
		return true
	}
	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return true
	}
	var certErr x509.CertificateInvalidError
	if errors.As(err, &certErr) {
		return true
	}
	var authErr x509.UnknownAuthorityError
	return errors.As(err, &authErr)
}

// checkProblem turns the last check's error into the hostname's Problem.
func checkProblem(err error) *Problem {
	return checkProblemFor(err, "", "")
}

// checkProblemFor turns the last check's error into the hostname's Problem,
// using hostname and zone to recognize multi-level subdomains that Cloudflare's
// free Universal SSL does not cover.
func checkProblemFor(err error, hostname, zone string) *Problem {
	var ce *CheckError
	if errors.As(err, &ce) {
		return &Problem{Code: ce.Code, Message: ce.Message, Details: ce.Details}
	}
	if isTLSError(err) {
		if isDeepSubdomain(hostname, zone) {
			msg := fmt.Sprintf(
				"Cloudflare's free SSL only covers one subdomain level under %s (such as %s), not %s. Use a single-level subdomain, or enable Cloudflare's Advanced Certificate Manager.",
				zone, suggestedSingleLevel(hostname, zone), hostname,
			)
			return &Problem{Code: ProblemDeepSubdomain, Message: msg, Details: errText(err)}
		}
		return &Problem{Code: ProblemTLS, Message: msgTLS, Details: errText(err)}
	}
	return &Problem{Code: ProblemUnreachable, Message: msgNoAnswer, Details: errText(err)}
}

// HTTPSChecker is the real Checker: resolve the hostname through DoHURL,
// then fetch https://<hostname>/.well-known/nextserver-check/<token> from
// that address with normal certificate verification. It passes only when
// the body is the reply Identity expects: proof the request reached this
// NextServer. Without Identity (tests) any answer but a Cloudflare error
// passes.
type HTTPSChecker struct {
	DoH      string
	Timeout  time.Duration
	Identity Identity
	// Dial overrides where the HTTPS request goes (tests); nil dials the
	// resolved address on port 443.
	Dial func(ctx context.Context, network, ip string) (net.Conn, error)
	// TLS overrides the client's TLS settings (tests).
	TLS *tls.Config
}

// NewChecker returns the real Checker without an identity check.
func NewChecker() *HTTPSChecker { return &HTTPSChecker{DoH: DoHURL, Timeout: 15 * time.Second} }

// NewIdentityChecker returns the real Checker that proves the answer came
// from this NextServer.
func NewIdentityChecker(id Identity) *HTTPSChecker {
	c := NewChecker()
	c.Identity = id
	return c
}

// Check implements Checker.
func (c *HTTPSChecker) Check(ctx context.Context, hostname string) error {
	ip, err := c.resolve(ctx, hostname)
	if err != nil {
		return err
	}
	dialer := &net.Dialer{Timeout: c.Timeout}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		if c.Dial != nil {
			return c.Dial(ctx, network, ip)
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip, "443"))
	}
	tlsConf := &tls.Config{ServerName: hostname, MinVersion: tls.VersionTLS12}
	if c.TLS != nil {
		tlsConf = c.TLS.Clone()
		tlsConf.ServerName = hostname
	}
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         dial,
		TLSClientConfig:     tlsConf,
		TLSHandshakeTimeout: c.Timeout,
		DisableKeepAlives:   true,
	}
	hc := &http.Client{Transport: tr, Timeout: c.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	path, want := "/", ""
	if c.Identity != nil {
		var token string
		token, want = c.Identity.IssueCheckToken()
		path = CheckPath + token
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hostname+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("User-Agent", "NextServer-check")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return classifyAnswer(resp, body, c.Identity != nil, want)
}

var cfErrorCode = regexp.MustCompile(`(?i)error(?: code)?:?\s*(1\d{3}|5\d{2})\b`)

// classifyAnswer decides whether an answer is NextServer's. With an
// identity check, only 200 with exactly want passes.
func classifyAnswer(resp *http.Response, body []byte, identity bool, want string) error {
	details := fmt.Sprintf("HTTP %d", resp.StatusCode)
	code := ""
	if m := cfErrorCode.FindSubmatch(body); m != nil {
		code = string(m[1])
		details += ", Cloudflare error " + code
	}
	if ray := resp.Header.Get("Cf-Ray"); ray != "" {
		details += ", Ray ID " + ray
	}
	if resp.StatusCode == 530 {
		// Cloudflare found no running connector for the tunnel the name's
		// record points at (often with error 1033); the check runs only
		// after NextServer's own record exists, so that is this tunnel.
		return &CheckError{Code: ProblemTunnelDown, Message: msgTunnelDown, Details: details}
	}
	cfPage := strings.EqualFold(resp.Header.Get("Server"), "cloudflare") &&
		(code != "" || bytes.Contains(bytes.ToLower(body), []byte("cloudflare")))
	if resp.StatusCode == http.StatusBadGateway || code == "1033" || (resp.StatusCode >= 500 && cfPage) || (cfPage && code != "") {
		return &CheckError{Code: ProblemOtherServer, Message: msgOtherServer, Details: details}
	}
	if !identity {
		return nil
	}
	got := strings.TrimSpace(string(body))
	if resp.StatusCode == http.StatusOK && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1 {
		return nil
	}
	return &CheckError{Code: ProblemNotNextServer, Message: msgNotNextServer, Details: details}
}

// resolve asks the public resolver for an A record, then AAAA.
func (c *HTTPSChecker) resolve(ctx context.Context, hostname string) (string, error) {
	hc := &http.Client{Timeout: c.Timeout}
	for _, typ := range []string{"A", "AAAA"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.DoH+"?name="+url.QueryEscape(hostname)+"&type="+typ, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Accept", "application/dns-json")
		resp, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		var r struct {
			Status int `json:"Status"`
			Answer []struct {
				Type int    `json:"type"`
				Data string `json:"data"`
			} `json:"Answer"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&r)
		resp.Body.Close()
		if err != nil {
			return "", err
		}
		for _, a := range r.Answer {
			if (a.Type == 1 || a.Type == 28) && net.ParseIP(a.Data) != nil {
				return a.Data, nil
			}
		}
	}
	return "", fmt.Errorf("%s does not resolve yet", hostname)
}
