package requirements

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
)

// FS is what collecting reads. Names are OS paths joined from Source.Top.
// detect.FS satisfies it, so a sparse copy of a GitHub commit works too.
type FS interface {
	ReadFile(name string) ([]byte, error)
	ReadDir(name string) ([]fs.DirEntry, error)
}

// Source says what to read.
type Source struct {
	FS  FS
	Top string // the source top, an OS path
	// App is the app folder relative to Top (slash form, "" the top);
	// Packages are further folders whose code the app runs or builds (the
	// workspace packages it depends on, its background apps).
	App      string
	Packages []string
	// Dockerfile and Compose are files relative to Top to read; empty
	// means look for the usual names in App, then at the top.
	Dockerfile string
	Compose    []string
	// Settings are the site's settings, read for service addresses.
	// SettingNamesOnly keeps their addresses out of the requirements (an
	// import plan never holds a container's values).
	Settings         map[string]string
	SettingNamesOnly bool
	// NodeVersion is the version detection chose ("" the newest LTS) and
	// NodeFrom where it came from.
	NodeVersion string
	// Light skips what needs many reads (lockfiles, scanning sources):
	// for a GitHub commit read file by file.
	Light bool
}

// Collect finds what the project in src needs. cat may be nil (the
// shipped catalog).
func Collect(src Source, cat *Catalog) []Requirement {
	if cat == nil {
		cat = DefaultCatalog()
	}
	c := &collector{src: src, cat: cat, s: newSet(), entries: maxEntries}
	dirs := c.codeDirs()
	for _, d := range dirs {
		c.pkg(d) // dependency names first: their bins are not programs
	}
	c.sql(dirs)
	c.envFiles()
	c.settings()
	if !src.Light {
		c.lockfiles()
		c.sources(dirs)
	}
	c.scripts(dirs)
	c.browsers(dirs)
	c.dockerfile()
	ignore := c.compose()
	c.node()
	for _, n := range ignore {
		c.ignore(n)
	}
	return c.s.list()
}

type collector struct {
	src Source
	cat *Catalog
	s   *set
	// deps are the dependency names of the packages read (their bins are
	// not programs to look for).
	deps   map[string]bool
	df     *Dockerfile
	dfAt   string
	noAddr bool
	// entries is what is left of the walk's entry budget.
	entries int
}

// abs is the OS path of a folder or file relative to the top.
func (c *collector) abs(rel string) string {
	if rel == "" {
		return c.src.Top
	}
	if filepath.IsAbs(rel) {
		return rel // a compose file outside the source
	}
	return filepath.Join(c.src.Top, filepath.FromSlash(rel))
}

func (c *collector) read(rel string) ([]byte, bool) {
	b, err := c.src.FS.ReadFile(c.abs(rel))
	if err != nil {
		return nil, false
	}
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF}), true
}

// codeDirs are the app folder, the packages, and the top, each once.
func (c *collector) codeDirs() []string {
	var out []string
	seen := map[string]bool{}
	for _, d := range append(append([]string{c.src.App}, c.src.Packages...), "") {
		d = strings.Trim(path.Clean("/"+d), "/")
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

type pkgJSON struct {
	Name         string            `json:"name"`
	Scripts      map[string]string `json:"scripts"`
	Dependencies map[string]string `json:"dependencies"`
	DevDeps      map[string]string `json:"devDependencies"`
	OptDeps      map[string]string `json:"optionalDependencies"`
	Engines      map[string]string `json:"engines"`
}

func (c *collector) pkg(dir string) *pkgJSON {
	b, ok := c.read(path.Join(dir, "package.json"))
	if !ok {
		return nil
	}
	var p pkgJSON
	if json.Unmarshal(b, &p) != nil {
		return nil
	}
	if c.deps == nil {
		c.deps = map[string]bool{}
	}
	for _, m := range []map[string]string{p.Dependencies, p.DevDeps, p.OptDeps} {
		for k := range m {
			c.deps[k] = true
			if i := strings.LastIndex(k, "/"); i >= 0 {
				c.deps[k[i+1:]] = true
			}
		}
	}
	return &p
}

// skipDir: folders never read for requirements.
func skipDir(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch strings.ToLower(name) {
	case "node_modules", "dist", "build", "out", "coverage", "target", "vendor", "bower_components", "tmp", "temp":
		return true
	}
	return false
}

// walk calls fn for each file under rel (slash paths relative to the top),
// depth-first in name order, until fn has counted max files (it returns
// whether a file counted) or the walk's entry budget is spent; skipSrc also
// leaves out test, script and documentation folders.
func (c *collector) walk(rel string, depth int, max *int, skipSrc bool, fn func(file string) bool) {
	if depth < 0 || *max <= 0 || c.entries <= 0 {
		return
	}
	ents, err := c.src.FS.ReadDir(c.abs(rel))
	if err != nil {
		return
	}
	for _, e := range ents {
		if *max <= 0 || c.entries <= 0 {
			return
		}
		c.entries--
		name := e.Name()
		p := path.Join(rel, name)
		if e.IsDir() {
			if skipDir(name) || (skipSrc && skipSourceDir(name)) {
				continue
			}
			c.walk(p, depth-1, max, skipSrc, fn)
			continue
		}
		if fn(p) {
			*max--
		}
	}
}

// maxEntries bounds the folder entries one collection looks at.
const maxEntries = 60000

func skipSourceDir(name string) bool {
	switch strings.ToLower(name) {
	case "test", "tests", "__tests__", "__mocks__", "e2e", "spec", "fixtures", "testdata", "scripts", "docs", "examples",
		"stories", "storybook", "public", "static", "assets", "bench", "benchmarks", "loadtest", "migrations", "drizzle":
		return true
	}
	return false
}

// ignore drops requirements a compose file's x-nextserver ignore lists.
func (c *collector) ignore(name string) {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return
	}
	for _, id := range append([]string{}, c.s.order...) {
		r := c.s.byID[id]
		if r.ID == n || strings.ToLower(r.Name) == n {
			c.s.remove(id)
		}
	}
}
