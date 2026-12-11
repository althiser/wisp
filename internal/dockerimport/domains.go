package dockerimport

import (
	"regexp"
	"sort"
	"strings"
)

// Domain is a hostname a reverse proxy routes to the web container.
type Domain struct {
	Host string `json:"host"`
	// From is traefik (v2 and v3 rules), traefik-v1, caddy
	// (caddy-docker-proxy) or virtual-host (nginx-proxy's VIRTUAL_HOST).
	From string `json:"from"`
	// Key is the label (or "VIRTUAL_HOST") it came from.
	Key string `json:"key"`
	// Path is a path prefix the rule also required, if any; NextServer
	// routes whole hostnames, so the review shows it.
	Path string `json:"path,omitempty"`
}

var (
	reTraefikRouterRule = regexp.MustCompile(`^traefik\.(?:http|tcp)\.routers\.([^.]+)\.rule$`)
	reHostCall          = regexp.MustCompile(`\bHost(?:SNI)?\s*\(([^)]*)\)`)
	reQuoted            = regexp.MustCompile("[`\"']([^`\"']+)[`\"']")
	rePathPrefix        = regexp.MustCompile("\\bPath(?:Prefix)?\\s*\\(\\s*[`\"']([^`\"']+)[`\"']")
	reCaddyKey          = regexp.MustCompile(`^caddy(?:_\d+)?$`)
)

// domainsFrom finds the hostnames Traefik (v1, v2/v3) or caddy-docker-proxy
// labels route to a container, plus nginx-proxy's VIRTUAL_HOST (an env
// value, passed separately). Names that are not public hostnames
// (templates, wildcards, .localhost, single labels) are skipped.
func domainsFrom(labels map[string]string, virtualHost string) []Domain {
	var out []Domain
	seen := map[string]bool{}
	add := func(d Domain) {
		h, ok := publicHostname(d.Host)
		if !ok || seen[h] {
			return
		}
		seen[h] = true
		d.Host = h
		out = append(out, d)
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := labels[k]
		switch {
		case reTraefikRouterRule.MatchString(k):
			p := ""
			if m := rePathPrefix.FindStringSubmatch(v); m != nil {
				p = m[1]
			}
			for _, call := range reHostCall.FindAllStringSubmatch(v, -1) {
				for _, q := range reQuoted.FindAllStringSubmatch(call[1], -1) {
					add(Domain{Host: q[1], From: "traefik", Key: k, Path: p})
				}
			}
		case k == "traefik.frontend.rule": // Traefik v1: Host:a.com,b.com;PathPrefix:/x
			for _, part := range strings.Split(v, ";") {
				if rest, ok := strings.CutPrefix(strings.TrimSpace(part), "Host:"); ok {
					for _, h := range strings.Split(rest, ",") {
						add(Domain{Host: h, From: "traefik-v1", Key: k})
					}
				}
			}
		case reCaddyKey.MatchString(k): // caddy=a.com b.com, caddy=http://a.com
			for _, h := range strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == ',' }) {
				h = strings.TrimPrefix(strings.TrimPrefix(h, "https://"), "http://")
				h, _, _ = strings.Cut(h, "/")
				if host, _, ok := strings.Cut(h, ":"); ok {
					h = host
				}
				if strings.Contains(h, "{{") {
					continue
				}
				add(Domain{Host: h, From: "caddy", Key: k})
			}
		}
	}
	for _, h := range strings.Split(virtualHost, ",") {
		add(Domain{Host: h, From: "virtual-host", Key: "VIRTUAL_HOST"})
	}
	return out
}

// publicHostname normalises h the way the engine does (lower case, no
// trailing dot, letters, digits and inner hyphens per label) and accepts
// only names a site can be given: dotted, no wildcard, not .localhost.
func publicHostname(h string) (string, bool) {
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	if h == "" || len(h) > 253 || !strings.Contains(h, ".") || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return "", false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 {
			return "", false
		}
		for i, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' && i > 0 && i < len(label)-1) {
				return "", false
			}
		}
	}
	return h, true
}
