//go:build windows

package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"nextserver/internal/iisimport"
	"nextserver/internal/proc"
	"nextserver/internal/proxy"
	"nextserver/internal/store"
)

// Import from IIS (SPEC section 18). It follows Import from Docker: the
// plan reads and changes nothing (package iisimport), the import makes and
// deploys the site from the PM2 app's folder (or the static folder) while
// IIS and PM2 keep serving, and Switch over stops the PM2 app and the IIS
// site, takes their ports, attaches the domains with their certificates
// and checks them. Switch back undoes it; Done with IIS forgets the record.
// The record is the same as a Docker import's (kind "iis"), with the same
// states and actions (imports.go).
//
// The only changes NextServer makes in PM2 and IIS are "pm2 stop", "pm2
// restart", "pm2 save", appcmd's serverAutoStart and "appcmd stop/start
// site", each recorded before it is made so Switch back can undo it.

// Import kinds (Import.Kind).
const (
	ImportKindDocker = "docker"
	ImportKindIIS    = "iis"
)

// CodeIISChanged: the IIS site or its PM2 app changed since the review.
const CodeIISChanged = "iis_changed"

// Steps of each IIS job, in order.
var (
	iisImportSteps     = []string{"check_iis", "site", "deploy"}
	iisSwitchOverSteps = []string{"check_iis", "stop_pm2", "stop_iis", "ports", "domains", "reach"}
	iisSwitchBackSteps = []string{"domains", "https", "start_iis", "start_pm2"}
)

func init() {
	for k, v := range map[string]string{
		"check_iis": "Check the IIS site",
		"stop_pm2":  "Stop the PM2 app",
		"stop_iis":  "Stop the IIS site",
		"ports":     "Wait for the ports",
		"https":     "Give the HTTPS port back",
		"start_iis": "Start the IIS site",
		"start_pm2": "Start the PM2 app",
	} {
		stepLabels[k] = v
	}
}

// HTTPSSettings are HTTPS on this server's settings (SPEC section 17).
type HTTPSSettings struct {
	Enabled   bool   `json:"enabled"`
	Listening bool   `json:"listening"`
	Port      int    `json:"port"`
	Address   string `json:"address"` // "" all addresses
}

// ImportHTTPS is HTTPS on this server as Import from IIS uses it (package
// https through the app).
type ImportHTTPS interface {
	// Settings are the current settings.
	Settings(ctx context.Context) HTTPSSettings
	// Enable turns HTTPS on at port and address ("" all), binding the port
	// first. A taken port is an error whose message names the holder in
	// section 17's words.
	Enable(ctx context.Context, port int, address string) error
	// Restore puts recorded settings back (turning HTTPS off when it was
	// off).
	Restore(ctx context.Context, s HTTPSSettings) error
	// SetStoreCertificate makes the Local Computer, Personal certificate
	// with thumbprint hostname's HTTPS source, with Follow renewals.
	// hostname is one of site's domains.
	SetStoreCertificate(ctx context.Context, site, hostname, thumbprint string) error
	// Covers reports whether that certificate covers hostname.
	Covers(thumbprint, hostname string) bool
	// Holder says what holds port at address, in section 17's words ("" when
	// it can be bound now).
	Holder(ctx context.Context, address string, port int) string
}

// IISDeps is what Import from IIS needs.
type IISDeps struct {
	// Options are the scan's; SitesPort and SitesAddress are set from the
	// engine at each scan.
	Options iisimport.Options
	// Runner runs appcmd and pm2.
	Runner proc.Runner
	// SystemRoot is %SystemRoot% (C:\Windows).
	SystemRoot string
	// MachinePath is the machine PATH pm2 runs with.
	MachinePath func() string
	// HTTPS is HTTPS on this server. nil: HTTPS bindings are not moved.
	HTTPS ImportHTTPS
	// CommandTimeout bounds each appcmd or pm2 command (default 2 min).
	CommandTimeout time.Duration
}

// ---- API objects (docs/api.md 15a) ----

// IISStatus is GET /api/iis.
type IISStatus struct {
	// State: ok, not_installed (no IIS on this server), error,
	// unavailable (this NextServer has no IIS import).
	State    string                  `json:"state"`
	Message  *string                 `json:"message"`
	Sites    []IISSite               `json:"sites"`
	PM2      []iisimport.PM2HomeInfo `json:"pm2"`
	Problems []string                `json:"problems"`
}

// IISSite is one IIS site's plan with what NextServer has of it
// (POST /api/iis/plan).
type IISSite struct {
	Plan iisimport.Plan `json:"plan"`
	// NameTaken: a site of the plan's name exists.
	NameTaken bool `json:"nameTaken"`
	// Import is this IIS site's import NextServer keeps, if any.
	Import *ImportSummary `json:"import"`
}

// StartIISImportRequest is POST /api/imports with kind "iis".
type StartIISImportRequest struct {
	Site        string
	Fingerprint string
	Choices     ImportChoices
}

// IISSwitch is what Switch over changed in PM2, IIS and HTTPS.
type IISSwitch struct {
	PM2          *IISSwitchPM2   `json:"pm2"`
	Site         *IISSwitchSite  `json:"site"`
	HTTPS        *IISSwitchHTTPS `json:"https"`
	Certificates []string        `json:"certificates"`
}

// IISSwitchPM2 is the PM2 app Switch over stopped.
type IISSwitchPM2 struct {
	Name      string `json:"name"`
	Home      string `json:"home"`
	WasOnline bool   `json:"wasOnline"`
	Stopped   bool   `json:"stopped"`
}

// IISSwitchSite is the IIS site Switch over stopped.
type IISSwitchSite struct {
	Name string `json:"name"`
	// ServerAutoStart and State are as recorded before the change.
	ServerAutoStart  bool   `json:"serverAutoStart"`
	State            string `json:"state"`
	AutoStartChanged bool   `json:"autoStartChanged"`
	Stopped          bool   `json:"stopped"`
}

// IISSwitchHTTPS is HTTPS on this server before Switch over turned it on
// or moved it.
type IISSwitchHTTPS struct {
	WasEnabled bool    `json:"wasEnabled"`
	Port       int     `json:"port"`
	Address    *string `json:"address"`
	Changed    bool    `json:"changed"`
}

// ---- stored JSON ----

type iisSwitchRec struct {
	PM2          *iisPM2Rec   `json:"pm2,omitempty"`
	Site         *iisSiteRec  `json:"site,omitempty"`
	HTTPS        *iisHTTPSRec `json:"https,omitempty"`
	Certificates []string     `json:"certificates,omitempty"`
}

type iisPM2Rec struct {
	Name      string               `json:"name"`
	Home      iisimport.Home       `json:"home"`
	Command   iisimport.PM2Command `json:"command"`
	Recorded  bool                 `json:"recorded"`
	WasOnline bool                 `json:"wasOnline"`
	Stopped   bool                 `json:"stopped"`
}

type iisSiteRec struct {
	Name         string `json:"name"`
	Recorded     bool   `json:"recorded"`
	AutoStart    bool   `json:"autoStart"`
	State        string `json:"state"`
	AutoStartSet bool   `json:"autoStartSet"`
	Stopped      bool   `json:"stopped"`
}

type iisHTTPSRec struct {
	Before  HTTPSSettings `json:"before"`
	Changed bool          `json:"changed"`
}

func (r *iisSwitchRec) view() *IISSwitch {
	if r == nil {
		return nil
	}
	v := &IISSwitch{Certificates: append([]string{}, r.Certificates...)}
	if p := r.PM2; p != nil {
		v.PM2 = &IISSwitchPM2{Name: p.Name, Home: p.Home.Path, WasOnline: p.WasOnline, Stopped: p.Stopped}
	}
	if s := r.Site; s != nil {
		v.Site = &IISSwitchSite{Name: s.Name, ServerAutoStart: s.AutoStart, State: s.State, AutoStartChanged: s.AutoStartSet, Stopped: s.Stopped}
	}
	if h := r.HTTPS; h != nil {
		v.HTTPS = &IISSwitchHTTPS{WasEnabled: h.Before.Enabled, Port: h.Before.Port, Address: nullStr(h.Before.Address), Changed: h.Changed}
	}
	return v
}

// iisStops names what Switch over stops.
func iisStops(p iisimport.Plan) []string {
	out := []string{}
	if a := p.PM2; a != nil {
		who := "PM2"
		if a.Home.User != "" {
			who = "PM2 of " + a.Home.User
		}
		out = append(out, "PM2 app "+a.Name+" ("+who+")")
	}
	return append(out, "IIS site "+p.Site)
}

// ---- the scan ----

func (e *Engine) iisDeps() (*IISDeps, error) {
	d := e.imp.deps.IIS
	if d == nil {
		return nil, errf(CodeInvalidState, "Import from IIS isn't available in this NextServer.")
	}
	return d, nil
}

// iisScanner is a scanner with the engine's current sites port.
func (e *Engine) iisScanner(d *IISDeps) *iisimport.Scanner {
	o := d.Options
	o.SitesPort = e.ProxyPort()
	o.SitesAddress = e.o.ProxyHost
	if o.SitesAddress == "0.0.0.0" || o.SitesAddress == "::" {
		o.SitesAddress = ""
	}
	return iisimport.New(o)
}

// iisErr turns a scan failure into an API error.
func iisErr(err error) error {
	var ee *Error
	switch {
	case errors.As(err, &ee):
		return err
	case errors.Is(err, iisimport.ErrNoSite):
		return errf(CodeNotFound, "IIS has no site of that name (any more).")
	case errors.Is(err, fs.ErrNotExist):
		return errf(CodeInvalidState, "IIS isn't installed on this server.")
	}
	var ce *iisimport.ChangedError
	if errors.As(err, &ce) {
		return &Error{Code: CodeIISChanged, Message: "The IIS site or its PM2 app changed since you reviewed it. Review it again.", Err: err}
	}
	return &Error{Code: CodeInvalidState, Message: "NextServer couldn't read IIS's configuration: " + err.Error(), Err: err}
}

// IISStatus scans IIS and PM2 on this server: every IIS site's plan, with
// whether its name is taken and its import. No IIS is a normal answer.
func (e *Engine) IISStatus(ctx context.Context) (IISStatus, error) {
	d := e.imp.deps.IIS
	if d == nil {
		m := "Import from IIS isn't available in this NextServer."
		return IISStatus{State: "unavailable", Message: &m, Sites: []IISSite{}, PM2: []iisimport.PM2HomeInfo{}, Problems: []string{}}, nil
	}
	st := e.iisScanner(d).Scan()
	out := IISStatus{State: st.State, Message: nullStr(st.Message), Sites: []IISSite{}, PM2: st.PM2, Problems: st.Problems}
	rows, err := e.st.ListImports(ctx)
	if err != nil {
		return IISStatus{}, err
	}
	for _, p := range st.Sites {
		out.Sites = append(out.Sites, e.iisSite(ctx, p, rows))
	}
	return out, nil
}

// PlanIISImport plans one IIS site.
func (e *Engine) PlanIISImport(ctx context.Context, site string) (IISSite, error) {
	if strings.TrimSpace(site) == "" {
		return IISSite{}, fieldErr(CodeInvalidInput, "site", "Choose an IIS site.")
	}
	d, err := e.iisDeps()
	if err != nil {
		return IISSite{}, err
	}
	p, err := e.iisScanner(d).Plan(site)
	if err != nil {
		return IISSite{}, iisErr(err)
	}
	e.checkIISPlan(ctx, &p)
	rows, err := e.st.ListImports(ctx)
	if err != nil {
		return IISSite{}, err
	}
	return e.iisSite(ctx, p, rows), nil
}

func (e *Engine) iisSite(ctx context.Context, p iisimport.Plan, rows []store.Import) IISSite {
	out := IISSite{Plan: p}
	if p.Name != "" {
		if _, err := e.st.GetSiteByName(ctx, p.Name); err == nil {
			out.NameTaken = true
		}
	}
	importing := map[string]bool{}
	for _, r := range rows {
		if r.Kind != ImportKindIIS {
			continue
		}
		importing[strings.ToLower(r.Project)] = true
		if strings.EqualFold(r.Project, p.Site) {
			if x, err := decodeImport(r); err == nil {
				out.Import = x.summary()
			}
		}
	}
	for i := range out.Plan.Conflicts {
		out.Plan.Conflicts[i].Importing = importing[strings.ToLower(out.Plan.Conflicts[i].Site)]
	}
	return out
}

func (e *Engine) importOfIISSite(ctx context.Context, site string) (*importRec, error) {
	rows, err := e.st.ListImports(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.Kind == ImportKindIIS && strings.EqualFold(r.Project, site) {
			return decodeImport(r)
		}
	}
	return nil, nil
}

// StartIISImport checks the choices against a fresh plan of the IIS site,
// records the import and starts the job.
func (e *Engine) StartIISImport(ctx context.Context, req StartIISImportRequest) (Import, error) {
	ch := req.Choices
	if err := validateName(ch.Name); err != nil {
		return Import{}, err
	}
	if _, err := e.st.GetSiteByName(ctx, ch.Name); err == nil {
		return Import{}, fieldErr(CodeNameTaken, "name", "A site with this name already exists.")
	}
	if strings.TrimSpace(req.Site) == "" {
		return Import{}, fieldErr(CodeInvalidInput, "site", "Choose an IIS site.")
	}
	if x, err := e.importOfIISSite(ctx, req.Site); err != nil {
		return Import{}, err
	} else if x != nil {
		return Import{}, errf(CodeInvalidState, "This IIS site is already being imported as the site "+x.row.Site+".")
	}
	if x, err := e.importOfSite(ctx, ch.Name); err != nil {
		return Import{}, err
	} else if x != nil {
		return Import{}, fieldErr(CodeNameTaken, "name", "Another import uses this site name.")
	}
	d, err := e.iisDeps()
	if err != nil {
		return Import{}, err
	}
	p, err := e.iisScanner(d).Plan(req.Site)
	if err != nil {
		return Import{}, iisErr(err)
	}
	if req.Fingerprint == "" || p.Fingerprint != req.Fingerprint {
		return Import{}, errf(CodeIISChanged, "The IIS site or its PM2 app changed since you reviewed it. Review it again.")
	}
	if p.Kind == iisimport.KindUnsupported {
		return Import{}, errf(CodeInvalidState, sentence(p.Reason, "This IIS site can't be imported."))
	}
	if msg := planBlocked(p.Requirements, ch.NotNeeded); msg != "" {
		return Import{}, errf(CodeInvalidState, msg)
	}
	if ch.Domains == nil {
		ch.Domains = append([]string{}, p.Domains...)
	}
	doms, err := e.validateDomains(ctx, 0, ch.Domains)
	if err != nil {
		return Import{}, err
	}
	ch.Domains = doms
	ch.Source, ch.Repo, ch.Branch, ch.TagPattern, ch.Volumes, ch.WithoutDatabase, ch.EmptyDatabase = ImportFromFolder, "", "", "", nil, false, false
	if len(p.EnvFiles) == 0 {
		ch.ImportEnvFiles = false
	}
	planJSON, err := json.Marshal(p)
	if err != nil {
		return Import{}, err
	}
	x := &importRec{iis: &p, choices: ch}
	x.row = store.Import{Kind: ImportKindIIS, Project: p.Site, Site: ch.Name, Plan: string(planJSON)}
	x.startJob("import", ImportImporting, iisImportSteps, false)
	row, err := e.st.AddImport(ctx, x.encode())
	if err != nil {
		return Import{}, err
	}
	x.row = row
	e.log.Info("import from IIS started", "iisSite", p.Site, "site", ch.Name, "import", row.ID)
	if !e.imp.claim(row.ID) {
		return Import{}, errf(CodeInvalidState, "NextServer is stopping.")
	}
	e.publishImport(x)
	e.imp.run(row.ID, func(ctx context.Context) { e.runIISImport(ctx, row.ID) })
	return x.view(), nil
}

// iisRetry restarts the job that stopped, at its step (RetryImport).
func (e *Engine) iisRetry(x *importRec) func(context.Context) {
	switch x.row.State {
	case ImportFailed:
		x.startJob("import", ImportImporting, iisImportSteps, true)
		return func(ctx context.Context) { e.runIISImport(ctx, x.row.ID) }
	case ImportSwitchBackFailed:
		x.startJob("switch_back", ImportSwitchingBack, iisSwitchBackSteps, true)
		return func(ctx context.Context) { e.runIISSwitchBack(ctx, x.row.ID) }
	}
	x.startJob("switch_over", ImportSwitching, iisSwitchOverSteps, true)
	return func(ctx context.Context) { e.runIISSwitchOver(ctx, x.row.ID) }
}

// ---- the import job ----

func (e *Engine) runIISImport(ctx context.Context, id int64) {
	j, ok := e.loadJob(ctx, id)
	if !ok {
		return
	}
	x := j.x
	p := x.iis
	failStep := func(code string, err error) { j.fail(ImportFailed, code, stepErr(err), err) }
	d, err := e.iisDeps()
	if err != nil {
		j.begin("check_iis")
		failStep(ImportErrStep, err)
		return
	}

	// check_iis: the IIS site and PM2 app are the reviewed ones; the
	// settings' values are read again (memory only).
	j.begin("check_iis")
	vals, err := e.iisScanner(d).Values(*p)
	if err != nil {
		var ce *iisimport.ChangedError
		if errors.As(err, &ce) {
			msg := "The IIS site or its PM2 app changed since you reviewed it. Remove this import and import it again."
			if !x.progress.SiteCreated {
				msg = "The IIS site or its PM2 app changed since you reviewed it, so nothing was created. Remove this import and review it again."
			}
			j.fail(ImportFailed, ImportErrChanged, msg, err)
			return
		}
		failStep(ImportErrStep, iisErr(err))
		return
	}
	j.done("check_iis", certificatesNote(*p, x.choices.Domains, d.HTTPS))

	// site: made from the folder, not deployed, no domains.
	if !x.stepDone("site") {
		j.begin("site")
		if !x.progress.SiteCreated {
			if err := e.createIISSite(ctx, x, vals, func(msg string) { j.note("site", msg) }); err != nil {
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
		j.begin(firstPending(x, iisImportSteps))
		failStep(ImportErrStep, errf(CodeNotFound, "The site this import made was deleted. Remove this import and import again."))
		return
	}

	// deploy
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
	e.log.Info("import from IIS finished", "site", name, "import", id)
}

// certificatesNote says which domains have no certificate NextServer can
// use ("" when every HTTPS domain has one).
func certificatesNote(p iisimport.Plan, domains []string, h ImportHTTPS) string {
	if p.HTTPS == nil {
		return ""
	}
	var missing []string
	for _, d := range domains {
		if _, ok := certificateFor(p, d, h); !ok {
			missing = append(missing, d)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return "No usable certificate from IIS for " + strings.Join(missing, ", ") + ". Choose one on the site's HTTPS settings after Switch over."
}

// certificateFor is the thumbprint of hostname's certificate: its own
// binding's, else the certificate of a binding with no host name when it
// covers the name.
func certificateFor(p iisimport.Plan, hostname string, h ImportHTTPS) (string, bool) {
	for _, c := range p.Certificates {
		if c.Hostname == hostname && c.Found {
			return c.Thumbprint, true
		}
	}
	for _, c := range p.Certificates {
		if c.Hostname == "" && c.Found && h != nil && h.Covers(c.Thumbprint, hostname) {
			return c.Thumbprint, true
		}
	}
	return "", false
}

// createIISSite makes the site from the plan's folder with the PM2 app's
// settings (and the .env files' when chosen); a clone's GitHub repo is
// kept as the suggested link. Not deployed, no domains.
func (e *Engine) createIISSite(ctx context.Context, x *importRec, vals map[string]string, progress func(string)) error {
	p := x.iis
	if p.Source == nil {
		return errf(CodeInvalidState, "The plan has no folder to import.")
	}
	req := CreateSiteRequest{Name: x.row.Site, Source: SourceInput{Kind: "folder", Path: p.Source.Path}, Env: vals, Domains: []string{},
		ImportEnvFiles: x.choices.ImportEnvFiles, NotNeeded: x.choices.NotNeeded}
	if _, _, err := e.createSite(ctx, req, false, progress); err != nil {
		return err
	}
	if p.Source.Repo != "" {
		s, err := e.getSite(ctx, x.row.Site)
		if err != nil {
			return err
		}
		sm := parseSiteMeta(s.Meta)
		sm.Suggested = &suggestedRepo{Repo: p.Source.Repo, Branch: p.Source.Branch}
		if err := e.st.SetSiteMeta(ctx, s.ID, sm.encode()); err != nil {
			return err
		}
		e.notify.siteChanged(s.Name, e.publishSite)
	}
	return nil
}

// ---- commands ----

// iisRun runs spec and returns its output; a non-zero exit is an error
// with the output's last line.
func (e *Engine) iisRun(ctx context.Context, d *IISDeps, what string, spec proc.Spec) (string, error) {
	if d.Runner == nil {
		return "", errf(CodeInvalidState, "NextServer can't run "+what+" here.")
	}
	t := d.CommandTimeout
	if t <= 0 {
		t = 2 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	out := &lockedBuffer{}
	spec.Stdout, spec.Stderr = out, out
	st, err := proc.Run(cctx, d.Runner, spec)
	text := out.String()
	if err != nil {
		return text, fmt.Errorf("%s: %w", what, err)
	}
	if st.Code != 0 {
		return text, errf(CodeInvalidState, fmt.Sprintf("%s failed (exit code %d)%s", what, st.Code, lastLine(text)))
	}
	e.log.Info("ran a command for Import from IIS", "command", what)
	return text, nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")), "\n")
	l := strings.TrimSpace(lines[len(lines)-1])
	if l == "" {
		return "."
	}
	if len(l) > 300 {
		l = l[:300]
	}
	return ": " + strings.TrimSuffix(l, ".") + "."
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.b.Len() > 1<<20 {
		return len(p), nil
	}
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (d *IISDeps) machinePath() string {
	if d.MachinePath == nil {
		return ""
	}
	return d.MachinePath()
}

func (e *Engine) pm2(ctx context.Context, d *IISDeps, r *iisPM2Rec, args ...string) (string, error) {
	spec, err := iisimport.PM2Spec(r.Command, r.Home, d.SystemRoot, d.machinePath(), args...)
	if err != nil {
		return "", errf(CodeInvalidState, "The PM2 app's name "+r.Name+" has characters NextServer can't pass to pm2. Stop it by hand, then Try again.")
	}
	return e.iisRun(ctx, d, "pm2 "+args[0], spec)
}

func (e *Engine) appcmd(ctx context.Context, d *IISDeps, args ...string) (string, error) {
	return e.iisRun(ctx, d, "appcmd "+args[0]+" "+args[1], iisimport.AppcmdSpec(d.SystemRoot, args...))
}

// ---- Switch over ----

func (e *Engine) runIISSwitchOver(ctx context.Context, id int64) {
	j, ok := e.loadJob(ctx, id)
	if !ok {
		return
	}
	x := j.x
	p := x.iis
	name := x.row.Site
	fail := func(code string, err error) { j.fail(ImportSwitchFailed, code, stepErr(err), err) }
	d, err := e.iisDeps()
	if err != nil {
		j.begin(firstPending(x, iisSwitchOverSteps))
		fail(ImportErrStep, err)
		return
	}
	if _, err := e.getSite(ctx, name); err != nil {
		j.begin(firstPending(x, iisSwitchOverSteps))
		fail(ImportErrStep, errf(CodeNotFound, "The site "+name+" no longer exists. Switch back to start the IIS site again."))
		return
	}
	if x.sw.IIS == nil {
		x.sw.IIS = &iisSwitchRec{}
	}
	rec := x.sw.IIS
	sc := e.iisScanner(d)

	// check_iis: the IIS site is still there.
	if !x.stepDone("check_iis") {
		j.begin("check_iis")
		cfg, err := sc.Config()
		if err != nil {
			fail(ImportErrStep, iisErr(err))
			return
		}
		found := false
		for _, s := range cfg.Sites {
			if strings.EqualFold(s.Name, p.Site) {
				found = true
			}
		}
		if !found {
			fail(ImportErrStep, errf(CodeNotFound, "IIS has no site "+p.Site+" any more."))
			return
		}
		j.done("check_iis", "")
	}

	// stop_pm2: record whether it ran, stop it, save PM2's list so it stays
	// stopped after a reboot.
	if !x.stepDone("stop_pm2") {
		j.begin("stop_pm2")
		if p.PM2 == nil {
			j.skip("stop_pm2", "The IIS site serves files; there's no PM2 app.")
		} else {
			if p.PM2.PM2 == nil {
				fail(ImportErrStep, errf(CodeInvalidState, "pm2 wasn't found for "+p.PM2.Name+". Stop the PM2 app by hand ("+"pm2 stop "+p.PM2.Name+", then pm2 save), then Try again."))
				return
			}
			if rec.PM2 == nil {
				rec.PM2 = &iisPM2Rec{Name: p.PM2.Name, Home: p.PM2.Home, Command: *p.PM2.PM2}
			}
			if !rec.PM2.Recorded {
				rec.PM2.WasOnline = p.PM2.Status == "online"
				if out, err := e.pm2(ctx, d, rec.PM2, "jlist"); err == nil {
					if st, err := iisimport.ParseJList([]byte(out)); err == nil {
						if s, ok := st[rec.PM2.Name]; ok {
							rec.PM2.WasOnline = s == "online"
						}
					}
				}
				rec.PM2.Recorded = true
				j.save()
			}
			if _, err := e.pm2(ctx, d, rec.PM2, "stop", rec.PM2.Name); err != nil {
				fail(ImportErrStep, err)
				return
			}
			rec.PM2.Stopped = true
			j.save()
			if _, err := e.pm2(ctx, d, rec.PM2, "save"); err != nil {
				fail(ImportErrStep, err)
				return
			}
			e.log.Info("stopped a PM2 app", "app", rec.PM2.Name, "home", rec.PM2.Home.Path)
			j.done("stop_pm2", "")
		}
	}

	// stop_iis: record serverAutoStart and the state, then keep it from
	// starting after a reboot and stop it.
	if !x.stepDone("stop_iis") {
		j.begin("stop_iis")
		if rec.Site == nil {
			rec.Site = &iisSiteRec{Name: p.Site}
		}
		if !rec.Site.Recorded {
			cfg, err := sc.Config()
			if err != nil {
				fail(ImportErrStep, iisErr(err))
				return
			}
			rec.Site.AutoStart = p.ServerAutoStart
			for _, s := range cfg.Sites {
				if strings.EqualFold(s.Name, p.Site) {
					rec.Site.AutoStart = s.ServerAutoStart
				}
			}
			out, err := e.appcmd(ctx, d, "list", "site", iisimport.SiteArg(p.Site), "/text:state")
			if err != nil {
				fail(ImportErrStep, err)
				return
			}
			rec.Site.State = strings.TrimSpace(out)
			rec.Site.Recorded = true
			j.save()
		}
		if rec.Site.AutoStart && !rec.Site.AutoStartSet {
			if _, err := e.appcmd(ctx, d, "set", "site", iisimport.SiteArg(p.Site), "/serverAutoStart:false"); err != nil {
				fail(ImportErrStep, err)
				return
			}
			rec.Site.AutoStartSet = true
			j.save()
		}
		if !rec.Site.Stopped {
			if !strings.EqualFold(rec.Site.State, "Stopped") {
				if _, err := e.appcmd(ctx, d, "stop", "site", iisimport.SiteArg(p.Site)); err != nil {
					fail(ImportErrStep, err)
					return
				}
			}
			rec.Site.Stopped = true
			j.save()
		}
		e.log.Info("stopped an IIS site", "iisSite", p.Site)
		j.done("stop_iis", "")
	}

	// ports: HTTPS on this server at the binding's port and address, and
	// the sites port, within PortWait.
	if !x.stepDone("ports") {
		j.begin("ports")
		if busy, msg, err := e.iisTakePorts(ctx, d, p, rec, j); err != nil {
			if ctx.Err() != nil {
				return
			}
			if busy {
				j.fail(ImportPortBusy, ImportErrPortBusy, msg, err)
			} else {
				j.fail(ImportSwitchFailed, ImportErrStep, msg, err)
			}
			return
		}
		j.done("ports", "")
	}

	// domains: attached, with their certificates from IIS.
	if !x.stepDone("domains") {
		j.begin("domains")
		msg, err := e.iisAttach(ctx, d, j)
		if err != nil {
			fail(ImportErrStep, err)
			return
		}
		j.done("domains", msg)
	}

	// reach: each name answers as this NextServer at this server's own
	// address (HTTPS when it has a certificate).
	if !x.stepDone("reach") {
		j.begin("reach")
		if len(x.choices.Domains) == 0 {
			j.skip("reach", "The site has no domains yet.")
		} else {
			checks := e.iisChecks(ctx, x, true)
			if ctx.Err() != nil {
				return
			}
			x.sw.Checks = checks
			j.done("reach", checksMessage(checks))
		}
	}
	j.finish(ImportSwitched)
	e.log.Info("switched over from IIS", "site", name, "import", id)
}

// iisTakePorts waits for the plan's ports after the IIS site stopped:
// HTTPS on this server is turned on at the HTTPS binding's port and
// address, and the proxy takes the sites port when an HTTP binding of the
// site was on it. On failure it returns the message and whether a port
// stayed taken (port_busy) rather than something else failing.
func (e *Engine) iisTakePorts(ctx context.Context, d *IISDeps, p *iisimport.Plan, rec *iisSwitchRec, j *jobRun) (busy bool, msg string, err error) {
	deadline := time.Now().Add(e.imp.deps.PortWait)
	wait := func() bool {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(e.imp.deps.PortPoll):
			return true
		}
	}
	if hp := p.HTTPS; hp != nil {
		h := d.HTTPS
		if h == nil {
			return false, "HTTPS on this server isn't available in this NextServer.", errors.New("no HTTPS")
		}
		now := h.Settings(ctx)
		if rec.HTTPS == nil {
			rec.HTTPS = &iisHTTPSRec{Before: now}
			j.save()
		}
		switch {
		case now.Enabled && now.Listening && now.Port == hp.Port && (now.Address == hp.Address || now.Address == ""):
			// Already serving there.
		case now.Enabled && now.Listening:
			// Moving it could cut off what it serves now.
			return false, fmt.Sprintf("HTTPS on this server already listens on port %d%s, and this site's HTTPS binding is port %d%s. Change HTTPS on this server in Settings, Internet, then Try again.",
				now.Port, atAddr(now.Address), hp.Port, atAddr(hp.Address)), errors.New("https listens elsewhere")
		default:
			for {
				err := h.Enable(ctx, hp.Port, hp.Address)
				if err == nil {
					rec.HTTPS.Changed = true
					j.save()
					e.log.Info("HTTPS on this server turned on for an IIS import", "port", hp.Port, "address", hp.Address)
					break
				}
				if !wait() {
					return true, fmt.Sprintf("%s The IIS site stopped %d seconds ago. Try again, or Switch back.", sentence(stepErr(err), "The HTTPS port is still taken."),
						int(e.imp.deps.PortWait/time.Second)), err
				}
			}
		}
	}
	// The sites port, when one of the site's HTTP bindings was on it.
	port := e.ProxyPort()
	held := false
	for _, b := range p.Bindings {
		if b.Protocol == "http" && b.Port == port {
			held = true
		}
	}
	if !held {
		return false, "", nil
	}
	for {
		if pr := e.Proxy(); pr.Listening && pr.Port == port {
			return false, "", nil
		}
		if err := e.SetProxyPort(ctx, port); err == nil {
			e.log.Info("the sites port is free after the IIS site stopped", "port", port)
			return false, "", nil
		}
		if !wait() {
			holder := ""
			if d.HTTPS != nil {
				holder = d.HTTPS.Holder(ctx, e.o.ProxyHost, port)
			}
			if holder == "" {
				holder = fmt.Sprintf("Port %d is still in use", port)
				if h := proxy.PortHolder(port); h != "" {
					holder += " by " + h
				}
				holder += "."
			}
			return true, holder + " Try again, or Switch back.", errors.New("sites port taken")
		}
	}
}

// otherIISHTTPS reports whether another switched IIS import relies on
// HTTPS on this server.
func (e *Engine) otherIISHTTPS(id int64) bool {
	rows, err := e.st.ListImports(context.Background())
	if err != nil {
		return false
	}
	for _, r := range rows {
		if r.ID == id || r.Kind != ImportKindIIS || r.State == ImportImported || r.State == ImportFailed || r.State == ImportImporting {
			continue
		}
		if x, err := decodeImport(r); err == nil && x.iis != nil && x.iis.HTTPS != nil {
			return true
		}
	}
	return false
}

func atAddr(a string) string {
	if a == "" {
		return " on all addresses"
	}
	return " at " + a
}

// iisAttach attaches the import's domains and gives each its certificate
// from IIS; it returns the step's note (names left without one).
func (e *Engine) iisAttach(ctx context.Context, d *IISDeps, j *jobRun) (string, error) {
	x := j.x
	name := x.row.Site
	site, err := e.GetSite(ctx, name)
	if err != nil {
		return "", err
	}
	have := map[string]bool{}
	for _, dm := range site.Domains {
		have[dm] = true
	}
	var add []string
	for _, dm := range x.choices.Domains {
		if !have[dm] {
			add = append(add, dm)
		}
	}
	if len(add) > 0 {
		all := append(append([]string{}, site.Domains...), add...)
		if _, err := e.UpdateSite(ctx, name, UpdateSiteRequest{Domains: &all}); err != nil {
			return "", err
		}
		for _, dm := range add {
			if !containsString(x.sw.Domains, dm) {
				x.sw.Domains = append(x.sw.Domains, dm)
			}
		}
		j.save()
	}
	if x.iis.HTTPS == nil || d.HTTPS == nil {
		return "", nil
	}
	var notes []string
	for _, dm := range x.choices.Domains {
		if containsString(x.sw.IIS.Certificates, dm) {
			continue
		}
		tp, ok := certificateFor(*x.iis, dm, d.HTTPS)
		if !ok {
			notes = append(notes, dm+" has no certificate from IIS NextServer can use: choose one on the site's HTTPS settings.")
			continue
		}
		if err := d.HTTPS.SetStoreCertificate(ctx, name, dm, tp); err != nil {
			notes = append(notes, dm+": "+stepErr(err))
			continue
		}
		x.sw.IIS.Certificates = append(x.sw.IIS.Certificates, dm)
		j.save()
	}
	return strings.Join(notes, " "), nil
}

// iisChecks checks each domain at this server's own address: over HTTPS
// when it has a certificate and HTTPS listens, else over the sites port.
// With wait, a name that fails is checked again every CheckPoll until
// CheckWait.
func (e *Engine) iisChecks(ctx context.Context, x *importRec, wait bool) []checkRec {
	var h ImportHTTPS
	if d := e.imp.deps.IIS; d != nil {
		h = d.HTTPS
	}
	out := make([]checkRec, len(x.choices.Domains))
	var wg sync.WaitGroup
	for i, host := range x.choices.Domains {
		wg.Add(1)
		go func() {
			defer wg.Done()
			deadline := time.Now().Add(e.imp.deps.CheckWait)
			for {
				scheme, addr := "http", net.JoinHostPort(loopbackOr(e.o.ProxyHost), strconv.Itoa(e.ProxyPort()))
				if h != nil && x.sw.IIS != nil && containsString(x.sw.IIS.Certificates, host) {
					if s := h.Settings(ctx); s.Enabled && s.Listening {
						scheme, addr = "https", net.JoinHostPort(loopbackOr(s.Address), strconv.Itoa(s.Port))
					}
				}
				p := e.CheckIdentity(ctx, scheme, addr, host)
				r := checkRec{Hostname: host, OK: p == nil, CheckedAt: time.Now().UTC()}
				if p != nil {
					r.Code, r.Message, r.Details = p.Code, p.Message, p.Details
				}
				out[i] = r
				if p == nil || !wait || time.Now().After(deadline) || ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(e.imp.deps.CheckPoll):
				}
			}
		}()
	}
	wg.Wait()
	return out
}

func loopbackOr(a string) string {
	if a == "" || a == "0.0.0.0" || a == "::" {
		return "127.0.0.1"
	}
	return a
}

// Name problem codes of the check at this server's own address.
const (
	ProblemUnreachable   = "unreachable"
	ProblemNotNextServer = "not_nextserver"
)

// CheckIdentity fetches the identity path (SPEC section 16) for hostname
// from addr (host:port) over scheme, and reports nil when this NextServer
// answered. The TLS certificate is not verified: the answer's HMAC under
// a key that never leaves this process is the proof, and a name whose
// certificate is missing fails the handshake.
func (e *Engine) CheckIdentity(ctx context.Context, scheme, addr, hostname string) *NameProblem {
	token, want := e.IssueCheckToken()
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", addr)
		},
		// #nosec G402 -- identity is proven by the HMAC, not the certificate.
		TLSClientConfig:   &tls.Config{ServerName: hostname, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
		Proxy:             nil,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+hostname+proxy.IdentityPath+token, nil)
	if err != nil {
		return &NameProblem{Code: ProblemUnreachable, Message: "NextServer couldn't check " + hostname + ".", Details: err.Error()}
	}
	resp, err := client.Do(req)
	if err != nil {
		msg := fmt.Sprintf("Nothing answered for %s at %s.", hostname, addr)
		if scheme == "https" {
			msg = fmt.Sprintf("HTTPS for %s at %s didn't work. Check its certificate on the site's HTTPS settings.", hostname, addr)
		}
		return &NameProblem{Code: ProblemUnreachable, Message: msg, Details: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != want {
		return &NameProblem{Code: ProblemNotNextServer, Message: fmt.Sprintf("Something other than NextServer answered for %s at %s.", hostname, addr),
			Details: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	return nil
}

// ---- Switch back ----

func (e *Engine) runIISSwitchBack(ctx context.Context, id int64) {
	j, ok := e.loadJob(ctx, id)
	if !ok {
		return
	}
	x := j.x
	p := x.iis
	name := x.row.Site
	fail := func(code string, err error) { j.fail(ImportSwitchBackFailed, code, stepErr(err), err) }
	d, err := e.iisDeps()
	if err != nil {
		j.begin(firstPending(x, iisSwitchBackSteps))
		fail(ImportErrStep, err)
		return
	}
	rec := x.sw.IIS
	if rec == nil {
		rec = &iisSwitchRec{}
		x.sw.IIS = rec
	}

	if !x.stepDone("domains") {
		j.begin("domains")
		if err := e.switchBackDomains(ctx, j); err != nil {
			fail(ImportErrStep, err)
			return
		}
		rec.Certificates = nil
		j.done("domains", "")
	}

	// https: the settings as they were, unless another switched IIS import
	// uses HTTPS on this server.
	if !x.stepDone("https") {
		j.begin("https")
		switch {
		case rec.HTTPS == nil || !rec.HTTPS.Changed:
			j.skip("https", "")
		case d.HTTPS == nil:
			fail(ImportErrStep, errf(CodeInvalidState, "HTTPS on this server isn't available, so its settings can't be put back."))
			return
		case e.otherIISHTTPS(x.row.ID):
			rec.HTTPS.Changed = false
			j.done("https", "HTTPS on this server stays on: another site imported from IIS uses it.")
		default:
			if err := d.HTTPS.Restore(ctx, rec.HTTPS.Before); err != nil {
				fail(ImportErrStep, err)
				return
			}
			rec.HTTPS.Changed = false
			j.done("https", "")
		}
	}

	// start_iis: the IIS site starts again (when it ran) and serverAutoStart
	// is restored.
	if !x.stepDone("start_iis") {
		j.begin("start_iis")
		if s := rec.Site; s != nil && (s.Stopped || s.AutoStartSet) {
			if s.Stopped && strings.EqualFold(s.State, "Started") {
				port, listening := e.ProxyPort(), e.Proxy().Listening
				for _, b := range p.Bindings {
					if b.Protocol == "http" && b.Port == port && listening {
						fail(ImportErrStep, errf(CodeInvalidState, fmt.Sprintf(
							"The IIS site %s needs port %d, which NextServer's sites now use. Change NextServer's sites port in Settings, then try again.", p.Site, port)))
						return
					}
				}
				if _, err := e.appcmd(ctx, d, "start", "site", iisimport.SiteArg(p.Site)); err != nil {
					fail(ImportErrStep, err)
					return
				}
			}
			s.Stopped = false
			j.save()
			if s.AutoStartSet {
				if _, err := e.appcmd(ctx, d, "set", "site", iisimport.SiteArg(p.Site), "/serverAutoStart:true"); err != nil {
					fail(ImportErrStep, err)
					return
				}
				s.AutoStartSet = false
				j.save()
			}
			e.log.Info("started an IIS site again", "iisSite", p.Site)
		}
		j.done("start_iis", "")
	}

	// start_pm2: restarted when it ran, and PM2's list saved.
	if !x.stepDone("start_pm2") {
		j.begin("start_pm2")
		if a := rec.PM2; a == nil || !a.Stopped {
			j.skip("start_pm2", "")
		} else {
			if a.WasOnline {
				if _, err := e.pm2(ctx, d, a, "restart", a.Name); err != nil {
					fail(ImportErrStep, err)
					return
				}
				if _, err := e.pm2(ctx, d, a, "save"); err != nil {
					fail(ImportErrStep, err)
					return
				}
			}
			a.Stopped = false
			j.save()
			e.log.Info("started a PM2 app again", "app", a.Name)
			j.done("start_pm2", "")
		}
	}
	x.sw = switchRec{}
	j.finish(ImportImported)
	e.log.Info("switched back to IIS", "site", name, "import", id)
}
