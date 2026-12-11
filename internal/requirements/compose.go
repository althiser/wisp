package requirements

import (
	"fmt"
	"path"
	"strings"

	"gopkg.in/yaml.v3"
)

// ---- Dockerfile ----

func (c *collector) dockerfile() {
	var names []string
	if c.src.Dockerfile != "" {
		names = []string{c.src.Dockerfile}
	} else {
		names = []string{path.Join(c.src.App, "Dockerfile"), "Dockerfile"}
	}
	for _, f := range names {
		b, ok := c.read(f)
		if !ok {
			continue
		}
		c.df, c.dfAt = ParseDockerfile(string(b)), f
		break
	}
	if c.df == nil {
		return
	}
	install, build := c.df.Recipe()
	add := func(name, title string, steps []Step) {
		if len(steps) == 0 {
			return
		}
		parts := make([]string, 0, len(steps))
		r := Requirement{Kind: KindCommand, Name: name, Title: title}
		for _, s := range steps {
			parts = append(parts, s.Command)
			r.Evidence = append(r.Evidence, Evidence{File: c.dfAt, Line: s.Line, Text: "RUN " + shorten(s.Command, 100)})
		}
		r.Command = strings.Join(parts, " && ")
		c.s.add(r)
	}
	add("install", "The install command", install)
	add("build", "The build command", build)
	if st := c.df.Start(); st != "" {
		c.s.add(Requirement{Kind: KindCommand, Name: "start", Title: "The start command", Command: st,
			Evidence: []Evidence{{File: c.dfAt, Text: "CMD " + shorten(st, 100)}}})
	}
	for _, p := range c.df.SystemPackages() {
		ev := Evidence{File: c.dfAt, Line: p.Line, Text: p.Manager + " " + p.Name}
		rule := c.cat.Package(p.Name)
		switch {
		case rule == nil:
			c.s.add(Requirement{Kind: KindPackage, Name: p.Name, Title: p.Name, Evidence: []Evidence{ev}})
		case rule.Program != "":
			c.program(rule.Program, ev)
		case rule.LinuxOnly != "":
			c.s.add(Requirement{Kind: KindPackage, Name: p.Name, Title: p.Name, Detail: rule.LinuxOnly, Evidence: []Evidence{ev}})
		}
	}
}

// Recipe returns the steps of the Dockerfile's own recipe: the install
// steps before the first build step, and every build step, in order.
func (d *Dockerfile) Recipe() (install, build []Step) {
	for _, s := range d.Steps() {
		switch s.Kind {
		case StepBuild:
			build = append(build, s)
		case StepInstall:
			if len(build) == 0 {
				install = append(install, s)
			}
		}
	}
	return install, build
}

// ---- Compose file (the Compose Specification) ----

var composeNames = []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"}

type composeDoc struct {
	Services map[string]composeSvc `yaml:"services"`
	X        *xNextServer          `yaml:"x-nextserver"`
}

type composeSvc struct {
	Image       string       `yaml:"image"`
	Build       yaml.Node    `yaml:"build"`
	Environment yaml.Node    `yaml:"environment"`
	X           *xNextServer `yaml:"x-nextserver"`
}

// xNextServer is the x-nextserver extension: needs states requirements,
// ignore waives them (by name, service or image).
type xNextServer struct {
	Needs  []string `yaml:"needs"`
	Ignore []string `yaml:"ignore"`
}

// imageExtensions are extensions a database image brings.
var imageExtensions = map[string]string{"timescale/timescaledb*": "timescaledb", "timescale/timescaledb-ha": "timescaledb",
	"postgis/postgis": "postgis", "pgvector/pgvector": "vector", "ankane/pgvector": "vector"}

// compose reads the compose file and returns the names its x-nextserver
// ignore lists.
func (c *collector) compose() []string {
	var names []string
	if len(c.src.Compose) > 0 {
		names = c.src.Compose
	} else {
		for _, d := range []string{c.src.App, ""} {
			for _, n := range composeNames {
				names = append(names, path.Join(d, n))
			}
		}
	}
	var ignore []string
	seen := map[string]bool{}
	for _, f := range names {
		if seen[f] {
			continue
		}
		seen[f] = true
		b, ok := c.read(f)
		if !ok {
			continue
		}
		var doc composeDoc
		if yaml.Unmarshal(b, &doc) != nil {
			continue
		}
		if doc.X != nil {
			ignore = append(ignore, doc.X.Ignore...)
			c.needs(f, doc.X.Needs)
		}
		for _, name := range sortedKeys(doc.Services) {
			svc := doc.Services[name]
			if svc.X != nil {
				ignore = append(ignore, svc.X.Ignore...)
				c.needs(f, svc.X.Needs)
			}
			if !svc.Build.IsZero() || svc.Image == "" {
				// The app's own services: their settings point at the others.
				vals := composeEnv(svc.Environment)
				c.noAddr = c.src.SettingNamesOnly
				c.settingValues(vals, func(k string) Evidence {
					return Evidence{File: f, Text: name + ": " + k}
				})
				c.noAddr = false
				continue
			}
			ev := Evidence{File: f, Text: fmt.Sprintf("%s: image %s", name, svc.Image)}
			if c.cat.IgnoredImage(svc.Image) {
				continue
			}
			if s := c.cat.ServiceForImage(svc.Image); s != nil {
				c.s.add(Requirement{Kind: KindService, Name: s.Name, Title: s.Title, Evidence: []Evidence{ev}})
			} else {
				n := imageName(svc.Image)
				if i := strings.LastIndex(n, "/"); i >= 0 {
					n = n[i+1:]
				}
				c.s.add(Requirement{ID: ID(KindService, n), Kind: KindService, Name: n, Title: svc.Image, Evidence: []Evidence{ev}})
			}
			img := imageName(svc.Image)
			for pat, ext := range imageExtensions {
				if globName(pat, img) {
					c.extension(ext, ev)
				}
			}
			alias := img
			if s := c.cat.ServiceForImage(svc.Image); s != nil {
				alias = s.Name
			}
			ignoreAlias(&ignore, name, alias)
		}
	}
	return ignore
}

// ignoreAlias: an ignored compose service name also waives the requirement
// its image made (ignore: [mail] with mail: image mailhog/mailhog waives
// smtp, which the app's SMTP_HOST setting needed only for it).
func ignoreAlias(ignore *[]string, service, name string) {
	for _, x := range *ignore {
		if strings.EqualFold(x, service) {
			if i := strings.LastIndex(name, "/"); i >= 0 {
				name = name[i+1:]
			}
			*ignore = append(*ignore, name)
			return
		}
	}
}

// needs adds what x-nextserver needs states: a catalog program, service or
// extension by name, else a program.
func (c *collector) needs(file string, names []string) {
	for _, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" {
			continue
		}
		ev := Evidence{File: file, Text: "x-nextserver needs " + n}
		switch {
		case c.cat.Service(n) != nil:
			s := c.cat.Service(n)
			c.s.add(Requirement{Kind: KindService, Name: s.Name, Title: s.Title, Evidence: []Evidence{ev}})
		case c.cat.Extension(n) != nil:
			c.extension(n, ev)
		case c.cat.Program(n) != nil:
			c.program(c.cat.Program(n).Name, ev)
		default:
			c.program(n, ev)
		}
	}
}

// composeEnv reads environment: as a map or a list of KEY=value.
func composeEnv(n yaml.Node) map[string]string {
	out := map[string]string{}
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			out[n.Content[i].Value] = n.Content[i+1].Value
		}
	case yaml.SequenceNode:
		for _, x := range n.Content {
			if k, v, ok := strings.Cut(x.Value, "="); ok {
				out[k] = v
			}
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
