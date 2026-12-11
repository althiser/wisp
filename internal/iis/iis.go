// Package iis reads IIS configuration without changing it: the sites,
// applications, physical paths and bindings in applicationHost.config
// ([ParseApplicationHost]), and the HTTP.sys certificate bindings that
// "netsh http show sslcert" lists ([ParseSSLCertBindings]).
//
// It is used to name what holds a port (SPEC section 17) and is the reader
// Import from IIS builds on (SPEC section 18). Nothing here runs a command
// or writes a file; callers run netsh themselves and pass its output.
package iis

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Config is what NextServer reads from applicationHost.config.
type Config struct {
	Sites    []Site
	AppPools []AppPool
}

// Site is one IIS site.
type Site struct {
	Name string
	ID   int
	// ServerAutoStart is the site's serverAutoStart attribute (IIS's
	// default, true, when absent).
	ServerAutoStart bool
	Applications    []Application
	Bindings        []Binding
}

// Application is one application of a site ("/" is the root).
type Application struct {
	Path               string
	AppPool            string // "" means the site default (siteDefaults/applicationDefaults)
	VirtualDirectories []VirtualDirectory
}

// VirtualDirectory maps a URL path inside an application to a folder.
type VirtualDirectory struct {
	Path string
	// PhysicalPath is the folder as written in the file, environment
	// variables unexpanded (%SystemDrive%\inetpub\wwwroot); see ExpandPath.
	PhysicalPath string
}

// AppPool is one application pool.
type AppPool struct {
	Name string
	// ManagedRuntimeVersion is "" for "No Managed Code", else "v4.0" or
	// "v2.0" (classic ASP.NET).
	ManagedRuntimeVersion string
	ManagedPipelineMode   string
	AutoStart             bool
}

// Binding is one site binding.
type Binding struct {
	Protocol string // http, https, net.tcp, ...
	// Information is bindingInformation as written ("*:443:www.example.com").
	Information string
	// IP is the binding's address; "" for all unassigned ("*").
	IP string
	// Port is 0 for a binding that is not ip:port:host (net.tcp and others).
	Port int
	// Host is the host name; "" answers any name.
	Host string
	// CertificateHash is the SHA-1 thumbprint, upper case, "" if none.
	CertificateHash      string
	CertificateStoreName string // usually "My" or "WebHosting"
	// SSLFlags: 1 = SNI, 2 = central certificate store.
	SSLFlags int
}

// SNI reports whether the binding requires Server Name Indication.
func (b Binding) SNI() bool { return b.SSLFlags&1 != 0 }

// CentralCertificateStore reports whether the binding takes its certificate
// from the IIS central certificate store (a folder of PFX files).
func (b Binding) CentralCertificateStore() bool { return b.SSLFlags&2 != 0 }

// HTTP reports whether the binding is http or https.
func (b Binding) HTTP() bool { return b.Protocol == "http" || b.Protocol == "https" }

// Matches reports whether the binding takes connections on port at
// address ip ("" or an unspecified address: any address).
func (b Binding) Matches(ip string, port int) bool {
	if !b.HTTP() || b.Port != port {
		return false
	}
	if b.IP == "" || ip == "" {
		return true
	}
	a, c := net.ParseIP(b.IP), net.ParseIP(ip)
	if a == nil || c == nil {
		return strings.EqualFold(b.IP, ip)
	}
	return a.IsUnspecified() || c.IsUnspecified() || a.Equal(c)
}

// PhysicalPath is the folder of the site's root application ("/" with its
// "/" virtual directory), unexpanded; "" if none.
func (s Site) PhysicalPath() string {
	for _, a := range s.Applications {
		if a.Path != "/" {
			continue
		}
		for _, v := range a.VirtualDirectories {
			if v.Path == "/" {
				return v.PhysicalPath
			}
		}
	}
	return ""
}

// RootAppPool is the application pool of the site's root application.
func (s Site) RootAppPool() string {
	for _, a := range s.Applications {
		if a.Path == "/" {
			return a.AppPool
		}
	}
	return ""
}

// AppPool returns the named pool, or false.
func (c *Config) AppPool(name string) (AppPool, bool) {
	for _, p := range c.AppPools {
		if strings.EqualFold(p.Name, name) {
			return p, true
		}
	}
	return AppPool{}, false
}

// SiteBinding is one binding with the site it belongs to.
type SiteBinding struct {
	Site    string
	Binding Binding
}

// BindingsOn returns the http and https bindings that take connections on
// port at address ip ("" for any address), in file order.
func (c *Config) BindingsOn(ip string, port int) []SiteBinding {
	var out []SiteBinding
	for _, s := range c.Sites {
		for _, b := range s.Bindings {
			if b.Matches(ip, port) {
				out = append(out, SiteBinding{Site: s.Name, Binding: b})
			}
		}
	}
	return out
}

// DefaultPath is applicationHost.config under %windir%.
func DefaultPath() string {
	win := os.Getenv("windir")
	if win == "" {
		win = os.Getenv("SystemRoot")
	}
	if win == "" {
		win = `C:\Windows`
	}
	return filepath.Join(win, "System32", "inetsrv", "config", "applicationHost.config")
}

// Load reads and parses the file at path. A missing file is returned as an
// error satisfying os.IsNotExist (IIS is not installed).
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseApplicationHost(bytes.NewReader(data))
}

// ---- XML ----

type xmlConfig struct {
	AppHost struct {
		AppPools struct {
			Add []struct {
				Name                  string  `xml:"name,attr"`
				ManagedRuntimeVersion *string `xml:"managedRuntimeVersion,attr"`
				ManagedPipelineMode   string  `xml:"managedPipelineMode,attr"`
				AutoStart             string  `xml:"autoStart,attr"`
			} `xml:"add"`
			Defaults struct {
				ManagedRuntimeVersion *string `xml:"managedRuntimeVersion,attr"`
			} `xml:"applicationPoolDefaults"`
		} `xml:"applicationPools"`
		Sites struct {
			Site []struct {
				Name            string `xml:"name,attr"`
				ID              string `xml:"id,attr"`
				ServerAutoStart string `xml:"serverAutoStart,attr"`
				Application     []struct {
					Path    string `xml:"path,attr"`
					AppPool string `xml:"applicationPool,attr"`
					VDir    []struct {
						Path         string `xml:"path,attr"`
						PhysicalPath string `xml:"physicalPath,attr"`
					} `xml:"virtualDirectory"`
				} `xml:"application"`
				Bindings struct {
					Binding []struct {
						Protocol             string `xml:"protocol,attr"`
						Information          string `xml:"bindingInformation,attr"`
						CertificateHash      string `xml:"certificateHash,attr"`
						CertificateStoreName string `xml:"certificateStoreName,attr"`
						SSLFlags             string `xml:"sslFlags,attr"`
					} `xml:"binding"`
				} `xml:"bindings"`
			} `xml:"site"`
			AppDefaults struct {
				AppPool string `xml:"applicationPool,attr"`
			} `xml:"applicationDefaults"`
		} `xml:"sites"`
	} `xml:"system.applicationHost"`
}

// ParseApplicationHost parses applicationHost.config. Sections other than
// system.applicationHost are ignored, as are attributes NextServer does not
// use.
func ParseApplicationHost(r io.Reader) (*Config, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var x xmlConfig
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	dec.CharsetReader = func(label string, in io.Reader) (io.Reader, error) {
		// The file is UTF-8 in practice whatever its declaration says.
		return in, nil
	}
	if err := dec.Decode(&x); err != nil {
		return nil, fmt.Errorf("applicationHost.config: %w", err)
	}
	out := &Config{}
	defRuntime := "v4.0"
	if d := x.AppHost.AppPools.Defaults.ManagedRuntimeVersion; d != nil {
		defRuntime = *d
	}
	for _, p := range x.AppHost.AppPools.Add {
		ap := AppPool{Name: p.Name, ManagedPipelineMode: p.ManagedPipelineMode, AutoStart: !strings.EqualFold(p.AutoStart, "false"),
			ManagedRuntimeVersion: defRuntime}
		if p.ManagedRuntimeVersion != nil {
			ap.ManagedRuntimeVersion = *p.ManagedRuntimeVersion
		}
		out.AppPools = append(out.AppPools, ap)
	}
	defPool := x.AppHost.Sites.AppDefaults.AppPool
	for _, xs := range x.AppHost.Sites.Site {
		s := Site{Name: xs.Name, ServerAutoStart: !strings.EqualFold(strings.TrimSpace(xs.ServerAutoStart), "false")}
		s.ID, _ = strconv.Atoi(strings.TrimSpace(xs.ID))
		for _, xa := range xs.Application {
			a := Application{Path: xa.Path, AppPool: xa.AppPool}
			if a.AppPool == "" {
				a.AppPool = defPool
			}
			for _, v := range xa.VDir {
				a.VirtualDirectories = append(a.VirtualDirectories, VirtualDirectory{Path: v.Path, PhysicalPath: v.PhysicalPath})
			}
			s.Applications = append(s.Applications, a)
		}
		for _, xb := range xs.Bindings.Binding {
			b := Binding{Protocol: strings.ToLower(strings.TrimSpace(xb.Protocol)), Information: xb.Information,
				CertificateHash: strings.ToUpper(strings.TrimSpace(xb.CertificateHash)), CertificateStoreName: xb.CertificateStoreName}
			b.SSLFlags, _ = strconv.Atoi(strings.TrimSpace(xb.SSLFlags))
			if b.HTTP() {
				b.IP, b.Port, b.Host = ParseBindingInformation(xb.Information)
			}
			s.Bindings = append(s.Bindings, b)
		}
		out.Sites = append(out.Sites, s)
	}
	return out, nil
}

// ParseBindingInformation splits an http(s) bindingInformation
// "ip:port:host" ("*:443:www.example.com", "[::1]:80:", "10.0.0.5:443:").
// ip is "" for "*"; port is 0 when it cannot be read.
func ParseBindingInformation(info string) (ip string, port int, host string) {
	info = strings.TrimSpace(info)
	rest := info
	if strings.HasPrefix(rest, "[") {
		end := strings.Index(rest, "]")
		if end < 0 {
			return "", 0, ""
		}
		ip, rest = rest[1:end], strings.TrimPrefix(rest[end+1:], ":")
	} else {
		i := strings.Index(rest, ":")
		if i < 0 {
			return "", 0, ""
		}
		ip, rest = rest[:i], rest[i+1:]
	}
	if ip == "*" {
		ip = ""
	}
	p, h, _ := strings.Cut(rest, ":")
	port, _ = strconv.Atoi(p)
	return ip, port, strings.ToLower(strings.TrimSpace(h))
}

var envRef = regexp.MustCompile(`%([^%]+)%`)

// ExpandPath expands %NAME% references with getenv (os.Getenv when nil),
// leaving unknown names as they are.
func ExpandPath(p string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	return envRef.ReplaceAllStringFunc(p, func(m string) string {
		if v := getenv(m[1 : len(m)-1]); v != "" {
			return v
		}
		return m
	})
}

// ---- netsh http show sslcert ----

// SSLCertBinding is one HTTP.sys certificate binding.
type SSLCertBinding struct {
	// Address is the binding as listed: "0.0.0.0:443", "[::]:443",
	// "www.example.com:443" (SNI) or "443" (central certificate store).
	Address string
	// Kind is "ipport", "hostnameport" or "ccs".
	Kind            string
	IP              string // for ipport; "" for 0.0.0.0 and [::]
	Host            string // for hostnameport
	Port            int
	CertificateHash string // upper case
	StoreName       string
	AppID           string
}

// Matches reports whether the binding takes connections on port at ip
// ("" for any address).
func (b SSLCertBinding) Matches(ip string, port int) bool {
	if b.Port != port {
		return false
	}
	if b.Kind != "ipport" || b.IP == "" || ip == "" {
		return true
	}
	a, c := net.ParseIP(b.IP), net.ParseIP(ip)
	return a == nil || c == nil || c.IsUnspecified() || a.Equal(c)
}

// ParseSSLCertBindings parses the output of "netsh http show sslcert". Each
// binding is a block of "Name : value" lines; the block's first value that
// is an address with a port is the binding, so it does not depend on the
// display language for that. The hash, store and application ID are read
// from their English labels when present.
func ParseSSLCertBindings(text string) []SSLCertBinding {
	var out []SSLCertBinding
	var cur *SSLCertBinding
	flush := func() {
		if cur != nil && cur.Address != "" {
			out = append(out, *cur)
		}
		cur = nil
	}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		name, value, ok := strings.Cut(line, " : ")
		if !ok {
			continue
		}
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
		if cur == nil {
			b, ok := parseSSLAddress(name, value)
			if !ok {
				continue
			}
			cur = &b
			continue
		}
		switch {
		case strings.HasPrefix(name, "certificate hash"):
			cur.CertificateHash = strings.ToUpper(value)
		case strings.HasPrefix(name, "certificate store name"):
			cur.StoreName = value
		case strings.HasPrefix(name, "application id"):
			cur.AppID = value
		}
	}
	flush()
	return out
}

func parseSSLAddress(name, value string) (SSLCertBinding, bool) {
	b := SSLCertBinding{Address: value}
	if p, err := strconv.Atoi(value); err == nil && strings.Contains(name, "central") {
		b.Kind, b.Port = "ccs", p
		return b, true
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		return b, false
	}
	p, err := strconv.Atoi(port)
	if err != nil || p <= 0 {
		return b, false
	}
	b.Port = p
	if ip := net.ParseIP(host); ip != nil {
		b.Kind = "ipport"
		if !ip.IsUnspecified() {
			b.IP = ip.String()
		}
		return b, true
	}
	b.Kind, b.Host = "hostnameport", strings.ToLower(host)
	return b, true
}
