//go:build windows

package app

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/backup"
	"nextserver/internal/engine"
	"nextserver/internal/store"
)

// siteControl is what backups need from the sites (backup.Sites): the
// engine for site control, settings, Redis and new sites; the database
// server for a new site's database.
type siteControl struct{ a *App }

func (s siteControl) eng() (*engine.Engine, error) {
	e := s.a.engine()
	if e == nil {
		return nil, errors.New("NextServer is stopping")
	}
	return e, nil
}

// asBackupErr turns an engine refusal into one the backup package passes
// on with its message.
func asBackupErr(err error) error {
	var ee *engine.Error
	if errors.As(err, &ee) {
		kind := backup.KindInvalidState
		switch ee.Code {
		case engine.CodeInvalidInput:
			kind = backup.KindInvalidInput
		case engine.CodeNotFound:
			kind = backup.KindNotFound
		case engine.CodeNameTaken:
			kind = backup.KindNameTaken
		}
		return &backup.Error{Kind: kind, Message: ee.Message, Fields: ee.Fields}
	}
	return err
}

// StopForRestore implements backup.Sites: stop the website and background
// processes and wait until they are down.
func (s siteControl) StopForRestore(ctx context.Context, name string) (bool, error) {
	e, err := s.eng()
	if err != nil {
		return false, err
	}
	site, err := e.GetSite(ctx, name)
	if err != nil {
		return false, err
	}
	was := false
	switch site.State {
	case engine.StateDeploying:
		return false, &backup.Error{Kind: backup.KindInvalidState, Message: "The site is being deployed. Restore when the deploy has finished."}
	case engine.StateStopped:
		return false, nil
	case engine.StateRunning, engine.StateStarting, engine.StateCrashed:
		was = true
		if _, err := e.StopSite(ctx, name); err != nil {
			return false, err
		}
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		site, err := e.GetSite(ctx, name)
		if err != nil {
			return was, err
		}
		if site.State == engine.StateStopped || site.State == engine.StateCrashed && !was {
			return was, nil
		}
		if time.Now().After(deadline) {
			return was, &backup.Error{Kind: backup.KindInvalidState, Message: "The site didn't stop within 3 minutes, so nothing was changed."}
		}
		select {
		case <-ctx.Done():
			return was, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// StartAfterRestore implements backup.Sites.
func (s siteControl) StartAfterRestore(ctx context.Context, name string) error {
	e, err := s.eng()
	if err != nil {
		return err
	}
	_, err = e.StartSite(ctx, name)
	return err
}

// BeginRestore implements backup.Sites.
func (s siteControl) BeginRestore(ctx context.Context, name string) (func(), error) {
	e, err := s.eng()
	if err != nil {
		return nil, err
	}
	end, err := e.BeginRestore(ctx, name)
	return end, asBackupErr(err)
}

// Settings implements backup.Sites: the site's variables without the
// managed database's connection variable while it holds NextServer's value
// (as the secrets export: it belongs to this PC's database server and is
// set again when a database is made). Never log the result.
func (s siteControl) Settings(ctx context.Context, name string) (map[string]string, error) {
	e, err := s.eng()
	if err != nil {
		return nil, err
	}
	vars, err := e.Variables(ctx, name)
	if err != nil {
		return nil, err
	}
	if db, err := s.a.pg.SiteDatabase(ctx, name); err == nil && db != nil {
		if url, err := s.a.pg.ConnectionString(ctx, name); err == nil {
			if v, ok := vars[db.EnvKey]; ok && v == url {
				delete(vars, db.EnvKey)
			}
		}
	}
	return vars, nil
}

// ApplySettings implements backup.Sites (a settings change: pending
// restart or rebuild).
func (s siteControl) ApplySettings(ctx context.Context, name string, set map[string]string) error {
	e, err := s.eng()
	if err != nil {
		return err
	}
	_, _, err = e.PatchEnv(ctx, name, engine.EnvPatch{Set: set})
	return asBackupErr(err)
}

// SnapshotRedis implements backup.Sites.
func (s siteControl) SnapshotRedis(ctx context.Context, name, dst string) (bool, error) {
	e, err := s.eng()
	if err != nil {
		return false, err
	}
	return e.SnapshotRedis(ctx, name, dst)
}

// RestoreRedis implements backup.Sites.
func (s siteControl) RestoreRedis(ctx context.Context, name, src string, maxMemory int64) error {
	e, err := s.eng()
	if err != nil {
		return err
	}
	return asBackupErr(e.RestoreRedis(ctx, name, src, maxMemory))
}

// ApplyConfig implements backup.Sites: the configuration as a settings
// change (never the source).
func (s siteControl) ApplyConfig(ctx context.Context, name string, c backup.SiteConfig) error {
	e, err := s.eng()
	if err != nil {
		return err
	}
	cur, err := e.GetSite(ctx, name)
	if err != nil {
		return err
	}
	noCheck := false // the backup's commands are restored as they were
	cfg := engine.ConfigInput{InstallCommand: &c.Commands.Install, BuildCommand: &c.Commands.Build, ReleaseCommand: &c.Commands.Release,
		ReleaseFolder: &c.Commands.ReleaseDir, CheckCommands: &noCheck,
		NodeVersion: &c.NodeVersion, HealthPath: &c.HealthPath, CopyAllFiles: &c.CopyAllFiles, LegacyOpenSSL: &c.LegacyOpenSSL}
	if c.Type == string(store.SiteStatic) {
		cfg.OutputDir = &c.OutputDir
	} else {
		cfg.StartCommand = &c.Commands.Start
	}
	if c.Type == string(store.SiteNext) {
		cfg.Standalone = &c.Standalone
	}
	// Always given, so a build command restored over a live-folder site
	// turns serving live off instead of being refused.
	live := c.LiveFolder && c.Type == string(store.SiteStatic) && cur.Source.Kind == "folder" && c.Commands.Build == ""
	cfg.LiveFolder = &live
	if cur.Config.RootDir == nil || c.RootDir != *cur.Config.RootDir {
		cfg.RootDir = &c.RootDir
	}
	if c.Source.Kind == string(store.SourceGitHub) && cur.Source.Kind == "github" {
		cfg.AutoDeploy = &c.AutoDeploy
	}
	bg := make([]engine.BackgroundProcessInput, 0, len(c.Background))
	for _, p := range c.Background {
		bg = append(bg, engine.BackgroundProcessInput{Name: p.Name, Folder: p.Dir, Command: p.Command})
	}
	cfg.BackgroundProcesses = &bg
	domains := append([]string{}, c.Domains...)
	if _, err := e.UpdateSite(ctx, name, engine.UpdateSiteRequest{Domains: &domains, Config: cfg}); err != nil {
		return asBackupErr(err)
	}
	if c.RedisMaxMemory > 0 {
		if r, err := e.GetRedis(ctx, name); err == nil && r.State != engine.RedisOff && r.MaxMemoryBytes != c.RedisMaxMemory {
			if _, err := e.SetRedisMemory(ctx, name, int(c.RedisMaxMemory>>20)); err != nil {
				return asBackupErr(err)
			}
		}
	}
	return nil
}

// CreateFromBackup implements backup.Sites.
func (s siteControl) CreateFromBackup(ctx context.Context, name string, c backup.SiteConfig) ([]string, error) {
	e, err := s.eng()
	if err != nil {
		return nil, err
	}
	return e.CreateRestoredSite(ctx, name, engine.RestoredSite{Type: c.Type, SourceKind: c.Source.Kind, SourceLocation: c.Source.Location,
		SourceBranch: c.Source.Branch, RootDir: c.RootDir, Workspace: c.Workspace, OutputDir: c.OutputDir, NodeVersion: c.NodeVersion,
		HealthPath: c.HealthPath, Install: c.Commands.Install, Build: c.Commands.Build, Start: c.Commands.Start, Release: c.Commands.Release, ReleaseDir: c.Commands.ReleaseDir,
		Background: c.Background, Domains: c.Domains, AutoDeploy: c.AutoDeploy, CopyAllFiles: c.CopyAllFiles, LegacyOpenSSL: c.LegacyOpenSSL,
		Standalone: c.Standalone, LiveFolder: c.LiveFolder})
}

// CreateDatabase implements backup.Sites.
func (s siteControl) CreateDatabase(ctx context.Context, name string) (string, error) {
	db, err := s.a.pg.CreateDatabaseReplacing(ctx, name, "", false)
	if err != nil {
		return "", err
	}
	return db.Name, nil
}

// bkErr maps the backup manager's refusals to API errors.
func bkErr(err error) error {
	var be *backup.Error
	if !errors.As(err, &be) {
		return errOut(err)
	}
	status, code := http.StatusBadRequest, api.CodeInvalidInput
	switch be.Kind {
	case backup.KindInvalidState:
		status, code = http.StatusConflict, api.CodeInvalidState
	case backup.KindNotFound:
		status, code = http.StatusNotFound, api.CodeNotFound
	case backup.KindNameTaken:
		status, code = http.StatusConflict, api.CodeNameTaken
	}
	e := api.NewError(status, code, be.Message)
	if len(be.Fields) > 0 {
		e.Fields = map[string]string{}
		for k, v := range be.Fields {
			e.Fields[k] = v
		}
	}
	return e
}

func scheduleOut(s backup.Schedule) api.BackupSchedule {
	out := api.BackupSchedule{Kind: s.Kind}
	if s.At != "" {
		at := s.At
		out.At = &at
	}
	if s.Hours != 0 {
		h := s.Hours
		out.Hours = &h
	}
	if len(s.Days) > 0 {
		out.Days = append([]int{}, s.Days...)
	}
	return out
}

func scheduleIn(s api.BackupSchedule) backup.Schedule {
	out := backup.Schedule{Kind: s.Kind, Days: s.Days}
	if s.At != nil {
		out.At = *s.At
	}
	if s.Hours != nil {
		out.Hours = *s.Hours
	}
	return out
}

func backupSettingsOut(s backup.Settings) api.BackupSettings {
	return api.BackupSettings{Schedule: scheduleOut(s.Schedule), Destination: s.Destination, Keep: s.Keep}
}

func problemOut(p *backup.Problem) *api.BackupProblem {
	if p == nil {
		return nil
	}
	return &api.BackupProblem{Code: p.Code, Message: p.Message}
}

func runOut(r backup.Run) api.BackupRun {
	out := api.BackupRun{ID: strconv.FormatInt(r.ID, 10), Kind: r.Kind, Status: r.Status, File: strPtr(r.File), Destination: r.Destination,
		StartedAt: api.T(r.StartedAt), FinishedAt: api.T(r.FinishedAt), Error: problemOut(r.Error),
		Parts: append([]string{}, r.Parts...), Warnings: append([]string{}, r.Warnings...),
		DatabaseState: strPtr(r.DatabaseState), SafetyFile: strPtr(r.SafetyFile), PartResults: []api.BackupPartResult{}}
	for _, p := range r.PartResults {
		out.PartResults = append(out.PartResults, api.BackupPartResult{Part: p.Part, Status: p.Status, Message: strPtr(p.Message)})
	}
	if r.SizeBytes > 0 {
		n := r.SizeBytes
		out.SizeBytes = &n
	}
	if !r.FinishedAt.IsZero() && !r.StartedAt.IsZero() {
		d := r.FinishedAt.Sub(r.StartedAt).Milliseconds()
		out.DurationMs = &d
	}
	return out
}

func runPtr(r *backup.Run) *api.BackupRun {
	if r == nil {
		return nil
	}
	o := runOut(*r)
	return &o
}

func siteBackupsOut(s backup.State) api.SiteBackups {
	out := api.SiteBackups{Site: s.Site, Settings: backupSettingsOut(s.Settings), IncludeStorage: s.IncludeStorage, Empty: s.Empty,
		PasswordSet: s.PasswordSet, NextAt: api.T(s.NextAt), LastSuccess: runPtr(s.LastOK), Failing: runPtr(s.Failing),
		DestinationError: strPtr(s.DestError), Runs: make([]api.BackupRun, 0, len(s.Runs)),
		Contents: api.BackupContents{Database: strPtr(s.Contents.Database), Redis: s.Contents.Redis, Settings: s.Contents.Settings,
			Storage: api.BackupStorageSize{Bytes: s.Contents.Storage.Bytes, Files: s.Contents.Storage.Files, Complete: s.Contents.Storage.Complete}}}
	if o := s.Override; o.Schedule != nil {
		sc := scheduleOut(*o.Schedule)
		out.Override.Schedule = &sc
	}
	out.Override.Destination, out.Override.Keep = s.Override.Destination, s.Override.Keep
	if a := s.Active; a != nil {
		out.Active = &api.BackupActive{Kind: a.Kind, Status: a.Status, Step: strPtr(a.Step), File: strPtr(a.File), Parts: append([]string{}, a.Parts...), StartedAt: api.T(a.StartedAt)}
	}
	if n := s.Network; n != nil {
		out.Network = &api.BackupNetwork{Server: n.Server, SignedIn: n.SignedIn, Username: strPtr(n.Username)}
	}
	for _, r := range s.Runs {
		out.Runs = append(out.Runs, runOut(r))
	}
	return out
}

func planOut(p backup.Plan) api.RestorePlan {
	out := api.RestorePlan{File: p.File, Path: p.Path, CreatedAt: api.T(p.CreatedAt), Site: p.Site, NextServerVersion: strPtr(p.NextServer),
		SizeBytes: p.SizeBytes, Parts: []api.RestorePlanPart{}, SiteChanges: []api.RestorePlanChange{}, Warnings: append([]string{}, p.Warnings...),
		NameTaken: p.NameTaken}
	for _, x := range p.Parts {
		out.Parts = append(out.Parts, api.RestorePlanPart{Part: x.Part, SizeBytes: x.SizeBytes, Files: x.Files})
	}
	for _, c := range p.SiteChanges {
		out.SiteChanges = append(out.SiteChanges, api.RestorePlanChange{Field: c.Field, From: c.From, To: c.To})
	}
	if s := p.Settings; s != nil {
		out.Settings = &api.RestorePlanSettings{State: s.State, EarlierPassword: s.EarlierPassword, Add: append([]string{}, s.Add...),
			Replace: append([]string{}, s.Replace...), Unchanged: s.Unchanged}
	}
	if s := p.Source; s != nil {
		out.Source = &api.RestorePlanSource{Kind: s.Kind, Location: s.Location, Available: s.Available}
	}
	return out
}

func passwordOut(p backup.PasswordState) api.BackupPassword {
	return api.BackupPassword{Set: p.Set, SetAt: api.T(p.SetAt), MinLength: 12}
}

// ---- api.BackupsBackend ----

func (b *backend) Backups(ctx context.Context) (api.BackupsOverview, error) {
	g, err := b.a.bk.Global(ctx)
	if err != nil {
		return api.BackupsOverview{}, err
	}
	out := api.BackupsOverview{Settings: backupSettingsOut(g),
		Defaults: backupSettingsOut(backup.Settings{Schedule: backup.DefaultSchedule(), Destination: b.a.layout.BackupsDir(), Keep: backup.DefaultKeep})}
	sis, err := b.a.bk.Signins(ctx)
	if err != nil {
		return api.BackupsOverview{}, err
	}
	for _, s := range sis {
		out.Signins = append(out.Signins, api.BackupSignin{Server: s.Server, Username: s.Username})
	}
	pw, err := b.a.bk.Password(ctx)
	if err != nil {
		return api.BackupsOverview{}, err
	}
	out.Password = passwordOut(pw)
	states, err := b.a.bk.States(ctx)
	if err != nil {
		return api.BackupsOverview{}, err
	}
	for _, s := range states {
		out.Sites = append(out.Sites, siteBackupsOut(s))
	}
	return out, nil
}

func (b *backend) UpdateBackupSettings(ctx context.Context, s api.BackupSettings) (api.BackupSettings, error) {
	g, err := b.a.bk.SetGlobal(ctx, backup.Settings{Schedule: scheduleIn(s.Schedule), Destination: s.Destination, Keep: s.Keep})
	if err != nil {
		return api.BackupSettings{}, bkErr(err)
	}
	return backupSettingsOut(g), nil
}

func (b *backend) SetBackupPassword(ctx context.Context, password string) (api.BackupPassword, error) {
	p, err := b.a.bk.SetPassword(ctx, password)
	if err != nil {
		return api.BackupPassword{}, bkErr(err)
	}
	return passwordOut(p), nil
}

func (b *backend) TestBackupDestination(ctx context.Context, destination string) (api.BackupTest, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	r := b.a.bk.TestDestination(ctx, destination)
	return api.BackupTest{OK: r.OK, Error: problemOut(r.Problem)}, nil
}

func (b *backend) SaveBackupSignin(ctx context.Context, server, username, password string) (api.BackupSignin, error) {
	s, err := b.a.bk.SaveSignin(ctx, server, username, password)
	if err != nil {
		return api.BackupSignin{}, bkErr(err)
	}
	return api.BackupSignin{Server: s.Server, Username: s.Username}, nil
}

func (b *backend) DeleteBackupSignin(ctx context.Context, server string) error {
	return bkErr(b.a.bk.DeleteSignin(ctx, server))
}

func (b *backend) InspectBackup(ctx context.Context, path, password string) (api.RestorePlan, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	p, err := b.a.bk.Inspect(ctx, path, password)
	if err != nil {
		return api.RestorePlan{}, bkErr(err)
	}
	return planOut(p), nil
}

func (b *backend) RestoreSite(ctx context.Context, path, name string, parts []string, password string) (api.SiteBackups, error) {
	s, err := b.a.bk.RestoreSite(ctx, path, name, parts, password)
	if err != nil {
		return api.SiteBackups{}, bkErr(err)
	}
	return siteBackupsOut(s), nil
}

func (b *backend) SiteBackups(ctx context.Context, site string) (api.SiteBackups, error) {
	s, err := b.a.bk.State(ctx, site)
	if err != nil {
		return api.SiteBackups{}, bkErr(err)
	}
	return siteBackupsOut(s), nil
}

func (b *backend) UpdateSiteBackupSettings(ctx context.Context, site string, o api.BackupOverride, includeStorage *bool) (api.SiteBackups, error) {
	in := backup.Override{Destination: o.Destination, Keep: o.Keep}
	if o.Schedule != nil {
		sc := scheduleIn(*o.Schedule)
		in.Schedule = &sc
	}
	if err := b.a.bk.SetOverride(ctx, site, in, includeStorage); err != nil {
		return api.SiteBackups{}, bkErr(err)
	}
	return b.SiteBackups(ctx, site)
}

func (b *backend) BackUpNow(ctx context.Context, site string) (api.SiteBackups, error) {
	s, err := b.a.bk.BackUpNow(ctx, site)
	if err != nil {
		return api.SiteBackups{}, bkErr(err)
	}
	return siteBackupsOut(s), nil
}

func (b *backend) BackupFiles(ctx context.Context, site string) (api.BackupFileList, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	files, err := b.a.bk.Files(ctx, site)
	var p *backup.Problem
	if errors.As(err, &p) {
		return api.BackupFileList{Files: []api.BackupFile{}, Error: problemOut(p)}, nil
	}
	if err != nil {
		return api.BackupFileList{}, bkErr(err)
	}
	out := api.BackupFileList{Files: make([]api.BackupFile, 0, len(files))}
	for _, f := range files {
		out.Files = append(out.Files, api.BackupFile{Name: f.Name, Kind: f.Kind, CreatedAt: api.T(f.CreatedAt), SizeBytes: f.SizeBytes,
			Format: f.Format, Parts: append([]string{}, f.Parts...), Warnings: f.Warnings, KeyMatches: f.KeyMatches})
	}
	return out, nil
}

func (b *backend) RestorePlan(ctx context.Context, site, file, path, password string) (api.RestorePlan, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	p, err := b.a.bk.Plan(ctx, site, file, path, password)
	if err != nil {
		return api.RestorePlan{}, bkErr(err)
	}
	return planOut(p), nil
}

func (b *backend) RestoreBackup(ctx context.Context, site string, r api.RestoreRequest) (api.SiteBackups, error) {
	s, err := b.a.bk.Restore(ctx, site, r.File, r.Path, r.Parts, r.Password, r.Confirm)
	if err != nil {
		return api.SiteBackups{}, bkErr(err)
	}
	return siteBackupsOut(s), nil
}
