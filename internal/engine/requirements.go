//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nextserver/internal/detect"
	"nextserver/internal/dockerimport"
	"nextserver/internal/iisimport"
	"nextserver/internal/proc"
	"nextserver/internal/requirements"
	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// What an app needs (SPEC section 21): requirements found in a site's code
// are kept per site (store.SiteRequirement), re-read from each new release,
// and checked against this server whenever they are shown.

// RequirementsDeps is what checking requirements needs from outside the
// engine. Zero values check less (nothing found, nothing offered).
type RequirementsDeps struct {
	// Postgres reports the managed server: whether it is set up, its major
	// version and port, and the extensions it has (pg_available_extensions;
	// nil when they can't be listed).
	Postgres func() (on bool, major, port int, extensions []string)
	// Packs finds extension packs (SPEC section 22); nil finds none.
	Packs requirements.PackFinder
	// MachinePath is this server's machine PATH.
	MachinePath func() string
	// ProgramFiles is the Program Files folder (default
	// %ProgramFiles%, else C:\Program Files).
	ProgramFiles string
	// Winget finds winget.exe and the environment it runs with.
	Winget func() (exe string, env []string, err error)
	// Runner runs winget; nil uses the engine's runner.
	Runner proc.Runner
	// Dial reports whether address accepts connections (default: a TCP
	// connect within 1.5 s).
	Dial func(ctx context.Context, address string) bool
	// Catalog defaults to the shipped one.
	Catalog *requirements.Catalog
}

// Requirement states and views are package requirements' own types.
type (
	RequirementLine = requirements.Line
)

// RequirementsView is GET /api/sites/{name}/requirements (docs/api.md 5.9).
type RequirementsView struct {
	Requirements []requirements.Line `json:"requirements"`
	// Open counts lines still needing something; Blocking those that can't
	// run on Windows.
	Open     int                  `json:"open"`
	Blocking int                  `json:"blocking"`
	Installs []RequirementInstall `json:"installs"`
}

// RequirementInstall is one "Install with winget" run (docs/api.md 5.9).
type RequirementInstall struct {
	WingetID string `json:"wingetId"`
	Title    string `json:"title"`
	// Command is the full command line, shown before it runs.
	Command string `json:"command"`
	State   string `json:"state"` // running | done | failed
	// Output is the last 64 KB of winget's output.
	Output     string `json:"output"`
	ExitCode   *int   `json:"exitCode"`
	Message    string `json:"message,omitempty"`
	StartedAt  Time   `json:"startedAt"`
	FinishedAt Time   `json:"finishedAt"`
}

// installs are the winget runs of this service's lifetime.
type installs struct {
	mu   sync.Mutex
	byID map[string]*RequirementInstall
}

func (e *Engine) reqCatalog() *requirements.Catalog {
	if c := e.o.Requirements.Catalog; c != nil {
		return c
	}
	return requirements.DefaultCatalog()
}

// ---- checkers ----

type extChecker struct{ d RequirementsDeps }

func (c extChecker) Extensions() (int, []string, bool) {
	if c.d.Postgres == nil {
		return 0, nil, false
	}
	on, major, _, ext := c.d.Postgres()
	return major, ext, on && ext != nil
}

type nodeChecker struct {
	ctx context.Context
	e   *Engine
}

func (n nodeChecker) Node(spec string) (string, bool, bool) {
	if strings.TrimSpace(spec) == "" {
		return "the newest LTS", false, true
	}
	ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
	defer cancel()
	res, err := n.e.o.Tools.ResolveNodeVersion(ctx, "", spec)
	if err != nil {
		return "", false, false
	}
	installed := false
	if t, ok := n.e.o.Tools.(interface {
		InstalledNode(string) (tools.Node, bool)
	}); ok {
		_, installed = t.InstalledNode(res.Version)
	}
	return strings.TrimPrefix(res.Version, "v"), installed, true
}

// serviceChecker answers for one site (siteID 0: before the site exists;
// plan: what an import will set up).
type serviceChecker struct {
	ctx    context.Context
	e      *Engine
	siteID int64
	plan   *dockerimport.Plan
}

func (s serviceChecker) pg() (bool, int, int) {
	if s.e.o.Requirements.Postgres == nil {
		return false, 0, 0
	}
	on, major, port, _ := s.e.o.Requirements.Postgres()
	return on, major, port
}

func (s serviceChecker) Provided(service string) (string, bool) {
	switch service {
	case "postgres":
		_, major, _ := s.pg()
		if s.siteID != 0 {
			if d, err := s.e.st.GetSiteDatabase(s.ctx, s.siteID); err == nil {
				return fmt.Sprintf("NextServer's Postgres %d (database %s)", major, d.Name), true
			}
		}
		if s.plan != nil && s.plan.Database != nil && s.plan.Database.Verdict == dockerimport.DBOK {
			return fmt.Sprintf("NextServer's Postgres %d, with the data copied from %s", major, s.plan.Database.Container), true
		}
	case "redis":
		if s.siteID != 0 {
			if r, err := s.e.st.GetSiteRedis(s.ctx, s.siteID); err == nil && r.Enabled {
				return "NextServer's Redis for this site", true
			}
		}
		if s.plan != nil && s.plan.Redis != nil {
			return "NextServer's Redis for this site (the import turns it on)", true
		}
	}
	return "", false
}

func (s serviceChecker) Offer(service string) *requirements.Action {
	switch service {
	case "postgres":
		if on, _, _ := s.pg(); on {
			return &requirements.Action{Kind: requirements.ActionDatabase, Label: "Add the database"}
		}
		return &requirements.Action{Kind: requirements.ActionPostgres, Label: "Set up Postgres"}
	case "redis":
		if s.e.redisTools() != nil {
			return &requirements.Action{Kind: requirements.ActionRedis, Label: "Turn on Redis"}
		}
	}
	return nil
}

func (s serviceChecker) Answers(address string) bool {
	dial := s.e.o.Requirements.Dial
	if dial == nil {
		dial = func(ctx context.Context, a string) bool {
			c, err := (&net.Dialer{Timeout: 1500 * time.Millisecond}).DialContext(ctx, "tcp", a)
			if err != nil {
				return false
			}
			c.Close()
			return true
		}
	}
	return dial(s.ctx, address)
}

func (s serviceChecker) Managed(service, address string) bool {
	if service != "postgres" {
		return false
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	_, _, mport := s.pg()
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return port == strconv.Itoa(mport)
	}
	return false
}

// programFinder looks programs up with the site's PATH (Windows folders
// and the folders of programs found before), then the machine's.
func (e *Engine) programFinder(extra []string) requirements.ProgramFinder {
	sysroot := os.Getenv("SystemRoot")
	if sysroot == "" {
		sysroot = `C:\Windows`
	}
	site := append([]string{filepath.Join(sysroot, "System32"), sysroot, filepath.Join(sysroot, "System32", "Wbem")}, extra...)
	pf := e.programFiles()
	f := requirements.PathFinder{SitePath: strings.Join(site, ";"), Extra: []string{filepath.Join(pf, "WinGet", "Links")},
		Getenv: func(k string) string {
			if strings.EqualFold(k, "ProgramFiles") {
				return pf
			}
			return os.Getenv(k)
		}}
	if mp := e.o.Requirements.MachinePath; mp != nil {
		f.MachinePath = mp()
	}
	return f
}

func (e *Engine) programFiles() string {
	if pf := e.o.Requirements.ProgramFiles; pf != "" {
		return pf
	}
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		return pf
	}
	return `C:\Program Files`
}

// browserPath finds a browser named in the site's settings.
func browserPath(settings map[string]string) (string, bool) {
	for _, k := range []string{"PUPPETEER_EXECUTABLE_PATH", "PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH", "CHROME_PATH", "CHROME_BIN", "BROWSER_PATH"} {
		if p := settings[k]; p != "" {
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p, true
			}
		}
	}
	return "", false
}

// reqEnv is the check environment for a site (nil before it exists).
func (e *Engine) reqEnv(ctx context.Context, s *store.Site, rows []store.SiteRequirement) requirements.Env {
	env := requirements.Env{Catalog: e.reqCatalog(), Extensions: extChecker{e.o.Requirements}, Packs: e.o.Requirements.Packs,
		Node: nodeChecker{ctx, e}, Services: serviceChecker{ctx: ctx, e: e}, BrowserPath: browserPath, NotNeeded: map[string]bool{}}
	var paths []string
	for _, r := range rows {
		if r.NotNeeded {
			env.NotNeeded[r.ID] = true
		}
		if r.Path != "" {
			paths = append(paths, r.Path)
		}
	}
	env.Programs = e.programFinder(paths)
	if s != nil {
		env.Services = serviceChecker{ctx: ctx, e: e, siteID: s.ID}
		if vars, err := (envSource{e}).SiteVars(ctx, *s); err == nil {
			env.Settings = vars
		}
		env.Commands = map[string]string{"install": s.Commands.Install, "build": s.Commands.Build, "start": s.Commands.Start}
	}
	return env
}

// checkPlanLines re-checks an import plan's lines against this server.
func (e *Engine) checkPlanLines(ctx context.Context, lines []requirements.Line, p *dockerimport.Plan, cmds map[string]string, from map[string]string) []requirements.Line {
	reqs := make([]requirements.Requirement, 0, len(lines))
	for _, l := range lines {
		reqs = append(reqs, l.Requirement)
	}
	env := e.reqEnv(ctx, nil, nil)
	env.Services = serviceChecker{ctx: ctx, e: e, plan: p}
	env.Commands, env.CommandsFrom = cmds, from
	out := requirements.Check(reqs, env)
	if out == nil {
		out = []requirements.Line{}
	}
	return out
}

func (e *Engine) checkDockerPlan(ctx context.Context, p *dockerimport.Plan) {
	if p.Detect == nil {
		return
	}
	d := p.Detect
	p.Requirements = e.checkPlanLines(ctx, p.Requirements, p,
		map[string]string{"install": d.InstallCommand, "build": d.BuildCommand, "start": d.StartCommand},
		map[string]string{"install": d.InstallCommandFrom, "build": d.BuildCommandFrom})
}

func (e *Engine) checkIISPlan(ctx context.Context, p *iisimport.Plan) {
	if p.Detect == nil {
		return
	}
	d := p.Detect
	p.Requirements = e.checkPlanLines(ctx, p.Requirements, nil,
		map[string]string{"install": d.InstallCommand, "build": d.BuildCommand, "start": d.StartCommand}, nil)
}

// planBlocked is the sentence an import is refused with when the plan has
// requirements that can't run on Windows the user didn't mark Not needed.
func planBlocked(lines []requirements.Line, notNeeded []string) string {
	nn := map[string]bool{}
	for _, id := range notNeeded {
		nn[id] = true
	}
	var open []requirements.Line
	for _, l := range lines {
		if l.Blocking && !nn[l.ID] {
			open = append(open, l)
		}
	}
	return requirements.BlockingMessage(open)
}

// ---- collecting ----

// collectFrom finds the requirements of the code in top (app folder
// rootDir) with det's workspace and Node version.
func collectFrom(fsys requirements.FS, top string, det detect.Result, light bool, settings map[string]string, extraDirs []string) []requirements.Requirement {
	src := requirements.Source{FS: fsys, Top: top, App: det.RootDir, NodeVersion: det.NodeVersion, Light: light, Settings: settings}
	if ws := det.Workspace; ws != nil && det.InWorkspace {
		if app := ws.Package(det.RootDir); app != nil {
			for _, p := range ws.Closure(*app) {
				src.Packages = append(src.Packages, p.Dir)
			}
		}
	}
	src.Packages = append(src.Packages, extraDirs...)
	return requirements.Collect(src, nil)
}

type osReqFS struct{}

func (osReqFS) ReadFile(n string) ([]byte, error)       { return os.ReadFile(n) }
func (osReqFS) ReadDir(n string) ([]os.DirEntry, error) { return os.ReadDir(n) }

func encodeRequirement(r requirements.Requirement) string {
	b, _ := json.Marshal(r)
	return string(b)
}

func decodeRequirements(rows []store.SiteRequirement) []requirements.Requirement {
	out := make([]requirements.Requirement, 0, len(rows))
	for _, row := range rows {
		var r requirements.Requirement
		if json.Unmarshal([]byte(row.Data), &r) == nil && r.ID != "" {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return lineRank(out[i]) < lineRank(out[j]) })
	return out
}

func lineRank(r requirements.Requirement) int {
	switch r.Kind {
	case requirements.KindCommand:
		return 0
	case requirements.KindPlatform, requirements.KindPackage:
		return 1
	case requirements.KindExtension, requirements.KindService:
		return 2
	case requirements.KindProgram, requirements.KindBrowser:
		return 3
	}
	return 4
}

// saveRequirements stores lines as the site's requirements (notNeeded:
// acknowledged before the site existed) and records found programs'
// folders. It returns the IDs newly found.
func (e *Engine) saveRequirements(ctx context.Context, siteID int64, lines []requirements.Line, notNeeded map[string]bool) ([]string, error) {
	rows := make([]store.SiteRequirement, 0, len(lines))
	for _, l := range lines {
		rows = append(rows, store.SiteRequirement{ID: l.ID, Data: encodeRequirement(l.Requirement), NotNeeded: notNeeded[l.ID], Path: l.Path})
	}
	added, err := e.st.ReplaceSiteRequirements(ctx, siteID, rows)
	if err != nil {
		return nil, err
	}
	for _, l := range lines {
		if l.Kind == requirements.KindProgram || l.Kind == requirements.KindPackage || l.Kind == requirements.KindBrowser {
			if err := e.st.SetRequirementPath(ctx, siteID, l.ID, l.Path); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
		}
	}
	return added, nil
}

// releaseRequirements re-reads a site's requirements from a new release
// (a deploy, after fetching) and returns the deploy log's notes: newly
// found requirements, and on the site's first deploy the open ones.
func (e *Engine) releaseRequirements(ctx context.Context, site store.Site, releaseDir string, det detect.Result, first bool) []string {
	vars, _ := (envSource{e}).SiteVars(ctx, site)
	var extra []string
	for _, b := range site.Background {
		extra = append(extra, b.Dir)
	}
	reqs := collectFrom(osReqFS{}, releaseDir, det, false, vars, extra)
	before, err := e.st.ListSiteRequirements(ctx, site.ID)
	if err != nil {
		e.log.Warn("read requirements", "site", site.Name, "err", err)
		return nil
	}
	env := e.reqEnv(ctx, &site, before)
	lines := requirements.Check(reqs, env)
	added, err := e.saveRequirements(ctx, site.ID, lines, nil)
	if err != nil {
		e.log.Warn("save requirements", "site", site.Name, "err", err)
		return nil
	}
	isNew := map[string]bool{}
	for _, id := range added {
		isNew[id] = true
	}
	var notes []string
	open := 0
	for _, l := range lines {
		if env.NotNeeded[l.ID] {
			continue
		}
		if l.Open() {
			open++
		}
		if isNew[l.ID] && len(before) > 0 {
			notes = append(notes, "Note: newly found requirement: "+l.Message)
		}
	}
	if first && open > 0 {
		notes = append(notes, fmt.Sprintf("Note: %s of this app still %s something on this server; see What this app needs on the site page.",
			pluralWord(open, "requirement", "requirements"), map[bool]string{true: "needs", false: "need"}[open == 1]))
	}
	if len(added) > 0 || first {
		e.notify.siteChanged(site.Name, e.publishSite)
	}
	return notes
}

func pluralWord(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// siteExtraPath is the folders of programs the site needs that are off
// the PATH sites get (deploy.EnvSource ExtraPath).
func (e *Engine) siteExtraPath(ctx context.Context, siteID int64) []string {
	rows, err := e.st.ListSiteRequirements(ctx, siteID)
	if err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range rows {
		k := strings.ToLower(r.Path)
		if r.Path == "" || r.NotNeeded || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r.Path)
	}
	return out
}

// ExtraPath implements the deploy's optional PATH source.
func (s envSource) ExtraPath(ctx context.Context, site store.Site) []string {
	return s.e.siteExtraPath(ctx, site.ID)
}

// ---- API ----

// SiteRequirements returns a site's requirements checked against this
// server now.
func (e *Engine) SiteRequirements(ctx context.Context, name string) (RequirementsView, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return RequirementsView{}, err
	}
	rows, err := e.st.ListSiteRequirements(ctx, s.ID)
	if err != nil {
		return RequirementsView{}, err
	}
	lines := requirements.Check(decodeRequirements(rows), e.reqEnv(ctx, &s, rows))
	return e.requirementsView(lines), nil
}

func (e *Engine) requirementsView(lines []requirements.Line) RequirementsView {
	if lines == nil {
		lines = []requirements.Line{}
	}
	v := RequirementsView{Requirements: lines, Open: requirements.Open(lines), Blocking: len(requirements.Blocking(lines)),
		Installs: e.RequirementInstalls()}
	return v
}

// CheckSiteRequirements checks again ("Check again"): found programs'
// folders are recorded for the site's PATH.
func (e *Engine) CheckSiteRequirements(ctx context.Context, name string) (RequirementsView, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return RequirementsView{}, err
	}
	rows, err := e.st.ListSiteRequirements(ctx, s.ID)
	if err != nil {
		return RequirementsView{}, err
	}
	lines := requirements.Check(decodeRequirements(rows), e.reqEnv(ctx, &s, rows))
	for _, l := range lines {
		if l.Kind == requirements.KindProgram || l.Kind == requirements.KindPackage || l.Kind == requirements.KindBrowser {
			for _, r := range rows {
				if r.ID == l.ID && r.Path != l.Path {
					if err := e.st.SetRequirementPath(ctx, s.ID, l.ID, l.Path); err != nil {
						return RequirementsView{}, err
					}
				}
			}
		}
	}
	e.notify.siteChanged(s.Name, e.publishSite)
	return e.requirementsView(lines), nil
}

// SetRequirementNotNeeded acknowledges a requirement (Not needed) or
// undoes that.
func (e *Engine) SetRequirementNotNeeded(ctx context.Context, name, id string, notNeeded bool) (RequirementsView, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return RequirementsView{}, err
	}
	if err := e.st.SetRequirementNotNeeded(ctx, s.ID, id, notNeeded); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return RequirementsView{}, errf(CodeNotFound, "This site has no such requirement.")
		}
		return RequirementsView{}, err
	}
	e.notify.siteChanged(s.Name, e.publishSite)
	return e.SiteRequirements(ctx, name)
}

// siteRequirement returns one of the site's requirements.
func (e *Engine) siteRequirement(ctx context.Context, s store.Site, id string) (requirements.Requirement, error) {
	rows, err := e.st.ListSiteRequirements(ctx, s.ID)
	if err != nil {
		return requirements.Requirement{}, err
	}
	for _, r := range decodeRequirements(rows) {
		if r.ID == id {
			return r, nil
		}
	}
	return requirements.Requirement{}, errf(CodeNotFound, "This site has no such requirement.")
}

// UseAnotherServer stores the address of a server that provides a
// requirement as the site's setting (the requirement's setting, else the
// catalog's for that service). The site is restarted or rebuilt as for any
// setting change.
func (e *Engine) UseAnotherServer(ctx context.Context, name, id, address, setting string) (RequirementsView, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return RequirementsView{}, err
	}
	r, err := e.siteRequirement(ctx, s, id)
	if err != nil {
		return RequirementsView{}, err
	}
	address = strings.TrimSpace(address)
	if address == "" {
		return RequirementsView{}, fieldErr(CodeInvalidInput, "address", "Paste the server's address.")
	}
	key := strings.TrimSpace(setting)
	if key == "" {
		key = r.Setting
	}
	if key == "" {
		if svc := e.reqCatalog().Service(r.Name); svc != nil {
			key = svc.Setting
		}
	}
	if key == "" && r.Kind == requirements.KindExtension {
		key = "DATABASE_URL"
	}
	if key == "" {
		return RequirementsView{}, fieldErr(CodeInvalidInput, "setting", "Name the setting that holds the address.")
	}
	if _, _, err := e.PatchEnv(ctx, name, EnvPatch{Set: map[string]string{key: address}}); err != nil {
		return RequirementsView{}, err
	}
	return e.SiteRequirements(ctx, name)
}

// UseDockerCommand sets the site's install or build command to the one
// its Dockerfile used.
func (e *Engine) UseDockerCommand(ctx context.Context, name, id string) (RequirementsView, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return RequirementsView{}, err
	}
	r, err := e.siteRequirement(ctx, s, id)
	if err != nil {
		return RequirementsView{}, err
	}
	if r.Kind != requirements.KindCommand || r.Command == "" || (r.Name != "install" && r.Name != "build") {
		return RequirementsView{}, errf(CodeInvalidState, "This requirement has no command to use.")
	}
	cmd := r.Command
	cfg := ConfigInput{}
	if r.Name == "install" {
		cfg.InstallCommand = &cmd
	} else {
		cfg.BuildCommand = &cmd
	}
	if _, err := e.UpdateSite(ctx, name, UpdateSiteRequest{Config: cfg}); err != nil {
		return RequirementsView{}, err
	}
	return e.SiteRequirements(ctx, name)
}

// ---- Install with winget ----

// RequirementInstalls lists this service's winget runs, newest first.
func (e *Engine) RequirementInstalls() []RequirementInstall {
	e.inst.mu.Lock()
	defer e.inst.mu.Unlock()
	out := make([]RequirementInstall, 0, len(e.inst.byID))
	for _, x := range e.inst.byID {
		out = append(out, *x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt.Time) })
	return out
}

// wingetFor is the catalog program a requirement installs with winget.
func (e *Engine) wingetFor(id string) (*requirements.Program, error) {
	kind, name, _ := strings.Cut(id, ":")
	cat := e.reqCatalog()
	var p *requirements.Program
	switch requirements.Kind(kind) {
	case requirements.KindProgram:
		p = cat.Program(name)
	case requirements.KindBrowser:
		p = cat.Program("chrome")
	case requirements.KindPackage:
		if r := cat.Package(name); r != nil && r.Program != "" {
			p = cat.Program(r.Program)
		}
	}
	if p == nil || p.Winget == "" {
		return nil, errf(CodeInvalidState, "NextServer has no winget package for this requirement.")
	}
	return p, nil
}

// InstallRequirement runs "Install with winget" for a requirement (by its
// ID, such as program:ffmpeg): only winget IDs from the catalog are ever
// installed. It returns at once; the run's output is in
// RequirementInstalls and the service log.
func (e *Engine) InstallRequirement(ctx context.Context, id string) (RequirementInstall, error) {
	p, err := e.wingetFor(id)
	if err != nil {
		return RequirementInstall{}, err
	}
	if e.o.Requirements.Winget == nil {
		return RequirementInstall{}, errf(CodeInvalidState, "winget isn't available to NextServer on this server.")
	}
	exe, env, err := e.o.Requirements.Winget()
	if err != nil {
		return RequirementInstall{}, errf(CodeInvalidState, sentence(err.Error(), "winget isn't installed on this server."))
	}
	e.inst.mu.Lock()
	if x := e.inst.byID[p.Winget]; x != nil && x.State == "running" {
		cur := *x
		e.inst.mu.Unlock()
		return cur, nil
	}
	x := &RequirementInstall{WingetID: p.Winget, Title: p.Title, Command: requirements.WingetCommand(p.Winget), State: "running",
		StartedAt: Time{time.Now()}}
	e.inst.byID[p.Winget] = x
	out := *x
	e.inst.mu.Unlock()
	runner := e.o.Requirements.Runner
	if runner == nil {
		runner = e.o.Runner
	}
	e.log.Info("installing with winget", "command", x.Command)
	go func() {
		buf := &tailWriter{max: 64 << 10, on: func(s string) {
			e.inst.mu.Lock()
			x.Output = s
			e.inst.mu.Unlock()
		}}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		code, err := requirements.Winget(ctx, runner, exe, p.Winget, env, buf)
		e.inst.mu.Lock()
		x.FinishedAt = Time{time.Now()}
		x.Output = buf.String()
		switch {
		case err != nil:
			x.State, x.Message = "failed", "winget could not be run."
		case code != 0:
			x.State, x.Message = "failed", fmt.Sprintf("winget ended with code %d.", code)
			x.ExitCode = &code
		default:
			x.State, x.Message = "done", p.Title+" is installed. Check again."
			x.ExitCode = &code
		}
		state, tail := x.State, x.Output
		e.inst.mu.Unlock()
		if len(tail) > 4000 {
			tail = tail[len(tail)-4000:]
		}
		e.log.Info("winget finished", "package", p.Winget, "state", state, "err", err, "output", tail)
	}()
	return out, nil
}

// tailWriter keeps the last max bytes written and reports them.
type tailWriter struct {
	mu  sync.Mutex
	b   []byte
	max int
	on  func(string)
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.b = append(w.b, p...)
	if len(w.b) > w.max {
		w.b = append([]byte{}, w.b[len(w.b)-w.max:]...)
	}
	s := string(w.b)
	w.mu.Unlock()
	if w.on != nil {
		w.on(s)
	}
	return len(p), nil
}

func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.b)
}
