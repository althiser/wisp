package requirements

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"
)

// Dockerfile is what the requirements and the import read from a
// Dockerfile: its stages with their RUN steps, copies, working folders and
// start command.
type Dockerfile struct {
	Stages []Stage
}

// Stage is one FROM section.
type Stage struct {
	Name string // the AS name, lower case ("" when none)
	// Base is the base image with ARG defaults applied, lower case; From
	// is the index of the stage it builds on (-1 for an image).
	Base string
	From int
	Line int
	// Runs are the RUN steps, each with the working folder it ran in.
	Runs   []Run
	Copies []DockerCopy
	// Cmd and Entrypoint as command lines ("" when not set in the stage);
	// Workdir is the stage's last WORKDIR.
	Cmd, Entrypoint string
	Workdir         string
}

// Run is one RUN instruction.
type Run struct {
	Line    int
	Workdir string // absolute in the image ("" when it uses a variable)
	Command string // shell form, or the exec form joined with spaces
}

// DockerCopy is one COPY or ADD: From is the --from stage or image ("" for
// the build context).
type DockerCopy struct {
	From      string
	Src, Dest string // Dest absolute in the image
	Line      int
}

var reArgRef = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)(?::?-([^}]*))?\}?`)

type dfLine struct {
	n    int
	text string
}

// dockerLines joins continuation lines and drops comments, keeping each
// instruction's first line number.
func dockerLines(s string) []dfLine {
	var out []dfLine
	var cur strings.Builder
	start := 0
	for i, raw := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if cur.Len() == 0 {
			start = i + 1
		}
		if strings.HasSuffix(line, "\\") {
			cur.WriteString(strings.TrimSuffix(line, "\\"))
			cur.WriteByte(' ')
			continue
		}
		cur.WriteString(line)
		if t := strings.TrimSpace(cur.String()); t != "" {
			out = append(out, dfLine{start, t})
		}
		cur.Reset()
	}
	if t := strings.TrimSpace(cur.String()); t != "" {
		out = append(out, dfLine{start, t})
	}
	return out
}

// ParseDockerfile reads a Dockerfile. It never fails: what it can't read
// is left out.
func ParseDockerfile(text string) *Dockerfile {
	df := &Dockerfile{}
	args := map[string]string{}
	byName := map[string]int{}
	var st *Stage
	for _, l := range dockerLines(text) {
		instr, rest, _ := strings.Cut(l.text, " ")
		rest = strings.TrimSpace(rest)
		switch strings.ToUpper(instr) {
		case "ARG":
			if st != nil {
				continue
			}
			for _, a := range strings.Fields(rest) {
				k, v, _ := strings.Cut(a, "=")
				args[k] = strings.Trim(v, `"'`)
			}
		case "FROM":
			f := strings.Fields(rest)
			for len(f) > 0 && strings.HasPrefix(f[0], "--") {
				f = f[1:]
			}
			if len(f) == 0 {
				continue
			}
			img := strings.ToLower(reArgRef.ReplaceAllStringFunc(f[0], func(m string) string {
				sm := reArgRef.FindStringSubmatch(m)
				if v, ok := args[sm[1]]; ok && v != "" {
					return v
				}
				return sm[2]
			}))
			s := Stage{Base: img, From: -1, Line: l.n, Workdir: "/"}
			if i, ok := byName[img]; ok {
				s.From = i
				s.Workdir = df.Stages[i].Workdir
			}
			if len(f) >= 3 && strings.EqualFold(f[1], "AS") {
				s.Name = strings.ToLower(f[2])
			}
			df.Stages = append(df.Stages, s)
			st = &df.Stages[len(df.Stages)-1]
			byName[st.Name] = len(df.Stages) - 1
			if st.Name == "" {
				delete(byName, "")
			}
		case "WORKDIR":
			if st == nil {
				continue
			}
			w := strings.Trim(rest, `"'`)
			switch {
			case strings.Contains(w, "$"):
				st.Workdir = ""
			case path.IsAbs(w):
				st.Workdir = path.Clean(w)
			case st.Workdir != "":
				st.Workdir = path.Join(st.Workdir, w)
			}
		case "RUN":
			if st == nil {
				continue
			}
			cmd := rest
			for strings.HasPrefix(cmd, "--") { // --mount=..., --network=...
				_, cmd, _ = strings.Cut(cmd, " ")
				cmd = strings.TrimSpace(cmd)
			}
			st.Runs = append(st.Runs, Run{Line: l.n, Workdir: st.Workdir, Command: execForm(cmd)})
		case "COPY", "ADD":
			if st == nil {
				continue
			}
			f := strings.Fields(rest)
			from := ""
			for len(f) > 0 && strings.HasPrefix(f[0], "--") {
				if v, ok := strings.CutPrefix(f[0], "--from="); ok {
					from = strings.ToLower(v)
				}
				f = f[1:]
			}
			if len(f) != 2 || strings.HasPrefix(f[0], "[") {
				continue
			}
			src, dest := strings.Trim(f[0], `"'`), strings.Trim(f[1], `"'`)
			if strings.Contains(dest, "$") {
				continue
			}
			if !path.IsAbs(dest) {
				if st.Workdir == "" {
					continue
				}
				dest = path.Join(st.Workdir, dest)
			}
			st.Copies = append(st.Copies, DockerCopy{From: from, Src: src, Dest: path.Clean(dest), Line: l.n})
		case "CMD":
			if st != nil {
				st.Cmd = execForm(rest)
			}
		case "ENTRYPOINT":
			if st != nil {
				st.Entrypoint = execForm(rest)
			}
		}
	}
	return df
}

// execForm turns ["a","b"] into "a b"; shell form is returned as is.
func execForm(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "[") {
		var argv []string
		if json.Unmarshal([]byte(s), &argv) == nil {
			for i, a := range argv {
				if strings.ContainsAny(a, " \t") {
					argv[i] = `"` + a + `"`
				}
			}
			return strings.Join(argv, " ")
		}
	}
	return s
}

// Chain is the stages that make the final image, in file order: the last
// stage, the stages it builds on, and the stages it copies from, followed
// through.
func (d *Dockerfile) Chain() []int {
	if len(d.Stages) == 0 {
		return nil
	}
	in := map[int]bool{}
	var walk func(i int)
	walk = func(i int) {
		if i < 0 || in[i] {
			return
		}
		in[i] = true
		s := d.Stages[i]
		walk(s.From)
		for _, c := range s.Copies {
			if c.From == "" {
				continue
			}
			for j, t := range d.Stages {
				if j != i && (t.Name == c.From || c.From == itoa(j)) {
					walk(j)
				}
			}
		}
	}
	walk(len(d.Stages) - 1)
	var out []int
	for i := range d.Stages {
		if in[i] {
			out = append(out, i)
		}
	}
	return out
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// Start is the final stage's start command: ENTRYPOINT then CMD, as
// Docker joins them (inherited from the stage it builds on when unset).
func (d *Dockerfile) Start() string {
	if len(d.Stages) == 0 {
		return ""
	}
	var ep, cmd string
	for i := len(d.Stages) - 1; i >= 0; {
		s := d.Stages[i]
		if ep == "" {
			ep = s.Entrypoint
		}
		if cmd == "" {
			cmd = s.Cmd
		}
		i = s.From
	}
	return strings.TrimSpace(ep + " " + cmd)
}

// Step kinds of a RUN command part.
const (
	StepInstall = "install"
	StepBuild   = "build"
	StepOther   = "other"
)

// Step is one part of a RUN command (split on &&), classified.
type Step struct {
	Kind    string
	Command string
	Workdir string // absolute in the image, after any cd in the RUN
	Line    int
	Stage   int
}

// Steps returns the parts of the chain's RUN commands with their kinds,
// in order.
func (d *Dockerfile) Steps() []Step {
	var out []Step
	for _, i := range d.Chain() {
		for _, r := range d.Stages[i].Runs {
			wd := r.Workdir
			for _, part := range splitAnd(r.Command) {
				f := strings.Fields(part)
				if len(f) >= 1 && f[0] == "cd" {
					if len(f) == 2 && wd != "" && !strings.Contains(f[1], "$") {
						if path.IsAbs(f[1]) {
							wd = path.Clean(f[1])
						} else {
							wd = path.Join(wd, f[1])
						}
					} else {
						wd = ""
					}
					continue
				}
				out = append(out, Step{Kind: classifyStep(part), Command: part, Workdir: wd, Line: r.Line, Stage: i})
			}
		}
	}
	return out
}

// splitAnd splits a shell command on && (and ;), outside quotes.
func splitAnd(s string) []string {
	var out []string
	var cur strings.Builder
	var q rune
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case q != 0:
			if c == q {
				q = 0
			}
			cur.WriteRune(c)
		case c == '"' || c == '\'':
			q = c
			cur.WriteRune(c)
		case c == '&' && i+1 < len(rs) && rs[i+1] == '&':
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
			i++
		case c == ';':
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteRune(c)
		}
	}
	out = append(out, strings.TrimSpace(cur.String()))
	var clean []string
	for _, p := range out {
		if p != "" {
			clean = append(clean, p)
		}
	}
	return clean
}

// classifyStep says whether a command installs dependencies, builds the
// app, or does something else (system packages, files, users, corepack).
func classifyStep(cmd string) string {
	f := strings.Fields(cmd)
	for len(f) > 0 && strings.Contains(f[0], "=") && !strings.HasPrefix(f[0], "-") {
		f = f[1:] // NODE_ENV=production pnpm build
	}
	if len(f) == 0 {
		return StepOther
	}
	args := f[1:]
	sub := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			sub = a
			break
		}
	}
	global := false
	for _, a := range args {
		if a == "-g" || a == "--global" {
			global = true
		}
	}
	switch f[0] {
	case "npm":
		switch sub {
		case "ci", "install", "i":
			if global {
				return StepOther
			}
			return StepInstall
		case "run", "run-script", "exec", "x":
			return StepBuild
		}
		return StepOther
	case "pnpm":
		if len(args) > 0 && (args[0] == "--filter" || args[0] == "-F" || strings.HasPrefix(args[0], "--filter=") ||
			args[0] == "-r" || args[0] == "--recursive" || args[0] == "-C" || args[0] == "--dir") {
			return StepBuild
		}
		switch sub {
		case "install", "i":
			if global {
				return StepOther
			}
			return StepInstall
		case "", "add", "fetch", "deploy", "prune", "store", "config", "setup", "env", "self-update", "--version":
			return StepOther
		}
		return StepBuild
	case "yarn":
		switch sub {
		case "", "install":
			return StepInstall
		case "global", "cache", "config", "set":
			return StepOther
		}
		return StepBuild
	case "npx", "turbo", "node":
		return StepBuild
	}
	return StepOther
}

// SystemPackage is a package a RUN step installs with apt-get, apt or apk.
type SystemPackage struct {
	Name    string
	Manager string // apt or apk
	Line    int
}

var reVersionPin = regexp.MustCompile(`[=<>~].*$`)

// SystemPackages lists the apt and apk packages the chain installs.
func (d *Dockerfile) SystemPackages() []SystemPackage {
	var out []SystemPackage
	seen := map[string]bool{}
	for _, i := range d.Chain() {
		for _, r := range d.Stages[i].Runs {
			for _, part := range splitAnd(r.Command) {
				f := strings.Fields(part)
				if len(f) < 2 {
					continue
				}
				mgr := ""
				var names []string
				switch {
				case (f[0] == "apt-get" || f[0] == "apt") && contains(f[1:], "install"):
					mgr = "apt"
					after := false
					for _, a := range f[1:] {
						if a == "install" {
							after = true
							continue
						}
						if after && !strings.HasPrefix(a, "-") {
							names = append(names, a)
						}
					}
				case f[0] == "apk" && f[1] == "add":
					mgr = "apk"
					skipNext := false
					for _, a := range f[2:] {
						if skipNext {
							skipNext = false
							continue
						}
						if a == "--virtual" || a == "-t" || a == "--repository" || a == "-X" {
							skipNext = true
							continue
						}
						if !strings.HasPrefix(a, "-") {
							names = append(names, a)
						}
					}
				}
				for _, n := range names {
					n = reVersionPin.ReplaceAllString(strings.Trim(n, `"'`), "")
					if n == "" || strings.ContainsAny(n, "$`/") || seen[n] {
						continue
					}
					seen[n] = true
					out = append(out, SystemPackage{Name: n, Manager: mgr, Line: r.Line})
				}
			}
		}
	}
	return out
}

var reNodeImageTag = regexp.MustCompile(`^(?:(?:docker\.io|index\.docker\.io|registry-1\.docker\.io)/)?(?:library/)?node:v?(\d+(?:\.\d+){0,2})`)

// NodeBase returns the Node version of the chain's node base image ("22",
// "24.20.0") and its line, or "" when none is node:<number>.
func (d *Dockerfile) NodeBase() (string, int) {
	chain := d.Chain()
	for k := len(chain) - 1; k >= 0; k-- {
		s := d.Stages[chain[k]]
		if m := reNodeImageTag.FindStringSubmatch(s.Base); m != nil {
			return m[1], s.Line
		}
	}
	return "", 0
}
