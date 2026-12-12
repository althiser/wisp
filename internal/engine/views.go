//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"nextserver/internal/deploy"
	"nextserver/internal/detect"
	"nextserver/internal/dotenv"
	"nextserver/internal/source"
	"nextserver/internal/store"
	"nextserver/internal/supervisor"
)

// siteMeta is the engine's part of the site row (store.Site.Meta).
type siteMeta struct {
	Pending *pendingMeta `json:"pending,omitempty"`
	// AutoSeen is the branch head auto-deploy last acted on (deployed, or
	// found already deployed): a different head starts a deploy.
	AutoSeen string `json:"autoSeen,omitempty"`
	// Alert is a failed automatic deploy, until a deploy succeeds.
	Alert *alertMeta `json:"alert,omitempty"`
	// EnvChecked is set once the project's files were read (at creation or
	// a deploy's fetch): EnvExample is its example file (nil if none),
	// EnvNeeded the names of it the site must set itself, EnvFiles its real
	// env files (folder sources; names only).
	EnvChecked bool               `json:"envChecked,omitempty"`
	EnvExample *detect.EnvExample `json:"envExample,omitempty"`
	EnvNeeded  []string           `json:"envNeeded,omitempty"`
	EnvFiles   []detect.EnvFile   `json:"envFiles,omitempty"`
	// Asked are EnvExample names the app printed before it stopped in the
	// last failed deploy (cleared by a successful one).
	Asked []string `json:"asked,omitempty"`
	// EnvHidden are EnvExample names the user hid on the environment page
	// (PUT /api/sites/{name}/env/hidden). Names no longer in the example
	// file are dropped when it is read again; a name given a value is
	// dropped then.
	EnvHidden []string `json:"envHidden,omitempty"`
	// Redis is why the project needs Redis (detect.Result.Redis), read with
	// the example file; "" if it does not.
	Redis string `json:"redis,omitempty"`
	// Suggested is the GitHub repo a folder site imported from Docker was
	// cloned from, offered on the site page as a link for automatic
	// deploys (Site.SuggestedRepo).
	Suggested *suggestedRepo `json:"suggested,omitempty"`
}

type suggestedRepo struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch,omitempty"`
}

type alertMeta struct {
	DeployID int64          `json:"deployId"`
	Number   int64          `json:"number"`
	Step     string         `json:"step,omitempty"`
	Message  string         `json:"message"`
	Commit   *source.Commit `json:"commit,omitempty"`
	At       time.Time      `json:"at"`
}

type pendingMeta struct {
	Action  string    `json:"action"`
	Reasons []string  `json:"reasons"`
	Since   time.Time `json:"since"`
}

func parseSiteMeta(s string) siteMeta {
	var m siteMeta
	if s != "" {
		json.Unmarshal([]byte(s), &m)
	}
	return m
}

func (m siteMeta) encode() string {
	if m.Pending == nil && m.AutoSeen == "" && m.Alert == nil && !m.EnvChecked && len(m.EnvHidden) == 0 && m.Suggested == nil {
		return ""
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// addPending merges a pending change (rebuild outranks restart).
func (m *siteMeta) addPending(action, reason string) {
	now := time.Now().UTC()
	if m.Pending == nil {
		m.Pending = &pendingMeta{Action: action, Reasons: []string{reason}, Since: now}
		return
	}
	if action == "rebuild" {
		m.Pending.Action = "rebuild"
	}
	found := false
	for _, r := range m.Pending.Reasons {
		found = found || r == reason
	}
	if !found {
		m.Pending.Reasons = append(m.Pending.Reasons, reason)
	}
	m.Pending.Since = now
}

func idStr(id int64) string { return strconv.FormatInt(id, 10) }

func parseID(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0
}

func commitView(c *source.Commit) *Commit {
	if c == nil {
		return nil
	}
	return &Commit{SHA: c.SHA, Message: c.Message, Author: c.Author, CommittedAt: T(c.CommittedAt)}
}

func sourceView(s store.Site) SourceRef {
	if s.SourceKind == store.SourceLocal {
		return SourceRef{Kind: "folder", Path: s.SourceLocation}
	}
	return SourceRef{Kind: "github", URL: "https://github.com/" + s.SourceLocation, Branch: s.SourceBranch, TagPattern: s.TagPattern}
}

func deploySourceView(si deploy.SourceInfo) SourceRef {
	if si.Kind == source.KindFolder {
		return SourceRef{Kind: "folder", Path: si.Path, WithCommit: true}
	}
	return SourceRef{Kind: "github", URL: si.URL, Branch: si.Branch, Tag: si.Tag, WithCommit: true, Commit: commitView(si.Commit)}
}

func configView(s store.Site) Config {
	c := Config{
		RootDir:        nullStr(s.RootDir),
		InstallCommand: nullStr(s.Commands.Install),
		BuildCommand:   nullStr(s.Commands.Build),
		StartCommand:   nullStr(s.Commands.Start),
		ReleaseCommand: nullStr(s.Commands.Release),
		ReleaseFolder:  releaseFolderView(s.Commands.ReleaseDir),
		NodeVersion:    nullStr(s.NodeVersion),
		HealthPath:     s.HealthPath,

		BackgroundProcesses: backgroundView(s),
		AutoDeploy:          (s.SourceKind == store.SourceGitHub || (s.SourceKind == store.SourceLocal && !s.ServesLive())) && s.AutoDeploy,
		CopyAllFiles:        s.CopyAllFiles,
		LegacyOpenSSL:       s.LegacyOpenSSL,
		Standalone:          s.Standalone,
		LiveFolder:          s.ServesLive(),
	}
	if s.Type == store.SiteStatic {
		c.OutputDir, c.StartCommand = nullStr(s.OutputDir), nil
	}
	if c.HealthPath == "" {
		c.HealthPath = "/"
	}
	return c
}

// releaseFolderView is config.releaseFolder: nil automatic, "." the top
// folder, else the folder (the store form).
func releaseFolderView(rd string) *string {
	if rd == "" {
		return nil
	}
	return &rd
}

func deployStatus(s store.DeployStatus) string {
	if s == store.DeployCanceled {
		return "cancelled"
	}
	return string(s)
}

func triggerView(t store.DeployTrigger) string {
	if t == store.TriggerAuto {
		return "push"
	}
	return string(t)
}

func (e *Engine) siteName(id int64) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.names[id]
}

// deployView converts a deploy row (and its live meta) to the API object.
func (e *Engine) deployView(d store.Deploy, m deploy.Meta) Deploy {
	out := Deploy{
		ID: idStr(d.ID), Site: e.siteName(d.SiteID), Number: d.Number, Trigger: triggerView(d.Trigger),
		Status: deployStatus(d.Status), Source: deploySourceView(m.Source),
		CreatedAt: T(d.CreatedAt), StartedAt: T(d.StartedAt), FinishedAt: T(d.FinishedAt), Steps: []DeployStep{},
	}
	if d.ReleaseID != 0 {
		r := idStr(d.ReleaseID)
		out.ReleaseID = &r
	}
	if m.RollbackOf != nil {
		out.RollbackOf = &RollbackOf{ReleaseID: idStr(m.RollbackOf.ReleaseID), Number: m.RollbackOf.Number}
	}
	if d.Status == store.DeployQueued {
		if p := e.dep.QueuePosition(d.ID); p > 0 {
			out.QueuePosition = &p
		}
	}
	if !d.StartedAt.IsZero() && !d.FinishedAt.IsZero() {
		ms := d.FinishedAt.Sub(d.StartedAt).Milliseconds()
		out.DurationMs = &ms
	}
	for _, s := range m.Steps {
		st := DeployStep{Name: s.Name, Status: string(s.Status), StartedAt: T(s.StartedAt), FinishedAt: T(s.FinishedAt), Detail: nullStr(s.Detail)}
		if !s.StartedAt.IsZero() && !s.FinishedAt.IsZero() {
			ms := s.FinishedAt.Sub(s.StartedAt).Milliseconds()
			st.DurationMs = &ms
		}
		out.Steps = append(out.Steps, st)
	}
	if m.Error != nil && d.Status == store.DeployFailed {
		out.Error = &DeployError{Code: m.Error.Code, Step: m.Error.Step, Message: m.Error.Message, Output: append([]string{}, m.Error.Output...)}
		if u := m.Error.Unreachable; u != nil {
			uc := *u
			out.Error.Unreachable = &uc
		}
		if p := m.Error.MissingPath; p != nil {
			pc := *p
			out.Error.MissingPath = &pc
		}
		if n := m.Error.NativeBuild; n != nil {
			nc := *n
			nc.Packages = append([]string{}, n.Packages...)
			out.Error.NativeBuild = &nc
		}
		if f := m.Error.CommandFix; f != nil {
			fc := *f
			out.Error.CommandFix = &fc
		}
		out.Error.Suggestions = append([]deploy.Suggestion{}, m.Error.Suggestions...)
	}
	if st := m.Stall; st != nil {
		sc := *st
		sc.Lines = append([]string{}, st.Lines...)
		out.Stall = &sc
	}
	if d.Trigger == store.TriggerImport {
		out.ImportID = e.deployImport(out.Site)
	}
	if r := m.ResumedFrom; r != nil {
		out.ResumedFrom = &DeployRef{ID: idStr(r.DeployID), Number: r.Number}
	}
	out.Retry = e.retryView(d, m)
	return out
}

// crashSuggestions adds suggestions (SPEC 21) to the crash of the site and
// of each process, read from the process's last output.
func (e *Engine) crashSuggestions(ctx context.Context, s store.Site, snap supervisor.State, out *Site) {
	var eps []deploy.Endpoint
	read := false
	suggest := func(c *Crash, output []string) {
		if c == nil || len(output) == 0 {
			return
		}
		if !read {
			read = true
			vars := map[string]string{}
			if supplied, err := (envSource{e}).SuppliedEnv(ctx, s, false); err == nil {
				for k, v := range supplied {
					vars[k] = v
				}
			}
			if own, err := (envSource{e}).SiteVars(ctx, s); err == nil {
				for k, v := range own {
					vars[k] = v
				}
			}
			eps = deploy.Endpoints(vars)
		}
		c.Suggestions = deploy.Suggest(deploy.SuggestInput{Output: output, Endpoints: eps,
			ReleasesDir: e.layout.ReleasesDir(s.Name), BuildCommand: s.Commands.Build})
	}
	if snap.Crash != nil {
		suggest(out.Crash, snap.Crash.Output)
	}
	for i := range out.Processes {
		p := &out.Processes[i]
		if p.Crash == nil {
			continue
		}
		if p.Kind == KindWeb && snap.Crash != nil {
			suggest(p.Crash, snap.Crash.Output)
			continue
		}
		for _, b := range snap.Background {
			if b.Name == p.Name && b.Crash != nil {
				suggest(p.Crash, b.Crash.Output)
			}
		}
	}
}

// deployImport is the ID of the import record of site, which a deploy
// with trigger import is part of; nil when the record is gone.
func (e *Engine) deployImport(site string) *string {
	if site == "" {
		return nil
	}
	x, err := e.importOfSite(context.Background(), site)
	if err != nil || x == nil {
		return nil
	}
	id := x.view().ID
	return &id
}

// retryView is a deploy's "retry": set when it is the site's latest deploy
// and failed or was cancelled (not a rollback).
func (e *Engine) retryView(d store.Deploy, m deploy.Meta) *DeployRetry {
	if (d.Status != store.DeployFailed && d.Status != store.DeployCanceled) || d.Trigger == store.TriggerRollback {
		return nil
	}
	ctx := context.Background()
	latest, err := e.st.ListDeploys(ctx, d.SiteID, 1)
	if err != nil || len(latest) == 0 || latest[0].ID != d.ID {
		return nil
	}
	out := &DeployRetry{}
	if step, _, ok := e.dep.Resumable(ctx, d, m); ok {
		if step != deploy.StepRelease {
			step = deploy.StepStart
		}
		out.ResumeStep = &step
	}
	return out
}

func (e *Engine) summary(d store.Deploy, m deploy.Meta) *DeploySummary {
	v := e.deployView(d, m)
	s := &DeploySummary{ID: v.ID, Number: v.Number, Status: v.Status, Trigger: v.Trigger, QueuePosition: v.QueuePosition,
		StartedAt: v.StartedAt, FinishedAt: v.FinishedAt}
	if r := m.Running(); r != "" {
		s.Step = &r
	}
	if m.Error != nil && d.Status == store.DeployFailed && m.Error.Step != "" {
		f := m.Error.Step
		s.FailedStep = &f
	}
	return s
}

// liveDeploy returns the deploy with live meta (from the deployer if it is
// running, else the row).
func (e *Engine) liveDeploy(d store.Deploy) (store.Deploy, deploy.Meta) {
	if ld, lm, ok := e.dep.Live(d.ID); ok {
		return ld, lm
	}
	return d, deploy.ParseMeta(d.Meta)
}

// siteView builds the site object.
func (e *Engine) siteView(ctx context.Context, s store.Site) (Site, error) {
	out := Site{
		Name: s.Name, Type: string(s.Type), Source: sourceView(s), Workspace: s.Workspace, Config: configView(s),
		LocalURL: e.localURL(s.Name), Domains: []string{}, CreatedAt: T(s.CreatedAt),
	}
	ds, err := e.st.ListDomains(ctx, s.ID)
	if err != nil {
		return Site{}, err
	}
	for _, d := range ds {
		out.Domains = append(out.Domains, d.Hostname)
	}
	if l, err := e.st.GetSiteLabel(ctx, s.ID); err == nil {
		out.DisplayName, out.Group = l.DisplayName, l.Group
	}
	out.Redirects = []SiteRedirect{}
	if rs, err := e.st.ListSiteRedirects(ctx, s.ID); err == nil {
		for _, r := range rs {
			out.Redirects = append(out.Redirects, SiteRedirect{
				ID: r.ID, Host: r.Host, From: r.From, To: r.To, Status: r.Status,
			})
		}
	}
	snap, err := e.sup.Snapshot(s.Name)
	if err != nil {
		snap = supervisor.State{Status: supervisor.StatusStopped, ChangedAt: s.UpdatedAt}
	}
	out.State, out.StateChangedAt, out.Serving = string(snap.Status), T(snap.ChangedAt), snap.Serving
	if p := snap.Process; p != nil {
		out.Process = &Process{PID: p.PID, Port: p.Port, StartedAt: T(p.StartedAt), MemoryBytes: p.MemoryBytes, CPUPercent: p.CPUPercent, Restarts: p.Restarts}
	}
	if c := snap.Crash; c != nil {
		out.Crash = &Crash{ExitCode: c.ExitCode, At: T(c.At), Count: c.Count, RetryAt: T(c.RetryAt)}
	}
	out.Processes, out.Warning = processesView(s, snap)
	e.crashSuggestions(ctx, s, snap, &out)
	if ad, am, ok := e.dep.Active(s.ID); ok {
		out.ActiveDeploy = e.summary(ad, am)
		out.State = StateDeploying
		if ad.CreatedAt.After(out.StateChangedAt.Time) {
			out.StateChangedAt = T(ad.CreatedAt)
		}
	}
	deps, err := e.st.ListDeploys(ctx, s.ID, 5)
	if err != nil {
		return Site{}, err
	}
	for _, d := range deps {
		if d.Status == store.DeploySucceeded || d.Status == store.DeployFailed || d.Status == store.DeployCanceled {
			out.LastDeploy = e.summary(d, deploy.ParseMeta(d.Meta))
			break
		}
	}
	if s.CurrentReleaseID != 0 {
		if r, err := e.st.GetRelease(ctx, s.CurrentReleaseID); err == nil {
			rm := deploy.ParseReleaseMeta(r.Meta)
			out.Release = &ReleaseRef{ID: idStr(r.ID), Number: rm.Number, Commit: commitView(rm.Source.Commit), CreatedAt: T(r.CreatedAt),
				StandaloneBuilt: rm.Standalone != "", LiveFolder: nullStr(rm.Live)}
		} else if !errors.Is(err, store.ErrNotFound) {
			return Site{}, err
		}
	}
	sm := parseSiteMeta(s.Meta)
	if pm := sm.Pending; pm != nil {
		out.Pending = &Pending{Action: pm.Action, Reasons: append([]string{}, pm.Reasons...)}
	}
	if a := sm.Alert; a != nil {
		out.Alert = &SiteAlert{Code: AlertAutoDeployFailed, DeployID: idStr(a.DeployID), Number: a.Number, Step: nullStr(a.Step),
			Message: a.Message, Commit: commitView(a.Commit), At: T(a.At)}
	}
	out.AutoDeploy = e.autoDeployView(s)
	out.EnvFiles = []EnvFileInfo{}
	vars, err := e.st.ListEnvVars(ctx, s.ID)
	if err != nil {
		return Site{}, err
	}
	have := map[string]bool{}
	ownRedis := false
	for _, v := range vars {
		have[strings.ToUpper(v.Key)] = true
		ownRedis = ownRedis || v.Key == detect.RedisEnvKey
	}
	out.Redis = e.siteRedis(ctx, s, sm, ownRedis)
	out.Import = e.siteImport(ctx, s.Name)
	out.CommandChecks = e.siteCommandChecks(ctx, s)
	if g := sm.Suggested; g != nil && s.SourceKind == store.SourceLocal {
		out.SuggestedRepo = &RepoLink{Repo: g.Repo, Branch: nullStr(g.Branch)}
	}
	if sm.EnvExample != nil || len(sm.EnvFiles) > 0 {
		if x := sm.EnvExample; x != nil {
			out.ProjectEnv = projectEnvView(x, sm, have, e.supplies(ctx, s.ID))
		}
		if s.SourceKind == store.SourceLocal {
			for _, f := range sm.EnvFiles {
				n := 0
				for _, k := range f.Keys {
					if !have[strings.ToUpper(k)] && !detect.ProvidedEnv(k) {
						n++
					}
				}
				if n > 0 {
					out.EnvFiles = append(out.EnvFiles, EnvFileInfo{File: f.Name, Folder: nullStr(f.Folder), Names: n})
				}
			}
		}
	}
	return out, nil
}

// supplied says which optional variables NextServer supplies to a site.
type supplied struct {
	managedDB bool // DATABASE_URL: the site has a managed database
	redis     bool // REDIS_URL: the site's Redis is on
}

func (e *Engine) supplies(ctx context.Context, siteID int64) supplied {
	var out supplied
	if _, err := e.st.GetSiteDatabase(ctx, siteID); err == nil {
		out.managedDB = true
	}
	out.redis = e.redisOn(ctx, siteID)
	return out
}

// projectEnvView is the example file with what the site has for each
// variable (have: upper-case names the site has a value for).
func projectEnvView(x *detect.EnvExample, sm siteMeta, have map[string]bool, sup supplied) *ProjectEnv {
	asked, hidden := map[string]bool{}, map[string]bool{}
	for _, k := range sm.Asked {
		asked[k] = true
	}
	for _, k := range sm.EnvHidden {
		hidden[k] = true
	}
	lines := func(in []dotenv.ExampleLine) []EnvLine {
		out := make([]EnvLine, 0, len(in))
		for _, l := range in {
			v := EnvLine{Kind: l.Kind, Text: l.Text, Name: l.Name, Example: l.Example, Comment: l.Comment}
			if l.Kind == dotenv.LineVariable {
				v.Provided = providedEnv(l.Name, sup)
				v.Set = have[strings.ToUpper(l.Name)]
				v.Asked = asked[l.Name] && !v.Provided
				v.Hidden = hidden[l.Name] && !v.Set && !v.Provided
			}
			out = append(out, v)
		}
		return out
	}
	out := &ProjectEnv{File: x.File, Lines: lines(x.Lines), Others: []ProjectEnvSection{}}
	for _, o := range x.Others {
		out.Others = append(out.Others, ProjectEnvSection{File: o.File, Lines: lines(o.Lines)})
	}
	return out
}

// providedEnv reports whether NextServer supplies k for the site, so the
// environment page shows it read-only and it is never missing.
func providedEnv(k string, sup supplied) bool {
	return detect.ProvidedEnv(k) || (sup.managedDB && strings.EqualFold(k, "DATABASE_URL")) ||
		(sup.redis && strings.EqualFold(k, detect.RedisEnvKey))
}

// keepNames returns the names of names that are in keep, in order (nil
// when none are).
func keepNames(names, keep []string) []string {
	in := map[string]bool{}
	for _, k := range keep {
		in[k] = true
	}
	var out []string
	for _, k := range names {
		if in[k] {
			out = append(out, k)
		}
	}
	return out
}

func (e *Engine) localURL(name string) string {
	port := e.ProxyPort()
	if port == 80 || port == 0 {
		return "http://" + name + ".localhost"
	}
	return "http://" + name + ".localhost:" + strconv.Itoa(port)
}

// publishSite sends a site event (runs on the notifier).
func (e *Engine) publishSite(name string) {
	ctx := context.Background()
	s, err := e.st.GetSiteByName(ctx, name)
	if err != nil {
		return // deleted meanwhile
	}
	v, err := e.siteView(ctx, s)
	if err != nil {
		e.log.Warn("build site event", "site", name, "err", err)
		return
	}
	e.bus.publish(Event{Kind: EventSite, Site: &v})
}

// publishDeploy sends a deploy event and refreshes the site (runs on the
// notifier).
func (e *Engine) publishDeploy(d store.Deploy, m deploy.Meta) {
	v := e.deployView(d, m)
	e.bus.publish(Event{Kind: EventDeploy, Deploy: &v})
	if name := e.siteName(d.SiteID); name != "" {
		e.notify.siteChanged(name, e.publishSite)
	}
}

// deployFinished clears pending changes a successful deploy made live,
// records the commit auto-deploy has now seen, raises or clears the
// failed-auto-deploy alert, and lets the poller look at the branch again
// (commits that arrived during the deploy).
func (e *Engine) deployFinished(d store.Deploy, m deploy.Meta) {
	ctx := context.Background()
	name := e.siteName(d.SiteID)
	if name == "" {
		return
	}
	unlock := e.lockSite(name)
	s, err := e.st.GetSite(ctx, d.SiteID)
	if err != nil {
		unlock()
		return
	}
	sm := parseSiteMeta(s.Meta)
	before := sm.encode()
	if d.Status == store.DeploySucceeded {
		if sm.Pending != nil && !sm.Pending.Since.After(m.BuildStartedAt) {
			sm.Pending = nil
		}
		sm.Alert = nil
	}
	if s.SourceKind == store.SourceGitHub && d.CommitSHA != "" {
		switch {
		case d.Trigger == store.TriggerManual && s.TagPattern != "":
			// A site following tags remembers the newest matching tag it
			// saw: a chosen older tag must not make it deploy the newest
			// one again at once.
		case d.Trigger == store.TriggerCreate, d.Trigger == store.TriggerImport, d.Trigger == store.TriggerManual, d.Trigger == store.TriggerAuto:
			sm.AutoSeen = d.CommitSHA
		}
	}
	if m.EnvChecked {
		sm.EnvChecked, sm.EnvExample, sm.EnvNeeded, sm.EnvFiles = true, m.EnvExample, m.EnvNeeded, m.EnvFiles
		sm.Redis = m.Redis
		sm.EnvHidden = keepNames(sm.EnvHidden, sm.EnvExample.Names())
	}
	switch {
	case d.Status == store.DeploySucceeded:
		sm.Asked = nil
	case d.Status == store.DeployFailed && m.Error != nil && len(m.Error.Output) > 0:
		var names []string
		for _, k := range sm.EnvExample.Names() {
			if !detect.ProvidedEnv(k) {
				names = append(names, k)
			}
		}
		sm.Asked = deploy.NamesIn(names, m.Error.Output)
	}
	if d.Trigger == store.TriggerAuto && d.Status == store.DeployFailed {
		a := &alertMeta{DeployID: d.ID, Number: d.Number, Message: d.Error, At: d.FinishedAt.UTC()}
		if m.Error != nil {
			a.Step, a.Message = m.Error.Step, m.Error.Message
		}
		if m.Source.Commit != nil {
			c := *m.Source.Commit
			a.Commit = &c
		}
		sm.Alert = a
		e.log.Warn("automatic deploy failed; the previous version keeps running", "site", name, "deploy", d.Number, "step", a.Step)
	}
	if after := sm.encode(); after != before {
		e.st.SetSiteMeta(ctx, s.ID, after)
	}
	unlock()
	e.notify.siteChanged(name, e.publishSite)
	if e.poll != nil {
		e.poll.kickSite(s.ID)
	}
	if e.fwatch != nil {
		e.fwatch.kickSite(s.ID)
	}
}
