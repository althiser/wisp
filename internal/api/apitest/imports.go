package apitest

import (
	"context"
	"strconv"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/dockerimport"
)

// Import from Docker, faked: Docker runs with two compose projects, "blog2"
// (importable, with a database and an uploads volume) and "legacy"
// (cannot import). An import makes its site at once and is "imported"
// after one StepDelay; Switch over and Switch back finish after one
// StepDelay too. The fake site gets the setting FakeImportSecret, which no
// response may contain.

// FakeImportSecret is the value of the imported site's SESSION_SECRET.
const FakeImportSecret = "fake-import-secret-0123456789"

// FakeImportFingerprint is the fingerprint of the fake plan.
const FakeImportFingerprint = "v1:fakefingerprint"

type fimports struct {
	list   []*api.Import
	nextID int
}

func (f *Fake) impLocked() *fimports {
	if f.imp == nil {
		f.imp = &fimports{}
	}
	return f.imp
}

func fakePlan() dockerimport.Plan {
	return dockerimport.Plan{
		Project: "blog2", Verdict: dockerimport.VerdictImportable, Reason: "Builds from the folder C:\\src\\blog2.", Name: "blog2",
		Source: dockerimport.Source{Kind: "folder", Path: `C:\src\blog2`, From: "build_folder"},
		Detect: &dockerimport.Detection{Type: "nextjs", PackageManager: "pnpm", NodeVersion: "22", InstallCommand: "pnpm install --frozen-lockfile",
			BuildCommand: "pnpm run build", StartCommand: "next start", Problems: []dockerimport.Problem{}},
		Web:             &dockerimport.Service{Service: "web", Container: "blog2-web-1", ContainerID: "aaaaaaaaaaaa", Image: "blog2-web", State: "running", RestartPolicy: "unless-stopped", Ports: []string{"0.0.0.0:80->3000/tcp"}, Replicas: 1},
		WebAlternatives: []string{}, Background: []dockerimport.Service{},
		Settings: []dockerimport.Setting{
			{Name: "DATABASE_URL", Decision: dockerimport.DecisionReplaced, Replace: dockerimport.ReplaceDatabase, Form: dockerimport.FormURL, Reason: "database"},
			{Name: "SESSION_SECRET", Decision: dockerimport.DecisionKept},
			{Name: "PORT", Decision: dockerimport.DecisionDropped, Reason: "set_by_nextserver", Message: "NextServer sets PORT for the site."},
		},
		Domains: []dockerimport.Domain{{Host: "blog.example.com", From: "virtual-host", Key: "VIRTUAL_HOST"}},
		Database: &dockerimport.Database{Container: "blog2-db-1", ContainerID: "bbbbbbbbbbbb", Image: "postgres:16", Setting: "DATABASE_URL", Host: "db:5432",
			Name: "blog", User: "blog", ServerVersion: "16.4", ServerMajor: 16, ManagedMajor: 18, SizeBytes: 8 << 20, Extensions: []string{"plpgsql"},
			MissingInBuild: []string{}, Verdict: dockerimport.DBOK},
		Volumes: []dockerimport.Volume{{Name: "blog2_uploads", ContainerID: "aaaaaaaaaaaa", Service: "web", Destination: "/app/uploads", SizeBytes: 3 << 20, Copy: true, Settings: []string{}}},
		Stop: []dockerimport.StopContainer{
			{Container: "blog2-web-1", ContainerID: "aaaaaaaaaaaa", Service: "web", Role: "web", State: "running", RestartPolicy: "unless-stopped"},
			{Container: "blog2-db-1", ContainerID: "bbbbbbbbbbbb", Service: "db", Role: "database", State: "running", RestartPolicy: "unless-stopped"},
		},
		Attention: []dockerimport.Attention{}, Missing: []string{},
		Containers:  []dockerimport.ContainerRef{{ID: "aaaaaaaaaaaa", Name: "blog2-web-1", Service: "web", Role: "web", ImageID: "sha256:1"}},
		Fingerprint: FakeImportFingerprint,
	}
}

// Docker implements api.Backend.
func (f *Fake) Docker(ctx context.Context) (api.DockerStatus, error) {
	ov := dockerimport.Overview{Standalone: []dockerimport.ContainerSummary{}, Projects: []dockerimport.ProjectSummary{
		{Project: "blog2", Verdict: dockerimport.VerdictImportable, Reason: "Builds from the folder C:\\src\\blog2.", Web: "web", Running: 2,
			Containers: []dockerimport.ContainerSummary{
				{ID: "aaaaaaaaaaaa", Name: "blog2-web-1", Service: "web", Image: "blog2-web", State: "running", Status: "Up 3 hours", RestartPolicy: "unless-stopped", Ports: []string{"0.0.0.0:80->3000/tcp"}},
				{ID: "bbbbbbbbbbbb", Name: "blog2-db-1", Service: "db", Image: "postgres:16", State: "running", Status: "Up 3 hours", RestartPolicy: "unless-stopped", Ports: []string{}},
			}},
		{Project: "legacy", Verdict: dockerimport.VerdictCannotImport, Reason: "The database uses TimescaleDB, which NextServer's PostgreSQL doesn't have.",
			Containers: []dockerimport.ContainerSummary{}},
	}}
	v, a := "29.5.2", "1.54"
	return api.DockerStatus{State: "running", Version: &v, APIVersion: &a, Overview: &ov}, nil
}

// DockerPlan implements api.Backend.
func (f *Fake) DockerPlan(ctx context.Context, project string) (api.DockerPlan, error) {
	if project != "blog2" {
		return api.DockerPlan{}, api.ErrNotFound("Docker has no containers of that project (any more).")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := fakePlan()
	_, taken := f.sites[p.Name]
	out := api.DockerPlan{Plan: p, NameTaken: taken}
	for _, i := range f.impLocked().list {
		if i.Project == project && i.Kind == "docker" {
			out.Import = importSummary(i)
		}
	}
	return out, nil
}

// DockerGitHub implements api.Backend: "acme/blog2" can be read, any
// other repo is not visible (not signed in).
func (f *Fake) DockerGitHub(ctx context.Context, repo, branch, commit string) (api.GitHubAccess, error) {
	str := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	if repo != "acme/blog2" {
		return api.GitHubAccess{State: "not_signed_in", Message: str("NextServer isn't signed in to GitHub, so it can only read public repos, and " + repo + " isn't one it can see."),
			Repo: repo, Branch: str(branch), LocalCommit: str(commit), Relation: "unknown"}, nil
	}
	head := "1111111111111111111111111111111111111111"
	rel := "unknown"
	switch {
	case branch == "":
		head = ""
	case commit == head:
		rel = "same"
	case commit != "":
		rel = "local_behind"
	}
	return api.GitHubAccess{State: "ok", CanDeploy: true, Repo: repo, Branch: str(branch), BranchHead: str(head), LocalCommit: str(commit), Relation: rel,
		DefaultBranch: str("main")}, nil
}

func importSummary(i *api.Import) *api.ImportSummary {
	stops := []string{"blog2-web-1 (web)", "blog2-db-1 (database)"}
	if i.Kind == "iis" {
		stops = []string{"PM2 app shop (PM2 of svc-web)", "IIS site Shop"}
	}
	return &api.ImportSummary{ID: i.ID, Kind: i.Kind, State: i.State, Step: i.Step, Error: i.Error, Actions: append([]string{}, i.Actions...),
		Stops: stops}
}

func cloneImport(i *api.Import) api.Import {
	c := *i
	c.Steps = append([]api.ImportStep{}, i.Steps...)
	c.Actions = append([]string{}, i.Actions...)
	return c
}

func importActionsFor(state string) []string {
	switch state {
	case "imported":
		return []string{"switch_over", "remove"}
	case "switched":
		return []string{"switch_back", "done"}
	case "import_failed":
		return []string{"retry", "remove"}
	}
	return []string{}
}

func (f *Fake) setImportLocked(i *api.Import, state string) {
	i.State, i.Actions, i.UpdatedAt = state, importActionsFor(state), api.T(time.Now())
	for k := range i.Steps {
		if state == "imported" || state == "switched" {
			i.Steps[k].Status = "done"
		}
	}
	if s, ok := f.sites[i.Site]; ok {
		s.site.Import = importSummary(i)
		f.emitSiteLocked(s)
	}
	f.emitLocked(api.EventImport, cloneImport(i))
}

func (f *Fake) laterImport(i *api.Import, state string) {
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		select {
		case <-f.stop:
			return
		case <-time.After(f.opts.StepDelay):
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.setImportLocked(i, state)
	}()
}

func (f *Fake) findImportLocked(id string) (*api.Import, error) {
	for _, i := range f.impLocked().list {
		if i.ID == id {
			return i, nil
		}
	}
	return nil, api.ErrNotFound("There's no such import.")
}

// StartImport implements api.Backend.
func (f *Fake) StartImport(ctx context.Context, req api.ImportRequest) (api.Import, error) {
	if req.Project != "blog2" {
		return api.Import{}, api.ErrNotFound("Docker has no containers of that project (any more).")
	}
	if req.Fingerprint != FakeImportFingerprint {
		return api.Import{}, api.ErrDockerChanged("The Docker site changed since you reviewed it. Review it again.")
	}
	if req.Source == "github" {
		return api.Import{}, api.ErrInvalidInput("source", "The build folder isn't a clone of a GitHub repo, so the site is imported from the folder.")
	}
	f.mu.Lock()
	for _, i := range f.impLocked().list {
		if i.Project == req.Project && i.Kind == "docker" {
			f.mu.Unlock()
			return api.Import{}, api.ErrInvalidState("This Docker project is already being imported as the site " + i.Site + ".")
		}
	}
	f.mu.Unlock()
	_, _, err := f.CreateSite(ctx, api.CreateSiteRequest{Name: req.Name, Source: api.SourceInput{Kind: api.KindFolder, Path: `C:\src\blog2`},
		Env: map[string]string{"SESSION_SECRET": FakeImportSecret}})
	if err != nil {
		return api.Import{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fi := f.impLocked()
	fi.nextID++
	domains := []string{"blog.example.com"}
	if req.Domains != nil {
		domains = append([]string{}, *req.Domains...)
	}
	now := api.T(time.Now())
	step := "check"
	plan := fakePlan()
	i := &api.Import{ID: strconv.Itoa(fi.nextID), Kind: "docker", Project: req.Project, Site: req.Name, State: "importing", Step: &step, Plan: &plan,
		Choices: api.ImportChoices{Name: req.Name, Source: "folder", Volumes: map[string]bool{}, WithoutDatabase: req.WithoutDatabase, Domains: domains},
		Actions: []string{}, Skipped: []string{}, Previous: []string{}, CreatedAt: now, UpdatedAt: now}
	for _, n := range []string{"check", "site", "database", "redis", "volumes", "deploy"} {
		i.Steps = append(i.Steps, api.ImportStep{Name: n, Label: n, Status: "pending"})
	}
	fi.list = append(fi.list, i)
	f.setImportLocked(i, "importing")
	f.laterImport(i, "imported")
	return cloneImport(i), nil
}

// ListImports implements api.Backend.
func (f *Fake) ListImports(ctx context.Context) ([]api.Import, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []api.Import{}
	for _, i := range f.impLocked().list {
		out = append(out, cloneImport(i))
	}
	return out, nil
}

// GetImport implements api.Backend.
func (f *Fake) GetImport(ctx context.Context, id string) (api.Import, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.findImportLocked(id)
	if err != nil {
		return api.Import{}, err
	}
	return cloneImport(i), nil
}

func (f *Fake) importTransition(id, from, via, to string) (api.Import, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.findImportLocked(id)
	if err != nil {
		return api.Import{}, err
	}
	if i.State != from {
		return api.Import{}, api.ErrInvalidState("That isn't possible in the import's current state.")
	}
	f.setImportLocked(i, via)
	f.laterImport(i, to)
	return cloneImport(i), nil
}

// SwitchOver implements api.Backend.
func (f *Fake) SwitchOver(ctx context.Context, id, confirm string) (api.Import, error) {
	return f.importTransition(id, "imported", "switching", "switched")
}

// SwitchBack implements api.Backend.
func (f *Fake) SwitchBack(ctx context.Context, id string) (api.Import, error) {
	return f.importTransition(id, "switched", "switching_back", "imported")
}

// CheckImport implements api.Backend: every domain passes.
func (f *Fake) CheckImport(ctx context.Context, id string) (api.Import, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.findImportLocked(id)
	if err != nil {
		return api.Import{}, err
	}
	if i.State != "switched" {
		return api.Import{}, api.ErrInvalidState("The site hasn't switched over, so there's nothing to check.")
	}
	return cloneImport(i), nil
}

// RetryImport implements api.Backend.
func (f *Fake) RetryImport(ctx context.Context, id string) (api.Import, error) {
	return f.importTransition(id, "import_failed", "importing", "imported")
}

func (f *Fake) dropImportLocked(i *api.Import) {
	fi := f.impLocked()
	for k, x := range fi.list {
		if x == i {
			fi.list = append(fi.list[:k], fi.list[k+1:]...)
			break
		}
	}
	if s, ok := f.sites[i.Site]; ok {
		s.site.Import = nil
		f.emitSiteLocked(s)
	}
	f.emitLocked(api.EventImportDeleted, api.ImportDeleted{ID: i.ID})
}

// DoneWithDocker implements api.Backend.
func (f *Fake) DoneWithDocker(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.findImportLocked(id)
	if err != nil {
		return err
	}
	if i.State != "switched" {
		return api.ErrInvalidState("The site hasn't switched over.")
	}
	f.dropImportLocked(i)
	return nil
}

// RemoveImport implements api.Backend.
func (f *Fake) RemoveImport(ctx context.Context, id, confirm string) error {
	f.mu.Lock()
	i, err := f.findImportLocked(id)
	if err != nil {
		f.mu.Unlock()
		return err
	}
	if i.State != "imported" && i.State != "import_failed" {
		f.mu.Unlock()
		return api.ErrInvalidState("That isn't possible in the import's current state.")
	}
	f.dropImportLocked(i)
	site := i.Site
	f.mu.Unlock()
	if err := f.DeleteSite(ctx, site, true); err != nil {
		if e, ok := err.(*api.Error); !ok || e.Code != api.CodeNotFound {
			return err
		}
	}
	return nil
}

// DockerDatabase implements api.Backend: the fake import's database
// container, for a site that has an import record.
func (f *Fake) DockerDatabase(ctx context.Context, site string) (api.DockerDatabase, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sites[site]; !ok {
		return api.DockerDatabase{}, api.ErrSiteNotFound()
	}
	for _, i := range f.impLocked().list {
		if i.Site == site && i.Kind == "docker" {
			return api.DockerDatabase{Database: fakePlan().Database}, nil
		}
	}
	return api.DockerDatabase{}, api.ErrNotFound("This site has no import from Docker, so there's no Docker database to copy.")
}

// CopyDockerDatabase implements api.Backend: the copy succeeds at once.
func (f *Fake) CopyDockerDatabase(ctx context.Context, site string) (api.DockerDatabase, error) {
	return f.DockerDatabase(ctx, site)
}
