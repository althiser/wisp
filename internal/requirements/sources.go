package requirements

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
)

// ---- Postgres extensions: CREATE EXTENSION in migration files ----

var (
	reCreateExt   = regexp.MustCompile(`(?i)\bcreate\s+extension\s+(?:if\s+not\s+exists\s+)?"?([a-z0-9_\-]+)"?`)
	rePrismaExt   = regexp.MustCompile(`(?s)extensions\s*=\s*\[([^\]]*)\]`)
	rePrismaExtID = regexp.MustCompile(`[A-Za-z0-9_]+`)
)

// migrationDirs are read at the top of a workspace whose app is elsewhere.
var migrationDirs = []string{"drizzle", "migrations", "prisma", "db", "supabase/migrations", "sql", "database"}

const (
	maxSQLFiles   = 400
	maxSQLLight   = 80
	maxSourceSize = 2 << 20
)

func (c *collector) sql(dirs []string) {
	max := maxSQLFiles
	if c.src.Light {
		max = maxSQLLight
	}
	var files []string
	visit := func(file string) bool {
		lower := strings.ToLower(file)
		if strings.HasSuffix(lower, ".sql") || strings.HasSuffix(lower, ".prisma") {
			files = append(files, file)
			return true
		}
		return false
	}
	for _, d := range dirs {
		if d == "" && c.src.App != "" {
			for _, m := range migrationDirs {
				c.walk(m, 5, &max, false, visit)
			}
			continue
		}
		c.walk(d, 6, &max, false, visit)
	}
	// A GitHub commit read file by file fetches them together.
	if p, ok := c.src.FS.(interface{ Prefetch(names []string) }); ok && len(files) > 0 {
		names := make([]string, 0, len(files))
		for _, f := range files {
			names = append(names, c.abs(f))
		}
		p.Prefetch(names)
	}
	for _, f := range files {
		if strings.HasSuffix(strings.ToLower(f), ".sql") {
			c.sqlFile(f)
		} else {
			c.prismaFile(f)
		}
	}
}

func (c *collector) sqlFile(file string) {
	b, ok := c.read(file)
	if !ok || len(b) > maxSourceSize {
		return
	}
	for i, line := range strings.Split(string(b), "\n") {
		code := line
		if j := strings.Index(code, "--"); j >= 0 {
			code = code[:j]
		}
		for _, m := range reCreateExt.FindAllStringSubmatch(code, -1) {
			c.extension(strings.ToLower(m[1]), Evidence{File: file, Line: i + 1, Text: shorten(line, 120)})
		}
	}
}

func (c *collector) prismaFile(file string) {
	b, ok := c.read(file)
	if !ok || len(b) > maxSourceSize {
		return
	}
	text := string(b)
	for _, m := range rePrismaExt.FindAllStringSubmatchIndex(text, -1) {
		line := strings.Count(text[:m[0]], "\n") + 1
		for _, id := range rePrismaExtID.FindAllString(text[m[2]:m[3]], -1) {
			if id == "map" || id == "schema" || id == "version" {
				continue
			}
			c.extension(strings.ToLower(id), Evidence{File: file, Line: line, Text: shorten(text[m[0]:m[1]], 120)})
		}
	}
}

func (c *collector) extension(name string, ev Evidence) {
	title := name
	if e := c.cat.Extension(name); e != nil && e.Title != "" {
		title = e.Title
	}
	c.s.add(Requirement{Kind: KindExtension, Name: name, Title: title, Evidence: []Evidence{ev}})
}

// ---- Services: connection settings by scheme ----

var envExampleNames = []string{".env.example", ".env.sample", ".env.template", ".env.dist", ".env.defaults",
	".env.local.example", ".env.production.example", "example.env", ".env.docker.example"}

func (c *collector) envFiles() {
	seen := map[string]bool{}
	for _, d := range c.codeDirs() {
		for _, n := range envExampleNames {
			f := path.Join(d, n)
			if seen[f] {
				continue
			}
			seen[f] = true
			b, ok := c.read(f)
			if !ok {
				continue
			}
			vals := map[string]string{}
			lines := map[string]int{}
			sc := bufio.NewScanner(bytes.NewReader(b))
			sc.Buffer(make([]byte, 64<<10), 1<<20)
			for i := 1; sc.Scan(); i++ {
				k, v, ok := envLine(sc.Text())
				if ok {
					vals[k], lines[k] = v, i
				}
			}
			c.settingValues(vals, func(k string) Evidence {
				return Evidence{File: f, Line: lines[k], Text: k + "=" + shorten(maskURL(vals[k]), 100)}
			})
		}
	}
}

func (c *collector) settings() {
	if len(c.src.Settings) == 0 {
		return
	}
	c.noAddr = c.src.SettingNamesOnly
	c.settingValues(c.src.Settings, func(k string) Evidence {
		return Evidence{File: "", Text: "The site's setting " + k}
	})
	c.noAddr = false
}

// envLine parses KEY=value (export, quotes and trailing comments).
func envLine(line string) (string, string, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	line = strings.TrimPrefix(line, "export ")
	k, v, ok := strings.Cut(line, "=")
	k = strings.TrimSpace(k)
	if !ok || k == "" || strings.ContainsAny(k, " \t") {
		return "", "", false
	}
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') {
		if j := strings.IndexByte(v[1:], v[0]); j >= 0 {
			v = v[1 : j+1]
		}
	} else if j := strings.Index(v, " #"); j >= 0 {
		v = strings.TrimSpace(v[:j])
	}
	return k, v, true
}

var defaultPorts = map[string]string{"postgres": "5432", "redis": "6379", "mongodb": "27017", "mysql": "3306",
	"amqp": "5672", "smtp": "25", "elasticsearch": "9200", "meilisearch": "7700"}

// settingValues finds services in settings (name to value).
func (c *collector) settingValues(vals map[string]string, ev func(k string) Evidence) {
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := strings.TrimSpace(vals[k])
		if v == "" || strings.Contains(v, "${") {
			continue
		}
		if scheme, _, ok := strings.Cut(v, "://"); ok {
			if svc := c.cat.ServiceForScheme(scheme); svc != nil {
				c.s.add(Requirement{Kind: KindService, Name: svc.Name, Title: svc.Title, Setting: k, Address: c.addr(urlAddress(v, svc.Name)),
					Evidence: []Evidence{ev(k)}})
				continue
			}
		}
		for _, svc := range c.cat.Services {
			if !contains(svc.Names, strings.ToUpper(k)) {
				continue
			}
			addr := v
			if strings.Contains(v, "://") {
				addr = urlAddress(v, svc.Name)
			} else if _, _, err := net.SplitHostPort(v); err != nil {
				port := defaultPorts[svc.Name]
				if p := vals[strings.TrimSuffix(strings.ToUpper(k), "_HOST")+"_PORT"]; p != "" {
					port = p
				}
				if port != "" {
					addr = net.JoinHostPort(v, port)
				}
			}
			c.s.add(Requirement{Kind: KindService, Name: svc.Name, Title: svc.Title, Setting: k, Address: c.addr(addr), Evidence: []Evidence{ev(k)}})
		}
	}
}

// addr is a found address, or "" while reading settings whose values must
// not be kept.
func (c *collector) addr(a string) string {
	if c.noAddr {
		return ""
	}
	return a
}

// urlAddress is a connection URL's host:port, with the scheme's default
// port.
func urlAddress(v, service string) string {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" {
		return ""
	}
	host := u.Host
	if i := strings.Index(host, ","); i >= 0 {
		host = host[:i] // mongodb://a:1,b:2
	}
	if u.Port() != "" || strings.Contains(host, "]:") {
		return host
	}
	if strings.Count(host, ":") == 1 {
		return host
	}
	switch u.Scheme {
	case "https":
		return net.JoinHostPort(strings.Trim(host, "[]"), "443")
	case "http":
		return net.JoinHostPort(strings.Trim(host, "[]"), "80")
	}
	if p := defaultPorts[service]; p != "" {
		return net.JoinHostPort(strings.Trim(host, "[]"), p)
	}
	return host
}

// maskURL hides a URL's password.
func maskURL(v string) string {
	u, err := url.Parse(v)
	if err != nil || u.User == nil {
		return v
	}
	if _, ok := u.User.Password(); ok {
		u.User = url.UserPassword(u.User.Username(), "xxxxx")
		return strings.Replace(u.String(), "xxxxx", "•••", 1)
	}
	return v
}

// ---- Lockfiles: native builds and platforms ----

func (c *collector) lockfiles() {
	seen := map[string]bool{}
	for _, d := range []string{c.src.App, ""} {
		for _, n := range []string{"pnpm-lock.yaml", "package-lock.json"} {
			f := path.Join(d, n)
			if seen[f] {
				continue
			}
			seen[f] = true
			b, ok := c.read(f)
			if !ok {
				continue
			}
			var pkgs []lockPackage
			if n == "pnpm-lock.yaml" {
				pkgs = parsePnpmLock(b)
			} else {
				pkgs = parseNpmLock(b)
			}
			c.lockPackages(f, pkgs)
			return // the nearest lockfile is the one installs use
		}
	}
}

type lockPackage struct {
	Name     string
	Build    bool // requiresBuild or hasInstallScript
	OS, CPU  []string
	Optional bool
	Line     int
}

func (c *collector) lockPackages(file string, pkgs []lockPackage) {
	var native []string
	for _, p := range pkgs {
		if p.Build && !p.Optional {
			native = append(native, p.Name)
		}
		if p.Optional {
			continue
		}
		if why := platformProblem(p.OS, p.CPU); why != "" {
			c.s.add(Requirement{Kind: KindPlatform, Name: p.Name, Title: p.Name, Detail: why, Packages: []string{p.Name},
				Evidence: []Evidence{{File: file, Line: p.Line, Text: p.Name}}})
		}
	}
	if len(native) > 0 {
		sort.Strings(native)
		r := Requirement{Kind: KindNative, Name: "packages", Title: "Packages that build native code", Packages: native}
		for i, n := range native {
			if i >= 3 {
				break
			}
			r.Evidence = append(r.Evidence, Evidence{File: file, Text: n})
		}
		c.s.add(r)
	}
}

// platformProblem says why os and cpu fields leave out Windows x64, or "".
func platformProblem(osList, cpuList []string) string {
	allowed := func(list []string, want string) bool {
		if len(list) == 0 {
			return true
		}
		pos, neg := false, false
		for _, x := range list {
			x = strings.ToLower(strings.TrimSpace(x))
			switch {
			case x == "!"+want:
				return false
			case strings.HasPrefix(x, "!"):
				neg = true
			case x == want || x == "any":
				return true
			default:
				pos = true
			}
		}
		return neg && !pos
	}
	switch {
	case !allowed(osList, "win32"):
		return "It runs only on " + strings.Join(osList, ", ") + " (its os field)."
	case !allowed(cpuList, "x64"):
		return "It runs only on " + strings.Join(cpuList, ", ") + " processors (its cpu field)."
	}
	return ""
}

// parsePnpmLock reads the packages and snapshots sections of a
// pnpm-lock.yaml line by line (lockfiles can be large).
func parsePnpmLock(b []byte) []lockPackage {
	byName := map[string]*lockPackage{}
	var order []string
	section := ""
	var cur *lockPackage
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 256<<10), 4<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimRight(sc.Text(), " \r")
		if line == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		t := strings.TrimSpace(line)
		switch {
		case indent == 0:
			section = strings.TrimSuffix(t, ":")
			cur = nil
		case indent == 2 && (section == "packages" || section == "snapshots") && strings.HasSuffix(t, ":"):
			key := strings.Trim(strings.TrimSuffix(t, ":"), `'"`)
			name := pnpmName(key)
			p, ok := byName[name]
			if !ok {
				p = &lockPackage{Name: name, Line: n}
				byName[name] = p
				order = append(order, name)
			}
			cur = p
		case indent == 4 && cur != nil:
			k, v, _ := strings.Cut(t, ":")
			v = strings.TrimSpace(v)
			switch k {
			case "requiresBuild", "hasInstallScript":
				cur.Build = cur.Build || v == "true"
			case "optional":
				cur.Optional = cur.Optional || v == "true"
			case "os":
				cur.OS = yamlFlowList(v)
			case "cpu":
				cur.CPU = yamlFlowList(v)
			}
		}
	}
	out := make([]lockPackage, 0, len(order))
	for _, n := range order {
		out = append(out, *byName[n])
	}
	return out
}

// pnpmName is the package name of a lockfile key: "/@scope/x@1.2.3(peer)"
// or "@scope/x@1.2.3" -> "@scope/x".
func pnpmName(key string) string {
	key = strings.TrimPrefix(key, "/")
	if i := strings.Index(key, "("); i >= 0 {
		key = key[:i]
	}
	at := strings.LastIndex(key, "@")
	if at > 0 {
		key = key[:at]
	} else if i := strings.LastIndex(key, "/"); i > 0 && !strings.HasPrefix(key, "@") {
		key = key[:i] // lockfile v5: /name/1.2.3
	}
	return key
}

func yamlFlowList(v string) []string {
	v = strings.Trim(strings.TrimSpace(v), "[]")
	var out []string
	for _, x := range strings.Split(v, ",") {
		if x = strings.Trim(strings.TrimSpace(x), `'"`); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func parseNpmLock(b []byte) []lockPackage {
	var lock struct {
		Packages map[string]struct {
			HasInstallScript bool     `json:"hasInstallScript"`
			Optional         bool     `json:"optional"`
			DevOptional      bool     `json:"devOptional"`
			OS               []string `json:"os"`
			CPU              []string `json:"cpu"`
		} `json:"packages"`
	}
	if json.Unmarshal(b, &lock) != nil {
		return nil
	}
	keys := make([]string, 0, len(lock.Packages))
	for k := range lock.Packages {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []lockPackage
	for _, k := range keys {
		if k == "" {
			continue
		}
		p := lock.Packages[k]
		name := k
		if i := strings.LastIndex(k, "node_modules/"); i >= 0 {
			name = k[i+len("node_modules/"):]
		}
		out = append(out, lockPackage{Name: name, Build: p.HasInstallScript, OS: p.OS, CPU: p.CPU, Optional: p.Optional || p.DevOptional})
	}
	return out
}

// ---- Programs: package scripts and child_process calls ----

// runScripts are the scripts that run on the server (install, build, start
// and their hooks).
var runScripts = []string{"preinstall", "install", "postinstall", "prebuild", "build", "postbuild", "prestart", "start", "poststart"}

var reScriptSplit = regexp.MustCompile(`&&|\|\||[;|]`)

func (c *collector) scripts(dirs []string) {
	for _, d := range dirs {
		p := c.pkg(d)
		if p == nil {
			continue
		}
		for _, s := range runScripts {
			cmd, ok := p.Scripts[s]
			if !ok {
				continue
			}
			for _, part := range reScriptSplit.Split(cmd, -1) {
				f := strings.Fields(part)
				for len(f) > 0 && (strings.Contains(f[0], "=") || f[0] == "cross-env" || f[0] == "env") {
					f = f[1:]
				}
				if len(f) == 0 {
					continue
				}
				if prog := c.cat.Program(f[0]); prog != nil {
					c.program(prog.Name, Evidence{File: path.Join(d, "package.json"), Text: `"` + s + `": ` + shorten(cmd, 100)})
				}
			}
		}
	}
}

var (
	reSpawnCall = regexp.MustCompile(`(?:^|[^.\w$])(?:spawn|spawnSync|execSync|execFile|execFileSync|execa|execaSync|execaCommand|execaCommandSync|crossSpawn)\s*\(\s*['"` + "`" + `]([^'"` + "`" + `\s$]+)`)
	reCPCall    = regexp.MustCompile(`\b(?:child_process|childProcess|cp)\.(?:spawn|spawnSync|exec|execSync|execFile|execFileSync)\s*\(\s*['"` + "`" + `]([^'"` + "`" + `\s$]+)`)
	reExecCall  = regexp.MustCompile(`(?:^|[^.\w$])exec\s*\(\s*['"` + "`" + `]([^'"` + "`" + `\s$]+)`)
	reProgName  = regexp.MustCompile(`^[a-z][a-z0-9._+-]*$`)
)

var notPrograms = map[string]bool{"node": true, "node.exe": true, "npm": true, "npx": true, "pnpm": true, "yarn": true, "bun": true,
	"corepack": true, "cmd": true, "cmd.exe": true, "powershell": true, "pwsh": true, "tsx": true, "ts-node": true, "where": true}

var sourceExts = []string{".js", ".mjs", ".cjs", ".ts", ".mts", ".cts", ".jsx", ".tsx"}

const maxSourceFiles = 3000

func (c *collector) sources(dirs []string) {
	max := maxSourceFiles
	for _, d := range dirs {
		if d == "" && c.src.App != "" {
			continue
		}
		c.walk(d, 8, &max, true, func(file string) bool {
			lower := strings.ToLower(file)
			if strings.HasSuffix(lower, ".d.ts") || strings.Contains(lower, ".test.") || strings.Contains(lower, ".spec.") {
				return false
			}
			ok := false
			for _, e := range sourceExts {
				ok = ok || strings.HasSuffix(lower, e)
			}
			if !ok {
				return false
			}
			b, rok := c.read(file)
			if !rok || len(b) > maxSourceSize || !(bytes.Contains(b, []byte("child_process")) || bytes.Contains(b, []byte("execa")) || bytes.Contains(b, []byte("cross-spawn"))) {
				return true
			}
			lines := strings.Split(string(b), "\n")
			for i, line := range lines {
				t := strings.TrimSpace(line)
				if strings.HasPrefix(t, "//") || strings.HasPrefix(t, "*") {
					continue
				}
				for _, re := range []*regexp.Regexp{reSpawnCall, reCPCall, reExecCall} {
					for _, m := range re.FindAllStringSubmatch(line, -1) {
						c.calledProgram(m[1], Evidence{File: file, Line: i + 1, Text: shorten(t, 120)})
					}
				}
			}
			return true
		})
	}
}

// calledProgram records a program named in a child_process call.
func (c *collector) calledProgram(name string, ev Evidence) {
	n := strings.ToLower(name)
	if strings.ContainsAny(n, `/\`) {
		return
	}
	n = strings.TrimSuffix(n, ".exe")
	if notPrograms[n] || !reProgName.MatchString(n) || c.deps[n] {
		return
	}
	if p := c.cat.Program(n); p != nil {
		n = p.Name
	}
	c.program(n, ev)
}

func (c *collector) program(name string, ev Evidence) {
	title := name
	if p := c.cat.Program(name); p != nil {
		title = p.Title
	}
	c.s.add(Requirement{Kind: KindProgram, Name: name, Title: title, Evidence: []Evidence{ev}})
}

// ---- Browsers ----

var browserPackages = []string{"puppeteer", "puppeteer-core", "playwright", "playwright-core", "playwright-chromium"}

func (c *collector) browsers(dirs []string) {
	for _, d := range dirs {
		if d == "" && c.src.App != "" {
			continue
		}
		p := c.pkg(d)
		if p == nil {
			continue
		}
		for _, b := range browserPackages {
			if v, ok := p.Dependencies[b]; ok {
				c.s.add(Requirement{Kind: KindBrowser, Name: b, Title: "A browser for " + b,
					Evidence: []Evidence{{File: path.Join(d, "package.json"), Text: fmt.Sprintf("%q: %q", b, v)}}})
			}
		}
	}
}

// ---- Node version ----

func (c *collector) node() {
	r := Requirement{Kind: KindNode, Name: "node", Title: "Node.js", Version: c.src.NodeVersion}
	for _, d := range c.codeDirs() {
		if d != c.src.App && d != "" {
			continue
		}
		for _, n := range []string{".nvmrc", ".node-version"} {
			if b, ok := c.read(path.Join(d, n)); ok {
				if v := strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0]); v != "" {
					r.Evidence = append(r.Evidence, Evidence{File: path.Join(d, n), Line: 1, Text: shorten(v, 40)})
					if r.Version == "" && n == ".node-version" {
						r.Version = strings.TrimPrefix(v, "v")
					}
				}
			}
		}
		if p := c.pkg(d); p != nil && p.Engines["node"] != "" {
			r.Evidence = append(r.Evidence, Evidence{File: path.Join(d, "package.json"), Text: `"engines": {"node": "` + p.Engines["node"] + `"}`})
		}
	}
	if c.df != nil {
		if v, line := c.df.NodeBase(); v != "" {
			r.Evidence = append(r.Evidence, Evidence{File: c.dfAt, Line: line, Text: "FROM node:" + v})
			if r.Version == "" {
				r.Version = strings.SplitN(v, ".", 2)[0]
			}
		}
	}
	if len(r.Evidence) == 0 {
		return
	}
	c.s.add(r)
}
