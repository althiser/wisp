//go:build windows

package engine

import (
	"context"
	"errors"
	"fmt"
	neturl "net/url"
	"path/filepath"
	"regexp"
	"strings"

	"nextserver/internal/deploy"
	"nextserver/internal/detect"
	"nextserver/internal/dockerimport"
	"nextserver/internal/store"
)

// The import job (SPEC section 14, "Import"): check, site, database,
// redis, volumes, deploy. The Docker site keeps running throughout and
// nothing in Docker changes. Every step can run again (Try again).

func (e *Engine) runImport(ctx context.Context, id int64) {
	j, ok := e.loadJob(ctx, id)
	if !ok {
		return
	}
	x := j.x
	failStep := func(code string, err error) {
		j.fail(ImportFailed, code, stepErr(err), err)
	}
	d, err := e.importDocker()
	if err != nil {
		j.begin("check")
		failStep(ImportErrDocker, err)
		return
	}
	sc, err := e.scanner(d)
	if err != nil {
		j.begin("check")
		failStep(ImportErrStep, err)
		return
	}

	// check: the containers are the reviewed ones; read the values.
	j.begin("check")
	vals, err := sc.Values(ctx, x.plan)
	if err != nil {
		var ce *dockerimport.ChangedError
		if errors.As(err, &ce) {
			msg := "The Docker site changed since you reviewed it. Remove this import and import it again."
			if !x.progress.SiteCreated {
				msg = "The Docker site changed since you reviewed it, so nothing was created. Remove this import and review it again."
			}
			j.fail(ImportFailed, ImportErrChanged, msg, err)
			return
		}
		failStep(ImportErrDocker, err)
		return
	}
	// A GitHub source must be readable before anything is made (the
	// review checked it, but the connection or the repo's access may have
	// changed since).
	if src, _ := importSource(x.plan, x.choices); src.Kind == "github" {
		repo := strings.TrimPrefix(src.URL, "https://github.com/")
		if a := e.githubAccess(ctx, repo, src.Branch, ""); a != nil && !a.CanDeploy {
			msg := sentence(a.Message, "NextServer can't read the GitHub repo "+repo+".")
			if x.plan.Source.Path != "" && x.plan.Source.From == "git_clone" && !x.progress.SiteCreated {
				msg += " Fix that, then Try again, or remove this import and import it from the folder."
			} else {
				msg += " Fix that, then Try again."
			}
			j.fail(ImportFailed, ImportErrGitHub, msg, errors.New("github: "+a.State))
			return
		}
	}
	j.done("check", "")

	// site: made from the plan without deploying, domains not attached.
	if !x.stepDone("site") {
		j.begin("site")
		if !x.progress.SiteCreated {
			if err := e.createImportedSite(ctx, x, vals, func(msg string) { j.note("site", msg) }); err != nil {
				failStep(ImportErrStep, err)
				return
			}
			x.progress.SiteCreated = true
		} else if _, err := e.getSite(ctx, x.row.Site); err != nil {
			failStep(ImportErrStep, errf(CodeNotFound, "The site this import made was deleted. Remove this import and import again."))
			return
		}
		j.done("site", "")
	}
	name := x.row.Site
	if _, err := e.getSite(ctx, name); err != nil {
		j.begin(firstPending(x, importSteps))
		failStep(ImportErrStep, errf(CodeNotFound, "The site this import made was deleted. Remove this import and import again."))
		return
	}

	// Deploys wait until the data is in place.
	endHold, err := e.BeginRestore(ctx, name)
	if err != nil {
		j.begin(firstPending(x, importSteps))
		failStep(ImportErrStep, err)
		return
	}
	released := false
	release := func() {
		if !released {
			released = true
			endHold()
		}
	}
	defer release()

	// database
	if !x.stepDone("database") {
		j.begin("database")
		switch {
		case x.plan.Database == nil && x.choices.EmptyDatabase && x.plan.DatabaseAddress != nil:
			if err := e.emptyDatabase(ctx, x); err != nil {
				failStep(ImportErrStep, err)
				return
			}
			j.done("database", "Set up an empty database. The data at "+x.plan.DatabaseAddress.Address+" was not copied.")
		case x.plan.Database == nil && x.plan.DatabaseAddress != nil:
			j.skip("database", x.plan.DatabaseAddress.Setting+" keeps the address "+x.plan.DatabaseAddress.Address+", as chosen.")
		case x.plan.Database == nil:
			j.skip("database", "The Docker site uses no PostgreSQL database.")
		case x.choices.WithoutDatabase:
			j.skip("database", "Imported without the database, as chosen.")
		default:
			if err := e.importDatabase(ctx, d, x, vals.DatabasePassword); err != nil {
				failStep(ImportErrStep, err)
				return
			}
			j.done("database", "")
		}
	}

	// redis
	if !x.stepDone("redis") {
		j.begin("redis")
		if x.plan.Redis == nil {
			j.skip("redis", "The Docker site uses no Redis.")
		} else {
			if err := e.importRedis(ctx, x); err != nil {
				failStep(ImportErrStep, err)
				return
			}
			j.done("redis", "Redis data isn't copied: it's treated as cache and queues.")
		}
	}

	// volumes
	if !x.stepDone("volumes") {
		j.begin("volumes")
		n, err := e.copyVolumes(ctx, d, x, false)
		if err != nil {
			failStep(ImportErrStep, err)
			return
		}
		switch {
		case n == 0:
			j.skip("volumes", "No volumes were chosen for copying.")
		default:
			j.done("volumes", skippedMessage(x.progress.Skipped))
		}
	}
	release()

	// deploy: Try again after a failed deploy tries that deploy again,
	// resuming after its build when nothing the build depends on changed.
	prevDeploy := ""
	if st := x.step("deploy"); st != nil {
		prevDeploy = st.DeployID
	}
	j.begin("deploy")
	queued := func(deployID string) {
		if s := x.step("deploy"); s != nil {
			s.DeployID = deployID
		}
		j.save()
	}
	if err := e.importDeploy(ctx, name, prevDeploy, queued); err != nil {
		code := ImportErrStep
		var df *deployFailed
		if errors.As(err, &df) {
			code = ImportErrDeploy
		}
		j.fail(ImportFailed, code, stepErr(err), err)
		return
	}
	j.done("deploy", "")
	j.finish(ImportImported)
	e.log.Info("import from Docker finished", "site", name, "import", id)
}

func firstPending(x *importRec, names []string) string {
	for _, n := range names {
		if !x.stepDone(n) {
			return n
		}
	}
	return names[len(names)-1]
}

func skippedMessage(skipped []string) string {
	if len(skipped) == 0 {
		return ""
	}
	return fmt.Sprintf("%d items were left out: links, special files and names Windows can't use are not copied.", len(skipped))
}

// importSource is the plan's source with the user's choices.
func importSource(p dockerimport.Plan, ch ImportChoices) (SourceInput, string) {
	root := p.Source.RootDir
	if p.Detect != nil {
		root = p.Detect.RootDir
	}
	switch {
	case ch.Source == ImportFromFolder && p.Source.Path != "":
		return SourceInput{Kind: "folder", Path: p.Source.Path}, root
	case ch.Repo != "":
		branch := ch.Branch
		if branch == "" {
			branch = p.Source.Branch
		}
		return SourceInput{Kind: "github", URL: "https://github.com/" + ch.Repo, Branch: branch, TagPattern: ch.TagPattern}, ""
	case p.Source.Kind == "github":
		branch := p.Source.Branch
		if ch.Branch != "" {
			branch = ch.Branch
		}
		return SourceInput{Kind: "github", URL: "https://github.com/" + p.Source.Repo, Branch: branch, TagPattern: ch.TagPattern}, root
	default:
		return SourceInput{Kind: "folder", Path: p.Source.Path}, root
	}
}

var processNameBad = regexp.MustCompile(`[^a-z0-9-]+`)

// processName turns a compose service name into a background process name
// (^[a-z][a-z0-9-]{0,30}$, not "web", unique).
func processName(service string, seen map[string]bool) string {
	n := processNameBad.ReplaceAllString(strings.ToLower(service), "-")
	n = strings.Trim(n, "-")
	if n == "" || n[0] < 'a' || n[0] > 'z' {
		n = "p-" + n
	}
	if len(n) > 28 {
		n = strings.TrimRight(n[:28], "-")
	}
	base := n
	for i := 2; seen[n] || n == WebProcess; i++ {
		n = fmt.Sprintf("%s-%d", base, i)
	}
	seen[n] = true
	return n
}

// createImportedSite makes the site from the plan: source, commands,
// background processes, release command and the settings it keeps (with
// storage paths for settings that pointed into volumes). It is not
// deployed and its domains are not attached.
// progress is told what inspecting the source is doing.
func (e *Engine) createImportedSite(ctx context.Context, x *importRec, vals dockerimport.Values, progress func(string)) error {
	p := x.plan
	src, root := importSource(p, x.choices)
	cfg := ConfigInput{}
	if root != "" {
		cfg.RootDir = &root
	}
	if p.Release != nil && strings.TrimSpace(p.Release.Command) != "" {
		rc := p.Release.Command
		cfg.ReleaseCommand = &rc
		// Where Docker ran it (its working folder) or where its scripts
		// are; otherwise automatic.
		if f := p.Release.FolderFrom; f == dockerimport.FolderWorkingDir || f == dockerimport.FolderScripts || f == dockerimport.FolderFiles {
			rd := p.Release.Folder
			if rd == "" {
				rd = "."
			}
			cfg.ReleaseFolder = &rd
		}
	}
	// A project that pins no Node version runs on the major version its
	// Docker image was built on.
	if p.Detect != nil && p.Detect.NodeVersionFrom == dockerimport.NodeFromDockerfile && p.Detect.NodeVersion != "" {
		nv := p.Detect.NodeVersion
		cfg.NodeVersion = &nv
	}
	// Commands follow the project's own recipe (SPEC section 21): the
	// Dockerfile's install and build steps, when the plan took them.
	if p.Detect != nil && p.Detect.InstallCommandFrom == dockerimport.CommandFromDockerfile && p.Detect.InstallCommand != "" {
		c := p.Detect.InstallCommand
		cfg.InstallCommand = &c
	}
	if p.Detect != nil && p.Detect.BuildCommandFrom == dockerimport.CommandFromDockerfile && p.Detect.BuildCommand != "" {
		c := p.Detect.BuildCommand
		cfg.BuildCommand = &c
	}
	static := p.Detect != nil && p.Detect.Type == string(store.SiteStatic)
	if !static && len(p.Background) > 0 {
		seen := map[string]bool{}
		bg := []BackgroundProcessInput{}
		for _, b := range p.Background {
			if strings.TrimSpace(b.Command) == "" || len(bg) >= maxBackground {
				continue
			}
			folder := root
			if b.FolderFrom != "" {
				folder = b.Folder
			}
			bg = append(bg, BackgroundProcessInput{Name: processName(b.Service, seen), Folder: folder, Command: b.Command})
		}
		if len(bg) > 0 {
			cfg.BackgroundProcesses = &bg
		}
	}
	env := map[string]string{}
	for k, v := range vals.Settings {
		env[k] = v
	}
	folders := e.volumeFolders(x)
	for _, st := range p.Settings {
		if st.Decision == dockerimport.DecisionReplaced && st.Replace == dockerimport.ReplaceStoragePath {
			env[st.Name] = e.storagePath(x.row.Site, folders[st.Volume], st.SubPath)
		}
	}
	if _, _, err := e.createSite(ctx, CreateSiteRequest{Name: x.row.Site, Source: src, Env: env, Config: cfg, Domains: []string{},
		NotNeeded: x.choices.NotNeeded}, false, progress); err != nil {
		return err
	}
	// From the folder, the repo it was cloned from stays as a suggested
	// link: the site page offers to switch to it for automatic deploys.
	if src.Kind == "folder" && p.Source.Kind == "github" && p.Source.Repo != "" {
		branch := p.Source.Branch
		if x.choices.Branch != "" || x.choices.SuggestBranchMissing {
			branch = x.choices.Branch
		}
		s, err := e.getSite(ctx, x.row.Site)
		if err != nil {
			return err
		}
		sm := parseSiteMeta(s.Meta)
		sm.Suggested = &suggestedRepo{Repo: p.Source.Repo, Branch: branch}
		if err := e.st.SetSiteMeta(ctx, s.ID, sm.encode()); err != nil {
			return err
		}
		e.notify.siteChanged(s.Name, e.publishSite)
	}
	return nil
}

// volumeFolders gives each planned volume its folder in the storage
// folder: the volume's name without the compose project's prefix, made
// safe, unique.
func (e *Engine) volumeFolders(x *importRec) map[string]string {
	if x.progress.Folders != nil {
		return x.progress.Folders
	}
	out := map[string]string{}
	seen := map[string]bool{}
	for _, v := range x.plan.Volumes {
		n := strings.TrimPrefix(v.Name, x.plan.Project+"_")
		n = strings.Trim(regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(n, "-"), "-.")
		if n == "" {
			n = "volume"
		}
		base := n
		for i := 2; seen[strings.ToLower(n)]; i++ {
			n = fmt.Sprintf("%s-%d", base, i)
		}
		seen[strings.ToLower(n)] = true
		out[v.Name] = n
	}
	x.progress.Folders = out
	return out
}

func (e *Engine) storagePath(site, folder, sub string) string {
	p := filepath.Join(e.layout.SiteStorage(site), folder)
	if sub = strings.Trim(sub, "/"); sub != "" {
		p = filepath.Join(p, filepath.FromSlash(sub))
	}
	return p
}

// importDatabase creates the site's database (once), sets the settings
// that pointed at the old database to NextServer's, and copies the data.
func (e *Engine) importDatabase(ctx context.Context, d ImportDocker, x *importRec, password string) error {
	db := e.imp.deps.Database
	if db == nil {
		return errf(CodeInvalidState, "The built-in database server isn't available in this NextServer.")
	}
	if !db.Running() {
		return errf(CodeInvalidState, "The built-in database server isn't running. Turn it on in Settings, Database, then try again.")
	}
	name := x.row.Site
	has, err := db.HasDatabase(ctx, name)
	if err != nil {
		return err
	}
	if !has {
		if err := db.Create(ctx, name, databaseKey(x.plan)); err != nil {
			return err
		}
		x.progress.DatabaseCreated = true
	}
	if err := e.setReplaced(ctx, x, dockerimport.ReplaceDatabase); err != nil {
		return err
	}
	return e.copyDatabase(ctx, d, x, password)
}

// databaseKey is the setting the new database's connection string goes
// into: the setting the database was found from when it held a URL, else
// DATABASE_URL, unless the app has a setting of that name (then
// NEXTSERVER_DATABASE_URL, so none of the app's settings is overwritten).
func databaseKey(p dockerimport.Plan) string {
	key := p.Database.Setting
	for _, st := range p.Settings {
		if st.Name == key && st.Replace == dockerimport.ReplaceDatabase && st.Form == dockerimport.FormURL {
			return key
		}
	}
	for _, st := range p.Settings {
		if strings.EqualFold(st.Name, "DATABASE_URL") {
			return "NEXTSERVER_DATABASE_URL"
		}
	}
	return "DATABASE_URL"
}

// isDatabasePart reports whether kind is one of the separate parts of a
// database connection (user, password, database name, port).
func isDatabasePart(kind string) bool {
	switch kind {
	case dockerimport.ReplaceDatabaseUser, dockerimport.ReplaceDatabasePassword, dockerimport.ReplaceDatabaseName, dockerimport.ReplaceDatabasePort:
		return true
	}
	return false
}

// databaseParts splits the managed database's connection string into the
// values the database_* replacements take. Errors never include the
// string (it holds the password).
func databaseParts(conn string) (map[string]string, error) {
	u, err := neturl.Parse(conn)
	if err != nil || u.User == nil {
		return nil, errors.New("the database's connection string can't be read")
	}
	pw, _ := u.User.Password()
	return map[string]string{
		dockerimport.ReplaceDatabaseUser:     u.User.Username(),
		dockerimport.ReplaceDatabasePassword: pw,
		dockerimport.ReplaceDatabaseName:     strings.TrimPrefix(u.Path, "/"),
		dockerimport.ReplaceDatabasePort:     u.Port(),
	}, nil
}

// setReplaced sets the settings replaced with NextServer's database or
// Redis in the form the old value had; for the database also the settings
// that hold its user, password, name or port on their own. Values go into
// the site's encrypted settings only.
func (e *Engine) setReplaced(ctx context.Context, x *importRec, kind string) error {
	name := x.row.Site
	set := map[string]string{}
	var parts map[string]string
	for _, st := range x.plan.Settings {
		if st.Decision != dockerimport.DecisionReplaced {
			continue
		}
		if kind == dockerimport.ReplaceDatabase && isDatabasePart(st.Replace) {
			if parts == nil {
				u, err := e.imp.deps.Database.URL(ctx, name)
				if err != nil {
					return err
				}
				if parts, err = databaseParts(u); err != nil {
					return err
				}
			}
			set[st.Name] = parts[st.Replace]
			continue
		}
		if st.Replace != kind {
			continue
		}
		var url, hostPort string
		switch kind {
		case dockerimport.ReplaceDatabase:
			if x.plan.Database != nil && st.Name == databaseKey(x.plan) {
				continue // set by the database itself
			}
			u, err := e.imp.deps.Database.URL(ctx, name)
			if err != nil {
				return err
			}
			url, hostPort = u, fmt.Sprintf("127.0.0.1:%d", e.imp.deps.Database.Port())
		case dockerimport.ReplaceRedis:
			if st.Name == detect.RedisEnvKey {
				continue // NextServer supplies REDIS_URL while the site's Redis is on
			}
			s, err := e.getSite(ctx, name)
			if err != nil {
				return err
			}
			rec, ok, err := e.redisRecord(ctx, s.ID)
			if err != nil || !ok {
				return errf(CodeInvalidState, "The site's Redis isn't on.")
			}
			if url, err = e.redisURL(rec); err != nil {
				return err
			}
			hostPort = fmt.Sprintf("127.0.0.1:%d", rec.Port)
		}
		switch st.Form {
		case dockerimport.FormHostPort:
			set[st.Name] = hostPort
		case dockerimport.FormHost:
			set[st.Name] = "127.0.0.1"
		default:
			set[st.Name] = url
		}
	}
	if len(set) == 0 {
		return nil
	}
	_, _, err := e.PatchEnv(ctx, name, EnvPatch{Set: set})
	return err
}

// importRedis turns the site's Redis on (empty) and points the settings
// that named the old Redis at it.
func (e *Engine) importRedis(ctx context.Context, x *importRec) error {
	s, err := e.getSite(ctx, x.row.Site)
	if err != nil {
		return err
	}
	if !e.redisOn(ctx, s.ID) {
		if _, err := e.EnableRedis(ctx, x.row.Site, 0); err != nil {
			return err
		}
	}
	return e.setReplaced(ctx, x, dockerimport.ReplaceRedis)
}

// importDeploy deploys the site (trigger import) and waits for the end;
// queued is told the deploy's ID as soon as it exists.
func (e *Engine) importDeploy(ctx context.Context, name, prev string, queued func(deployID string)) error {
	unlock := e.lockSite(name)
	s, err := e.getSite(ctx, name)
	if err != nil {
		unlock()
		return err
	}
	req := deploy.Request{Trigger: store.TriggerImport}
	if id, ok := parseID(prev); ok && prev != "" {
		if d, err := e.st.GetDeploy(ctx, id); err == nil && d.SiteID == s.ID &&
			(d.Status == store.DeployFailed || d.Status == store.DeployCanceled) {
			if latest, err := e.st.ListDeploys(ctx, s.ID, 1); err == nil && len(latest) == 1 && latest[0].ID == id {
				req.RetryOf = id
			}
		}
	}
	_, dep, err := e.enqueue(ctx, s, req)
	unlock()
	if err != nil {
		return err
	}
	queued(dep.ID)
	id, _ := parseID(dep.ID)
	if ch := e.dep.Done(id); ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d, err := e.GetDeploy(context.WithoutCancel(ctx), name, dep.ID)
	if err != nil {
		return err
	}
	switch d.Status {
	case "succeeded":
		return nil
	case "cancelled":
		return &deployFailed{msg: fmt.Sprintf("Deploy #%d was cancelled. Try again to deploy the site.", d.Number)}
	}
	msg := fmt.Sprintf("Deploy #%d failed. Check its log, fix the site's settings, then try again.", d.Number)
	if d.Error != nil && d.Error.Message != "" {
		msg = fmt.Sprintf("Deploy #%d failed: %s", d.Number, strings.TrimSpace(d.Error.Message))
	}
	return &deployFailed{msg: msg}
}

// deployFailed is an import's deploy that ran and did not succeed.
type deployFailed struct{ msg string }

func (d *deployFailed) Error() string { return d.msg }
