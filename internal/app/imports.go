//go:build windows

package app

import (
	"context"
	"errors"
	"io"
	"strings"

	"nextserver/internal/api"
	"nextserver/internal/docker"
	"nextserver/internal/engine"
	"nextserver/internal/github"
	"nextserver/internal/postgres"
	"nextserver/internal/tunnel"
)

// Import from Docker (docs/api.md 15): the shared Docker client, the
// engine's view of the database server and Cloudflare, and the API side.

// dockerClient returns the one Docker engine client of this service,
// made on first use. It does not contact Docker until a call needs it, so
// Docker not running costs nothing.
func (a *App) dockerClient() (engine.ImportDocker, error) {
	a.dockerOnce.Do(func() {
		c, err := docker.New(docker.Options{})
		if err != nil {
			a.dockerErr = err
			return
		}
		a.docker = c
	})
	if a.dockerErr != nil {
		return nil, a.dockerErr
	}
	return dockerAdapter{a.docker}, nil
}

// closeDocker closes the client's idle connections at shutdown.
func (a *App) closeDocker() {
	if a.docker != nil {
		a.docker.Close()
	}
}

// dockerAdapter is *docker.Client as engine.ImportDocker (archives as
// io.ReadCloser).
type dockerAdapter struct{ *docker.Client }

func (d dockerAdapter) Archive(ctx context.Context, containerID, path string) (io.ReadCloser, error) {
	a, err := d.Client.Archive(ctx, containerID, path)
	if err != nil {
		return nil, err
	}
	return a, nil
}

// importErr turns a refusal of the database server or Cloudflare into an
// engine error that keeps its plain sentence.
func importErr(err error) error {
	if err == nil {
		return nil
	}
	var pe *postgres.Error
	if errors.As(err, &pe) {
		return &engine.Error{Code: engine.CodeInvalidState, Message: pe.Message, Err: err}
	}
	var te *tunnel.Error
	if errors.As(err, &te) {
		return &engine.Error{Code: engine.CodeInvalidState, Message: te.Message, Err: err}
	}
	return err
}

// importDB is the managed PostgreSQL as imports use it.
type importDB struct{ a *App }

func (d importDB) Managed() (int, []string) {
	if d.a.pg == nil {
		return postgres.ManagedMajor(), nil
	}
	return postgres.ManagedMajor(), d.a.pg.AvailableExtensions()
}

func (d importDB) Running() bool {
	return d.a.pg != nil && d.a.pg.ServerState() == postgres.StateRunning
}

func (d importDB) HasDatabase(ctx context.Context, site string) (bool, error) {
	db, err := d.a.pg.SiteDatabase(ctx, site)
	return db != nil, importErr(err)
}

func (d importDB) Create(ctx context.Context, site, envKey string) error {
	_, err := d.a.pg.CreateDatabaseReplacing(ctx, site, envKey, true)
	return importErr(err)
}

func (d importDB) URL(ctx context.Context, site string) (string, error) {
	u, err := d.a.pg.ConnectionString(ctx, site)
	return u, importErr(err)
}

func (d importDB) Port() int { return d.a.pg.Status().Port }

func (d importDB) CheckArchive(ctx context.Context, file string) error {
	_, err := d.a.pg.CheckArchive(ctx, file)
	return importErr(err)
}

func (d importDB) Restore(ctx context.Context, site, file string) error {
	db, err := d.a.pg.SiteDatabase(ctx, site)
	if err != nil {
		return importErr(err)
	}
	if db == nil {
		return &engine.Error{Code: engine.CodeInvalidState, Message: "The site has no database to copy into."}
	}
	return importErr(d.a.pg.RestoreForeignDatabase(ctx, db.Name, file))
}

func (d importDB) Drop(ctx context.Context, site string) error {
	if d.a.pg == nil {
		return nil
	}
	return importErr(d.a.pg.DropSiteDatabase(ctx, site))
}

// importDNS is Cloudflare as Switch over uses it; without the tunnel
// manager nothing is repointed.
type importDNS struct{ a *App }

// tun is the tunnel manager, nil until it is made (after the engine
// starts).
func (d importDNS) tun() *tunnel.Manager { return d.a.tun }

func (d importDNS) ForeignTunnelRecord(ctx context.Context, hostname string) (string, bool, error) {
	t := d.tun()
	if t == nil {
		return "", false, nil
	}
	return t.ForeignTunnelRecord(ctx, hostname)
}

func (d importDNS) Repoint(ctx context.Context, site, hostname, target string) error {
	t := d.tun()
	if t == nil {
		return &engine.Error{Code: engine.CodeInvalidState, Message: "Cloudflare isn't ready yet. Try again in a moment."}
	}
	return importErr(t.RepointForeign(ctx, site, hostname, target))
}

func (d importDNS) Restore(ctx context.Context, site, hostname, target string) error {
	t := d.tun()
	if t == nil {
		return &engine.Error{Code: engine.CodeInvalidState, Message: "Cloudflare isn't ready yet. Try again in a moment."}
	}
	return importErr(t.RestoreForeign(ctx, site, hostname, target))
}

func (d importDNS) Connected(hostname string) bool {
	t := d.tun()
	return t != nil && t.Connected(hostname)
}

func (d importDNS) WildcardOnly(ctx context.Context, hostname string) (string, string, bool, error) {
	t := d.tun()
	if t == nil {
		return "", "", false, nil
	}
	w, c, ok, err := t.WildcardOnly(ctx, hostname)
	return w, c, ok, importErr(err)
}

func (d importDNS) Route(ctx context.Context, site, hostname string) error {
	t := d.tun()
	if t == nil {
		return &engine.Error{Code: engine.CodeInvalidState, Message: "Cloudflare isn't ready yet. Try again in a moment."}
	}
	return importErr(t.RouteName(ctx, site, hostname))
}

func (d importDNS) Unroute(ctx context.Context, site, hostname string) error {
	t := d.tun()
	if t == nil {
		return &engine.Error{Code: engine.CodeInvalidState, Message: "Cloudflare isn't ready yet. Try again in a moment."}
	}
	return importErr(t.UnrouteName(ctx, site, hostname))
}

func (d importDNS) Check(ctx context.Context, hostname string) *engine.NameProblem {
	t := d.tun()
	if t == nil {
		return &engine.NameProblem{Code: tunnel.ProblemUnreachable, Message: "Cloudflare isn't ready yet, so NextServer couldn't check this name."}
	}
	p := t.CheckName(ctx, hostname)
	if p == nil {
		return nil
	}
	return &engine.NameProblem{Code: p.Code, Message: p.Message, Details: p.Details}
}

func (d importDNS) SiteChanged(site string, domains []string) {
	if t := d.tun(); t != nil {
		t.SiteChanged(site, domains)
	}
}

// importGitHub is the GitHub connection as imports use it.
type importGitHub struct{ m *github.Manager }

func (g importGitHub) RepoAccess(ctx context.Context, repo, branch, localCommit string) engine.GitHubAccess {
	owner, name, _ := strings.Cut(repo, "/")
	r := g.m.RepoAccess(ctx, owner, name, branch, localCommit)
	return engine.GitHubAccess{State: r.State, Message: r.Message, InstallURL: r.InstallURL, CanDeploy: r.CanDeploy,
		BranchHead: r.BranchHead, Relation: r.Relation, DefaultBranch: r.DefaultBranch}
}

// importDeps wires imports into the engine.
func (a *App) importDeps() engine.ImportDeps {
	d := engine.ImportDeps{Docker: a.dockerClient, Database: importDB{a}, DNS: importDNS{a}, IIS: a.iisDeps()}
	if a.gh != nil {
		d.GitHub = importGitHub{a.gh}
	}
	return d
}

// ---- api.ImportsBackend ----

// importAPIErr maps the engine's import refusals to API errors.
func importAPIErr(err error) error {
	var ee *engine.Error
	if errors.As(err, &ee) {
		switch ee.Code {
		case engine.CodeDocker:
			return api.ErrDocker(ee.Message)
		case engine.CodeDockerChanged:
			return api.ErrDockerChanged(ee.Message)
		case engine.CodeIISChanged:
			return api.ErrIISChanged(ee.Message)
		}
	}
	return errOut(err)
}

func importErrorOut(e *engine.ImportError) *api.ImportError {
	if e == nil {
		return nil
	}
	return &api.ImportError{Code: e.Code, Message: e.Message, Step: e.Step}
}

func importSummaryOut(s *engine.ImportSummary) *api.ImportSummary {
	if s == nil {
		return nil
	}
	return &api.ImportSummary{ID: s.ID, Kind: s.Kind, State: s.State, Step: s.Step, Error: importErrorOut(s.Error),
		Actions: append([]string{}, s.Actions...), Stops: append([]string{}, s.Stops...)}
}

func importOut(i engine.Import) api.Import {
	out := api.Import{ID: i.ID, Kind: i.Kind, Project: i.Project, Site: i.Site, State: i.State, Step: i.Step, Error: importErrorOut(i.Error),
		Plan: i.Plan, IIS: i.IIS, Steps: make([]api.ImportStep, 0, len(i.Steps)), Skipped: append([]string{}, i.Skipped...),
		Previous: append([]string{}, i.Previous...), Actions: append([]string{}, i.Actions...),
		CreatedAt: at(i.CreatedAt), UpdatedAt: at(i.UpdatedAt),
		Choices: api.ImportChoices{Name: i.Choices.Name, Source: importSourceOut(i), Repo: strPtr(i.Choices.Repo), Branch: strPtr(i.Choices.Branch), TagPattern: strPtr(i.Choices.TagPattern),
			Volumes: map[string]bool{}, WithoutDatabase: i.Choices.WithoutDatabase, EmptyDatabase: i.Choices.EmptyDatabase, Domains: append([]string{}, i.Choices.Domains...),
			ImportEnvFiles: i.Choices.ImportEnvFiles}}
	for k, v := range i.Choices.Volumes {
		out.Choices.Volumes[k] = v
	}
	for _, s := range i.Steps {
		out.Steps = append(out.Steps, api.ImportStep{Name: s.Name, Label: s.Label, Status: s.Status, Message: s.Message, DeployID: s.DeployID})
	}
	if sw := i.Switch; sw != nil {
		o := &api.ImportSwitch{Containers: []api.ImportContainer{}, Domains: append([]string{}, sw.Domains...), DNS: []api.ImportDNSChange{},
			Hints: append([]string{}, sw.Hints...), Checks: []api.ImportNameCheck{}, Warning: sw.Warning}
		for _, c := range sw.Checks {
			o.Checks = append(o.Checks, api.ImportNameCheck{Hostname: c.Hostname, OK: c.OK, Code: c.Code, Message: c.Message, Details: c.Details,
				CheckedAt: at(c.CheckedAt)})
		}
		for _, c := range sw.Containers {
			o.Containers = append(o.Containers, api.ImportContainer{ID: c.ID, Name: c.Name, Role: c.Role, RestartPolicy: c.RestartPolicy,
				WasRunning: c.WasRunning, Stopped: c.Stopped, PolicyChanged: c.PolicyChanged, Ports: append([]int{}, c.Ports...)})
		}
		for _, d := range sw.DNS {
			o.DNS = append(o.DNS, api.ImportDNSChange{Hostname: d.Hostname, OriginalTarget: d.OriginalTarget, Repointed: d.Repointed, Restored: d.Restored,
				Wildcard: d.Wildcard})
		}
		o.IIS = iisSwitchOut(sw.IIS)
		out.Switch = o
	}
	return out
}

// importSourceOut is the choice's source; records made before the choice
// existed get the plan's.
func importSourceOut(i engine.Import) string {
	switch {
	case i.Choices.Source != "":
		return i.Choices.Source
	case i.Plan == nil || i.Plan.Source.Kind == "folder":
		return engine.ImportFromFolder
	}
	return engine.ImportFromGitHub
}

func (b *backend) Docker(ctx context.Context) (api.DockerStatus, error) {
	s, err := b.e.DockerStatus(ctx)
	if err != nil {
		return api.DockerStatus{}, importAPIErr(err)
	}
	return api.DockerStatus{State: s.State, Message: s.Message, Version: s.Version, APIVersion: s.APIVersion, Overview: s.Overview}, nil
}

func (b *backend) DockerPlan(ctx context.Context, project string) (api.DockerPlan, error) {
	p, err := b.e.PlanImport(ctx, project)
	if err != nil {
		return api.DockerPlan{}, importAPIErr(err)
	}
	return api.DockerPlan{Plan: p.Plan, NameTaken: p.NameTaken, Import: importSummaryOut(p.Import), GitHub: githubAccessOut(p.GitHub)}, nil
}

func githubAccessOut(a *engine.GitHubAccess) *api.GitHubAccess {
	if a == nil {
		return nil
	}
	return &api.GitHubAccess{State: a.State, Message: strPtr(a.Message), InstallURL: strPtr(a.InstallURL), CanDeploy: a.CanDeploy,
		Repo: a.Repo, Branch: strPtr(a.Branch), BranchHead: strPtr(a.BranchHead), LocalCommit: strPtr(a.LocalCommit), Relation: a.Relation,
		DefaultBranch: strPtr(a.DefaultBranch), RepoSize: repoSizeOut(a.RepoSize)}
}

func (b *backend) DockerGitHub(ctx context.Context, repo, branch, commit string) (api.GitHubAccess, error) {
	a, err := b.e.CheckImportGitHub(ctx, repo, branch, commit)
	if err != nil {
		return api.GitHubAccess{}, importAPIErr(err)
	}
	return *githubAccessOut(&a), nil
}

func (b *backend) StartImport(ctx context.Context, req api.ImportRequest) (api.Import, error) {
	ch := engine.ImportChoices{Name: req.Name, Source: req.Source, Repo: req.Repo, Branch: req.Branch, TagPattern: req.TagPattern, Volumes: req.Volumes, WithoutDatabase: req.WithoutDatabase, EmptyDatabase: req.EmptyDatabase,
		NotNeeded: req.NotNeeded}
	if req.Domains != nil {
		ch.Domains = append([]string{}, *req.Domains...)
	}
	i, err := b.e.StartImport(ctx, engine.StartImportRequest{Project: req.Project, Fingerprint: req.Fingerprint, Choices: ch})
	if err != nil {
		return api.Import{}, importAPIErr(err)
	}
	return importOut(i), nil
}

func (b *backend) ListImports(ctx context.Context) ([]api.Import, error) {
	list, err := b.e.ListImports(ctx)
	if err != nil {
		return nil, importAPIErr(err)
	}
	out := make([]api.Import, 0, len(list))
	for _, i := range list {
		out = append(out, importOut(i))
	}
	return out, nil
}

func (b *backend) GetImport(ctx context.Context, id string) (api.Import, error) {
	i, err := b.e.GetImport(ctx, id)
	if err != nil {
		return api.Import{}, importAPIErr(err)
	}
	return importOut(i), nil
}

func (b *backend) SwitchOver(ctx context.Context, id, confirm string) (api.Import, error) {
	i, err := b.e.SwitchOver(ctx, id, confirm)
	if err != nil {
		return api.Import{}, importAPIErr(err)
	}
	return importOut(i), nil
}

func (b *backend) SwitchBack(ctx context.Context, id string) (api.Import, error) {
	i, err := b.e.SwitchBack(ctx, id)
	if err != nil {
		return api.Import{}, importAPIErr(err)
	}
	return importOut(i), nil
}

func (b *backend) CheckImport(ctx context.Context, id string) (api.Import, error) {
	i, err := b.e.CheckImport(ctx, id)
	if err != nil {
		return api.Import{}, importAPIErr(err)
	}
	return importOut(i), nil
}

func (b *backend) RetryImport(ctx context.Context, id string) (api.Import, error) {
	i, err := b.e.RetryImport(ctx, id)
	if err != nil {
		return api.Import{}, importAPIErr(err)
	}
	return importOut(i), nil
}

func (b *backend) DoneWithDocker(ctx context.Context, id string) error {
	return importAPIErr(b.e.DoneWithDocker(ctx, id))
}

func (b *backend) RemoveImport(ctx context.Context, id, confirm string) error {
	i, err := b.e.GetImport(ctx, id)
	if err != nil {
		return importAPIErr(err)
	}
	if err := b.e.RemoveImport(ctx, id, confirm); err != nil {
		return importAPIErr(err)
	}
	// The site's records at Cloudflare go with it (it had no domains
	// until Switch over, so usually none).
	if t := (importDNS{b.a}).tun(); t != nil {
		t.SiteDeleted(i.Site)
	}
	return nil
}

func (b *backend) DockerDatabase(ctx context.Context, site string) (api.DockerDatabase, error) {
	d, err := b.e.DockerDatabase(ctx, site)
	if err != nil {
		return api.DockerDatabase{}, importAPIErr(err)
	}
	return api.DockerDatabase{Database: d.Database, Address: d.Address}, nil
}

func (b *backend) CopyDockerDatabase(ctx context.Context, site string) (api.DockerDatabase, error) {
	d, err := b.e.CopyDockerDatabase(ctx, site)
	if err != nil {
		return api.DockerDatabase{}, importAPIErr(importErr(err))
	}
	return api.DockerDatabase{Database: d.Database, Address: d.Address}, nil
}
