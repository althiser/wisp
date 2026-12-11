package api

import (
	"context"
	"net/http"
	"regexp"
	"strings"
)

// BackupsBackend is the backup part of [Backend] (docs/api.md section
// 10.3). Field errors use the request's paths ("schedule.at",
// "destination", "keep", "server", "username", "password", "file", "path",
// "parts", "name", "confirm"). Passwords are accepted and never returned.
type BackupsBackend interface {
	Backups(ctx context.Context) (BackupsOverview, error)
	UpdateBackupSettings(ctx context.Context, s BackupSettings) (BackupSettings, error)
	SetBackupPassword(ctx context.Context, password string) (BackupPassword, error)
	// TestBackupDestination tries a destination from inside the service.
	// A failed test is a result (OK false), not an error.
	TestBackupDestination(ctx context.Context, destination string) (BackupTest, error)
	SaveBackupSignin(ctx context.Context, server, username, password string) (BackupSignin, error)
	DeleteBackupSignin(ctx context.Context, server string) error
	InspectBackup(ctx context.Context, path, password string) (RestorePlan, error)
	RestoreSite(ctx context.Context, path, name string, parts []string, password string) (SiteBackups, error)

	SiteBackups(ctx context.Context, site string) (SiteBackups, error)
	UpdateSiteBackupSettings(ctx context.Context, site string, o BackupOverride, includeStorage *bool) (SiteBackups, error)
	BackUpNow(ctx context.Context, site string) (SiteBackups, error)
	BackupFiles(ctx context.Context, site string) (BackupFileList, error)
	RestorePlan(ctx context.Context, site, file, path, password string) (RestorePlan, error)
	RestoreBackup(ctx context.Context, site string, r RestoreRequest) (SiteBackups, error)
}

// EventBackup carries SiteBackups whenever a site's backup state changes
// (a job queued, a step, a result, a settings change).
const EventBackup = "backup"

// BackupSchedule is when backups run. at is "HH:MM" local time (daily,
// weekly), hours 1-168 (hours), days 0 (Sunday) to 6 (weekly); unused
// fields are null.
type BackupSchedule struct {
	Kind  string  `json:"kind"`
	At    *string `json:"at"`
	Hours *int    `json:"hours"`
	Days  []int   `json:"days"`
}

// BackupSettings are the global defaults or a site's settings in force.
type BackupSettings struct {
	Schedule    BackupSchedule `json:"schedule"`
	Destination string         `json:"destination"`
	Keep        int            `json:"keep"`
}

// BackupOverride is a site's own settings; null uses the default.
type BackupOverride struct {
	Schedule    *BackupSchedule `json:"schedule"`
	Destination *string         `json:"destination"`
	Keep        *int            `json:"keep"`
}

// BackupSignin is a saved network sign-in (never the password).
type BackupSignin struct {
	Server   string `json:"server"`
	Username string `json:"username"`
}

// BackupPassword says whether the backup password is set (never what it
// is).
type BackupPassword struct {
	Set       bool `json:"set"`
	SetAt     Time `json:"setAt"`
	MinLength int  `json:"minLength"`
}

// BackupsOverview is GET /api/backups.
type BackupsOverview struct {
	Settings BackupSettings `json:"settings"`
	Defaults BackupSettings `json:"defaults"`
	Signins  []BackupSignin `json:"signins"`
	Password BackupPassword `json:"password"`
	Sites    []SiteBackups  `json:"sites"`
}

// BackupProblem is a code and one plain sentence.
type BackupProblem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// BackupPartResult is what a restore did with one part.
type BackupPartResult struct {
	Part    string  `json:"part"`
	Status  string  `json:"status"`
	Message *string `json:"message"`
}

// BackupRun is one backup or restore.
type BackupRun struct {
	ID            string             `json:"id"`
	Kind          string             `json:"kind"`
	Status        string             `json:"status"`
	File          *string            `json:"file"`
	Destination   string             `json:"destination"`
	SizeBytes     *int64             `json:"sizeBytes"`
	DurationMs    *int64             `json:"durationMs"`
	StartedAt     Time               `json:"startedAt"`
	FinishedAt    Time               `json:"finishedAt"`
	Error         *BackupProblem     `json:"error"`
	Parts         []string           `json:"parts"`
	Warnings      []string           `json:"warnings"`
	DatabaseState *string            `json:"databaseState"`
	SafetyFile    *string            `json:"safetyFile"`
	PartResults   []BackupPartResult `json:"partResults"`
}

// BackupActive is a job waiting or running.
type BackupActive struct {
	Kind      string   `json:"kind"`
	Status    string   `json:"status"`
	Step      *string  `json:"step"`
	File      *string  `json:"file"`
	Parts     []string `json:"parts"`
	StartedAt Time     `json:"startedAt"`
}

// BackupNetwork says whether a network destination can be signed in to.
type BackupNetwork struct {
	Server   string  `json:"server"`
	SignedIn bool    `json:"signedIn"`
	Username *string `json:"username"`
}

// BackupStorageSize is the size of a site's storage folder.
type BackupStorageSize struct {
	Bytes    int64 `json:"bytes"`
	Files    int64 `json:"files"`
	Complete bool  `json:"complete"`
}

// BackupContents is what a site has that a backup holds.
type BackupContents struct {
	Database *string           `json:"database"`
	Redis    bool              `json:"redis"`
	Settings int               `json:"settings"`
	Storage  BackupStorageSize `json:"storage"`
}

// SiteBackups is a site's backup state.
type SiteBackups struct {
	Site             string         `json:"site"`
	Settings         BackupSettings `json:"settings"`
	Override         BackupOverride `json:"override"`
	IncludeStorage   bool           `json:"includeStorage"`
	Contents         BackupContents `json:"contents"`
	Empty            bool           `json:"empty"`
	PasswordSet      bool           `json:"passwordSet"`
	NextAt           Time           `json:"nextAt"`
	Active           *BackupActive  `json:"active"`
	LastSuccess      *BackupRun     `json:"lastSuccess"`
	Failing          *BackupRun     `json:"failing"`
	Network          *BackupNetwork `json:"network"`
	DestinationError *string        `json:"destinationError"`
	Runs             []BackupRun    `json:"runs"`
}

// BackupFile is a backup at the destination.
type BackupFile struct {
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	CreatedAt  Time     `json:"createdAt"`
	SizeBytes  int64    `json:"sizeBytes"`
	Format     string   `json:"format"`
	Parts      []string `json:"parts"`
	Warnings   int      `json:"warnings"`
	KeyMatches *bool    `json:"keyMatches"`
}

// BackupFileList is GET .../backups/files: the files, or why the
// destination could not be read.
type BackupFileList struct {
	Files []BackupFile   `json:"files"`
	Error *BackupProblem `json:"error"`
}

// BackupTest is the result of POST /api/backups/test.
type BackupTest struct {
	OK    bool           `json:"ok"`
	Error *BackupProblem `json:"error"`
}

// RestorePlanPart is one part in a backup file.
type RestorePlanPart struct {
	Part      string `json:"part"`
	SizeBytes int64  `json:"sizeBytes"`
	Files     *int   `json:"files"`
}

// RestorePlanSettings says whether the settings can be opened and what
// they change (names only).
type RestorePlanSettings struct {
	State           string   `json:"state"`
	EarlierPassword bool     `json:"earlierPassword"`
	Add             []string `json:"add"`
	Replace         []string `json:"replace"`
	Unchanged       int      `json:"unchanged"`
}

// RestorePlanChange is one change a site configuration restore makes.
type RestorePlanChange struct {
	Field string `json:"field"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// RestorePlanSource is a backup's site source.
type RestorePlanSource struct {
	Kind      string `json:"kind"`
	Location  string `json:"location"`
	Available *bool  `json:"available"`
}

// RestorePlan is what restoring a file would do.
type RestorePlan struct {
	File              string               `json:"file"`
	Path              string               `json:"path"`
	CreatedAt         Time                 `json:"createdAt"`
	Site              string               `json:"site"`
	NextServerVersion *string              `json:"nextServerVersion"`
	SizeBytes         int64                `json:"sizeBytes"`
	Parts             []RestorePlanPart    `json:"parts"`
	Settings          *RestorePlanSettings `json:"settings"`
	SiteChanges       []RestorePlanChange  `json:"siteChanges"`
	Warnings          []string             `json:"warnings"`
	Source            *RestorePlanSource   `json:"source"`
	NameTaken         *bool                `json:"nameTaken"`
}

// RestoreRequest is POST /api/sites/{name}/restore.
type RestoreRequest struct {
	File, Path string
	Parts      []string
	Password   string
	Confirm    string
}

func (d SiteBackups) normalized() SiteBackups {
	if d.Runs == nil {
		d.Runs = []BackupRun{}
	}
	for i := range d.Runs {
		d.Runs[i] = d.Runs[i].normalized()
	}
	if d.LastSuccess != nil {
		r := d.LastSuccess.normalized()
		d.LastSuccess = &r
	}
	if d.Failing != nil {
		r := d.Failing.normalized()
		d.Failing = &r
	}
	if d.Active != nil && d.Active.Parts == nil {
		d.Active.Parts = []string{}
	}
	return d
}

func (r BackupRun) normalized() BackupRun {
	if r.Parts == nil {
		r.Parts = []string{}
	}
	if r.Warnings == nil {
		r.Warnings = []string{}
	}
	if r.PartResults == nil {
		r.PartResults = []BackupPartResult{}
	}
	return r
}

func (o BackupsOverview) normalized() BackupsOverview {
	if o.Signins == nil {
		o.Signins = []BackupSignin{}
	}
	if o.Sites == nil {
		o.Sites = []SiteBackups{}
	}
	for i := range o.Sites {
		o.Sites[i] = o.Sites[i].normalized()
	}
	return o
}

func (p RestorePlan) normalized() RestorePlan {
	if p.Parts == nil {
		p.Parts = []RestorePlanPart{}
	}
	if p.SiteChanges == nil {
		p.SiteChanges = []RestorePlanChange{}
	}
	if p.Warnings == nil {
		p.Warnings = []string{}
	}
	if p.Settings != nil {
		s := *p.Settings
		if s.Add == nil {
			s.Add = []string{}
		}
		if s.Replace == nil {
			s.Replace = []string{}
		}
		p.Settings = &s
	}
	return p
}

func (s *Server) backupRoutes() {
	s.handle("GET /api/backups", requireSession, s.getBackups)
	s.handle("PUT /api/backups/settings", requireSession, s.putBackupSettings)
	s.handle("PUT /api/backups/password", requireSession, s.putBackupPassword)
	s.handle("POST /api/backups/test", requireSession, s.testBackupDestination)
	s.handle("PUT /api/backups/signins/{server}", requireSession, s.putBackupSignin)
	s.handle("DELETE /api/backups/signins/{server}", requireSession, s.deleteBackupSignin)
	s.handle("POST /api/backups/inspect", requireSession, s.inspectBackup)
	s.handle("POST /api/backups/restore-site", requireSession, s.restoreSite)

	s.handle("GET /api/sites/{name}/backups", requireSession, s.site(s.getSiteBackups))
	s.handle("PUT /api/sites/{name}/backups/settings", requireSession, s.site(s.putSiteBackupSettings))
	s.handle("POST /api/sites/{name}/backups", requireSession, s.site(s.backUpNow))
	s.handle("GET /api/sites/{name}/backups/files", requireSession, s.site(s.backupFiles))
	s.handle("POST /api/sites/{name}/backups/plan", requireSession, s.site(s.restorePlan))
	s.handle("POST /api/sites/{name}/restore", requireSession, s.site(s.restoreBackup))
}

func (s *Server) getBackups(w http.ResponseWriter, r *http.Request) error {
	o, err := s.backend.Backups(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, o.normalized())
	return nil
}

type scheduleBody struct {
	Kind  *string `json:"kind"`
	At    *string `json:"at"`
	Hours *int    `json:"hours"`
	Days  []int   `json:"days"`
}

func (b *scheduleBody) out() BackupSchedule {
	s := BackupSchedule{At: b.At, Hours: b.Hours, Days: b.Days}
	if b.Kind != nil {
		s.Kind = *b.Kind
	}
	return s
}

// checkDestination checks the shape of a destination; the backend checks
// the rest (drives, network paths).
func checkDestination(field, v string, fe *fieldErrors) string {
	d := strings.TrimSpace(v)
	switch {
	case d == "":
		fe.add(field, "Enter a folder.")
	case len(d) > 1000:
		fe.add(field, "Use a shorter folder path.")
	case strings.ContainsAny(d, "\x00*?\"<>|"):
		fe.add(field, "A folder path can't contain * ? \" < > or |.")
	}
	return d
}

type backupSettingsBody struct {
	Schedule    *scheduleBody `json:"schedule"`
	Destination *string       `json:"destination"`
	Keep        *int          `json:"keep"`
}

func (s *Server) putBackupSettings(w http.ResponseWriter, r *http.Request) error {
	var b backupSettingsBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	var out BackupSettings
	if b.Schedule == nil || b.Schedule.Kind == nil {
		fe.add("schedule.kind", "Choose when backups run.")
	} else {
		out.Schedule = b.Schedule.out()
	}
	if b.Destination == nil {
		fe.add("destination", "Enter a folder.")
	} else {
		out.Destination = checkDestination("destination", *b.Destination, &fe)
	}
	if b.Keep == nil {
		fe.add("keep", "Enter how many backups to keep.")
	} else {
		out.Keep = *b.Keep
	}
	if e := fe.err(); e != nil {
		return e
	}
	st, err := s.backend.UpdateBackupSettings(r.Context(), out)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, st)
	return nil
}

func (s *Server) putBackupPassword(w http.ResponseWriter, r *http.Request) error {
	var b struct {
		Password *string `json:"password"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Password == nil || *b.Password == "" {
		return ErrInvalidInput("password", "Enter a password.")
	}
	p, err := s.backend.SetBackupPassword(r.Context(), *b.Password)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, p)
	return nil
}

type testBody struct {
	Destination *string `json:"destination"`
}

func (s *Server) testBackupDestination(w http.ResponseWriter, r *http.Request) error {
	var b testBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	d := ""
	if b.Destination == nil {
		fe.add("destination", "Enter a folder.")
	} else {
		d = checkDestination("destination", *b.Destination, &fe)
	}
	if e := fe.err(); e != nil {
		return e
	}
	res, err := s.backend.TestBackupDestination(r.Context(), d)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

var serverNameRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,252}[A-Za-z0-9])?$`)

type signinBody struct {
	Username *string `json:"username"`
	Password *string `json:"password"`
}

func (s *Server) putBackupSignin(w http.ResponseWriter, r *http.Request) error {
	server := r.PathValue("server")
	if !serverNameRE.MatchString(server) {
		return ErrInvalidInput("server", "The server name can only have letters, digits, dots and hyphens.")
	}
	var b signinBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	if b.Username == nil || strings.TrimSpace(*b.Username) == "" {
		fe.add("username", "Enter the username.")
	}
	if b.Password == nil || *b.Password == "" {
		fe.add("password", "Enter the password.")
	}
	if e := fe.err(); e != nil {
		return e
	}
	si, err := s.backend.SaveBackupSignin(r.Context(), server, *b.Username, *b.Password)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, si)
	return nil
}

func (s *Server) deleteBackupSignin(w http.ResponseWriter, r *http.Request) error {
	server := r.PathValue("server")
	if !serverNameRE.MatchString(server) {
		return ErrNotFound("There's no saved sign-in for that server.")
	}
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if err := s.backend.DeleteBackupSignin(r.Context(), server); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// checkBackupPath checks the shape of a full path to a backup file.
func checkBackupPath(v string, fe *fieldErrors) string {
	p := strings.TrimSpace(v)
	switch {
	case p == "":
		fe.add("path", "Enter the full path of a .nsbackup file.")
	case len(p) > 1200 || strings.ContainsAny(p, "\x00*?\"<>|"):
		fe.add("path", "Enter the full path of a .nsbackup file.")
	}
	return p
}

func checkParts(parts []string, fe *fieldErrors) {
	if len(parts) == 0 || len(parts) > 5 {
		fe.add("parts", "Choose what to restore.")
		return
	}
	for _, p := range parts {
		switch p {
		case "database", "redis", "settings", "storage", "site":
		default:
			fe.add("parts", "Choose from database, redis, settings, storage and site.")
			return
		}
	}
}

func checkBackupPassword(p *string, fe *fieldErrors) string {
	if p == nil {
		return ""
	}
	if len(*p) > 1024 {
		fe.add("password", "That password is too long.")
	}
	return *p
}

type inspectBackupBody struct {
	Path     string  `json:"path"`
	Password *string `json:"password"`
}

func (s *Server) inspectBackup(w http.ResponseWriter, r *http.Request) error {
	var b inspectBackupBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	path := checkBackupPath(b.Path, &fe)
	pw := checkBackupPassword(b.Password, &fe)
	if e := fe.err(); e != nil {
		return e
	}
	p, err := s.backend.InspectBackup(r.Context(), path, pw)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, p.normalized())
	return nil
}

type restoreSiteBody struct {
	Path     string   `json:"path"`
	Name     string   `json:"name"`
	Parts    []string `json:"parts"`
	Password *string  `json:"password"`
}

func (s *Server) restoreSite(w http.ResponseWriter, r *http.Request) error {
	var b restoreSiteBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	path := checkBackupPath(b.Path, &fe)
	if strings.TrimSpace(b.Name) == "" {
		fe.add("name", "Enter a name for the site.")
	}
	checkParts(b.Parts, &fe)
	pw := checkBackupPassword(b.Password, &fe)
	if e := fe.err(); e != nil {
		return e
	}
	d, err := s.backend.RestoreSite(r.Context(), path, strings.TrimSpace(b.Name), b.Parts, pw)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, d.normalized())
	return nil
}

func (s *Server) getSiteBackups(w http.ResponseWriter, r *http.Request, name string) error {
	d, err := s.backend.SiteBackups(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, d.normalized())
	return nil
}

type overrideBody struct {
	Schedule       Optional[scheduleBody] `json:"schedule"`
	Destination    Optional[string]       `json:"destination"`
	Keep           Optional[int]          `json:"keep"`
	IncludeStorage *bool                  `json:"includeStorage"`
}

func (s *Server) putSiteBackupSettings(w http.ResponseWriter, r *http.Request, name string) error {
	var b overrideBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	var o BackupOverride
	if b.Schedule.Set && !b.Schedule.Null {
		if b.Schedule.Value.Kind == nil {
			fe.add("schedule.kind", "Choose when backups run.")
		}
		sc := b.Schedule.Value.out()
		o.Schedule = &sc
	}
	if b.Destination.Set && !b.Destination.Null {
		d := checkDestination("destination", b.Destination.Value, &fe)
		o.Destination = &d
	}
	if b.Keep.Set && !b.Keep.Null {
		k := b.Keep.Value
		o.Keep = &k
	}
	if e := fe.err(); e != nil {
		return e
	}
	d, err := s.backend.UpdateSiteBackupSettings(r.Context(), name, o, b.IncludeStorage)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, d.normalized())
	return nil
}

func (s *Server) backUpNow(w http.ResponseWriter, r *http.Request, name string) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	d, err := s.backend.BackUpNow(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, d.normalized())
	return nil
}

func (s *Server) backupFiles(w http.ResponseWriter, r *http.Request, name string) error {
	l, err := s.backend.BackupFiles(r.Context(), name)
	if err != nil {
		return err
	}
	if l.Files == nil {
		l.Files = []BackupFile{}
	}
	for i := range l.Files {
		if l.Files[i].Parts == nil {
			l.Files[i].Parts = []string{}
		}
	}
	writeJSON(w, http.StatusOK, l)
	return nil
}

type planBody struct {
	File     string  `json:"file"`
	Path     string  `json:"path"`
	Password *string `json:"password"`
}

// checkFileOrPath: exactly one of file (a name in the site's list) and
// path (a full path).
func checkFileOrPath(file, path string, fe *fieldErrors) (string, string) {
	file, path = strings.TrimSpace(file), strings.TrimSpace(path)
	switch {
	case file == "" && path == "":
		fe.add("file", "Choose a backup.")
	case file != "" && path != "":
		fe.add("file", "Choose a backup from the list or enter a path, not both.")
	case file != "" && (len(file) > 200 || strings.ContainsAny(file, `\/:`)):
		fe.add("file", "Choose one of this site's backups.")
	case path != "":
		path = checkBackupPath(path, fe)
	}
	return file, path
}

func (s *Server) restorePlan(w http.ResponseWriter, r *http.Request, name string) error {
	var b planBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	file, path := checkFileOrPath(b.File, b.Path, &fe)
	pw := checkBackupPassword(b.Password, &fe)
	if e := fe.err(); e != nil {
		return e
	}
	p, err := s.backend.RestorePlan(r.Context(), name, file, path, pw)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, p.normalized())
	return nil
}

type restoreBody struct {
	File     string   `json:"file"`
	Path     string   `json:"path"`
	Parts    []string `json:"parts"`
	Password *string  `json:"password"`
	Confirm  string   `json:"confirm"`
}

func (s *Server) restoreBackup(w http.ResponseWriter, r *http.Request, name string) error {
	var b restoreBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	file, path := checkFileOrPath(b.File, b.Path, &fe)
	checkParts(b.Parts, &fe)
	pw := checkBackupPassword(b.Password, &fe)
	if b.Confirm == "" {
		fe.add("confirm", "Type the site's name to confirm.")
	}
	if e := fe.err(); e != nil {
		return e
	}
	d, err := s.backend.RestoreBackup(r.Context(), name, RestoreRequest{File: file, Path: path, Parts: b.Parts, Password: pw, Confirm: b.Confirm})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, d.normalized())
	return nil
}
