package apitest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"nextserver/internal/api"
)

// fbackups is one site's fake backup state.
type fbackups struct {
	override       api.BackupOverride
	excludeStorage bool
	runs           []api.BackupRun // newest first
	files          []api.BackupFile
}

func defaultBackupSettings() api.BackupSettings {
	at := "03:00"
	return api.BackupSettings{Schedule: api.BackupSchedule{Kind: "daily", At: &at}, Destination: `C:\NextServer\backups`, Keep: 14}
}

func (f *Fake) bkLocked(site string) *fbackups {
	if f.bk == nil {
		f.bk = map[string]*fbackups{}
	}
	b := f.bk[site]
	if b == nil {
		b = &fbackups{}
		f.bk[site] = b
	}
	return b
}

func (f *Fake) backupSettingsLocked() api.BackupSettings {
	if f.bkSettings == nil {
		s := defaultBackupSettings()
		f.bkSettings = &s
	}
	return *f.bkSettings
}

func (f *Fake) siteBackupsLocked(site string) (api.SiteBackups, error) {
	if _, err := f.site(site); err != nil {
		return api.SiteBackups{}, err
	}
	b := f.bkLocked(site)
	eff := f.backupSettingsLocked()
	if b.override.Schedule != nil {
		eff.Schedule = *b.override.Schedule
	}
	if b.override.Destination != nil {
		eff.Destination = *b.override.Destination
	}
	if b.override.Keep != nil {
		eff.Keep = *b.override.Keep
	}
	out := api.SiteBackups{Site: site, Settings: eff, Override: b.override, IncludeStorage: !b.excludeStorage, PasswordSet: f.bkPasswordSet,
		Runs: append([]api.BackupRun{}, b.runs...)}
	if d := f.dbs[site]; d != nil {
		n := d.db.Name
		out.Contents.Database = &n
	}
	out.Contents.Storage.Complete = true
	out.Empty = out.Contents.Database == nil
	if eff.Schedule.Kind != "off" && (!out.Empty || b.override.Schedule != nil) {
		out.NextAt = api.T(time.Now().Truncate(24 * time.Hour).Add(27 * time.Hour))
	}
	for i := range b.runs {
		r := b.runs[i]
		if r.Kind == "restore" {
			continue
		}
		if r.Status == "failed" && out.LastSuccess == nil && out.Failing == nil {
			out.Failing = &r
		}
		if r.Status == "succeeded" {
			out.LastSuccess = &r
			break
		}
	}
	if strings.HasPrefix(eff.Destination, `\\`) {
		server := strings.ToLower(strings.SplitN(eff.Destination[2:], `\`, 2)[0])
		u, ok := f.signins[server]
		n := &api.BackupNetwork{Server: server, SignedIn: ok}
		if ok {
			n.Username = &u
		}
		out.Network = n
	}
	return out, nil
}

func (f *Fake) emitBackupLocked(site string) {
	if d, err := f.siteBackupsLocked(site); err == nil {
		f.emitLocked(api.EventBackup, d)
	}
}

func (f *Fake) emitAllBackupsLocked() {
	for site := range f.sites {
		f.emitBackupLocked(site)
	}
}
func checkFakeSchedule(s api.BackupSchedule, fe map[string]string) {
	switch s.Kind {
	case "off":
	case "daily", "weekly":
		if s.At == nil || len(*s.At) != 5 || (*s.At)[2] != ':' {
			fe["schedule.at"] = "Use a time like 03:00."
		}
		if s.Kind == "weekly" && len(s.Days) == 0 {
			fe["schedule.days"] = "Choose at least one day."
		}
	case "hours":
		if s.Hours == nil || *s.Hours < 1 || *s.Hours > 168 {
			fe["schedule.hours"] = "Use a number of hours from 1 to 168."
		}
	default:
		fe["schedule.kind"] = "Choose off, daily, every few hours or weekly."
	}
}

func checkFakeDestination(d string, fe map[string]string) {
	switch {
	case len(d) >= 2 && d[1] == ':' && (d[0] == 'Z' || d[0] == 'z'):
		fe["destination"] = `Z: is a mapped network drive, which the NextServer service can't see. Use its network path instead, like \\server\folder.`
	case !strings.HasPrefix(d, `\\`) && !(len(d) >= 3 && d[1] == ':' && d[2] == '\\'):
		fe["destination"] = `Use a full folder path, like D:\Backups.`
	}
}

func fieldErr(fe map[string]string) error {
	if len(fe) == 0 {
		return nil
	}
	e := api.NewError(400, api.CodeInvalidInput, "Check the highlighted fields.")
	for k, v := range fe {
		e = e.WithField(k, v)
		if len(fe) == 1 {
			e.Message = v
		}
	}
	return e
}

// Backups implements api.Backend.
func (f *Fake) Backups(context.Context) (api.BackupsOverview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := api.BackupsOverview{Settings: f.backupSettingsLocked(), Defaults: defaultBackupSettings(),
		Password: api.BackupPassword{Set: f.bkPasswordSet, MinLength: 12}}
	for server, user := range f.signins {
		o.Signins = append(o.Signins, api.BackupSignin{Server: server, Username: user})
	}
	for site := range f.sites {
		if d, err := f.siteBackupsLocked(site); err == nil {
			o.Sites = append(o.Sites, d)
		}
	}
	return o, nil
}

// UpdateBackupSettings implements api.Backend: a Z: drive counts as mapped.
func (f *Fake) UpdateBackupSettings(_ context.Context, s api.BackupSettings) (api.BackupSettings, error) {
	fe := map[string]string{}
	checkFakeSchedule(s.Schedule, fe)
	checkFakeDestination(s.Destination, fe)
	if s.Keep < 1 || s.Keep > 1000 {
		fe["keep"] = "Keep from 1 to 1000 backups."
	}
	if err := fieldErr(fe); err != nil {
		return api.BackupSettings{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bkSettings = &s
	f.emitAllBackupsLocked()
	return s, nil
}

// SetBackupPassword implements api.Backend; the password is not kept.
func (f *Fake) SetBackupPassword(_ context.Context, pw string) (api.BackupPassword, error) {
	if len([]rune(pw)) < 12 {
		return api.BackupPassword{}, api.ErrInvalidInput("password", "Use at least 12 characters.")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bkPasswordSet = true
	f.emitAllBackupsLocked()
	return api.BackupPassword{Set: true, SetAt: api.T(time.Now()), MinLength: 12}, nil
}

// TestBackupDestination implements api.Backend: a path containing
// "missing" is not found; a network path needs a saved sign-in.
func (f *Fake) TestBackupDestination(_ context.Context, d string) (api.BackupTest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(strings.ToLower(d), "missing"):
		return api.BackupTest{Error: &api.BackupProblem{Code: "not_found", Message: "NextServer can't find " + d + "."}}, nil
	case strings.HasPrefix(d, `\\`):
		server := strings.ToLower(strings.SplitN(d[2:], `\`, 2)[0])
		if _, ok := f.signins[server]; !ok {
			return api.BackupTest{Error: &api.BackupProblem{Code: "sign_in_missing", Message: "Save the network sign-in for " + server + " first."}}, nil
		}
	}
	return api.BackupTest{OK: true}, nil
}

// SaveBackupSignin implements api.Backend; the password is not kept.
func (f *Fake) SaveBackupSignin(_ context.Context, server, username, password string) (api.BackupSignin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.signins == nil {
		f.signins = map[string]string{}
	}
	server = strings.ToLower(server)
	f.signins[server] = username
	f.emitAllBackupsLocked()
	return api.BackupSignin{Server: server, Username: username}, nil
}

// DeleteBackupSignin implements api.Backend.
func (f *Fake) DeleteBackupSignin(_ context.Context, server string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	server = strings.ToLower(server)
	if _, ok := f.signins[server]; !ok {
		return api.ErrNotFound("There's no saved sign-in for that server.")
	}
	delete(f.signins, server)
	return nil
}

// fakePlanLocked is the plan of a file of site (the parts it was made with).
func (f *Fake) fakePlanLocked(site string, file api.BackupFile, dest string) api.RestorePlan {
	p := api.RestorePlan{File: file.Name, Path: dest + `\` + file.Name, CreatedAt: file.CreatedAt, Site: site, SizeBytes: file.SizeBytes}
	for _, part := range file.Parts {
		p.Parts = append(p.Parts, api.RestorePlanPart{Part: part, SizeBytes: 1000})
	}
	return p
}

// InspectBackup implements api.Backend: a path naming a file of a known
// site is that file; anything else is not found.
func (f *Fake) InspectBackup(_ context.Context, path, _ string) (api.RestorePlan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for site, b := range f.bk {
		for _, x := range b.files {
			if strings.HasSuffix(path, `\`+x.Name) {
				p := f.fakePlanLocked(site, x, path[:len(path)-len(x.Name)-1])
				taken := f.sites[site] != nil
				p.NameTaken = &taken
				return p, nil
			}
		}
	}
	return api.RestorePlan{}, api.ErrInvalidInput("path", "There's no backup file "+path+".")
}

// RestoreSite implements api.Backend: only the name check.
func (f *Fake) RestoreSite(_ context.Context, path, name string, parts []string, _ string) (api.SiteBackups, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sites[name] != nil {
		return api.SiteBackups{}, api.ErrNameTaken()
	}
	return api.SiteBackups{}, api.ErrInvalidState("The fake backend can't make sites from backups.")
}

// SiteBackups implements api.Backend.
func (f *Fake) SiteBackups(_ context.Context, site string) (api.SiteBackups, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.siteBackupsLocked(site)
}

// UpdateSiteBackupSettings implements api.Backend.
func (f *Fake) UpdateSiteBackupSettings(_ context.Context, site string, o api.BackupOverride, includeStorage *bool) (api.SiteBackups, error) {
	fe := map[string]string{}
	if o.Schedule != nil {
		checkFakeSchedule(*o.Schedule, fe)
	}
	if o.Destination != nil {
		checkFakeDestination(*o.Destination, fe)
	}
	if o.Keep != nil && (*o.Keep < 1 || *o.Keep > 1000) {
		fe["keep"] = "Keep from 1 to 1000 backups."
	}
	if err := fieldErr(fe); err != nil {
		return api.SiteBackups{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.siteBackupsLocked(site); err != nil {
		return api.SiteBackups{}, err
	}
	b := f.bkLocked(site)
	b.override = o
	if includeStorage != nil {
		b.excludeStorage = !*includeStorage
	}
	f.emitBackupLocked(site)
	return f.siteBackupsLocked(site)
}

// fakeRunLocked records a finished backup of site: it fails when the site
// has a database and the server is not running.
func (f *Fake) fakeRunLocked(site, kind string) api.BackupRun {
	d, _ := f.siteBackupsLocked(site)
	b := f.bkLocked(site)
	f.nextID++
	now := time.Now()
	r := api.BackupRun{ID: fmt.Sprint(f.nextID), Kind: kind, Destination: d.Settings.Destination, StartedAt: api.T(now), FinishedAt: api.T(now.Add(1200 * time.Millisecond))}
	ms := int64(1200)
	r.DurationMs = &ms
	if d.Contents.Database != nil && f.pg.State != "running" {
		r.Status = "failed"
		r.Error = &api.BackupProblem{Code: "server_off", Message: "The built-in database server is turned off."}
	} else {
		r.Status = "succeeded"
		name := "nextserver-" + site + "-" + now.UTC().Format("20060102T150405Z") + ".nsbackup"
		size := int64(1_234_567)
		r.File, r.SizeBytes = &name, &size
		r.Parts = []string{"site"}
		if d.Contents.Database != nil {
			r.Parts = []string{"database", "site"}
		}
		if !f.bkPasswordSet {
			r.Warnings = []string{"Settings aren't in this backup because no backup password is set."}
		}
		b.files = append([]api.BackupFile{{Name: name, Kind: kind, CreatedAt: api.T(now), SizeBytes: size, Format: "site", Parts: r.Parts, Warnings: len(r.Warnings)}}, b.files...)
		if keep := d.Settings.Keep; len(b.files) > keep {
			b.files = b.files[:keep]
		}
	}
	b.runs = append([]api.BackupRun{r}, b.runs...)
	return r
}

// BackUpNow implements api.Backend: the backup finishes at once.
func (f *Fake) BackUpNow(_ context.Context, site string) (api.SiteBackups, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.siteBackupsLocked(site); err != nil {
		return api.SiteBackups{}, err
	}
	f.fakeRunLocked(site, "manual")
	f.emitBackupLocked(site)
	return f.siteBackupsLocked(site)
}

// BackupFiles implements api.Backend.
func (f *Fake) BackupFiles(_ context.Context, site string) (api.BackupFileList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.siteBackupsLocked(site); err != nil {
		return api.BackupFileList{}, err
	}
	return api.BackupFileList{Files: append([]api.BackupFile{}, f.bkLocked(site).files...)}, nil
}

func (f *Fake) fileLocked(site, name string) (api.BackupFile, bool) {
	for _, x := range f.bkLocked(site).files {
		if x.Name == name {
			return x, true
		}
	}
	return api.BackupFile{}, false
}

// RestorePlan implements api.Backend (files of the list only).
func (f *Fake) RestorePlan(_ context.Context, site, file, path, _ string) (api.RestorePlan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.siteBackupsLocked(site)
	if err != nil {
		return api.RestorePlan{}, err
	}
	x, ok := f.fileLocked(site, file)
	if !ok {
		return api.RestorePlan{}, api.ErrInvalidInput("file", "Choose one of this site's backups.")
	}
	return f.fakePlanLocked(site, x, d.Settings.Destination), nil
}

// RestoreBackup implements api.Backend: a safety backup and the restore
// finish at once.
func (f *Fake) RestoreBackup(_ context.Context, site string, req api.RestoreRequest) (api.SiteBackups, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.siteBackupsLocked(site)
	if err != nil {
		return api.SiteBackups{}, err
	}
	if req.Confirm != site {
		return api.SiteBackups{}, api.ErrInvalidInput("confirm", "Type the site's name to confirm.")
	}
	x, ok := f.fileLocked(site, req.File)
	if !ok {
		return api.SiteBackups{}, api.ErrInvalidInput("file", "Choose one of this site's backups.")
	}
	var results []api.BackupPartResult
	for _, p := range req.Parts {
		if !slices.Contains(x.Parts, p) {
			return api.SiteBackups{}, api.ErrInvalidInput("parts", "This backup has no "+p+".")
		}
		results = append(results, api.BackupPartResult{Part: p, Status: "restored"})
	}
	safety := f.fakeRunLocked(site, "safety")
	f.nextID++
	now := time.Now()
	file := req.File
	r := api.BackupRun{ID: fmt.Sprint(f.nextID), Kind: "restore", Status: "succeeded", File: &file, Destination: d.Settings.Destination,
		StartedAt: api.T(now), FinishedAt: api.T(now), SafetyFile: safety.File, Parts: req.Parts, PartResults: results}
	b := f.bkLocked(site)
	b.runs = append([]api.BackupRun{r}, b.runs...)
	f.emitBackupLocked(site)
	return f.siteBackupsLocked(site)
}
