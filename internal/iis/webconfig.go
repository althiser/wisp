package iis

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// WebConfig is what NextServer reads from a site's root web.config (SPEC
// section 18): the URL Rewrite rules and the handlers that say what runs
// the site.
type WebConfig struct {
	// Rules are the URL Rewrite rules (system.webServer/rewrite/rules), in
	// file order.
	Rules []RewriteRule
	// Handlers are system.webServer/handlers "add" entries.
	Handlers []Handler
	// SystemWeb: the file has a system.web section with compilation or
	// httpRuntime (classic ASP.NET).
	SystemWeb bool
	// RulesConfigSource is the configSource of the rules element, when the
	// rules are kept in another file ("rewrite.config"); "" otherwise.
	RulesConfigSource string
}

// RewriteRule is one URL Rewrite rule.
type RewriteRule struct {
	Name string
	// Match is the rule's match url pattern.
	Match string
	// ActionType is Rewrite, Redirect, CustomResponse, AbortRequest or None.
	ActionType string
	// ActionURL is the action's url as written ("http://localhost:3000/{R:1}").
	ActionURL      string
	StopProcessing bool
}

// Handler is one handler mapping.
type Handler struct {
	Name            string
	Path            string
	Modules         string
	ScriptProcessor string
}

// Upstream is where a rewrite rule sends requests: an http(s) URL with a
// host other than a server variable.
type Upstream struct {
	Rule   string
	URL    string // the action's url as written
	Scheme string // http or https
	Host   string // lower case, brackets removed for IPv6
	Port   int    // the URL's port, else 80 or 443
	// Local: the host is this server (localhost, 127.0.0.1, ::1 or another
	// loopback address).
	Local bool
}

// Upstream returns the first Rewrite rule that sends requests to another
// server (Application Request Routing), or false when the rules only
// rewrite within the site.
func (w *WebConfig) Upstream() (Upstream, bool) {
	if w == nil {
		return Upstream{}, false
	}
	for _, r := range w.Rules {
		if !strings.EqualFold(r.ActionType, "Rewrite") {
			continue
		}
		if u, ok := ParseUpstream(r.ActionURL); ok {
			u.Rule = r.Name
			return u, true
		}
	}
	return Upstream{}, false
}

// ParseUpstream reads a rewrite action url as an upstream server
// ("http://localhost:3000/{R:1}", "http://127.0.0.1:8080", "https://app01/{R:0}").
// A url whose host is a server variable or rule back-reference
// ("http://{HTTP_HOST}/…") or a path ("/index.html") is not an upstream.
func ParseUpstream(raw string) (Upstream, bool) {
	s := strings.TrimSpace(raw)
	scheme, rest, ok := strings.Cut(s, "://")
	scheme = strings.ToLower(scheme)
	if !ok || (scheme != "http" && scheme != "https") {
		return Upstream{}, false
	}
	hostPort := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		hostPort = rest[:i]
	}
	if hostPort == "" || strings.ContainsAny(hostPort, "{}") {
		return Upstream{}, false
	}
	u, err := url.Parse(scheme + "://" + hostPort)
	if err != nil || u.Hostname() == "" {
		return Upstream{}, false
	}
	out := Upstream{URL: s, Scheme: scheme, Host: strings.ToLower(u.Hostname())}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return Upstream{}, false
		}
		out.Port = n
	} else if scheme == "https" {
		out.Port = 443
	} else {
		out.Port = 80
	}
	out.Local = IsLoopbackHost(out.Host)
	return out, true
}

// IsLoopbackHost reports whether host names this server: localhost or a
// loopback address.
func IsLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(host, "[]"))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// Handler kinds of interest (what runs a site inside IIS).

// IISNode reports whether a handler runs Node inside IIS (iisnode).
func (h Handler) IISNode() bool { return strings.EqualFold(strings.TrimSpace(h.Modules), "iisnode") }

// ASPNETCore reports whether a handler is the ASP.NET Core module.
func (h Handler) ASPNETCore() bool {
	m := strings.ToLower(h.Modules)
	return strings.HasPrefix(m, "aspnetcoremodule")
}

// PHP reports whether a handler runs PHP through FastCGI.
func (h Handler) PHP() bool {
	return strings.Contains(strings.ToLower(h.ScriptProcessor), "php") ||
		(strings.HasSuffix(strings.ToLower(h.Path), ".php") && strings.Contains(strings.ToLower(h.Modules), "fastcgi"))
}

// ---- XML ----

type xmlRule struct {
	Name           string `xml:"name,attr"`
	StopProcessing string `xml:"stopProcessing,attr"`
	Match          struct {
		URL string `xml:"url,attr"`
	} `xml:"match"`
	Action struct {
		Type string `xml:"type,attr"`
		URL  string `xml:"url,attr"`
	} `xml:"action"`
}

type xmlWebServer struct {
	Rewrite struct {
		Rules struct {
			ConfigSource string    `xml:"configSource,attr"`
			Rule         []xmlRule `xml:"rule"`
		} `xml:"rules"`
	} `xml:"rewrite"`
	Handlers struct {
		Add []struct {
			Name            string `xml:"name,attr"`
			Path            string `xml:"path,attr"`
			Modules         string `xml:"modules,attr"`
			ScriptProcessor string `xml:"scriptProcessor,attr"`
		} `xml:"add"`
	} `xml:"handlers"`
}

type xmlSystemWeb struct {
	Compilation *struct{} `xml:"compilation"`
	HTTPRuntime *struct{} `xml:"httpRuntime"`
	Pages       *struct{} `xml:"pages"`
}

type xmlWebConfig struct {
	WebServer xmlWebServer  `xml:"system.webServer"`
	SystemWeb *xmlSystemWeb `xml:"system.web"`
	Location  []struct {
		Path      string        `xml:"path,attr"`
		WebServer xmlWebServer  `xml:"system.webServer"`
		SystemWeb *xmlSystemWeb `xml:"system.web"`
	} `xml:"location"`
}

func (x xmlWebServer) into(w *WebConfig) {
	if x.Rewrite.Rules.ConfigSource != "" && w.RulesConfigSource == "" {
		w.RulesConfigSource = x.Rewrite.Rules.ConfigSource
	}
	for _, r := range x.Rewrite.Rules.Rule {
		w.Rules = append(w.Rules, RewriteRule{Name: r.Name, Match: r.Match.URL, ActionType: actionType(r.Action.Type), ActionURL: r.Action.URL,
			StopProcessing: strings.EqualFold(strings.TrimSpace(r.StopProcessing), "true")})
	}
	for _, h := range x.Handlers.Add {
		w.Handlers = append(w.Handlers, Handler{Name: h.Name, Path: h.Path, Modules: h.Modules, ScriptProcessor: h.ScriptProcessor})
	}
}

// actionType is the action's type; a rule with no type is read as a
// Rewrite (hand-written rules often leave it out).
func actionType(t string) string {
	t = strings.TrimSpace(t)
	if t == "" {
		return "Rewrite"
	}
	return t
}

func (s *xmlSystemWeb) classic() bool {
	return s != nil && (s.Compilation != nil || s.HTTPRuntime != nil || s.Pages != nil)
}

func decoder(data []byte) *xml.Decoder {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	dec.CharsetReader = func(label string, in io.Reader) (io.Reader, error) { return in, nil }
	return dec
}

// ParseWebConfig parses a web.config. Location elements that apply to the
// whole folder (path "" or ".") are read as part of it.
func ParseWebConfig(r io.Reader) (*WebConfig, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var x xmlWebConfig
	if err := decoder(data).Decode(&x); err != nil {
		return nil, fmt.Errorf("web.config: %w", err)
	}
	w := &WebConfig{SystemWeb: x.SystemWeb.classic()}
	x.WebServer.into(w)
	for _, l := range x.Location {
		if p := strings.TrimSpace(l.Path); p == "" || p == "." {
			l.WebServer.into(w)
			w.SystemWeb = w.SystemWeb || l.SystemWeb.classic()
		}
	}
	return w, nil
}

// LoadWebConfig reads the web.config in folder, and the rules file its
// rules' configSource names (a file in the same folder whose root element
// is <rules>). A missing web.config is an empty WebConfig (a site without
// one), not an error.
func LoadWebConfig(readFile func(string) ([]byte, error), folder string) (*WebConfig, error) {
	if readFile == nil {
		readFile = os.ReadFile
	}
	data, err := readFile(filepath.Join(folder, "web.config"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &WebConfig{}, nil
		}
		return nil, err
	}
	w, err := ParseWebConfig(bytes.NewReader(data))
	if err != nil || w.RulesConfigSource == "" {
		return w, err
	}
	src := filepath.Clean(filepath.FromSlash(w.RulesConfigSource))
	if filepath.IsAbs(src) || strings.HasPrefix(src, "..") {
		return w, nil
	}
	b, err := readFile(filepath.Join(folder, src))
	if err != nil {
		return w, nil
	}
	var rules struct {
		Rule []xmlRule `xml:"rule"`
	}
	if decoder(b).Decode(&rules) == nil {
		var x xmlWebServer
		x.Rewrite.Rules.Rule = rules.Rule
		x.into(w)
	}
	return w, nil
}

// LocationWebConfig returns the system.webServer settings applicationHost.config
// keeps for site in <location path="site"> elements (IIS Manager writes
// URL Rewrite rules there when the site's folder can't be written).
func LocationWebConfig(r io.Reader, site string) (*WebConfig, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var x xmlWebConfig
	if err := decoder(data).Decode(&x); err != nil {
		return nil, fmt.Errorf("applicationHost.config: %w", err)
	}
	w := &WebConfig{}
	for _, l := range x.Location {
		if strings.EqualFold(strings.Trim(strings.TrimSpace(l.Path), "/"), site) {
			l.WebServer.into(w)
			w.SystemWeb = w.SystemWeb || l.SystemWeb.classic()
		}
	}
	return w, nil
}

// Merge appends o's rules and handlers after w's. The order only decides
// which upstream is named first.
func (w *WebConfig) Merge(o *WebConfig) {
	if o == nil {
		return
	}
	w.Rules = append(w.Rules, o.Rules...)
	w.Handlers = append(w.Handlers, o.Handlers...)
	w.SystemWeb = w.SystemWeb || o.SystemWeb
	if w.RulesConfigSource == "" {
		w.RulesConfigSource = o.RulesConfigSource
	}
}
