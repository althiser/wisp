package requirements

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"sync"
)

//go:embed requirements.json
var catalogJSON []byte

// Catalog says how to satisfy known requirements (SPEC section 21, "The
// catalog"). It holds remedies only; finding a requirement never depends
// on it.
type Catalog struct {
	Version    int            `json:"version"`
	Programs   []Program      `json:"programs"`
	Packages   []PackageRule  `json:"packages"`
	Extensions []ExtensionRef `json:"extensions"`
	Services   []Service      `json:"services"`
	// IgnoreImages are compose images that are not requirements (proxies,
	// admin tools): NextServer routes the site itself.
	IgnoreImages []string `json:"ignoreImages"`
}

// Program is a program the catalog knows. Exe are the names it is run by
// (without .exe); Paths are folders it installs to off the PATH
// (%ProgramFiles% is expanded).
type Program struct {
	Name   string   `json:"name"`
	Title  string   `json:"title"`
	Exe    []string `json:"exe"`
	Winget string   `json:"winget,omitempty"`
	URL    string   `json:"url,omitempty"`
	Paths  []string `json:"paths,omitempty"`
}

// PackageRule maps apt and apk packages (Match: names, a trailing * matches
// any rest) to a program, to nothing (None: why Windows doesn't need it) or
// to Linux only (LinuxOnly: why it can't run on Windows).
type PackageRule struct {
	Match     []string `json:"match"`
	Program   string   `json:"program,omitempty"`
	None      string   `json:"none,omitempty"`
	LinuxOnly string   `json:"linuxOnly,omitempty"`
}

// ExtensionRef is a Postgres extension the managed build may lack: its
// extension pack (section 22), or NoWindows with the reason when no
// Windows build exists at all.
type ExtensionRef struct {
	Name      string `json:"name"`
	Title     string `json:"title"`
	Pack      string `json:"pack,omitempty"`
	Licence   string `json:"licence,omitempty"`
	NoWindows string `json:"noWindows,omitempty"`
}

// Service is a kind of server an app connects to. Provided: NextServer
// runs it (Postgres, Redis). Names are settings holding its address
// without a scheme (SMTP_HOST); Setting is the setting Use another server
// writes when none was found.
type Service struct {
	Name     string   `json:"name"`
	Title    string   `json:"title"`
	Schemes  []string `json:"schemes,omitempty"`
	Images   []string `json:"images,omitempty"`
	Names    []string `json:"names,omitempty"`
	Setting  string   `json:"setting"`
	Provided bool     `json:"provided,omitempty"`
}

var (
	defaultOnce    sync.Once
	defaultCatalog *Catalog
	defaultErr     error
)

// DefaultCatalog is the catalog shipped in the exe. It panics if the
// embedded file is broken (a test catches that).
func DefaultCatalog() *Catalog {
	defaultOnce.Do(func() { defaultCatalog, defaultErr = ParseCatalog(catalogJSON) })
	if defaultErr != nil {
		panic(defaultErr)
	}
	return defaultCatalog
}

// ParseCatalog reads a catalog and checks it: names are unique, package
// rules name known programs and say one thing, programs have an exe.
func ParseCatalog(b []byte) (*Catalog, error) {
	var c Catalog
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("requirements catalog: %w", err)
	}
	progs := map[string]bool{}
	for _, p := range c.Programs {
		if p.Name == "" || len(p.Exe) == 0 || progs[p.Name] {
			return nil, fmt.Errorf("requirements catalog: program %q has no exe or is listed twice", p.Name)
		}
		if p.Winget != "" && strings.ContainsAny(p.Winget, " \"'&|<>^%") {
			return nil, fmt.Errorf("requirements catalog: winget ID %q is not plain", p.Winget)
		}
		progs[p.Name] = true
	}
	for _, r := range c.Packages {
		n := 0
		for _, s := range []string{r.Program, r.None, r.LinuxOnly} {
			if s != "" {
				n++
			}
		}
		if n != 1 || len(r.Match) == 0 {
			return nil, fmt.Errorf("requirements catalog: package rule %v must say one thing", r.Match)
		}
		if r.Program != "" && !progs[r.Program] {
			return nil, fmt.Errorf("requirements catalog: package rule %v names unknown program %q", r.Match, r.Program)
		}
	}
	return &c, nil
}

// Program returns the catalog's program named name or run as name
// (python3 -> python), or nil.
func (c *Catalog) Program(name string) *Program {
	n := strings.ToLower(strings.TrimSuffix(strings.ToLower(name), ".exe"))
	for i := range c.Programs {
		p := &c.Programs[i]
		if p.Name == n {
			return p
		}
		for _, e := range p.Exe {
			if e == n {
				return p
			}
		}
	}
	return nil
}

// Package returns the rule for an apt or apk package, or nil.
func (c *Catalog) Package(name string) *PackageRule {
	n := strings.ToLower(name)
	for i := range c.Packages {
		for _, m := range c.Packages[i].Match {
			if globName(m, n) {
				return &c.Packages[i]
			}
		}
	}
	return nil
}

// Extension returns the catalog's entry for a Postgres extension, or nil.
func (c *Catalog) Extension(name string) *ExtensionRef {
	for i := range c.Extensions {
		if c.Extensions[i].Name == strings.ToLower(name) {
			return &c.Extensions[i]
		}
	}
	return nil
}

// Service returns the service named name, or nil.
func (c *Catalog) Service(name string) *Service {
	for i := range c.Services {
		if c.Services[i].Name == name {
			return &c.Services[i]
		}
	}
	return nil
}

// ServiceForScheme returns the service of a URL scheme, or nil.
func (c *Catalog) ServiceForScheme(scheme string) *Service {
	s := strings.ToLower(scheme)
	for i := range c.Services {
		for _, x := range c.Services[i].Schemes {
			if x == s {
				return &c.Services[i]
			}
		}
	}
	return nil
}

// ServiceForImage returns the service a container image runs, or nil.
func (c *Catalog) ServiceForImage(image string) *Service {
	n := imageName(image)
	for i := range c.Services {
		for _, m := range c.Services[i].Images {
			if globName(m, n) {
				return &c.Services[i]
			}
		}
	}
	return nil
}

// IgnoredImage reports whether image is a proxy or admin tool.
func (c *Catalog) IgnoredImage(image string) bool {
	n := imageName(image)
	for _, m := range c.IgnoreImages {
		if globName(m, n) {
			return true
		}
	}
	return false
}

// imageName is an image reference without registry prefix, tag or digest:
// "docker.io/library/postgres:16" -> "postgres".
func imageName(ref string) string {
	r := strings.ToLower(strings.TrimSpace(ref))
	if i := strings.Index(r, "@"); i >= 0 {
		r = r[:i]
	}
	if i := strings.LastIndex(r, ":"); i > strings.LastIndex(r, "/") {
		r = r[:i]
	}
	for _, p := range []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"} {
		r = strings.TrimPrefix(r, p)
	}
	return strings.TrimPrefix(r, "library/")
}

// globName matches a name against a pattern where * is any text.
func globName(pattern, name string) bool {
	ok, err := path.Match(strings.ToLower(pattern), name)
	return err == nil && ok
}
