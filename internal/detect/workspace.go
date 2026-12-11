package detect

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"nextserver/internal/tools"
)

// Workspace is a multi-package project found at the top of a source: a
// pnpm-workspace.yaml with a packages list, or a "workspaces" field in the
// top package.json (npm, Yarn, Bun). Only the top folder is looked at.
type Workspace struct {
	// File names what declares it: "pnpm-workspace.yaml" or "package.json".
	File string
	// Turbo is true when the top package.json depends on turbo and
	// turbo.json (or turbo.jsonc) defines a build task.
	Turbo bool
	// Packages are every folder the globs match that holds a package.json,
	// sorted by folder. The top folder itself is never one.
	Packages []WorkspacePackage
	// Apps are the packages that can run as a site, best guess first.
	Apps []WorkspacePackage
}

// WorkspacePackage is one package of a workspace.
type WorkspacePackage struct {
	Name     string // package.json name ("" if it has none)
	Dir      string // folder relative to the source top, forward slashes
	Type     Type   // how it would run; "" when it is not a site
	HasBuild bool   // has a build script
	HasStart bool   // has a start script
	// Website is true when the package uses a web framework
	// (WebFrameworkDeps).
	Website bool
	// Deps are the names of other workspace packages it depends on.
	Deps []string
	// Redis is the first Redis client package it depends on
	// (RedisPackages), or "".
	Redis string
}

// WebFrameworkDeps are dependencies that make a workspace package a
// website rather than a background process.
var WebFrameworkDeps = []string{"next", "vite", "astro", "react-scripts", "@11ty/eleventy", "nuxt", "@sveltejs/kit", "@remix-run/serve", "gatsby"}

// Words in a package name or folder that suggest a long-running background
// worker, and words that rule a package out (tests, tools, one-off jobs).
var (
	WorkerWords    = []string{"worker", "workers", "jobs", "queue", "cron", "scheduler", "consumer", "bot", "daemon"}
	NotWorkerWords = []string{"loadtest", "test", "tests", "e2e", "sim", "bench", "benchmark", "script", "scripts",
		"tool", "tools", "pipeline", "seed", "migrate", "storybook", "docs"}
	// WorkerParents are the top folders a suggested worker lives under.
	WorkerParents = []string{"apps", "services"}
)

// BackgroundCandidate is a workspace package that could run as a background
// process next to the website.
type BackgroundCandidate struct {
	Package WorkspacePackage
	// Process is the process name a site would give it: the folder's last
	// part, lower case, made to fit ProcessNameRE.
	Process   string
	Suggested bool
}

// BackgroundCandidates returns the packages with a start script that are
// not web-framework apps and not the website in websiteDir, sorted by
// folder.
func (w *Workspace) BackgroundCandidates(websiteDir string) []BackgroundCandidate {
	if w == nil {
		return nil
	}
	var out []BackgroundCandidate
	for _, p := range w.Packages {
		if !p.HasStart || p.Website || p.Type == TypeNext || strings.EqualFold(p.Dir, websiteDir) {
			continue
		}
		out = append(out, BackgroundCandidate{Package: p, Process: ProcessNameFor(p.Dir), Suggested: suggestWorker(p)})
	}
	return out
}

// suggestWorker applies the suggestion rule: a worker word in the name or
// folder, a folder under apps/ or services/, and no excluded word.
func suggestWorker(p WorkspacePackage) bool {
	segs := strings.Split(strings.ToLower(p.Dir), "/")
	under := false
	for _, w := range WorkerParents {
		under = under || (len(segs) > 1 && segs[0] == w)
	}
	words := tokens(p.Name + " " + p.Dir)
	has := func(list []string) bool {
		for _, t := range words {
			for _, w := range list {
				if t == w {
					return true
				}
			}
		}
		return false
	}
	return under && has(WorkerWords) && !has(NotWorkerWords)
}

func tokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
}

// ProcessNameRE is what a background process name must look like.
var ProcessNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// ProcessNameFor derives a process name from a folder ("apps/Worker_1" ->
// "worker-1"); "worker" if nothing usable is left. "web" is reserved for the
// website and becomes "web-worker".
func ProcessNameFor(dir string) string {
	dir = strings.Trim(strings.ReplaceAll(dir, `\`, "/"), "/")
	if i := strings.LastIndex(dir, "/"); i >= 0 {
		dir = dir[i+1:]
	}
	name := strings.Join(tokens(dir), "-")
	name = strings.TrimLeft(name, "0123456789-")
	if len(name) > 31 {
		name = strings.TrimRight(name[:31], "-")
	}
	switch {
	case name == "":
		return "worker"
	case name == "web":
		return "web-worker"
	}
	return name
}

// Package returns the workspace package in dir (slash form), or nil.
func (w *Workspace) Package(dir string) *WorkspacePackage {
	if w == nil || dir == "" {
		return nil
	}
	for i := range w.Packages {
		if strings.EqualFold(w.Packages[i].Dir, dir) {
			return &w.Packages[i]
		}
	}
	return nil
}

// Closure returns pkg and every workspace package it depends on, directly
// or not, dependencies before the packages that need them. Cycles are
// broken where they are found.
func (w *Workspace) Closure(pkg WorkspacePackage) []WorkspacePackage {
	byName := map[string]WorkspacePackage{}
	for _, p := range w.Packages {
		if p.Name != "" {
			byName[p.Name] = p
		}
	}
	var out []WorkspacePackage
	state := map[string]int{} // 1 visiting, 2 done
	var visit func(p WorkspacePackage)
	visit = func(p WorkspacePackage) {
		if state[p.Dir] != 0 {
			return
		}
		state[p.Dir] = 1
		deps := append([]string(nil), p.Deps...)
		sort.Strings(deps)
		for _, d := range deps {
			if q, ok := byName[d]; ok {
				visit(q)
			}
		}
		state[p.Dir] = 2
		out = append(out, p)
	}
	visit(pkg)
	return out
}

// Workspace limits: how deep "**" looks and how many folders a scan visits
// at most, so a huge source cannot stall an inspection.
const (
	workspaceMaxDepth = 8
	workspaceMaxDirs  = 20000
)

// FindWorkspace reads the workspace declared at the top of srcDir, without
// running a package manager. It returns nil when there is none (or the
// declaration lists no package folders). Malformed files count as no
// workspace; only unexpected I/O failures are errors.
func FindWorkspace(srcDir string) (*Workspace, error) {
	return FindWorkspaceFS(OS, srcDir)
}

// FindWorkspaceFS is FindWorkspace reading through fsys.
func FindWorkspaceFS(fsys FS, srcDir string) (*Workspace, error) {
	var patterns []string
	ws := &Workspace{}
	if b, err := fsys.ReadFile(filepath.Join(srcDir, "pnpm-workspace.yaml")); err == nil {
		ws.File = "pnpm-workspace.yaml"
		patterns = pnpmWorkspacePatterns(string(trimBOM(b)))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	top, topErr := readPackageJSON(fsys, srcDir)
	if ws.File == "" {
		if topErr != nil {
			return nil, nil
		}
		ws.File = "package.json"
		patterns = top.workspacePatterns()
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	dirs, err := resolveWorkspaceGlobs(fsys, srcDir, patterns)
	if err != nil {
		return nil, err
	}
	pj := make([]string, 0, len(dirs))
	for _, d := range dirs {
		pj = append(pj, filepath.Join(srcDir, filepath.FromSlash(d), "package.json"))
	}
	prefetch(fsys, pj...)
	names := map[string]bool{}
	pkgs := map[string]*packageJSON{}
	for _, d := range dirs {
		p, err := readPackageJSON(fsys, filepath.Join(srcDir, filepath.FromSlash(d)))
		if err != nil {
			continue // not valid JSON: package managers reject it too
		}
		pkgs[d] = p
		if p.Name != "" {
			names[p.Name] = true
		}
	}
	for _, d := range dirs {
		p := pkgs[d]
		if p == nil {
			continue
		}
		_, hasStart := p.Scripts["start"]
		wp := WorkspacePackage{Name: p.Name, Dir: d, Type: packageType(p), HasBuild: strings.TrimSpace(p.Scripts["build"]) != "",
			HasStart: hasStart, Redis: redisDep(p)}
		for _, f := range WebFrameworkDeps {
			wp.Website = wp.Website || p.hasDep(f)
		}
		seen := map[string]bool{}
		for _, m := range []map[string]string{p.Dependencies, p.DevDependencies, p.OptionalDependencies, p.PeerDependencies} {
			for dep := range m {
				if names[dep] && dep != p.Name && !seen[dep] {
					seen[dep] = true
					wp.Deps = append(wp.Deps, dep)
				}
			}
		}
		sort.Strings(wp.Deps)
		ws.Packages = append(ws.Packages, wp)
		if wp.Type != "" {
			ws.Apps = append(ws.Apps, wp)
		}
	}
	sortApps(ws.Apps)
	if topErr == nil && top.hasDep("turbo") {
		ws.Turbo = turboHasBuild(fsys, srcDir, top)
	}
	return ws, nil
}

// packageType is how a workspace package would run as a site: Next.js
// first, then a static build the detector knows (Vite, Astro, Create React
// App, Eleventy with a build script and no server of its own), then a
// start script.
func packageType(p *packageJSON) Type {
	_, hasStart := p.Scripts["start"]
	switch {
	case p.hasDep("next"):
		return TypeNext
	case staticBuildApp(p):
		return TypeStatic
	case hasStart:
		return TypeNode
	}
	return ""
}

// sortApps orders candidate apps best guess first: Next.js, then Node,
// then static; within that, folders under apps/ (or app/, sites/, web/,
// websites/), then folders named like a web front end, then the shallower
// folder, then by name.
func sortApps(apps []WorkspacePackage) {
	sort.SliceStable(apps, func(i, j int) bool { return appRank(apps[i]).less(appRank(apps[j])) })
}

type rank struct {
	kind   int // Next.js, then Node, then static
	apps   int // 0 under apps/ (or app/, sites/, web/, websites/), else 1
	webby  int // 0 when the folder is called web, site, www, app, frontend or website
	depth  int
	folder string
}

func (a rank) less(b rank) bool {
	switch {
	case a.kind != b.kind:
		return a.kind < b.kind
	case a.apps != b.apps:
		return a.apps < b.apps
	case a.webby != b.webby:
		return a.webby < b.webby
	case a.depth != b.depth:
		return a.depth < b.depth
	}
	return a.folder < b.folder
}

func appRank(p WorkspacePackage) rank {
	r := rank{folder: strings.ToLower(p.Dir), depth: strings.Count(p.Dir, "/"), apps: 1, webby: 1}
	switch p.Type {
	case TypeNode:
		r.kind = 1
	case TypeStatic:
		r.kind = 2
	}
	segs := strings.Split(r.folder, "/")
	switch segs[0] {
	case "apps", "app", "sites", "web", "websites":
		r.apps = 0
	}
	switch segs[len(segs)-1] {
	case "web", "site", "www", "app", "frontend", "website":
		r.webby = 0
	}
	return r
}

// workspacePatterns reads package.json "workspaces": an array of globs, or
// an object with a "packages" array (Yarn).
func (p *packageJSON) workspacePatterns() []string {
	if len(p.Workspaces) == 0 {
		return nil
	}
	var list []string
	if err := json.Unmarshal(p.Workspaces, &list); err == nil {
		return list
	}
	var obj struct {
		Packages []string `json:"packages"`
	}
	if err := json.Unmarshal(p.Workspaces, &obj); err == nil {
		return obj.Packages
	}
	return nil
}

// pnpmWorkspacePatterns reads the top-level packages list of a
// pnpm-workspace.yaml, block ("- apps/*") or flow (["apps/*"]) style. The
// rest of the file (catalogs, settings) is ignored.
func pnpmWorkspacePatterns(text string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	in := false
	for sc.Scan() {
		raw := strings.TrimRight(sc.Text(), "\r")
		line := stripYAMLComment(raw)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if indent == 0 && !strings.HasPrefix(trimmed, "-") {
			in = false
			key, rest, ok := strings.Cut(trimmed, ":")
			if !ok || strings.Trim(key, `'"`) != "packages" {
				continue
			}
			rest = strings.TrimSpace(rest)
			if strings.HasPrefix(rest, "[") {
				for _, item := range strings.Split(strings.Trim(rest, "[]"), ",") {
					if v := yamlScalar(item); v != "" {
						out = append(out, v)
					}
				}
				continue
			}
			in = rest == ""
			continue
		}
		if in && strings.HasPrefix(trimmed, "-") {
			if v := yamlScalar(strings.TrimPrefix(trimmed, "-")); v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

// stripYAMLComment removes a " #" comment outside quotes.
func stripYAMLComment(s string) string {
	var q rune
	for i, r := range s {
		switch {
		case q != 0:
			if r == q {
				q = 0
			}
		case r == '"' || r == '\'':
			q = r
		case r == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t'):
			return s[:i]
		}
	}
	return s
}

func yamlScalar(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
	}
	return strings.TrimSpace(s)
}

// cleanGlob normalises a workspace glob: forward slashes, no leading "./"
// or trailing "/", no "..". It returns "" for a pattern that can never
// match a folder inside the source.
func cleanGlob(g string) string {
	g = strings.TrimSpace(strings.ReplaceAll(g, `\`, "/"))
	for strings.HasPrefix(g, "./") {
		g = g[2:]
	}
	g = strings.TrimRight(g, "/")
	for strings.HasSuffix(g, "/**/*") {
		// "packages/**/*" means the same folders as "packages/**" here.
		g = strings.TrimSuffix(g, "/*")
	}
	if g == "" || g == "." || strings.HasPrefix(g, "/") || strings.Contains(g, ":") {
		return ""
	}
	for _, seg := range strings.Split(g, "/") {
		if seg == ".." || seg == "" {
			return ""
		}
	}
	return g
}

// resolveWorkspaceGlobs returns the folders (slash form, sorted) under
// srcDir that hold a package.json, match at least one positive pattern and
// no negated one ("!pattern"; negations apply whatever their position, as
// in pnpm). node_modules and dot folders are never entered.
func resolveWorkspaceGlobs(fsys FS, srcDir string, patterns []string) ([]string, error) {
	var pos, neg []string
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if strings.HasPrefix(p, "!") {
			if g := cleanGlob(p[1:]); g != "" {
				neg = append(neg, g)
			}
			continue
		}
		if g := cleanGlob(p); g != "" {
			pos = append(pos, g)
		}
	}
	found := map[string]bool{}
	visited := 0
	for _, g := range pos {
		segs := strings.Split(g, "/")
		lit := 0
		for lit < len(segs) && !hasGlobMeta(segs[lit]) {
			lit++
		}
		base := strings.Join(segs[:lit], "/")
		maxDepth := len(segs) - lit
		for _, s := range segs[lit:] {
			if s == "**" {
				maxDepth = workspaceMaxDepth
				break
			}
		}
		baseDir := filepath.Join(srcDir, filepath.FromSlash(base))
		if fi, err := fsys.Stat(baseDir); err != nil || !fi.IsDir() {
			continue
		}
		var walk func(dir, rel string, depth int) error
		walk = func(dir, rel string, depth int) error {
			if visited++; visited > workspaceMaxDirs {
				return nil
			}
			if rel != "" && globMatch(g, rel) && fileExists(fsys, filepath.Join(dir, "package.json")) {
				found[rel] = true
			}
			if depth >= maxDepth {
				return nil
			}
			entries, err := fsys.ReadDir(dir)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
					return nil
				}
				return err
			}
			for _, e := range entries {
				name := e.Name()
				if !e.IsDir() || name == "node_modules" || strings.HasPrefix(name, ".") {
					continue
				}
				if e.Type()&fs.ModeSymlink != 0 {
					continue
				}
				child := name
				if rel != "" {
					child = rel + "/" + name
				}
				if err := walk(filepath.Join(dir, name), child, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if err := walk(baseDir, base, 0); err != nil {
			return nil, err
		}
	}
	var out []string
	for d := range found {
		skip := false
		for _, n := range neg {
			if globMatch(n, d) || strings.HasPrefix(d+"/", n+"/") {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out, nil
}

func hasGlobMeta(s string) bool { return strings.ContainsAny(s, "*?[{") }

// globMatch matches a slash path against a glob: "**" is any number of
// folders (also none), other segments use path.Match, and {a,b} picks one
// of several words.
func globMatch(glob, p string) bool {
	return matchSegs(strings.Split(glob, "/"), strings.Split(p, "/"))
}

func matchSegs(g, p []string) bool {
	for len(g) > 0 {
		if g[0] == "**" {
			for i := 0; i <= len(p); i++ {
				if matchSegs(g[1:], p[i:]) {
					return true
				}
			}
			return false
		}
		if len(p) == 0 || !matchSeg(g[0], p[0]) {
			return false
		}
		g, p = g[1:], p[1:]
	}
	return len(p) == 0
}

func matchSeg(g, s string) bool {
	if open := strings.IndexByte(g, '{'); open >= 0 {
		if end := strings.IndexByte(g[open:], '}'); end > 0 {
			pre, post := g[:open], g[open+end+1:]
			for _, alt := range strings.Split(g[open+1:open+end], ",") {
				if matchSeg(pre+alt+post, s) {
					return true
				}
			}
			return false
		}
	}
	ok, err := path.Match(g, s)
	return err == nil && ok
}

// turboHasBuild reports whether turbo.json (or turbo.jsonc) defines a build
// task (tasks in Turborepo 2, pipeline in 1.x; "build" or "<pkg>#build").
// When the file cannot be parsed, a top build script that runs turbo
// counts instead.
func turboHasBuild(fsys FS, srcDir string, top *packageJSON) bool {
	scriptRunsTurbo := strings.Contains(top.Scripts["build"], "turbo")
	for _, name := range []string{"turbo.json", "turbo.jsonc"} {
		b, err := fsys.ReadFile(filepath.Join(srcDir, name))
		if err != nil {
			continue
		}
		var cfg struct {
			Tasks    map[string]json.RawMessage `json:"tasks"`
			Pipeline map[string]json.RawMessage `json:"pipeline"`
		}
		if err := json.Unmarshal(stripJSONComments(trimBOM(b)), &cfg); err != nil {
			return scriptRunsTurbo
		}
		for _, m := range []map[string]json.RawMessage{cfg.Tasks, cfg.Pipeline} {
			for k := range m {
				if k == "build" || strings.HasSuffix(k, "#build") {
					return true
				}
			}
		}
		return false
	}
	return false
}

// stripJSONComments removes // and /* */ comments and trailing commas
// before } or ] (JSONC), leaving strings alone.
func stripJSONComments(b []byte) []byte {
	out := make([]byte, 0, len(b))
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			out = append(out, c)
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch {
		case c == '"':
			inStr = true
			out = append(out, c)
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			for i < len(b) && b[i] != '\n' {
				i++
			}
			out = append(out, '\n')
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			i += 2
			for i+1 < len(b) && !(b[i] == '*' && b[i+1] == '/') {
				i++
			}
			i++
		case c == '}' || c == ']':
			j := len(out) - 1
			for j >= 0 && (out[j] == ' ' || out[j] == '\t' || out[j] == '\n' || out[j] == '\r') {
				j--
			}
			if j >= 0 && out[j] == ',' {
				out = append(out[:j], out[j+1:]...)
			}
			out = append(out, c)
		default:
			out = append(out, c)
		}
	}
	return out
}

// detectWorkspaceApp fills res for app, a package of ws in dir (srcDir is
// the workspace top): Node and the package manager come from the top (the
// app's own .nvmrc and engines count too), type and start command from
// the app, and the build command builds the app with what it depends on.
func detectWorkspaceApp(fsys FS, res *Result, srcDir, dir string, pkg *packageJSON, ws *Workspace, app WorkspacePackage, ov Overrides) {
	res.InWorkspace = true
	top, err := readPackageJSON(fsys, srcDir)
	if err != nil {
		top = &packageJSON{} // pnpm allows a workspace without a top package.json
	}
	detectWorkspaceNode(fsys, res, srcDir, dir, pkg, top, ov)
	if !detectPackageManager(fsys, res, srcDir, srcDir, top) {
		return
	}
	if ws.File == "pnpm-workspace.yaml" && res.PackageManager == "npm" && !res.HasLockfile {
		// No lockfile and no packageManager field: the workspace file says pnpm.
		res.PackageManager, res.PackageManagerVersion, res.PackageManagerFrom = "pnpm", tools.DefaultPnpmVersion, "pnpm-workspace.yaml"
	}
	detectType(fsys, res, dir, pkg, ov)
	detectCommands(fsys, res, dir, pkg, ov)
	if res.Type != "" && !ov.NoBuild && strings.TrimSpace(ov.BuildCommand) == "" {
		res.BuildCommand = WorkspaceBuildCommand(res.PackageManager, ws, app)
		// The project's own recipe (SPEC section 21): a top build script
		// that builds the app is what the project runs, and it may build
		// more than the app depends on (a web client the server serves).
		// The per-package command stays on offer under Advanced. Turborepo
		// is left as it was: turbo.json is already the project's recipe,
		// and the detected command keeps its loose env mode.
		if !ws.Turbo && TopBuildBuildsApp(top.Scripts["build"], app) {
			res.PackageBuildCommand = res.BuildCommand
			res.BuildCommand = res.PackageManager + " run build"
			res.BuildCommandFrom = BuildFromTopScript
		}
	}
}

// BuildFromTopScript is Result.BuildCommandFrom when the build command is
// the workspace top's own build script.
const BuildFromTopScript = "package.json"

var reRecursiveBuild = regexp.MustCompile(`(^|\s)(-r|--recursive|--workspaces|-ws|run-many)(\s|$)|\blerna\s+run\b|\bturbo\s+(run\s+)?build\b`)

// TopBuildBuildsApp reports whether a workspace top's build script builds
// app: it names the app's package or folder, or builds every package
// (pnpm -r, npm --workspaces, turbo build without a filter, lerna run,
// nx run-many).
func TopBuildBuildsApp(script string, app WorkspacePackage) bool {
	s := strings.TrimSpace(script)
	if s == "" {
		return false
	}
	for _, n := range []string{app.Name, app.Dir} {
		if n != "" && regexp.MustCompile(`(^|[\s"'=/.])`+regexp.QuoteMeta(n)+`($|[\s"'/])`).MatchString(s) {
			return true
		}
	}
	if reRecursiveBuild.MatchString(s) && !strings.Contains(s, "--filter") && !strings.Contains(s, " -F ") {
		return true
	}
	return false
}

// detectWorkspaceNode picks the Node version of a workspace app: the
// site's setting, then .nvmrc in the app folder, then at the top, then
// engines.node. When both the top and the app have engines.node, both
// ranges must hold ("<top> <app>"), unless one uses "||", where the app's
// own range wins.
func detectWorkspaceNode(fsys FS, res *Result, srcDir, dir string, app, top *packageJSON, ov Overrides) {
	if strings.TrimSpace(ov.NodeVersion) != "" {
		detectNode(fsys, res, dir, app, ov)
		return
	}
	for _, d := range []string{dir, srcDir} {
		if v := nvmrcVersion(fsys, d); v != "" {
			res.NodeVersion, res.NodeVersionFrom = normalNode(v), NodeFromNvmrc
			return
		}
	}
	if spec := combineRanges(top.Engines["node"], app.Engines["node"]); spec != "" {
		res.NodeVersion, res.NodeVersionFrom = normalNode(spec), NodeFromEngines
		return
	}
	res.NodeVersionFrom = NodeFromDefault
}

// combineRanges joins two engines.node ranges so both hold.
func combineRanges(top, app string) string {
	top, app = strings.TrimSpace(top), strings.TrimSpace(app)
	switch {
	case top == "" || top == app:
		return app
	case app == "":
		return top
	case strings.Contains(top, "||") || strings.Contains(app, "||"):
		return app
	}
	return top + " " + app
}

// WorkspaceBuildCommand is the build command for app in ws, run from the
// workspace top with package manager pm ("pnpm" or "npm"). It builds the
// app and the workspace packages it depends on, dependencies first, and
// nothing else; "" when none of them has a build script.
//
//   - Turborepo (ws.Turbo): "<pnpm exec|npx> turbo run build
//     --filter=<app>... --env-mode=loose". turbo.json decides the order
//     and caching as it does for the project's own builds; loose env mode
//     passes the site's variables through, as every other build does.
//   - pnpm: pnpm --filter "<app>..." run build. pnpm runs the selected
//     packages in dependency order and skips those without a build script.
//   - npm: one "npm run build --workspace=<pkg>" per package that has a
//     build script, dependencies first, joined with &&.
//
// extra are more apps to build in the same command (a site's background
// processes): one more --filter each for Turborepo and pnpm, their packages
// added to the npm chain (each package once, dependencies first).
func WorkspaceBuildCommand(pm string, ws *Workspace, app WorkspacePackage, extra ...WorkspacePackage) string {
	apps := []WorkspacePackage{app}
	seenApp := map[string]bool{strings.ToLower(app.Dir): true}
	for _, e := range extra {
		if k := strings.ToLower(e.Dir); !seenApp[k] {
			seenApp[k] = true
			apps = append(apps, e)
		}
	}
	var closure []WorkspacePackage
	inClosure := map[string]bool{}
	for _, a := range apps {
		for _, p := range ws.Closure(a) {
			if !inClosure[p.Dir] {
				inClosure[p.Dir] = true
				closure = append(closure, p)
			}
		}
	}
	need := false
	for _, p := range closure {
		need = need || p.HasBuild
	}
	if !need {
		return ""
	}
	sels := make([]string, 0, len(apps))
	for _, a := range apps {
		sel := a.Name
		if sel == "" {
			sel = "./" + a.Dir
		}
		sels = append(sels, sel)
	}
	if ws.Turbo {
		runner := "npx"
		if pm == "pnpm" {
			runner = "pnpm exec"
		}
		cmd := runner + " turbo run build"
		for _, s := range sels {
			cmd += " --filter=" + s + "..."
		}
		return cmd + " --env-mode=loose"
	}
	if pm == "pnpm" {
		cmd := "pnpm"
		for _, s := range sels {
			cmd += ` --filter "` + s + `..."`
		}
		return cmd + " run build"
	}
	var parts []string
	for _, p := range closure {
		if !p.HasBuild {
			continue
		}
		w := p.Name
		if w == "" {
			w = p.Dir
		}
		parts = append(parts, "npm run build --workspace="+w)
	}
	return strings.Join(parts, " && ")
}
