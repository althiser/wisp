package tunnel

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Failure kinds: what a Cloudflare refusal means, from the API's answer or
// cloudflared's output.
const (
	failAuth     = "auth"     // authentication error: the token or certificate is refused
	failExists   = "exists"   // a record of that name exists
	failInactive = "inactive" // the zone is not active
	failRate     = "rate"     // rate limited
	failNetwork  = "network"  // no answer from Cloudflare
	failOther    = "other"
)

// cfFailure is a classified refusal. Reason is Cloudflare's own sentence
// when there is one; Raw the full text for the details disclosure.
type cfFailure struct {
	Kind   string
	Code   int
	Reason string
	Raw    string
}

// cloudflared prints API refusals as "code: 10000, reason: Authentication
// error" (cfapi's apiError).
var cliAPIError = regexp.MustCompile(`code: (\d+), reason: ([^;\n]+)`)

// authCodes are Cloudflare's codes for a token that is invalid, revoked or
// not allowed: 10000 Authentication error, 9109 Unauthorized to access
// requested resource, 1000 Invalid API Token, 6003/6111 invalid request
// headers, 9103 unknown key, 10001 unable to authenticate.
var authCodes = map[int]bool{10000: true, 9109: true, 1000: true, 6003: true, 6111: true, 9103: true, 10001: true}

// rateCodes: 10429 and 971 are Cloudflare's rate-limit codes.
var rateCodes = map[int]bool{10429: true, 971: true}

// classify reads err (an *APIError, *NetError, *cliError or other).
func classify(err error) cfFailure {
	if err == nil {
		return cfFailure{}
	}
	if errors.Is(err, errRecordExists) {
		return cfFailure{Kind: failExists, Raw: err.Error()}
	}
	var ne *NetError
	if errors.As(err, &ne) {
		return cfFailure{Kind: failNetwork, Raw: err.Error()}
	}
	var ae *APIError
	if errors.As(err, &ae) {
		f := cfFailure{Code: ae.Code, Reason: ae.Message, Raw: ae.Error()}
		switch {
		case authCodes[ae.Code] || ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden:
			f.Kind = failAuth
		case rateCodes[ae.Code] || ae.Status == http.StatusTooManyRequests:
			f.Kind = failRate
		case ae.Code == 81053 || ae.Code == 81057 || ae.Code == 81058:
			f.Kind = failExists
		case inactiveText(ae.Message):
			f.Kind = failInactive
		default:
			f.Kind = failOther
		}
		return f
	}
	text := err.Error()
	var ce *cliError
	if errors.As(err, &ce) {
		text = ce.Stderr
	}
	f := cfFailure{Kind: failOther, Raw: strings.TrimSpace(text)}
	if m := cliAPIError.FindStringSubmatch(text); m != nil {
		f.Code, _ = strconv.Atoi(m[1])
		f.Reason = strings.TrimSpace(m[2])
	}
	low := strings.ToLower(text)
	switch {
	case authCodes[f.Code] || strings.Contains(low, "authentication error") || strings.Contains(low, "unauthorized") ||
		strings.Contains(low, "status 401") || strings.Contains(low, "status 403"):
		f.Kind = failAuth
	case rateCodes[f.Code] || strings.Contains(low, "too many requests") || strings.Contains(low, "rate limit") || strings.Contains(low, "status 429"):
		f.Kind = failRate
	case strings.Contains(low, "already exists"):
		f.Kind = failExists
	case inactiveText(low):
		f.Kind = failInactive
	case strings.Contains(low, "rest request failed") || strings.Contains(low, "dial tcp") || strings.Contains(low, "no such host") ||
		strings.Contains(low, "i/o timeout") || strings.Contains(low, "connection refused") || strings.Contains(low, "tls handshake") ||
		strings.Contains(low, "connectex") || strings.Contains(low, "context deadline exceeded"):
		f.Kind = failNetwork
	}
	return f
}

func inactiveText(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "not active") || strings.Contains(s, "zone is pending") || strings.Contains(s, "inactive zone")
}

// detailsOf is the text for a problem's details: cloudflared's or the
// API's own words, with every known secret removed.
func (m *Manager) detailsOf(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, m.red.clean(p))
		}
	}
	return strings.Join(kept, "\n")
}

// Plain sentences for each kind of refusal.

func refusedProblem(method, zone string) *Problem {
	if method == MethodToken {
		return &Problem{Code: ProblemSignInRefused, Action: ActionSettings,
			Message: "Cloudflare refused NextServer's API token for " + zone + ". Connect again in Settings, Internet, with a token that has DNS: Edit for " + zone + "."}
	}
	return &Problem{Code: ProblemSignInRefused, Action: ActionReconnect, Domain: zone,
		Message: "Cloudflare refused NextServer's sign-in for " + zone + ". Connect " + zone + " again in Settings, Internet."}
}

func otherAccountProblem(zone string) *Problem {
	return &Problem{Code: ProblemOtherAccount, Action: ActionSettings,
		Message: "This domain is in a different Cloudflare account than NextServer's tunnel. Move " + zone + " into the tunnel's account in Cloudflare, or disconnect and connect again with " + zone + " first."}
}

func inactiveProblem(zone string) *Problem {
	return &Problem{Code: ProblemZoneInactive,
		Message: zone + " isn't active in Cloudflare yet. Finish adding it in Cloudflare (its nameservers must point to Cloudflare), then try again."}
}

func rateProblem() *Problem {
	return &Problem{Code: ProblemRateLimited, Message: "Cloudflare is limiting requests right now. Wait a few minutes, then try again."}
}

func networkProblem() *Problem {
	return &Problem{Code: ProblemNetwork, Message: "NextServer can't reach Cloudflare. Check this PC's internet connection, then try again."}
}

func tunnelGoneProblem() *Problem {
	return &Problem{Code: ProblemTunnelGone, Action: ActionSettings,
		Message: "NextServer's tunnel is gone from Cloudflare. Disconnect in Settings, Internet, and connect again."}
}

// recordProblem is the problem for a failed record creation in zone.
func recordProblem(method, zone string, f cfFailure) *Problem {
	switch f.Kind {
	case failAuth:
		return refusedProblem(method, zone)
	case failInactive:
		return inactiveProblem(zone)
	case failRate:
		return rateProblem()
	case failNetwork:
		return networkProblem()
	}
	msg := "Cloudflare didn't create the record. Try again."
	if f.Reason != "" {
		r := strings.TrimRight(f.Reason, ". ")
		msg = "Cloudflare didn't create the record: " + r + "."
	}
	return &Problem{Code: ProblemRecord, Message: msg}
}

// mask shows the first 6 characters of a Cloudflare ID.
func mask(id string) string {
	if len(id) <= 6 {
		return id
	}
	return id[:6] + "…"
}
