//go:build windows

package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"wisp/internal/deploy"
	"wisp/internal/detect"
	"wisp/internal/github"
	"wisp/internal/paths"
	"wisp/internal/proc"
	"wisp/internal/source"
	"wisp/internal/store"
	"wisp/internal/supervisor"
)

var siteNameRE = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,38}[a-z0-9])?$`)

func validateName(name string) error {
	msg := "Use 1 to 40 lower-case letters, digits and single hyphens, starting with a letter."
	if !siteNameRE.MatchString(name) {
		return fieldErr(CodeInvalidInput, "name", msg)
	}
	if err := paths.ValidateSiteName(name); err != nil {
		if strings.Contains(err.Error(), "reserved") {
			return fieldErr(CodeInvalidInput, "name", "That name is reserved by Windows; choose another.")
		}
		return fieldErr(CodeInvalidInput, "name", msg)
	}
	return nil
}

// validateDomains normalises hostnames and checks they are free (siteID 0
// for a new site).
func (e *Engine) validateDomains(ctx context.Context, siteID int64, in []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for i, raw := range in {
		field := fmt.Sprintf("domains.%d", i)
		h, err := store.NormaliseHostname(raw)
		if err != nil || strings.Contains(h, "*") || !strings.Contains(h, ".") {
			return nil, fieldErr(CodeInvalidInput, field, fmt.Sprintf("%q is not a valid hostname.", strings.TrimSpace(raw)))
		}
		if h == "localhost" || strings.HasSuffix(h, ".localhost") {
			return nil, fieldErr(CodeInvalidInput, field, "Local .localhost names are added automatically; enter a public hostname.")
		}
		if seen[h] {
			continue
		}
		seen[h] = true
		if d, err := e.st.FindDomain(ctx, h); err == nil && d.SiteID != siteID {
			msg := fmt.Sprintf("%s is already used by another site.", h)
			return nil, &Error{Code: CodeDomainTaken, Message: msg, Fields: map[string]string{"domains": msg}}
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		out = append(out, h)
	}
	sort.Strings(out)
	return out, nil
}

func validateEnv(set map[string]string, prefix string) error {
	for k, v := range set {
		field := prefix + k
		switch {
		case !detect.ValidEnvKey(k):
			return fieldErr(CodeInvalidInput, field, "The name must start with a letter or underscore and use only letters, digits and underscores.")
		case proc.IsReservedEnv(k):
			return fieldErr(CodeInvalidInput, field, fmt.Sprintf("WISP sets %s itself; use another name.", k))
		case len(v) > 64<<10:
			return fieldErr(CodeInvalidInput, field, "Values can be at most 64 KB.")
		case strings.ContainsRune(v, 0):
			return fieldErr(CodeInvalidInput, field, "Values cannot contain a NUL character.")
		}
	}
	return nil
}

func validHealthPath(p string) bool {
	return strings.HasPrefix(p, "/") && len(p) <= 2000 && !strings.ContainsAny(p, " \t\r\n#")
}

// applyConfig applies a partial config to s. creating relaxes nothing; it
// only changes which errors mention "clear". It returns which kinds of
// pending change the edit causes.
func applyConfig(s *store.Site, c ConfigInput) (rebuild, restart bool, err error) {
	static := s.Type == store.SiteStatic
	set := func(dst *string, v *string, field string, required bool, build bool) error {
		if v == nil {
			return nil
		}
		nv := strings.TrimSpace(*v)
		if nv == "" && required {
			return fieldErr(CodeInvalidInput, "config."+field, "This value is required.")
		}
		if nv != *dst {
			*dst = nv
			if build {
				rebuild = true
			}
		}
		return nil
	}
	if c.RootDir != nil {
		rd, err := detect.ValidateRootDir(*c.RootDir)
		if err != nil {
			return false, false, fieldErr(CodeInvalidInput, "config.rootDir", err.Error())
		}
		if rd != s.RootDir {
			s.RootDir, rebuild = rd, true
		}
	}
	for _, f := range []struct {
		dst      *string
		v        *string
		name     string
		required bool
	}{
		{&s.Commands.Install, c.InstallCommand, "installCommand", !static},
		{&s.Commands.Build, c.BuildCommand, "buildCommand", false},
		{&s.Commands.Release, c.ReleaseCommand, "releaseCommand", false},
		{&s.NodeVersion, c.NodeVersion, "nodeVersion", !static},
	} {
		if err := set(f.dst, f.v, f.name, f.required, true); err != nil {
			return false, false, err
		}
	}
	for _, cmd := range []struct {
		v     *string
		field string
	}{{c.InstallCommand, "installCommand"}, {c.BuildCommand, "buildCommand"}, {c.ReleaseCommand, "releaseCommand"}} {
		if cmd.v != nil && strings.TrimSpace(*cmd.v) != "" {
			if _, err := detect.PlanCommand(*cmd.v); err != nil {
				return false, false, fieldErr(CodeInvalidInput, "config."+cmd.field, "This command can't be run.")
			}
		}
	}
	if c.ReleaseFolder != nil {
		rd, err := releaseFolderIn(*c.ReleaseFolder)
		if err != nil {
			return false, false, err
		}
		if rd != s.Commands.ReleaseDir {
			s.Commands.ReleaseDir, rebuild = rd, true
		}
	}
	if c.OutputDir != nil {
		if !static {
			if strings.TrimSpace(*c.OutputDir) != "" {
				return false, false, fieldErr(CodeInvalidInput, "config.outputDir", "Only static sites have an output folder.")
			}
		} else {
			rawOut := strings.TrimSpace(*c.OutputDir)
			var o string
			var err error
			if rawOut == "." {
				o = "."
			} else {
				o, err = detect.ValidateRootDir(rawOut)
			}
			if err != nil || o == "" {
				return false, false, fieldErr(CodeInvalidInput, "config.outputDir", "Enter the folder the build writes, like dist.")
			}
			if o != s.OutputDir {
				s.OutputDir, rebuild = o, true
			}
		}
	}
	if c.StartCommand != nil {
		v := strings.TrimSpace(*c.StartCommand)
		switch {
		case static && v != "":
			return false, false, fieldErr(CodeInvalidInput, "config.startCommand", "Static sites have no start command.")
		case !static && v == "":
			return false, false, fieldErr(CodeInvalidInput, "config.startCommand", "This value is required.")
		case !static && v != s.Commands.Start:
			if len(v) > 4000 || strings.ContainsRune(v, 0) {
				return false, false, fieldErr(CodeInvalidInput, "config.startCommand", "This command can't be run.")
			}
			s.Commands.Start, restart = v, true
		}
	}
	if c.HealthPath != nil {
		v := strings.TrimSpace(*c.HealthPath)
		if v == "" {
			v = "/"
		}
		if !validHealthPath(v) {
			return false, false, fieldErr(CodeInvalidInput, "config.healthPath", "Enter a path that starts with /, like /api/health.")
		}
		s.HealthPath = v
	}
	return rebuild, restart, nil
}

func storeSource(spec source.Spec, rev string) (store.SourceKind, string, string) {
	if spec.Kind == source.KindFolder {
		return store.SourceLocal, spec.Path, ""
	}
	return store.SourceGitHub, spec.Owner + "/" + spec.Repo, rev
}

func problemErr(in inspected) error {
	for _, p := range in.view.Problems {
		if p.Blocking {
			return &Error{Code: CodeSourceProblem, Message: p.Message}
		}
	}
	return &Error{Code: CodeSourceProblem, Message: "WISP can't tell how to run this source."}
}

// CreateSite validates the request, re-inspects the source, stores the
// site, its variables and domains, and queues its first deploy.
func (e *Engine) CreateSite(ctx context.Context, req CreateSiteRequest) (Site, Deploy, error) {
	return e.createSite(ctx, req, true, nil)
}

// createSite is CreateSite; without deployNow the site is left stopped and
// no deploy is queued (an import deploys it after copying its data).
// progress, if set, is told what inspecting the source is doing.
func (e *Engine) createSite(ctx context.Context, req CreateSiteRequest, deployNow bool, progress func(string)) (Site, Deploy, error) {
	if err := validateName(req.Name); err != nil {
		return Site{}, Deploy{}, err
	}
	if _, err := e.st.GetSiteByName(ctx, req.Name); err == nil {
		return Site{}, Deploy{}, fieldErr(CodeNameTaken, "name", "A site with this name already exists.")
	}
	domains, err := e.validateDomains(ctx, 0, req.Domains)
	if err != nil {
		return Site{}, Deploy{}, err
	}
	if err := validateEnv(req.Env, "env."); err != nil {
		return Site{}, Deploy{}, err
	}
	rootDir := ""
	if req.Config.RootDir != nil {
		rootDir = *req.Config.RootDir
	}
	// In a workspace, no root folder means the best app (as Inspect shows).
	in, err := e.inspect(ctx, req.Source, rootDir, inspectOpts{pickApp: true, progress: progress, requirements: true})
	if err != nil {
		return Site{}, Deploy{}, err
	}
	if !in.ok {
		return Site{}, Deploy{}, problemErr(in)
	}
	// What can't run on Windows stops the site before anything is made,
	// unless the user marked it Not needed (SPEC section 21).
	if msg := planBlocked(in.view.Requirements, req.NotNeeded); msg != "" {
		return Site{}, Deploy{}, &Error{Code: CodeSourceProblem, Message: msg}
	}
	det := in.det
	kind, loc, branch := storeSource(in.spec, in.view.Source.Branch)
	s := store.Site{
		Name: req.Name, Type: store.SiteType(det.Type), SourceKind: kind, SourceLocation: loc, SourceBranch: branch,
		RootDir: det.RootDir, Workspace: det.InWorkspace, OutputDir: det.OutputDir, NodeVersion: det.NodeVersion, HealthPath: "/",
		Commands: store.Commands{Install: det.InstallCommand, Build: det.BuildCommand, Start: det.StartCommand},
		Enabled:  true, DesiredState: store.DesiredRunning,
		// Pushes deploy by default for GitHub sources (SPEC section 7).
		AutoDeploy: kind == store.SourceGitHub,
	}
	tp, err := tagPatternIn(req.Source, kind)
	if err != nil {
		return Site{}, Deploy{}, err
	}
	s.TagPattern = tp
	var firstTag Tag
	if tp != "" && deployNow {
		// The first deploy is the newest matching tag; none is refused
		// before anything is made.
		if firstTag, err = e.newestTag(ctx, loc, tp); err != nil {
			return Site{}, Deploy{}, err
		}
	}
	if req.Config.AutoDeploy != nil {
		if *req.Config.AutoDeploy && kind != store.SourceGitHub && kind != store.SourceLocal {
			return Site{}, Deploy{}, fieldErr(CodeInvalidInput, "config.autoDeploy", "Only sites from GitHub or a local folder can deploy automatically.")
		}
		s.AutoDeploy = *req.Config.AutoDeploy
	}
	if req.Config.CopyAllFiles != nil {
		s.CopyAllFiles = *req.Config.CopyAllFiles
	}
	if req.Config.LegacyOpenSSL != nil {
		s.LegacyOpenSSL = *req.Config.LegacyOpenSSL
	}
	if v := req.Config.Standalone; v != nil {
		if *v && s.Type != store.SiteNext {
			return Site{}, Deploy{}, fieldErr(CodeInvalidInput, "config.standalone", "Only Next.js sites have a standalone build.")
		}
		s.Standalone = *v
	}
	if v := req.Config.LiveFolder; v != nil {
		s.LiveFolder = *v
	}
	if req.Redis && s.Type == store.SiteStatic {
		return Site{}, Deploy{}, fieldErr(CodeInvalidInput, "redis", "A static site has no server code, so it can't use Redis.")
	}
	if req.Redis && e.redisTools() == nil {
		return Site{}, Deploy{}, fieldErr(CodeInvalidInput, "redis", "Redis isn't available in this WISP.")
	}
	sm := siteMeta{EnvChecked: true, EnvExample: det.EnvExample, EnvNeeded: det.EnvNeeded, Redis: det.Redis}
	if kind == store.SourceLocal {
		sm.EnvFiles = det.EnvFiles
	}
	s.Meta = sm.encode()
	env := map[string]string{}
	if req.ImportEnvFiles && kind == store.SourceLocal {
		for k, v := range detect.ReadEnvFiles(in.spec.Path, det.RootDir) {
			// NODE_ENV and the like from a development file would break
			// a hosted site; WISP sets those itself (and REDIS_URL
			// when the site gets its own Redis).
			if !providedEnv(k, supplied{redis: req.Redis}) && validateEnv(map[string]string{k: v.Value}, "") == nil {
				env[k] = v.Value
			}
		}
	}
	for k, v := range req.Env {
		env[k] = v // what the form sends wins over the files
	}
	cfg := req.Config
	cfg.RootDir = nil // already applied through inspection
	if _, _, err := applyConfig(&s, cfg); err != nil {
		return Site{}, Deploy{}, err
	}
	if req.Config.BackgroundProcesses != nil {
		bg, err := validateBackground(s, *req.Config.BackgroundProcesses, true, det.PackageManager)
		if err != nil {
			return Site{}, Deploy{}, err
		}
		if in.spec.Kind == source.KindFolder {
			for i, b := range bg {
				if fi, err := os.Stat(filepath.Join(in.spec.Path, filepath.FromSlash(b.Dir))); err != nil || !fi.IsDir() {
					return Site{}, Deploy{}, fieldErr(CodeInvalidInput, fmt.Sprintf("config.backgroundProcesses.%d.folder", i), "There is no such folder in the source.")
				}
			}
		}
		s.Background = bg
		// The build covers the background apps too, unless it was set.
		if req.Config.BuildCommand == nil {
			if b, ok := workspaceBuild(det, backgroundDirs(bg)); ok {
				s.Commands.Build = b
			}
		}
	}
	if s.Type != store.SiteStatic && s.Commands.Start != "" {
		if _, err := detect.PlanStart(e.projectDirFor(in), s.Commands.Start); err != nil && in.spec.Kind == source.KindFolder {
			return Site{}, Deploy{}, fieldErr(CodeInvalidInput, "config.startCommand", "The start command names a script that package.json doesn't have.")
		}
	}
	// After the config: a build command given in the request rules it out.
	if err := e.checkLiveFolder(s, true); err != nil {
		return Site{}, Deploy{}, err
	}
	if s.AutoDeploy && s.ServesLive() {
		return Site{}, Deploy{}, fieldErr(CodeInvalidInput, "config.autoDeploy", "This site is served live from its folder, so it doesn't need automatic deploys.")
	}
	if s.SourceKind == store.SourceLocal && s.AutoDeploy && !s.ServesLive() && e.sources != nil && e.sources.Folder != nil {
		if fp, ferr := e.sources.Folder.Fingerprint(ctx, s.SourceLocation, folderFingerprintOpts(s)); ferr == nil {
			sm.AutoSeen = fp
			s.Meta = sm.encode()
		}
	}
	// A previous site can still be retiring its folders after its row is gone.
	unlock := e.lockSite(s.Name)
	defer unlock()
	if err := e.layout.EnsureSite(s.Name); err != nil {
		return Site{}, Deploy{}, err
	}
	s, err = e.st.CreateSite(ctx, s, e.o.PortRange)
	if err != nil {
		if errors.Is(err, store.ErrConflict) && strings.Contains(err.Error(), "name") {
			return Site{}, Deploy{}, fieldErr(CodeNameTaken, "name", "A site with this name already exists.")
		}
		return Site{}, Deploy{}, err
	}
	cleanup := func(cause error) (Site, Deploy, error) {
		e.st.DeleteSite(context.Background(), s.ID)
		e.sup.Unregister(context.Background(), s.Name)
		return Site{}, Deploy{}, cause
	}
	notNeeded := map[string]bool{}
	for _, id := range req.NotNeeded {
		notNeeded[id] = true
	}
	if _, err := e.saveRequirements(ctx, s.ID, in.view.Requirements, notNeeded); err != nil {
		return cleanup(err)
	}
	for k, v := range env {
		ct, err := e.o.Secrets.Seal([]byte(v), envAAD(s.ID, k))
		if err != nil {
			return cleanup(err)
		}
		if err := e.st.SetEnvVar(ctx, s.ID, k, ct); err != nil {
			return cleanup(err)
		}
	}
	for _, d := range domains {
		if _, err := e.st.AddDomain(ctx, s.ID, d); err != nil {
			if errors.Is(err, store.ErrConflict) {
				msg := fmt.Sprintf("%s is already used by another site.", d)
				return cleanup(&Error{Code: CodeDomainTaken, Message: msg, Fields: map[string]string{"domains": msg}})
			}
			return cleanup(err)
		}
	}
	if req.Source.Kind == "folder" {
		if proxyTarget := parseLocalProxySource(req.Source.Path); proxyTarget != "" {
			_, _ = e.st.ReplaceSiteRedirects(ctx, s.ID, []store.SiteRedirect{{
				SiteID: s.ID, From: "/*", To: proxyTarget, Status: 200,
			}})
		}
	}
	if _, err := e.actionsKey(ctx, s.ID); err != nil {
		return cleanup(err)
	}
	if err := e.register(ctx, s); err != nil {
		return cleanup(err)
	}
	if req.Redis {
		// Downloads (if needed) while the code is fetched; the deploy's
		// install waits for it.
		if err := e.enableRedis(ctx, s, 0); err != nil {
			e.forgetRedis(s.Name)
			return cleanup(err)
		}
	}
	if !deployNow {
		if e.fwatch != nil && s.SourceKind == store.SourceLocal && s.AutoDeploy && !s.ServesLive() {
			e.fwatch.kickSite(s.ID)
		}
		view, err := e.siteView(ctx, s)
		if err != nil {
			return Site{}, Deploy{}, err
		}
		e.notify.siteChanged(s.Name, e.publishSite)
		return view, Deploy{}, nil
	}
	dep, meta, err := e.dep.Enqueue(ctx, deploy.Request{SiteID: s.ID, Trigger: store.TriggerCreate, CommitSHA: firstTag.SHA, Tag: firstTag.Name})
	if err != nil {
		return cleanup(err)
	}
	if e.fwatch != nil && s.SourceKind == store.SourceLocal && s.AutoDeploy && !s.ServesLive() {
		e.fwatch.kickSite(s.ID)
	}
	view, err := e.siteView(ctx, s)
	if err != nil {
		return Site{}, Deploy{}, err
	}
	return view, e.deployView(dep, meta), nil
}

func (e *Engine) projectDirFor(in inspected) string {
	if in.spec.Kind != source.KindFolder {
		return ""
	}
	if in.det.RootDir == "" {
		return in.spec.Path
	}
	return in.spec.Path + `\` + strings.ReplaceAll(in.det.RootDir, "/", `\`)
}

func (e *Engine) getSite(ctx context.Context, name string) (store.Site, error) {
	s, err := e.st.GetSiteByName(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return store.Site{}, errf(CodeNotFound, "There is no site with that name.")
	}
	return s, err
}

// ListSites returns every site, sorted by name.
func (e *Engine) ListSites(ctx context.Context) ([]Site, error) {
	sites, err := e.st.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Site, 0, len(sites))
	for _, s := range sites {
		v, err := e.siteView(ctx, s)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// GetSite returns one site.
func (e *Engine) GetSite(ctx context.Context, name string) (Site, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, err
	}
	return e.siteView(ctx, s)
}

// UpdateSite changes domains (live at once), source and config (pending
// as docs/api.md section 5.2 describes).
func (e *Engine) UpdateSite(ctx context.Context, name string, req UpdateSiteRequest) (Site, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, err
	}
	var newDomains []string
	if req.Domains != nil {
		if newDomains, err = e.validateDomains(ctx, s.ID, *req.Domains); err != nil {
			return Site{}, err
		}
	}
	updated := s
	rebuild, restart, err := applyConfig(&updated, req.Config)
	if err != nil {
		return Site{}, err
	}
	rootChanged := updated.RootDir != s.RootDir
	if req.Source != nil || rootChanged {
		src := sourceInputOf(s)
		if req.Source != nil {
			src = *req.Source
		}
		// A new source keeps the site's way of building; a new root folder
		// is detected afresh (it may be an app of a workspace now) and the
		// commands that were never changed follow the detection.
		opt := inspectOpts{noWorkspace: !s.Workspace}
		if rootChanged {
			opt = inspectOpts{prevRoot: &s.RootDir, prevNoWorkspace: !s.Workspace}
		}
		in, err := e.inspect(ctx, src, updated.RootDir, opt)
		if err != nil {
			return Site{}, err
		}
		if !in.ok {
			return Site{}, problemErr(in)
		}
		if string(in.det.Type) != string(s.Type) {
			return Site{}, &Error{Code: CodeSourceProblem, Message: fmt.Sprintf(
				"This source is a %s site but %s is set up as %s; create a new site for it instead.", in.det.Type, s.Name, s.Type)}
		}
		if rootChanged {
			updated.Workspace = in.det.InWorkspace
			if in.prev != nil {
				prev, next := *in.prev, in.det
				if b, ok := workspaceBuild(prev, backgroundDirs(s.Background)); ok && len(s.Background) > 0 {
					prev.BuildCommand = b
				}
				if b, ok := workspaceBuild(next, backgroundDirs(s.Background)); ok && len(s.Background) > 0 {
					next.BuildCommand = b
				}
				followDetected(&updated, s, prev, next, req.Config)
			}
		}
		kind, loc, branch := storeSource(in.spec, in.view.Source.Branch)
		tp := s.TagPattern
		if req.Source != nil {
			if tp, err = tagPatternIn(*req.Source, kind); err != nil {
				return Site{}, err
			}
		}
		if kind != s.SourceKind || loc != s.SourceLocation || branch != s.SourceBranch || tp != s.TagPattern {
			updated.SourceKind, updated.SourceLocation, updated.SourceBranch, updated.TagPattern = kind, loc, branch, tp
			rebuild = true
		}
		if kind != s.SourceKind {
			updated.AutoDeploy = kind == store.SourceGitHub
		}
	}
	if v := req.Config.AutoDeploy; v != nil {
		if *v && updated.SourceKind != store.SourceGitHub && updated.SourceKind != store.SourceLocal {
			return Site{}, fieldErr(CodeInvalidInput, "config.autoDeploy", "Only sites from GitHub or a local folder can deploy automatically.")
		}
		updated.AutoDeploy = *v
	}
	if v := req.Config.CopyAllFiles; v != nil {
		updated.CopyAllFiles = *v
	}
	if v := req.Config.LegacyOpenSSL; v != nil {
		updated.LegacyOpenSSL = *v
	}
	if v := req.Config.Standalone; v != nil {
		if *v && updated.Type != store.SiteNext {
			return Site{}, fieldErr(CodeInvalidInput, "config.standalone", "Only Next.js sites have a standalone build.")
		}
		if *v != updated.Standalone {
			// How the app starts changes: a restart applies it.
			updated.Standalone, restart = *v, true
		}
	}
	if v := req.Config.LiveFolder; v != nil {
		updated.LiveFolder = *v
	}
	if updated.LiveFolder {
		// A change that rules out serving live is refused unless the same
		// request turns it off (the settings page does that).
		if req.Config.LiveFolder == nil && s.ServesLive() {
			switch {
			case updated.Commands.Build != "":
				return Site{}, fieldErr(CodeInvalidInput, "config.buildCommand",
					"This site is served live from its folder, so it has no build step. Turn off Serve live from this folder to add a build command.")
			case updated.SourceKind != store.SourceLocal:
				return Site{}, fieldErr(CodeInvalidInput, "source",
					"This site is served live from its folder. Turn off Serve live from this folder to deploy it from GitHub.")
			}
		}
		moved := !s.LiveFolder || updated.SourceLocation != s.SourceLocation || updated.RootDir != s.RootDir || updated.OutputDir != s.OutputDir
		if err := e.checkLiveFolder(updated, moved); err != nil {
			return Site{}, err
		}
	}
	if updated.ServesLive() && updated.AutoDeploy {
		if req.Config.AutoDeploy != nil && *req.Config.AutoDeploy {
			return Site{}, fieldErr(CodeInvalidInput, "config.autoDeploy", "This site is served live from its folder, so it doesn't need automatic deploys.")
		}
		updated.AutoDeploy = false
	}
	// Turning live on or off, or changing what a live site serves, takes
	// effect at once: a deploy is queued after the save (a live deploy only
	// re-points the site; turning it off copies the folder again).
	liveDeploy := updated.ServesLive() != s.ServesLive() || (updated.ServesLive() && rebuild)
	bgChanged := false
	if req.Config.BackgroundProcesses != nil {
		bg, err := validateBackground(updated, *req.Config.BackgroundProcesses, false, packageManagerOf(updated))
		if err != nil {
			return Site{}, err
		}
		if !sameBackground(bg, s.Background) {
			bgChanged = true
			updated.Background = bg
			if updated.Workspace && req.Config.BuildCommand == nil {
				// A build command that is still the detected one follows the
				// list (one more --filter per app).
				src := sourceInputOf(updated)
				if req.Source != nil {
					src = *req.Source
				}
				in, err := e.inspect(ctx, src, updated.RootDir, inspectOpts{})
				if err != nil {
					return Site{}, err
				}
				oldAuto, ok1 := workspaceBuild(in.det, backgroundDirs(s.Background))
				newAuto, ok2 := workspaceBuild(in.det, backgroundDirs(bg))
				if ok1 && ok2 && updated.Commands.Build == oldAuto && newAuto != oldAuto {
					updated.Commands.Build, rebuild = newAuto, true
				}
			}
			if !rebuild {
				restart = true
			}
		}
	}
	// The release command and background processes must find their
	// scripts where they run (in the current release's code), unless the
	// request says to save anyway.
	if (updated.Commands.Release != s.Commands.Release || updated.Commands.ReleaseDir != s.Commands.ReleaseDir || bgChanged) &&
		(req.Config.CheckCommands == nil || *req.Config.CheckCommands) {
		if err := e.checkSavedCommands(ctx, updated); err != nil {
			return Site{}, err
		}
	}
	if req.Domains != nil {
		cur, err := e.st.ListDomains(ctx, s.ID)
		if err != nil {
			return Site{}, err
		}
		want := map[string]bool{}
		for _, d := range newDomains {
			want[d] = true
		}
		for _, d := range cur {
			if !want[d.Hostname] {
				if err := e.st.RemoveDomain(ctx, d.ID); err != nil {
					return Site{}, err
				}
			}
			delete(want, d.Hostname)
		}
		for d := range want {
			if _, err := e.st.AddDomain(ctx, s.ID, d); err != nil {
				if errors.Is(err, store.ErrConflict) {
					msg := fmt.Sprintf("%s is already used by another site.", d)
					return Site{}, &Error{Code: CodeDomainTaken, Message: msg, Fields: map[string]string{"domains": msg}}
				}
				return Site{}, err
			}
		}
		e.proxy.SetSite(s.Name, newDomains)
	}
	sm := parseSiteMeta(s.Meta)
	if liveDeploy && (s.DesiredState != store.DesiredRunning || !s.Enabled) {
		// A stopped site is not started by a settings change: the change
		// waits for the next deploy, as any other.
		liveDeploy = false
		if s.CurrentReleaseID != 0 {
			sm.addPending("rebuild", "settings")
		}
	}
	if rebuild && s.CurrentReleaseID != 0 && !liveDeploy {
		sm.addPending("rebuild", "settings")
	}
	if restart && e.processLive(s.Name) {
		sm.addPending("restart", "settings")
	}
	updated.Meta = sm.encode()
	if _, err := e.st.UpdateSite(ctx, updated); err != nil {
		return Site{}, err
	}
	if bgChanged {
		e.sup.Register(supervisor.SiteConfig{Name: updated.Name, Static: updated.Type == store.SiteStatic, PortBase: updated.PortBase,
			PortCount: updated.PortCount, Background: backgroundNamesOf(updated.Background)})
	}
	e.notify.siteChanged(s.Name, e.publishSite)
	followChanged := updated.SourceLocation != s.SourceLocation || updated.SourceBranch != s.SourceBranch || updated.TagPattern != s.TagPattern
	if updated.SourceKind == store.SourceGitHub && e.poll != nil && updated.AutoDeploy && (!s.AutoDeploy || followChanged) {
		if followChanged {
			// A new branch or tag pattern: what it deployed last is not
			// this one's newest.
			sm := parseSiteMeta(updated.Meta)
			sm.AutoSeen = ""
			e.st.SetSiteMeta(ctx, s.ID, sm.encode())
		}
		e.poll.kickSite(s.ID)
	}
	if e.fwatch != nil {
		wasFolderWatch := s.SourceKind == store.SourceLocal && s.AutoDeploy && !s.ServesLive()
		nowFolderWatch := updated.SourceKind == store.SourceLocal && updated.AutoDeploy && !updated.ServesLive()
		switch {
		case nowFolderWatch && (!wasFolderWatch || followChanged || updated.RootDir != s.RootDir || updated.OutputDir != s.OutputDir || updated.Commands.Build != s.Commands.Build):
			sm := parseSiteMeta(updated.Meta)
			sm.AutoSeen = ""
			e.st.SetSiteMeta(ctx, s.ID, sm.encode())
			e.fwatch.forget(s.ID)
			e.fwatch.kickSite(s.ID)
		case wasFolderWatch && !nowFolderWatch:
			e.fwatch.forget(s.ID)
			if updated.SourceKind == store.SourceLocal {
				sm := parseSiteMeta(updated.Meta)
				sm.AutoSeen = ""
				e.st.SetSiteMeta(ctx, s.ID, sm.encode())
			}
		}
	}
	if liveDeploy {
		if _, _, err := e.enqueue(ctx, updated, deploy.Request{Trigger: store.TriggerManual}); err != nil {
			// Busy (a deploy is running): the change waits for the next one.
			e.log.Info("live folder change waits for the next deploy", "site", s.Name, "err", err)
			if cur, gerr := e.st.GetSite(ctx, s.ID); gerr == nil {
				sm := parseSiteMeta(cur.Meta)
				sm.addPending("rebuild", "settings")
				e.st.SetSiteMeta(ctx, s.ID, sm.encode())
				e.notify.siteChanged(s.Name, e.publishSite)
			}
		}
	}
	return e.GetSite(ctx, name)
}

// followDetected updates the commands (and a static site's output folder)
// of u that old still had as detected for its previous root folder (prev)
// to what next detects for the new one, unless the request sets them.
func followDetected(u *store.Site, old store.Site, prev, next detect.Result, c ConfigInput) {
	// optional: the new detected value may be empty (no build step).
	follow := func(dst *string, cur string, given *string, was, now string, optional bool) {
		if given == nil && cur == was && (now != "" || optional) {
			*dst = now
		}
	}
	follow(&u.Commands.Install, old.Commands.Install, c.InstallCommand, prev.InstallCommand, next.InstallCommand, false)
	follow(&u.Commands.Build, old.Commands.Build, c.BuildCommand, prev.BuildCommand, next.BuildCommand, true)
	if u.Type == store.SiteStatic {
		follow(&u.OutputDir, old.OutputDir, c.OutputDir, prev.OutputDir, next.OutputDir, false)
	} else {
		follow(&u.Commands.Start, old.Commands.Start, c.StartCommand, prev.StartCommand, next.StartCommand, false)
	}
}

// ClearBuildCache deletes the site's saved build work (section 5.4). Not
// while a deploy is queued or running.
func (e *Engine) ClearBuildCache(ctx context.Context, name string) (Site, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, err
	}
	if _, _, ok := e.dep.Active(s.ID); ok {
		return Site{}, invalidState(StateDeploying)
	}
	if err := deploy.ClearBuildCache(e.layout, s.Name); err != nil {
		return Site{}, err
	}
	return e.siteView(ctx, s)
}

// checkLiveFolder refuses LiveFolder ("Serve live from this folder") on a
// site it can't apply to: only a static site from a local folder with no
// build command is served live (SPEC section 7, "Live folder"). checkDir
// also checks the folder it would serve.
func (e *Engine) checkLiveFolder(s store.Site, checkDir bool) error {
	if !s.LiveFolder {
		return nil
	}
	const field = "config.liveFolder"
	switch {
	case s.Type != store.SiteStatic:
		return fieldErr(CodeInvalidInput, field, "Only static sites can be served live from their folder.")
	case s.SourceKind != store.SourceLocal:
		return fieldErr(CodeInvalidInput, field, "Only sites from a folder on this computer can be served live from it.")
	case s.Commands.Build != "":
		return fieldErr(CodeInvalidInput, field, "A site with a build command can't be served live from its folder; clear the build command first.")
	}
	if checkDir {
		if err := deploy.CheckLiveDir(e.layout, deploy.LiveDir(s)); err != nil {
			return fieldErr(CodeInvalidInput, field, upperFirst(err.Error())+".")
		}
	}
	return nil
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func sourceInputOf(s store.Site) SourceInput {
	if s.SourceKind == store.SourceLocal {
		return SourceInput{Kind: "folder", Path: s.SourceLocation}
	}
	return SourceInput{Kind: "github", URL: "https://github.com/" + s.SourceLocation, Branch: s.SourceBranch}
}

// processLive reports whether the site has (or is getting) a process.
func (e *Engine) processLive(name string) bool {
	snap, err := e.sup.Snapshot(name)
	if err != nil {
		return false
	}
	switch snap.Status {
	case supervisor.StatusRunning, supervisor.StatusStarting, supervisor.StatusCrashed:
		return true
	}
	return false
}

// DeleteSite removes a site entirely: deploy cancelled, processes stopped,
// routes, folders, logs, variables and secrets removed. confirm must equal
// the name.
func (e *Engine) DeleteSite(ctx context.Context, name, confirm string) error {
	if confirm != name {
		return fieldErr(CodeInvalidInput, "confirm", "Type the site's name to confirm.")
	}
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return err
	}
	if d, _, ok := e.dep.Active(s.ID); ok {
		if err := e.dep.Cancel(ctx, d.ID); err != nil {
			if ch := e.dep.Done(d.ID); ch != nil {
				<-ch // past the swap: let it finish, then remove everything
			}
		}
	}
	if err := e.sup.Unregister(ctx, name); err != nil {
		e.log.Warn("close app log", "site", name, "err", err)
	}
	// After the app, before the site's worker and account go: its data goes
	// with the site folder.
	e.forgetRedis(name)
	e.proxy.RemoveSite(name)
	if err := e.st.DeleteSite(ctx, s.ID); err != nil {
		return err
	}
	e.st.DeleteSetting(ctx, fmt.Sprintf(settingActionsKeyF, s.ID))
	e.mu.Lock()
	delete(e.names, s.ID)
	e.mu.Unlock()
	if e.poll != nil {
		e.poll.forget(s.ID)
	}
	if e.fwatch != nil {
		e.fwatch.forget(s.ID)
	}
	if e.o.Isolation != nil {
		// The site's worker must be gone before its folders are removed (it
		// keeps its log there) and its account must not outlive the site.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), RemoveSiteTimeout)
		err := e.o.Isolation.RemoveSite(rctx, name)
		cancel()
		if err != nil {
			e.log.Warn("remove site worker", "site", name, "err", err)
			e.st.AddEvent(context.Background(), store.Event{Level: "warn", Kind: "site.cleanup_failed",
				Message: fmt.Sprintf("Site %s was deleted, but cleaning up its Windows account did not finish: %v", name, err)})
		}
	}
	for _, dir := range []string{e.layout.SiteDir(name), e.layout.SiteLogsDir(name)} {
		e.retireSiteDir(dir)
	}
	e.bus.publish(Event{Kind: EventSiteDeleted, Name: name})
	e.siteDeletedImports(name)
	return nil
}

// retireSiteDir runs under the site lock. Only the unique retired path may
// be removed after the name becomes available to another site.
func (e *Engine) retireSiteDir(dir string) {
	retired := filepath.Join(filepath.Dir(dir), ".retired-"+rand.Text())
	if err := os.Rename(dir, retired); err != nil {
		// Windows can refuse a rename while a file is open. Finish retries
		// on the original path synchronously, before releasing the lock.
		if !errors.Is(err, os.ErrNotExist) {
			if err := removeAllRetry(dir); err != nil {
				e.log.Warn("remove deleted site folder", "path", dir, "err", err)
			}
		}
		return
	}
	go func() {
		if err := removeAllRetry(retired); err != nil {
			e.log.Warn("remove retired site folder", "path", retired, "err", err)
		}
	}()
}

// state returns the site's API state.
func (e *Engine) state(s store.Site) string {
	if _, _, ok := e.dep.Active(s.ID); ok {
		return StateDeploying
	}
	snap, err := e.sup.Snapshot(s.Name)
	if err != nil {
		return StateStopped
	}
	return string(snap.Status)
}

func invalidState(state string) error {
	return errf(CodeInvalidState, fmt.Sprintf("That can't be done while the site is %s.", state))
}

func (e *Engine) dropRestartPending(ctx context.Context, s store.Site) {
	sm := parseSiteMeta(s.Meta)
	if sm.Pending != nil && sm.Pending.Action == "restart" {
		sm.Pending = nil
		e.st.SetSiteMeta(ctx, s.ID, sm.encode())
	}
}

// StartSite starts the current release (from stopped or crashed).
func (e *Engine) StartSite(ctx context.Context, name string) (Site, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, err
	}
	if st := e.state(s); st != StateStopped && st != StateCrashed {
		return Site{}, invalidState(st)
	}
	if s.CurrentReleaseID == 0 {
		return Site{}, errf(CodeNoRelease, "This site has no working version yet; deploy it first.")
	}
	if err := e.st.SetSiteDesiredState(ctx, s.ID, store.DesiredRunning); err != nil {
		return Site{}, err
	}
	e.dropRestartPending(ctx, s)
	if err := e.startRelease(ctx, s); err != nil {
		if errors.Is(err, supervisor.ErrInvalidState) {
			return Site{}, invalidState(e.state(s))
		}
		return Site{}, err
	}
	return e.GetSite(ctx, name)
}

// StopSite stops the site gracefully (from starting, running or crashed);
// it is remembered across restarts.
func (e *Engine) StopSite(ctx context.Context, name string) (Site, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, err
	}
	if st := e.state(s); st != StateStarting && st != StateRunning && st != StateCrashed {
		return Site{}, invalidState(st)
	}
	if err := e.st.SetSiteDesiredState(ctx, s.ID, store.DesiredStopped); err != nil {
		return Site{}, err
	}
	done, err := e.sup.Stop(name)
	if err != nil && !errors.Is(err, supervisor.ErrInvalidState) {
		return Site{}, err
	}
	// The site's Redis stops after its processes, unless the site was
	// started again meanwhile.
	go func() {
		if done != nil {
			<-done
		}
		if cur, err := e.st.GetSite(context.Background(), s.ID); err == nil && cur.DesiredState == store.DesiredStopped && e.state(cur) == StateStopped {
			e.stopRedis(name)
		}
	}()
	e.dropRestartPending(ctx, s)
	return e.GetSite(ctx, name)
}

// RestartSite stops and starts the same release (from starting, running or
// crashed) and clears a pending restart.
func (e *Engine) RestartSite(ctx context.Context, name string) (Site, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, err
	}
	if st := e.state(s); st != StateStarting && st != StateRunning && st != StateCrashed {
		return Site{}, invalidState(st)
	}
	if s.CurrentReleaseID == 0 {
		return Site{}, errf(CodeNoRelease, "This site has no working version yet; deploy it first.")
	}
	e.st.SetSiteDesiredState(ctx, s.ID, store.DesiredRunning)
	if s.Type == store.SiteStatic {
		err = e.startRelease(ctx, s)
	} else if err = e.sup.Restart(name); errors.Is(err, supervisor.ErrInvalidState) {
		err = e.startRelease(ctx, s)
	}
	if err != nil {
		return Site{}, err
	}
	e.dropRestartPending(ctx, s)
	return e.GetSite(ctx, name)
}

func (e *Engine) enqueue(ctx context.Context, s store.Site, req deploy.Request) (Site, Deploy, error) {
	switch st := e.state(s); st {
	case StateDeploying:
		return Site{}, Deploy{}, errf(CodeDeployInProgress, "A deploy for this site is already queued or running.")
	case StateStopping:
		return Site{}, Deploy{}, invalidState(st)
	}
	if e.restoringSite(s.Name) {
		return Site{}, Deploy{}, errRestoring()
	}
	req.SiteID = s.ID
	// A site following tags deploys the newest matching tag when nothing
	// else picks the commit (create, Deploy latest, an import).
	if s.SourceKind == store.SourceGitHub && s.TagPattern != "" && req.CommitSHA == "" && req.RetryOf == 0 &&
		(req.Trigger == store.TriggerCreate || req.Trigger == store.TriggerManual || req.Trigger == store.TriggerImport) {
		t, err := e.newestTag(ctx, s.SourceLocation, s.TagPattern)
		if err != nil {
			return Site{}, Deploy{}, err
		}
		req.CommitSHA, req.Tag = t.SHA, t.Name
	}
	if s.SourceKind == store.SourceLocal && s.AutoDeploy && !s.ServesLive() &&
		(req.Trigger == store.TriggerCreate || req.Trigger == store.TriggerManual || req.Trigger == store.TriggerImport) &&
		e.sources != nil && e.sources.Folder != nil {
		if fp, ferr := e.sources.Folder.Fingerprint(ctx, s.SourceLocation, folderFingerprintOpts(s)); ferr == nil {
			sm := parseSiteMeta(s.Meta)
			if sm.AutoSeen != fp {
				sm.AutoSeen = fp
				e.st.SetSiteMeta(ctx, s.ID, sm.encode())
			}
		}
	}
	dep, meta, err := e.dep.Enqueue(ctx, req)
	switch {
	case errors.Is(err, deploy.ErrInProgress):
		return Site{}, Deploy{}, errf(CodeDeployInProgress, "A deploy for this site is already queued or running.")
	case errors.Is(err, deploy.ErrNoRelease):
		return Site{}, Deploy{}, errf(CodeNotFound, "That version is no longer kept.")
	case errors.Is(err, deploy.ErrNotRetryable):
		return Site{}, Deploy{}, errf(CodeInvalidState, "Only the latest deploy, when it failed or was cancelled, can be tried again.")
	case err != nil:
		return Site{}, Deploy{}, err
	}
	view, err := e.siteView(ctx, s)
	if err != nil {
		return Site{}, Deploy{}, err
	}
	return view, e.deployView(dep, meta), nil
}

// RetryDeploy tries the site's latest deploy again when it failed or was
// cancelled (docs/api.md 6.2): the same source; it resumes after the build
// with the failed deploy's kept release when nothing the build depends on
// changed, else it builds again (the deploy log says why).
func (e *Engine) RetryDeploy(ctx context.Context, name, deployID string) (Site, Deploy, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, d, err := e.siteDeploy(ctx, name, deployID)
	if err != nil {
		return Site{}, Deploy{}, err
	}
	return e.enqueue(ctx, s, deploy.Request{Trigger: store.TriggerRetry, RetryOf: d.ID})
}

// DeploySite queues a deploy of the branch head or a fresh folder snapshot.
func (e *Engine) DeploySite(ctx context.Context, name string) (Site, Deploy, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, Deploy{}, err
	}
	return e.enqueue(ctx, s, deploy.Request{Trigger: store.TriggerManual})
}

// DeployTag deploys one tag of a GitHub site (docs/api.md 5.4, "Deploy
// latest" with a tag): any tag of the repo, matching the pattern or not.
func (e *Engine) DeployTag(ctx context.Context, name, tag string) (Site, Deploy, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, Deploy{}, err
	}
	if s.SourceKind != store.SourceGitHub {
		return Site{}, Deploy{}, fieldErr(CodeInvalidInput, "tag", "Only sites from GitHub can deploy a tag.")
	}
	tag = strings.TrimSpace(tag)
	if tag == "" || strings.ContainsAny(tag, "*?[\\ ") || !github.ValidTagPattern(tag) {
		return Site{}, Deploy{}, fieldErr(CodeInvalidInput, "tag", "Choose a tag.")
	}
	t, err := e.newestTag(ctx, s.SourceLocation, tag)
	if err != nil {
		return Site{}, Deploy{}, err
	}
	return e.enqueue(ctx, s, deploy.Request{Trigger: store.TriggerManual, CommitSHA: t.SHA, Tag: t.Name})
}

// RedeploySite rebuilds the current release's source with a fresh install
// and build.
func (e *Engine) RedeploySite(ctx context.Context, name string) (Site, Deploy, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, Deploy{}, err
	}
	if s.CurrentReleaseID == 0 {
		return Site{}, Deploy{}, errf(CodeNoRelease, "This site has no working version yet; deploy it first.")
	}
	return e.enqueue(ctx, s, deploy.Request{Trigger: store.TriggerRedeploy, FromRelease: s.CurrentReleaseID})
}

// RollbackSite queues a rollback to a kept release.
func (e *Engine) RollbackSite(ctx context.Context, name, releaseID string) (Site, Deploy, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, Deploy{}, err
	}
	if s.ServesLive() {
		return Site{}, Deploy{}, errf(CodeInvalidState, "This site is served live from its folder, so there are no earlier versions to go back to.")
	}
	id, ok := parseID(releaseID)
	if !ok {
		return Site{}, Deploy{}, errf(CodeNotFound, "That version does not exist.")
	}
	if id == s.CurrentReleaseID {
		return Site{}, Deploy{}, fieldErr(CodeInvalidInput, "releaseId", "That version is already the current one.")
	}
	rel, err := e.st.GetRelease(ctx, id)
	if err != nil || rel.SiteID != s.ID || !deploy.Rollbackable(rel) {
		return Site{}, Deploy{}, errf(CodeNotFound, "That version is no longer kept.")
	}
	return e.enqueue(ctx, s, deploy.Request{Trigger: store.TriggerRollback, RollbackTo: id})
}

// ListReleases returns the kept releases (rollback targets), newest first.
func (e *Engine) ListReleases(ctx context.Context, name string) ([]Release, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return nil, err
	}
	rels, err := e.st.ListReleases(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	out := []Release{}
	if s.ServesLive() {
		// Served live: nothing to roll back to.
		return out, nil
	}
	for _, r := range rels {
		if !deploy.Rollbackable(r) {
			continue
		}
		rm := deploy.ParseReleaseMeta(r.Meta)
		out = append(out, Release{ID: idStr(r.ID), Number: rm.Number, Commit: commitView(rm.Source.Commit),
			CreatedAt: T(r.CreatedAt), Current: r.ID == s.CurrentReleaseID})
	}
	return out, nil
}
