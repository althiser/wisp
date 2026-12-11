package dockerimport

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Compose labels Docker Compose v2 puts on every container it creates.
const (
	LabelProject     = "com.docker.compose.project"
	LabelService     = "com.docker.compose.service"
	LabelWorkingDir  = "com.docker.compose.project.working_dir"
	LabelConfigFiles = "com.docker.compose.project.config_files"
	LabelOneoff      = "com.docker.compose.oneoff"
	LabelNumber      = "com.docker.compose.container-number"
)

// composeService is what the scan reads from one service of the compose
// files. Only the fields import needs; everything else (environment, ports,
// volumes, networks) is read from the containers themselves, where compose
// has already resolved it.
type composeService struct {
	Name       string
	Image      string
	HasBuild   bool
	ContextRaw string // as written
	Context    string // resolved against the project folder, in Docker's path namespace
	GitContext bool   // the context is a Git URL
	Dockerfile string
	// Command is compose's command:, nil when not set.
	Command []string
	// CommandShell: command: was a string (compose splits it like a shell).
	CommandShell  bool
	HasEntrypoint bool
	Restart       string
	Extends       bool
	Secrets       []string
	// Interpolated names fields whose text still holds ${...}: compose
	// resolved them from a .env file or the shell, which the scan does not
	// read.
	Interpolated []string
}

// composeProject is the merged compose files of one project.
type composeProject struct {
	Name     string
	Services map[string]*composeService
	Include  bool
	Secrets  []string // top-level secrets:
}

type composeFile struct {
	Name     string                    `yaml:"name"`
	Services map[string]composeFileSvc `yaml:"services"`
	Include  yaml.Node                 `yaml:"include"`
	Secrets  map[string]yaml.Node      `yaml:"secrets"`
}

type composeFileSvc struct {
	Image      string    `yaml:"image"`
	Build      yaml.Node `yaml:"build"`
	Command    yaml.Node `yaml:"command"`
	Entrypoint yaml.Node `yaml:"entrypoint"`
	Restart    string    `yaml:"restart"`
	Extends    yaml.Node `yaml:"extends"`
	Secrets    yaml.Node `yaml:"secrets"`
}

func hasInterp(s string) bool { return strings.Contains(strings.ReplaceAll(s, "$$", ""), "$") }

// parseCompose reads one compose file. base is the project folder, as
// Docker recorded it: compose resolves relative paths in every file against
// the project folder (by default the first file's folder), not against the
// file's own folder.
func parseCompose(data []byte, base string) (*composeProject, error) {
	var cf composeFile
	if err := yaml.Unmarshal(data, &cf); err != nil {
		return nil, fmt.Errorf("compose YAML: %w", err)
	}
	p := &composeProject{Name: cf.Name, Services: map[string]*composeService{}}
	p.Include = cf.Include.Kind != 0 && cf.Include.Tag != "!!null"
	for n := range cf.Secrets {
		p.Secrets = append(p.Secrets, n)
	}
	sort.Strings(p.Secrets)
	for name, s := range cf.Services {
		cs := &composeService{Name: name, Image: s.Image, Restart: s.Restart}
		if hasInterp(s.Image) {
			cs.Interpolated = append(cs.Interpolated, "image")
		}
		b := s.Build
		switch b.Kind {
		case yaml.ScalarNode:
			if b.Tag != "!!null" {
				cs.HasBuild, cs.ContextRaw = true, b.Value
			}
		case yaml.MappingNode:
			cs.HasBuild, cs.ContextRaw = true, "."
			for i := 0; i+1 < len(b.Content); i += 2 {
				switch b.Content[i].Value {
				case "context":
					cs.ContextRaw = b.Content[i+1].Value
				case "dockerfile":
					cs.Dockerfile = b.Content[i+1].Value
				}
			}
		}
		if cs.HasBuild {
			if hasInterp(cs.ContextRaw) {
				cs.Interpolated = append(cs.Interpolated, "build context")
			}
			if isGitContext(cs.ContextRaw) {
				cs.GitContext, cs.Context = true, cs.ContextRaw
			} else if base != "" {
				cs.Context = joinNative(base, cs.ContextRaw)
			}
		}
		switch s.Command.Kind {
		case yaml.ScalarNode:
			if s.Command.Tag != "!!null" {
				cs.Command, cs.CommandShell = splitShell(s.Command.Value), true
			}
		case yaml.SequenceNode:
			cs.Command = []string{}
			for _, n := range s.Command.Content {
				cs.Command = append(cs.Command, n.Value)
			}
		}
		for _, w := range cs.Command {
			if hasInterp(w) {
				cs.Interpolated = append(cs.Interpolated, "command")
				break
			}
		}
		cs.HasEntrypoint = s.Entrypoint.Kind != 0 && s.Entrypoint.Tag != "!!null"
		cs.Extends = s.Extends.Kind != 0 && s.Extends.Tag != "!!null"
		if s.Secrets.Kind == yaml.SequenceNode {
			for _, n := range s.Secrets.Content {
				switch n.Kind {
				case yaml.ScalarNode:
					cs.Secrets = append(cs.Secrets, n.Value)
				case yaml.MappingNode:
					for i := 0; i+1 < len(n.Content); i += 2 {
						if n.Content[i].Value == "source" {
							cs.Secrets = append(cs.Secrets, n.Content[i+1].Value)
						}
					}
				}
			}
		}
		p.Services[name] = cs
	}
	return p, nil
}

// merge overlays a later compose file on p: fields the later file sets win.
func (p *composeProject) merge(o *composeProject) {
	if o.Name != "" {
		p.Name = o.Name
	}
	p.Include = p.Include || o.Include
	p.Secrets = uniqSorted(append(p.Secrets, o.Secrets...))
	for name, s := range o.Services {
		b, ok := p.Services[name]
		if !ok {
			p.Services[name] = s
			continue
		}
		if s.Image != "" {
			b.Image = s.Image
		}
		if s.HasBuild {
			b.HasBuild, b.ContextRaw, b.Context, b.GitContext = true, s.ContextRaw, s.Context, s.GitContext
			if s.Dockerfile != "" {
				b.Dockerfile = s.Dockerfile
			}
		}
		if s.Command != nil {
			b.Command, b.CommandShell = s.Command, s.CommandShell
		}
		b.HasEntrypoint = b.HasEntrypoint || s.HasEntrypoint
		if s.Restart != "" {
			b.Restart = s.Restart
		}
		b.Extends = b.Extends || s.Extends
		b.Secrets = uniqSorted(append(b.Secrets, s.Secrets...))
		b.Interpolated = uniqSorted(append(b.Interpolated, s.Interpolated...))
	}
}

// splitShell splits a command line the way compose does for a string
// command: on blanks, honouring single and double quotes and backslashes.
func splitShell(s string) []string {
	var out []string
	var cur strings.Builder
	in := false
	var quote rune
	esc := false
	for _, r := range s {
		switch {
		case esc:
			cur.WriteRune(r)
			esc = false
			in = true
		case r == '\\' && quote != '\'':
			esc = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if in {
		out = append(out, cur.String())
	}
	return out
}

// joinCommand turns an argv into one command line, quoting words that need
// it.
func joinCommand(argv []string) string {
	parts := make([]string, 0, len(argv))
	for _, w := range argv {
		if w == "" || strings.ContainsAny(w, " \t\"'\\$&|;<>()") {
			w = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(w) + `"`
		}
		parts = append(parts, w)
	}
	return strings.Join(parts, " ")
}

func uniqSorted(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	sort.Strings(s)
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}
