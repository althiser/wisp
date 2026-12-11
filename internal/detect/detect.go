package detect

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"nextserver/internal/dotenv"
	"nextserver/internal/proc"
	"nextserver/internal/tools"
)

// Type is how a site runs. The values match store.SiteType and docs/api.md.
type Type string

// Site types.
const (
	TypeNext   Type = "nextjs"
	TypeNode   Type = "node"
	TypeStatic Type = "static"
)

// Problem codes (docs/api.md section 4). Source-level codes (not_found,
// not_a_folder, submodules, lfs) are produced by package source.
const (
	ProblemNoPackageJSON    = "no_package_json"
	ProblemYarn             = "yarn_not_supported"
	ProblemBun              = "bun_not_supported"
	ProblemNoStartOrOutput  = "no_start_or_output"
	ProblemLockfileMismatch = "lockfile_mismatch"
	ProblemNoLockfile       = "no_lockfile"
	ProblemRootDir          = "root_dir_not_found"
	// ProblemPackageManager: packageManager names something other than an
	// exact pnpm or npm version.
	ProblemPackageManager = "package_manager_not_supported"
	// ProblemStartViaPM is not in docs/api.md's list: the start script is not
	// a plain node command, so it runs through the package manager and a
	// graceful stop may not reach the app.
	ProblemStartViaPM = "start_via_package_manager"
)

// Problem is something wrong with a source. Message is one plain sentence.
type Problem struct {
	Code     string
	Blocking bool
	Message  string
}

// Overrides are per-site settings that replace detected values. Empty
// strings mean "detect".
type Overrides struct {
	InstallCommand string
	BuildCommand   string
	StartCommand   string
	OutputDir      string
	NodeVersion    string
	// NoBuild disables the build step even if a build script exists.
	NoBuild bool
	// PickApp: when rootDir is "" and the source top is a workspace with
	// apps, use the best app's folder as the root folder.
	PickApp bool
	// NoWorkspace turns workspace handling off: rootDir is treated as a
	// plain subfolder, as before workspaces were supported (sites created
	// before then).
	NoWorkspace bool
}

// Node version sources (docs/api.md nodeVersionFrom, plus "setting").
const (
	NodeFromSetting = "setting"
	NodeFromNvmrc   = "nvmrc"
	NodeFromEngines = "engines"
	NodeFromDefault = "default"
)

// Result is what detection found.
type Result struct {
	Type    Type // "" when nothing can run (always with a blocking problem)
	RootDir string

	PackageManager        string // "pnpm" or "npm"
	PackageManagerVersion string // exact pnpm version; "" for npm
	PackageManagerFrom    string // "packageManager", "pnpm-lock.yaml", "default", "no lockfile"
	HasLockfile           bool
	LockfilePnpmVersion   string // pnpm version recorded in pnpm-lock.yaml, if any

	// NodeVersion is the request as written ("22", "20.11.1", ">=20",
	// "lts/iron"); "" means newest LTS. Resolve it with tools.
	NodeVersion     string
	NodeVersionFrom string

	InstallCommand string
	BuildCommand   string // "" = no build step
	// BuildCommandFrom says where BuildCommand came from: "" detected,
	// BuildFromTopScript the workspace top's own build script. Then
	// PackageBuildCommand is the detected per-package command, offered
	// under Advanced.
	BuildCommandFrom    string
	PackageBuildCommand string
	StartCommand        string // "" for static
	OutputDir      string // static only
	HealthPath     string

	// EnvKeys are the names listed in the project's example files (app
	// folder and source top, sorted); EnvExample is the example file the
	// environment page mirrors (nil when there is none); EnvNeeded are its
	// names the site must set itself (not in the project's own .env files
	// in the app folder, not set by NextServer), in form order.
	EnvKeys    []string
	EnvExample *EnvExample
	EnvNeeded  []string
	// EnvFiles are the real env files in the app folder and the source top
	// (names of their variables only).
	EnvFiles []EnvFile
	Problems []Problem

	// Redis says why the project needs a Redis server, or "" (see
	// [NeedsRedis]): the client package its package.json (or a workspace
	// package the app builds) depends on, such as "bullmq", or "REDIS_URL"
	// when only an example env file lists it.
	Redis string

	// Workspace is the workspace declared at the source top, or nil.
	Workspace *Workspace
	// InWorkspace is true when RootDir is a package of Workspace. Then the
	// package manager and lockfile come from the source top, the install
	// and build commands run there (the build covers only this app and the
	// packages it depends on), and the app runs in RootDir.
	InWorkspace bool
}

// Blocking returns the first blocking problem, or nil.
func (r *Result) Blocking() *Problem {
	for i := range r.Problems {
		if r.Problems[i].Blocking {
			return &r.Problems[i]
		}
	}
	return nil
}

func (r *Result) add(code string, blocking bool, msg string) {
	r.Problems = append(r.Problems, Problem{Code: code, Blocking: blocking, Message: msg})
}

// SortProblems orders problems blocking first, keeping their relative order.
func SortProblems(ps []Problem) {
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].Blocking && !ps[j].Blocking })
}

type packageJSON struct {
	Name                 string            `json:"name"`
	Scripts              map[string]string `json:"scripts"`
	Dependencies         map[string]string `json:"dependencies"`
	DevDependencies      map[string]string `json:"devDependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
	PeerDependencies     map[string]string `json:"peerDependencies"`
	PackageManager       string            `json:"packageManager"`
	Engines              map[string]string `json:"engines"`
	Workspaces           json.RawMessage   `json:"workspaces"`
}

func (p *packageJSON) hasDep(name string) bool {
	_, a := p.Dependencies[name]
	_, b := p.DevDependencies[name]
	return a || b
}

func readPackageJSON(fsys FS, dir string) (*packageJSON, error) {
	b, err := fsys.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return nil, err
	}
	b = trimBOM(b)
	var p packageJSON
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("parse package.json: %w", err)
	}
	return &p, nil
}

func trimBOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b[3:]
	}
	return b
}

// ValidateRootDir checks a monorepo root folder setting: relative, forward
// or back slashes, no "..", no drive or UNC prefix. It returns the cleaned
// slash form ("" for the top level).
func ValidateRootDir(rootDir string) (string, error) {
	r := strings.TrimSpace(strings.ReplaceAll(rootDir, `\`, "/"))
	r = strings.Trim(r, "/")
	if r == "" || r == "." {
		return "", nil
	}
	if strings.Contains(r, ":") || strings.HasPrefix(rootDir, `\\`) {
		return "", errors.New("The root folder must be a folder inside the source, like apps/web.")
	}
	for _, seg := range strings.Split(r, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return "", errors.New("The root folder must be a folder inside the source, like apps/web.")
		}
	}
	return r, nil
}

func fileExists(fsys FS, p string) bool {
	fi, err := fsys.Stat(p)
	return err == nil && !fi.IsDir()
}

func dirExists(fsys FS, p string) bool {
	fi, err := fsys.Stat(p)
	return err == nil && fi.IsDir()
}

// Detect inspects srcDir (the unpacked source; rootDir is the monorepo
// subfolder, "" for the top level) and applies ov. It returns an error only
// for unexpected I/O failures; anything wrong with the project is reported
// as a Problem.
func Detect(srcDir, rootDir string, ov Overrides) (Result, error) {
	return DetectFS(OS, srcDir, rootDir, ov)
}

// detectFiles are the files detection reads in the source top and in the
// app folder (when they exist), named to a Prefetcher; the folder's real
// env files are added.
var detectFiles = append([]string{"package.json", "pnpm-workspace.yaml", "turbo.json", "turbo.jsonc", ".nvmrc"},
	append(append([]string{}, envExampleFiles...), envValueFiles...)...)

func prefetchDir(fsys FS, dir string) {
	if _, ok := fsys.(Prefetcher); !ok {
		return
	}
	names := make([]string, 0, len(detectFiles))
	for _, n := range detectFiles {
		names = append(names, filepath.Join(dir, n))
	}
	if entries, err := fsys.ReadDir(dir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && IsEnvValueFile(e.Name()) {
				names = append(names, filepath.Join(dir, e.Name()))
			}
		}
	}
	prefetch(fsys, names...)
}

// DetectFS is Detect reading the source through fsys.
func DetectFS(fsys FS, srcDir, rootDir string, ov Overrides) (Result, error) {
	res := Result{HealthPath: "/"}
	rd, err := ValidateRootDir(rootDir)
	if err != nil {
		res.add(ProblemRootDir, true, err.Error())
		return res, nil
	}
	prefetchDir(fsys, srcDir)
	var ws *Workspace
	if !ov.NoWorkspace {
		if ws, err = FindWorkspaceFS(fsys, srcDir); err != nil {
			return res, fmt.Errorf("detect: %w", err)
		}
		res.Workspace = ws
		if ws != nil && rd == "" && ov.PickApp && len(ws.Apps) > 0 {
			rd = ws.Apps[0].Dir
		}
	}
	res.RootDir = rd
	dir := srcDir
	if rd != "" {
		dir = filepath.Join(srcDir, filepath.FromSlash(rd))
		if !dirExists(fsys, dir) {
			res.add(ProblemRootDir, true, fmt.Sprintf("The root folder %s does not exist in this source.", rd))
			return res, nil
		}
	}

	if dir != srcDir {
		prefetchDir(fsys, dir)
	}
	pkg, err := readPackageJSON(fsys, dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if ok, outDir := hasStaticHTML(fsys, dir, ov); ok {
			res.Type = TypeStatic
			res.OutputDir = outDir
			res.EnvFiles = findEnvFiles(fsys, srcDir, rd)
			SortProblems(res.Problems)
			return res, nil
		}
		where := "the top folder"
		if rd != "" {
			where = rd
		}
		res.add(ProblemNoPackageJSON, true, fmt.Sprintf("There is no package.json in %s, so NextServer can't tell how to build this site.", where))
		return res, nil
	case err != nil && strings.HasPrefix(err.Error(), "parse package.json"):
		res.add(ProblemNoPackageJSON, true, "package.json is not valid JSON.")
		return res, nil
	case err != nil:
		return res, fmt.Errorf("detect: %w", err)
	}

	res.EnvKeys = envExampleKeys(fsys, dir, srcDir)
	res.EnvExample = envExample(fsys, dir, srcDir)
	res.EnvNeeded = neededEnv(fsys, res.EnvExample, dir)
	res.EnvFiles = findEnvFiles(fsys, srcDir, rd)
	res.Redis = redisReason(pkg, ws, rd, res.EnvKeys)
	if app := ws.Package(rd); app != nil {
		detectWorkspaceApp(fsys, &res, srcDir, dir, pkg, ws, *app, ov)
		SortProblems(res.Problems)
		return res, nil
	}
	detectNode(fsys, &res, dir, pkg, ov)
	if !detectPackageManager(fsys, &res, dir, srcDir, pkg) {
		SortProblems(res.Problems)
		return res, nil
	}
	detectType(fsys, &res, dir, pkg, ov)
	detectCommands(fsys, &res, dir, pkg, ov)
	SortProblems(res.Problems)
	return res, nil
}

var nodeMajorRE = regexp.MustCompile(`^v?(\d+)(\.\d+){0,2}$`)

// normalNode strips the "v" of an exact or major version ("v22" -> "22").
func normalNode(s string) string {
	s = strings.TrimSpace(s)
	if m := nodeMajorRE.FindString(s); m != "" {
		return strings.TrimPrefix(s, "v")
	}
	return s
}

// nvmrcVersion returns the first meaningful line of dir/.nvmrc, or "".
func nvmrcVersion(fsys FS, dir string) string {
	b, err := fsys.ReadFile(filepath.Join(dir, ".nvmrc"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

func detectNode(fsys FS, res *Result, dir string, pkg *packageJSON, ov Overrides) {
	switch {
	case strings.TrimSpace(ov.NodeVersion) != "":
		res.NodeVersion, res.NodeVersionFrom = normalNode(ov.NodeVersion), NodeFromSetting
	default:
		if v := nvmrcVersion(fsys, dir); v != "" {
			res.NodeVersion, res.NodeVersionFrom = normalNode(v), NodeFromNvmrc
			return
		}
		if s := strings.TrimSpace(pkg.Engines["node"]); s != "" {
			res.NodeVersion, res.NodeVersionFrom = normalNode(s), NodeFromEngines
			return
		}
		res.NodeVersionFrom = NodeFromDefault
	}
}

// detectPackageManager fills the package manager fields; false means a
// blocking problem was recorded.
func detectPackageManager(fsys FS, res *Result, dir, srcDir string, pkg *packageJSON) bool {
	lock := func(name string) bool {
		return fileExists(fsys, filepath.Join(dir, name)) || (dir != srcDir && fileExists(fsys, filepath.Join(srcDir, name)))
	}
	pmName, _, _ := strings.Cut(strings.TrimSpace(pkg.PackageManager), "@")
	hasPnpm, hasNpm := lock("pnpm-lock.yaml"), lock("package-lock.json") || lock("npm-shrinkwrap.json")
	switch {
	case pmName == "yarn" || (lock("yarn.lock") && !hasPnpm && !hasNpm):
		res.add(ProblemYarn, true, "This project uses Yarn, which NextServer doesn't support yet; use pnpm or npm instead.")
		return false
	case pmName == "bun" || ((lock("bun.lock") || lock("bun.lockb")) && !hasPnpm && !hasNpm):
		res.add(ProblemBun, true, "This project uses Bun, which NextServer doesn't support yet; use pnpm or npm instead.")
		return false
	}
	// A monorepo keeps its lockfile at the repository top; pnpm finds it
	// from the subfolder, tools.DetectPackageManager only looks in one.
	pmDir := dir
	if !fileExists(fsys, filepath.Join(dir, "pnpm-lock.yaml")) && fileExists(fsys, filepath.Join(srcDir, "pnpm-lock.yaml")) {
		pmDir = srcDir
	}
	pm, err := detectPM(fsys, pmDir)
	if err != nil && pmDir != dir {
		pm, err = detectPM(fsys, dir)
	}
	if err != nil {
		res.add(ProblemPackageManager, true, "The packageManager field in package.json is not a pnpm or npm version NextServer can use.")
		return false
	}
	res.PackageManager, res.PackageManagerVersion, res.PackageManagerFrom = pm.Name, pm.Version, pm.Source
	switch pm.Name {
	case "pnpm":
		res.HasLockfile = hasPnpm
		lockPath := filepath.Join(dir, "pnpm-lock.yaml")
		if !fileExists(fsys, lockPath) {
			lockPath = filepath.Join(srcDir, "pnpm-lock.yaml")
		}
		if v := lockfilePnpmVersion(fsys, lockPath); v != "" {
			res.LockfilePnpmVersion = v
			switch pm.Source {
			case "packageManager":
				if v != pm.Version {
					res.add(ProblemLockfileMismatch, false, fmt.Sprintf(
						"pnpm-lock.yaml was made with pnpm %s but package.json asks for pnpm %s, so the install will fail until you run pnpm install and commit the lockfile.",
						v, pm.Version))
				}
			default:
				// No packageManager field: use the version the lockfile
				// records, which a frozen install accepts.
				res.PackageManagerVersion, res.PackageManagerFrom = v, "pnpm-lock.yaml"
			}
		}
	default:
		res.HasLockfile = hasNpm
	}
	if !res.HasLockfile {
		res.add(ProblemNoLockfile, false, "There is no lockfile, so each deploy may install different package versions.")
	}
	return true
}

// LockfilePnpmVersion returns the pnpm version pnpm 12 records in the first
// YAML document of pnpm-lock.yaml (importers → packageManagerDependencies →
// pnpm → version), or "".
func LockfilePnpmVersion(path string) string {
	return lockfilePnpmVersion(OS, path)
}

// detectPM is tools.DetectPackageManager reading through fsys.
func detectPM(fsys FS, projectDir string) (tools.PackageManager, error) {
	b, err := fsys.ReadFile(filepath.Join(projectDir, "package.json"))
	if err != nil {
		b = nil
	} else if b == nil {
		b = []byte{}
	}
	_, lockErr := fsys.Stat(filepath.Join(projectDir, "pnpm-lock.yaml"))
	return tools.PackageManagerFrom(b, lockErr == nil)
}

func lockfilePnpmVersion(fsys FS, path string) string {
	f, err := fsys.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	inPMD, inPnpm, docs := false, false, 0
	pmdIndent, pnpmIndent := -1, -1
	for n := 0; sc.Scan() && n < 400; n++ {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "---" {
			docs++
			if docs > 1 {
				return ""
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 0 && trimmed == "packages:" {
			return ""
		}
		switch {
		case trimmed == "packageManagerDependencies:":
			inPMD, pmdIndent, inPnpm = true, indent, false
		case inPMD && indent <= pmdIndent:
			inPMD, inPnpm = false, false
		case inPMD && (trimmed == "pnpm:" || trimmed == "'pnpm':" || trimmed == `"pnpm":`):
			inPnpm, pnpmIndent = true, indent
		case inPnpm && indent <= pnpmIndent:
			inPnpm = false
		case inPnpm && strings.HasPrefix(trimmed, "version:"):
			v := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "version:")), `'"`)
			v, _, _ = strings.Cut(v, "(")
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func detectType(fsys FS, res *Result, dir string, pkg *packageJSON, ov Overrides) {
	_, hasStart := pkg.Scripts["start"]
	_, hasBuild := pkg.Scripts["build"]
	switch {
	case pkg.hasDep("next"):
		res.Type = TypeNext
	case strings.TrimSpace(ov.StartCommand) == "" && staticBuildApp(pkg):
		// A Create React App, Vite, Astro or Eleventy app whose start script
		// only runs the tool's development server: the build output is the
		// site.
		res.Type = TypeStatic
	case hasStart || strings.TrimSpace(ov.StartCommand) != "":
		res.Type = TypeNode
	case ov.OutputDir != "" || hasBuild || dirExists(fsys, filepath.Join(dir, "dist")) || dirExists(fsys, filepath.Join(dir, "build")):
		res.Type = TypeStatic
	default:
		res.add(ProblemNoStartOrOutput, true, "package.json has no start script and no build script, and there is no dist or build folder to serve.")
	}
}

func detectCommands(fsys FS, res *Result, dir string, pkg *packageJSON, ov Overrides) {
	if res.Type == "" {
		return
	}
	pm := res.PackageManager
	// Install.
	switch {
	case strings.TrimSpace(ov.InstallCommand) != "":
		res.InstallCommand = strings.TrimSpace(ov.InstallCommand)
	case pm == "pnpm" && res.HasLockfile:
		res.InstallCommand = "pnpm install --frozen-lockfile"
	case pm == "pnpm":
		res.InstallCommand = "pnpm install"
	case res.HasLockfile:
		res.InstallCommand = "npm ci"
	default:
		res.InstallCommand = "npm install"
	}
	// Build.
	switch {
	case ov.NoBuild:
	case strings.TrimSpace(ov.BuildCommand) != "":
		res.BuildCommand = strings.TrimSpace(ov.BuildCommand)
	case pkg.Scripts["build"] != "":
		res.BuildCommand = pm + " run build"
	}
	// Start or output.
	switch res.Type {
	case TypeStatic:
		res.OutputDir = staticOutputDir(fsys, dir, pkg, ov)
	default:
		if s := strings.TrimSpace(ov.StartCommand); s != "" {
			res.StartCommand = s
		} else {
			res.StartCommand = defaultStart(res.Type, pkg, pm)
		}
		if inv, err := planStart(fsys, dir, dir, res.StartCommand, 0); err == nil && inv.Degraded {
			res.add(ProblemStartViaPM, false, fmt.Sprintf(
				"The start command is not a plain node command, so NextServer runs it through %s and stopping the site may cut requests off.", inv.Wrapper()))
		}
	}
}

// defaultStart picks the display start command for a detected project.
func defaultStart(t Type, pkg *packageJSON, pm string) string {
	script := strings.TrimSpace(pkg.Scripts["start"])
	if t == TypeNext {
		toks, simple := SplitCommand(script)
		if script == "" || (simple && len(toks) >= 2 && toks[0] == "next" && toks[1] == "start") {
			return "next start"
		}
	}
	if script == "" {
		return ""
	}
	if toks, simple := SplitCommand(script); simple && len(toks) >= 2 && isNodeExe(toks[0]) {
		return script
	}
	return pm + " start"
}

func staticOutputDir(fsys FS, dir string, pkg *packageJSON, ov Overrides) string {
	if o := strings.Trim(strings.ReplaceAll(strings.TrimSpace(ov.OutputDir), `\`, "/"), "/"); o != "" {
		return o
	}
	switch {
	case pkg.hasDep("vite") || pkg.hasDep("astro"):
		return "dist"
	case pkg.hasDep("react-scripts"):
		return "build"
	case pkg.hasDep("@11ty/eleventy"):
		return "_site"
	case dirExists(fsys, filepath.Join(dir, "dist")):
		return "dist"
	case dirExists(fsys, filepath.Join(dir, "build")):
		return "build"
	}
	return "dist"
}

// StaticBuildDeps are the build tools whose output is a plain folder of
// files (index.html and assets): the site needs no server of its own.
var StaticBuildDeps = []string{"react-scripts", "vite", "astro", "@11ty/eleventy"}

// staticBuildApp reports whether pkg builds with a static build tool and
// has no server of its own: a build script, and no start script or one
// that only runs the tool's development or preview server (react-scripts
// start, vite, astro dev, serve -s build, …), which is not meant for
// visitors. A start script that runs anything else (node server.js) is the
// project's own server.
func staticBuildApp(pkg *packageJSON) bool {
	if strings.TrimSpace(pkg.Scripts["build"]) == "" {
		return false
	}
	tool := false
	for _, d := range StaticBuildDeps {
		tool = tool || pkg.hasDep(d)
	}
	if !tool {
		return false
	}
	start, ok := pkg.Scripts["start"]
	return !ok || strings.TrimSpace(start) == "" || devServerScript(start)
}

// devServerScript reports whether a start script only runs a static build
// tool's development or preview server, or a static file server. Leading
// "cross-env" and VAR=value words are skipped.
func devServerScript(script string) bool {
	words := strings.Fields(strings.ToLower(script))
	for len(words) > 0 && (words[0] == "cross-env" || words[0] == "npx" || strings.Contains(words[0], "=")) {
		words = words[1:]
	}
	if len(words) == 0 {
		return false
	}
	arg := ""
	if len(words) > 1 {
		arg = words[1]
	}
	switch words[0] {
	case "react-scripts", "craco", "react-app-rewired", "rescripts":
		return arg == "start"
	case "vite":
		return arg == "" || arg == "dev" || arg == "serve" || arg == "preview" || strings.HasPrefix(arg, "-")
	case "astro":
		return arg == "dev" || arg == "start" || arg == "preview"
	case "eleventy", "@11ty/eleventy":
		return strings.Contains(script, "--serve")
	case "serve", "http-server", "sirv", "sirv-cli":
		return true
	}
	return false
}

// Example files list the variables a project needs (names only are
// read); env files hold values the project supplies itself.
var (
	// Production examples first: their hints win for a name in both.
	envExampleFiles = []string{".env.production.example", ".env.production.sample", ".env.production.template",
		".env.example", ".env.sample", ".env.template", ".env.local.example", ".env.example.local",
		".env.local.sample", ".env.local.template", ".env.dist"}
	envValueFiles = []string{".env", ".env.production", ".env.local", ".env.production.local"}
)

// envExampleKeys returns the keys listed in the example files (.env.example,
// .env.sample, .env.template, .env.local.example and similar) of dir and
// the source top, sorted and unique. Values are never kept.
func envExampleKeys(fsys FS, dir, srcDir string) []string {
	return envFileKeys(fsys, envExampleFiles, dir, srcDir)
}

// EnvExample is the project's example file as the environment page shows
// it (SPEC section 8): File is the form, its lines in file order; Others
// are the other example files found, each with only the variables not
// listed before it (sections with none are left out).
type EnvExample struct {
	File  string               `json:"file"`
	Lines []dotenv.ExampleLine `json:"lines"`
	// Others are the remaining example files, best first.
	Others []EnvExampleSection `json:"others,omitempty"`
}

// EnvExampleSection is another example file's variables.
type EnvExampleSection struct {
	File  string               `json:"file"`
	Lines []dotenv.ExampleLine `json:"lines"`
}

// Names returns every variable name of x, in order (form, then others).
func (x *EnvExample) Names() []string {
	if x == nil {
		return nil
	}
	out := dotenv.ExampleNames(x.Lines)
	for _, o := range x.Others {
		out = append(out, dotenv.ExampleNames(o.Lines)...)
	}
	return out
}

// envExample reads the example files of dir and the source top. The form
// is the first found of: a production example (.env.production.example,
// .sample, .template) in dir, then at the top, then a general example
// (.env.example, .env.sample, ...) in dir, then at the top; the others
// follow in the same order. File names are relative to srcDir. nil when
// there is none.
func envExample(fsys FS, dir, srcDir string) *EnvExample {
	dirs := []string{dir}
	if !strings.EqualFold(filepath.Clean(dir), filepath.Clean(srcDir)) {
		dirs = append(dirs, srcDir)
	}
	type candidate struct{ dir, name string }
	var cands []candidate
	for _, prod := range []bool{true, false} {
		for _, d := range dirs {
			for _, name := range envExampleFiles {
				if strings.HasPrefix(name, ".env.production.") == prod {
					cands = append(cands, candidate{d, name})
				}
			}
		}
	}
	var out *EnvExample
	seen := map[string]bool{}
	for _, c := range cands {
		path := filepath.Join(c.dir, c.name)
		b, err := fsys.ReadFile(path)
		if err != nil || len(b) > 1<<20 {
			continue
		}
		rel := c.name
		if r, err := filepath.Rel(srcDir, path); err == nil {
			rel = filepath.ToSlash(r)
		}
		lines := dotenv.ParseExample(string(trimBOM(b)))
		if out == nil {
			out = &EnvExample{File: rel, Lines: lines}
			for _, k := range dotenv.ExampleNames(lines) {
				seen[k] = true
			}
			continue
		}
		var extra []dotenv.ExampleLine
		for _, l := range lines {
			if l.Kind == dotenv.LineVariable && !seen[l.Name] {
				seen[l.Name] = true
				extra = append(extra, l)
			}
		}
		if len(extra) > 0 {
			out.Others = append(out.Others, EnvExampleSection{File: rel, Lines: extra})
		}
	}
	return out
}

// envFileKeys returns the keys set in the named files of each folder.
func envFileKeys(fsys FS, names []string, dirs ...string) []string {
	keys := map[string]bool{}
	seen := map[string]bool{}
	for _, d := range dirs {
		if seen[strings.ToLower(d)] {
			continue
		}
		seen[strings.ToLower(d)] = true
		for _, name := range names {
			b, err := fsys.ReadFile(filepath.Join(d, name))
			if err != nil || len(b) > 1<<20 {
				continue
			}
			for _, v := range dotenv.Parse(string(trimBOM(b))).Vars {
				keys[v.Key] = true
			}
		}
	}
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// neededEnv returns the names of the example that a site must set itself:
// not set by the project's own env files in dir (.env, .env.production,
// .env.local, .env.production.local, which Next.js, Vite and dotenv load)
// and not provided by NextServer (PORT, NODE_ENV, HOSTNAME, its reserved
// names).
func neededEnv(fsys FS, x *EnvExample, dir string) []string {
	own := map[string]bool{}
	for _, k := range envFileKeys(fsys, envValueFiles, dir) {
		own[k] = true
	}
	out := []string{}
	for _, k := range x.Names() {
		if !own[k] && !ProvidedEnv(k) {
			out = append(out, k)
		}
	}
	return out
}

// ProvidedEnv reports whether NextServer sets k for every site, so a
// project's example file listing it does not mean the site must set it.
func ProvidedEnv(k string) bool {
	switch strings.ToUpper(k) {
	case "NODE_ENV", "HOSTNAME", "NEXT_SERVER_ACTIONS_ENCRYPTION_KEY":
		return true
	}
	return proc.IsReservedEnv(k)
}

// MissingEnv returns the names in needed for which has is false, in order.
func MissingEnv(needed []string, has func(string) bool) []string {
	out := []string{}
	for _, k := range needed {
		if !has(k) {
			out = append(out, k)
		}
	}
	return out
}

// RedisPackages are the client packages that mean a project needs a Redis
// server (SPEC section 9a), in the order a reason is named. @upstash/redis
// talks to Upstash over HTTPS, not to a Redis server, so it does not count.
var RedisPackages = []string{"bullmq", "bull", "ioredis", "redis", "connect-redis", "rate-limiter-flexible"}

// RedisEnvKey is the variable a site's Redis connection string goes into.
const RedisEnvKey = "REDIS_URL"

// redisDep returns the first of RedisPackages p depends on (dependencies,
// devDependencies or optionalDependencies), or "".
func redisDep(p *packageJSON) string {
	if p == nil {
		return ""
	}
	for _, name := range RedisPackages {
		for _, m := range []map[string]string{p.Dependencies, p.DevDependencies, p.OptionalDependencies} {
			if _, ok := m[name]; ok {
				return name
			}
		}
	}
	return ""
}

// redisReason applies the Redis rule: a client package in the app's
// package.json, in a workspace package the app depends on (directly or
// not), or in a background process the add-site form suggests; else
// REDIS_URL in an example env file of the app folder or the source top.
func redisReason(pkg *packageJSON, ws *Workspace, rootDir string, envKeys []string) string {
	if d := redisDep(pkg); d != "" {
		return d
	}
	if app := ws.Package(rootDir); app != nil {
		pkgs := ws.Closure(*app)
		for _, c := range ws.BackgroundCandidates(app.Dir) {
			if c.Suggested {
				pkgs = append(pkgs, ws.Closure(c.Package)...)
			}
		}
		for _, p := range pkgs {
			if p.Redis != "" {
				return p.Redis
			}
		}
	}
	for _, k := range envKeys {
		if k == RedisEnvKey {
			return RedisEnvKey
		}
	}
	return ""
}

// ValidEnvKey reports whether k is a valid variable name for a site
// (^[A-Za-z_][A-Za-z0-9_]*$); reserved names are checked separately with
// proc.IsReservedEnv.
func ValidEnvKey(k string) bool { return dotenv.ValidKey(k) }

// hasStaticHTML reports whether dir appears to be a static HTML folder.
func hasStaticHTML(fsys FS, dir string, ov Overrides) (bool, string) {
	if ov.OutputDir != "" && dirExists(fsys, filepath.Join(dir, filepath.FromSlash(ov.OutputDir))) {
		return true, ov.OutputDir
	}
	if fileExists(fsys, filepath.Join(dir, "index.html")) || fileExists(fsys, filepath.Join(dir, "index.htm")) {
		return true, "."
	}
	if fileExists(fsys, filepath.Join(dir, "_redirects")) {
		return true, "."
	}
	if fileExists(fsys, filepath.Join(dir, "dist", "index.html")) || fileExists(fsys, filepath.Join(dir, "dist", "index.htm")) {
		return true, "dist"
	}
	if fileExists(fsys, filepath.Join(dir, "public", "index.html")) || fileExists(fsys, filepath.Join(dir, "public", "index.htm")) {
		return true, "public"
	}
	if ents, err := fsys.ReadDir(dir); err == nil {
		for _, e := range ents {
			if !e.IsDir() {
				ext := strings.ToLower(filepath.Ext(e.Name()))
				if ext == ".html" || ext == ".htm" {
					return true, "."
				}
			}
		}
	}
	return false, ""
}

