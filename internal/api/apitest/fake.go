package apitest

import (
	"context"
	"crypto/sha1"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"nextserver/internal/api"
)

// Options tune the fake's timing. Zero values take the defaults.
type Options struct {
	StepDelay  time.Duration // per deploy step; default 1.5 s
	LogEvery   time.Duration // app log line per running site; default 2 s; <0 disables
	StatsEvery time.Duration // stats event; default 5 s; <0 disables
	Version    string        // default "0.1.0-dev"
	// NoSeed starts with no sites.
	NoSeed bool
	// GitHubApproveAfter, if set, approves a GitHub device sign-in by itself
	// after that long (the dev UI); otherwise ApproveGitHubSignIn does.
	GitHubApproveAfter time.Duration
}

// Fake is an in-memory api.Backend. It is safe for concurrent use.
type Fake struct {
	opts Options

	mu       sync.Mutex
	sites    map[string]*fsite
	deploys  map[string]*fdeploy
	settings api.Settings
	started  time.Time
	nextID   int

	pg  api.Postgres
	dbs map[string]*fdb // by site; kept after a site delete unless dropped

	redis map[string]*api.Redis // by site; nil until first used

	bk            map[string]*fbackups // by site
	bkSettings    *api.BackupSettings
	signins       map[string]string // server -> username
	bkPasswordSet bool

	cf *fcf // nil until first used
	gh *fgh // nil until first used

	imp *fimports // nil until first used

	https *fhttps // nil until first used (https.go)

	reqs *freqs // nil until first used (requirements.go)

	eventSubs  map[int]api.EventSink
	logSubs    map[int]logSub
	deploySubs map[int]deploySub
	nextSub    int

	stop chan struct{}
	wg   sync.WaitGroup
}

type logSub struct {
	site string
	sink api.LogSink
}

type deploySub struct {
	id   string
	sink api.DeploySink
}

type envVal struct {
	value   string
	updated time.Time
}

type fsite struct {
	site        api.Site
	env         map[string]envVal
	releases    []api.Release // oldest first
	logs        []api.LogLine
	deployCount int
	userStopped bool
}

type fdeploy struct {
	d     api.Deploy
	lines []api.LogLine
	fail  bool
}

var _ api.Backend = (*Fake)(nil)

// New returns a seeded fake and starts its background tickers. Call Close.
func New(opts Options) *Fake {
	if opts.StepDelay <= 0 {
		opts.StepDelay = 1500 * time.Millisecond
	}
	if opts.LogEvery == 0 {
		opts.LogEvery = 2 * time.Second
	}
	if opts.StatsEvery == 0 {
		opts.StatsEvery = 5 * time.Second
	}
	if opts.Version == "" {
		opts.Version = "0.1.0-dev"
	}
	f := &Fake{
		opts:       opts,
		sites:      map[string]*fsite{},
		deploys:    map[string]*fdeploy{},
		settings:   api.Settings{ProxyPort: 80, AdminPort: 7080, Logs: api.LogSettings{MaxFileMB: 10, KeepFiles: 5}},
		started:    time.Now(),
		eventSubs:  map[int]api.EventSink{},
		logSubs:    map[int]logSub{},
		deploySubs: map[int]deploySub{},
		stop:       make(chan struct{}),
		dbs:        map[string]*fdb{},
		pg:         api.Postgres{State: "off", Defaults: api.PostgresDefaults{DataDir: `C:\NextServer\pgdata`, Port: 5433}},
	}
	if !opts.NoSeed {
		f.seed()
	}
	f.wg.Add(1)
	go f.ticker()
	return f
}

// Close stops background work (running deploys freeze where they are).
func (f *Fake) Close() {
	select {
	case <-f.stop:
	default:
		close(f.stop)
	}
	f.wg.Wait()
}

// Subscribers returns the number of live event, log and deploy
// subscriptions (tests use it to check that streams clean up).
func (f *Fake) Subscribers() (events, logs, deploys int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.eventSubs), len(f.logSubs), len(f.deploySubs)
}

// EmitLog appends an app log line to a site and feeds log subscribers.
func (f *Fake) EmitLog(site, stream, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sites[site]; ok {
		f.appendLogLocked(s, api.LogLine{Time: api.T(time.Now()), Stream: stream, Text: text})
	}
}

// SetSiteState forces a site's state (tests).
func (f *Fake) SetSiteState(name, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sites[name]; ok {
		f.setStateLocked(s, state)
		f.emitSiteLocked(s)
	}
}

// ---- helpers ---------------------------------------------------------------

func ptr[T any](v T) *T { return &v }

func (f *Fake) id() string {
	f.nextID++
	return fmt.Sprintf("01JFAKE%012d", f.nextID)
}

func (f *Fake) localURL(name string) string {
	if f.settings.ProxyPort == 80 {
		return "http://" + name + ".localhost"
	}
	return fmt.Sprintf("http://%s.localhost:%d", name, f.settings.ProxyPort)
}

func cloneSite(s api.Site) api.Site {
	s.Domains = slices.Clone(s.Domains)
	return s
}

func cloneDeploy(d api.Deploy) api.Deploy {
	d.Steps = slices.Clone(d.Steps)
	return d
}

func summary(d api.Deploy) *api.DeploySummary {
	sum := &api.DeploySummary{ID: d.ID, Number: d.Number, Status: d.Status, Trigger: d.Trigger,
		QueuePosition: d.QueuePosition, StartedAt: d.StartedAt, FinishedAt: d.FinishedAt}
	for _, st := range d.Steps {
		if st.Status == api.StepRunning {
			sum.Step = ptr(st.Name)
		}
		if st.Status == api.StepFailed {
			sum.FailedStep = ptr(st.Name)
		}
	}
	return sum
}

func (f *Fake) setStateLocked(s *fsite, state string) {
	if s.site.State != state {
		s.site.State = state
		s.site.StateChangedAt = api.T(time.Now())
	}
}

func (f *Fake) emitLocked(name string, data any) {
	for _, sink := range f.eventSubs {
		sink.Send(name, data)
	}
}

func (f *Fake) emitSiteLocked(s *fsite) { f.emitLocked(api.EventSite, cloneSite(s.site)) }

func (f *Fake) emitDeployLocked(d *fdeploy) {
	snap := cloneDeploy(d.d)
	f.emitLocked(api.EventDeploy, snap)
	for _, sub := range f.deploySubs {
		if sub.id == d.d.ID {
			sub.sink.Deploy(snap)
		}
	}
}

func (f *Fake) appendLogLocked(s *fsite, l api.LogLine) {
	s.logs = append(s.logs, l)
	if len(s.logs) > 20000 {
		s.logs = slices.Clone(s.logs[len(s.logs)-10000:])
	}
	for _, sub := range f.logSubs {
		if sub.site == s.site.Name {
			sub.sink.Lines(l)
		}
	}
}

func (f *Fake) deployLineLocked(d *fdeploy, stream, text string) {
	l := api.LogLine{Time: api.T(time.Now()), Stream: stream, Text: text}
	d.lines = append(d.lines, l)
	for _, sub := range f.deploySubs {
		if sub.id == d.d.ID {
			sub.sink.Lines(l)
		}
	}
}

func (f *Fake) site(name string) (*fsite, error) {
	s, ok := f.sites[name]
	if !ok {
		return nil, api.ErrSiteNotFound()
	}
	return s, nil
}

func (f *Fake) deploy(name, id string) (*fdeploy, error) {
	if _, err := f.site(name); err != nil {
		return nil, err
	}
	d, ok := f.deploys[id]
	if !ok || d.d.Site != name {
		return nil, api.ErrNotFound("There's no deploy with that ID.")
	}
	return d, nil
}

// ---- seed ------------------------------------------------------------------

func (f *Fake) seed() {
	now := time.Now()
	commit := func(sha, msg string, ago time.Duration) *api.Commit {
		return &api.Commit{SHA: sha, Message: msg, Author: "Ana", CommittedAt: api.T(now.Add(-ago))}
	}
	nextCfg := api.SiteConfig{InstallCommand: "pnpm install --frozen-lockfile", BuildCommand: ptr("pnpm run build"),
		StartCommand: ptr("next start"), NodeVersion: "22", HealthPath: "/"}
	nodeCfg := api.SiteConfig{InstallCommand: "npm ci", StartCommand: ptr("node server.js"), NodeVersion: "20", HealthPath: "/health"}
	staticCfg := api.SiteConfig{InstallCommand: "npm ci", BuildCommand: ptr("npm run build"), OutputDir: ptr("dist"), NodeVersion: "22", HealthPath: "/"}

	add := func(name, typ string, src api.Source, cfg api.SiteConfig, domains []string, created time.Duration) *fsite {
		s := &fsite{env: map[string]envVal{}, site: api.Site{
			Name: name, Type: typ, State: api.StateStopped, StateChangedAt: api.T(now.Add(-time.Hour)),
			LocalURL: f.localURL(name), Domains: domains, Source: src, Config: cfg, CreatedAt: api.T(now.Add(-created)),
			Redis: api.SiteRedis{State: "off"},
		}}
		s.site.Config.AutoDeploy = src.Kind == api.KindGitHub
		syncAutoDeploy(&s.site)
		f.sites[name] = s
		return s
	}
	// finished adds a finished deploy to history.
	finished := func(s *fsite, trig, status string, c *api.Commit, ago time.Duration, failStep string) *fdeploy {
		s.deployCount++
		d := f.newDeployLocked(s, trig, c)
		d.d.CreatedAt = api.T(now.Add(-ago))
		d.d.StartedAt = d.d.CreatedAt
		d.d.FinishedAt = api.T(now.Add(-ago + 95*time.Second))
		d.d.DurationMs = ptr(int64(95000))
		d.d.Status = status
		failed := false
		for i := range d.d.Steps {
			st := &d.d.Steps[i]
			switch {
			case failed:
				st.Status = api.StepCancelled
			case st.Name == failStep:
				st.Status = api.StepFailed
				st.StartedAt, st.FinishedAt = d.d.StartedAt, d.d.FinishedAt
				failed = true
			default:
				st.Status = api.StepSucceeded
				st.StartedAt, st.FinishedAt, st.DurationMs = d.d.StartedAt, d.d.StartedAt, ptr(int64(1200))
			}
		}
		d.lines = append(d.lines, api.LogLine{Time: d.d.StartedAt, Stream: api.StreamSystem, Text: fmt.Sprintf("Deploy #%d started", d.d.Number)})
		if status == api.DeploySucceeded {
			rel := api.Release{ID: f.id(), Number: d.d.Number, Commit: c, CreatedAt: d.d.FinishedAt}
			s.releases = append(s.releases, rel)
			d.d.ReleaseID = ptr(rel.ID)
			s.site.Release = &rel
			d.lines = append(d.lines, api.LogLine{Time: d.d.FinishedAt, Stream: api.StreamSystem, Text: "Deploy succeeded"})
		} else {
			d.d.Error = &api.DeployError{Code: "build_failed", Step: ptr(failStep), Message: "The build failed. The previous version is still running."}
			d.lines = append(d.lines,
				api.LogLine{Time: d.d.FinishedAt, Stream: api.StreamErr, Text: "Type error: Property 'title' does not exist on type 'Props'."},
				api.LogLine{Time: d.d.FinishedAt, Stream: api.StreamSystem, Text: "The build failed."})
		}
		s.site.LastDeploy = summary(d.d)
		return d
	}
	running := func(s *fsite, pid, port int) {
		f.setStateLocked(s, api.StateRunning)
		s.site.Serving = true
		if s.site.Type != api.TypeStatic {
			s.site.Process = &api.Process{PID: pid, Port: port, StartedAt: api.T(now.Add(-3 * time.Hour)), MemoryBytes: 187695104, CPUPercent: 1.4}
		}
		for i := 0; i < 30; i++ {
			s.logs = append(s.logs, api.LogLine{Time: api.T(now.Add(time.Duration(i-30) * time.Minute)), Stream: api.StreamOut, Text: fmt.Sprintf("GET /products/%d 200 in %dms", i, 10+i)})
		}
	}

	shop := add("shop", api.TypeNextJS, api.Source{Kind: api.KindGitHub, URL: "https://github.com/acme/shop", Branch: "main"}, nextCfg, []string{"shop.example.com"}, 40*24*time.Hour)
	finished(shop, api.TriggerCreate, api.DeploySucceeded, commit("1a2b3c4d5e6f", "Initial commit", 40*24*time.Hour), 40*24*time.Hour, "")
	finished(shop, api.TriggerManual, api.DeployFailed, commit("2b3c4d5e6f7a", "Break the header", 2*24*time.Hour), 2*24*time.Hour, "build")
	finished(shop, api.TriggerManual, api.DeploySucceeded, commit("9f2c1e7a8b9c", "Fix header", 24*time.Hour), 24*time.Hour, "")
	running(shop, 11234, 4012)
	shop.env["DATABASE_URL"] = envVal{"postgres://shop:s3cret-db-pass@localhost:5433/shop", now.Add(-24 * time.Hour)}
	shop.env["NEXT_PUBLIC_SITE_URL"] = envVal{"https://shop.example.com", now.Add(-24 * time.Hour)}

	blog := add("blog", api.TypeStatic, api.Source{Kind: api.KindFolder, Path: `C:\Sites\blog`}, staticCfg, nil, 10*24*time.Hour)
	finished(blog, api.TriggerCreate, api.DeploySucceeded, nil, 10*24*time.Hour, "")
	running(blog, 0, 0)

	apiSite := add("api", api.TypeNode, api.Source{Kind: api.KindGitHub, URL: "https://github.com/acme/api", Branch: "main"}, nodeCfg, []string{"api.example.com"}, 5*24*time.Hour)
	finished(apiSite, api.TriggerCreate, api.DeploySucceeded, commit("77aa88bb99cc", "Add health route", 5*24*time.Hour), 5*24*time.Hour, "")
	f.setStateLocked(apiSite, api.StateCrashed)
	apiSite.site.Crash = &api.Crash{ExitCode: ptr(1), At: api.T(now.Add(-10 * time.Minute)), Count: 5}
	apiSite.logs = append(apiSite.logs,
		api.LogLine{Time: api.T(now.Add(-11 * time.Minute)), Stream: api.StreamErr, Text: "Error: Cannot find module './config'"},
		api.LogLine{Time: api.T(now.Add(-10 * time.Minute)), Stream: api.StreamSystem, Text: "Exited with code 1. Crashed five times in two minutes; not restarting."})
	apiSite.env["API_KEY"] = envVal{"sk-test-0123456789", now.Add(-5 * 24 * time.Hour)}

	add("docs", api.TypeNextJS, api.Source{Kind: api.KindGitHub, URL: "https://github.com/acme/docs", Branch: "main"}, nextCfg, nil, time.Hour)

	worker := add("worker", api.TypeNode, api.Source{Kind: api.KindFolder, Path: `C:\Sites\worker`}, nodeCfg, nil, 3*24*time.Hour)
	finished(worker, api.TriggerCreate, api.DeploySucceeded, nil, 3*24*time.Hour, "")
	running(worker, 22345, 4020)
	worker.deployCount++
	d := f.newDeployLocked(worker, api.TriggerManual, nil)
	f.startDeployLocked(worker, d)
}

// ---- deploys -----------------------------------------------------------------

func stepsFor(typ, trigger string, hasBuild, hasRelease, first, live bool) []string {
	if live {
		return []string{"swap"}
	}
	if trigger == api.TriggerRollback {
		if typ == api.TypeStatic {
			return []string{"swap"}
		}
		return []string{"start", "health", "swap", "drain"}
	}
	if typ == api.TypeStatic {
		return []string{"fetch", "install", "build", "swap", "prune"}
	}
	steps := []string{"fetch", "install"}
	if hasBuild {
		steps = append(steps, "build")
	}
	if hasRelease {
		steps = append(steps, "release")
	}
	steps = append(steps, "start", "health", "swap")
	if !first {
		steps = append(steps, "drain")
	}
	return append(steps, "prune")
}

// newDeployLocked creates a queued deploy (s.deployCount already counts it).
func (f *Fake) newDeployLocked(s *fsite, trigger string, c *api.Commit) *fdeploy {
	first := s.site.Release == nil
	names := stepsFor(s.site.Type, trigger, s.site.Config.BuildCommand != nil, s.site.Config.ReleaseCommand != nil, first, servesLive(s.site))
	steps := make([]api.Step, len(names))
	for i, n := range names {
		steps[i] = api.Step{Name: n, Status: api.StepPending}
	}
	d := &fdeploy{d: api.Deploy{
		ID: f.id(), Site: s.site.Name, Number: s.deployCount, Trigger: trigger, Status: api.DeployQueued,
		Source:    api.SourceWithCommit{Source: s.site.Source, Commit: c},
		CreatedAt: api.T(time.Now()), Steps: steps, QueuePosition: ptr(1),
	}}
	src := s.site.Source.URL + s.site.Source.Path
	d.fail = strings.Contains(src, "fail")
	f.deploys[d.d.ID] = d
	return d
}

func (f *Fake) startDeployLocked(s *fsite, d *fdeploy) {
	s.site.ActiveDeploy = summary(d.d)
	s.site.Crash = nil
	f.setStateLocked(s, api.StateDeploying)
	f.emitDeployLocked(d)
	f.emitSiteLocked(s)
	f.wg.Add(1)
	go f.runDeploy(d.d.ID)
}

func (f *Fake) runDeploy(id string) {
	defer f.wg.Done()
	sleep := func() bool {
		t := time.NewTimer(f.opts.StepDelay)
		defer t.Stop()
		select {
		case <-t.C:
			return true
		case <-f.stop:
			return false
		}
	}
	if !sleep() {
		return
	}
	f.mu.Lock()
	d, ok := f.deploys[id]
	if !ok || d.d.Status != api.DeployQueued {
		f.mu.Unlock()
		return
	}
	d.d.Status = api.DeployRunning
	d.d.QueuePosition = nil
	d.d.StartedAt = api.T(time.Now())
	f.deployLineLocked(d, api.StreamSystem, fmt.Sprintf("Deploy #%d started (%s)", d.d.Number, d.d.Trigger))
	f.mu.Unlock()

	for i := 0; ; i++ {
		f.mu.Lock()
		d, ok = f.deploys[id]
		if !ok || d.d.Status != api.DeployRunning || i >= len(d.d.Steps) {
			if ok && d.d.Status == api.DeployRunning {
				f.finishLocked(d, api.DeploySucceeded, "")
			}
			f.mu.Unlock()
			return
		}
		st := &d.d.Steps[i]
		st.Status = api.StepRunning
		st.StartedAt = api.T(time.Now())
		if st.Name == "install" {
			st.Detail = ptr("Installing dependencies")
		}
		f.deployLineLocked(d, api.StreamSystem, "Step "+st.Name+" started")
		f.updateActiveLocked(d)
		f.mu.Unlock()

		if !sleep() {
			return
		}

		f.mu.Lock()
		d, ok = f.deploys[id]
		if !ok || d.d.Status != api.DeployRunning {
			f.mu.Unlock()
			return
		}
		st = &d.d.Steps[i]
		st.FinishedAt = api.T(time.Now())
		st.DurationMs = ptr(st.FinishedAt.Sub(st.StartedAt.Time).Milliseconds())
		st.Detail = nil
		if d.fail && st.Name == "build" {
			st.Status = api.StepFailed
			f.deployLineLocked(d, api.StreamErr, "Error: Build failed because of webpack errors")
			f.finishLocked(d, api.DeployFailed, "build")
			f.mu.Unlock()
			return
		}
		st.Status = api.StepSucceeded
		f.deployLineLocked(d, api.StreamOut, "Step "+st.Name+" done")
		f.updateActiveLocked(d)
		f.mu.Unlock()
	}
}

func (f *Fake) updateActiveLocked(d *fdeploy) {
	f.emitDeployLocked(d)
	if s, ok := f.sites[d.d.Site]; ok && s.site.ActiveDeploy != nil && s.site.ActiveDeploy.ID == d.d.ID {
		s.site.ActiveDeploy = summary(d.d)
		f.emitSiteLocked(s)
	}
}

// finishLocked ends a deploy with status; failStep names the failed step.
func (f *Fake) finishLocked(d *fdeploy, status, failStep string) {
	now := time.Now()
	d.d.Status = status
	d.d.QueuePosition = nil
	d.d.FinishedAt = api.T(now)
	if !d.d.StartedAt.IsZero() {
		d.d.DurationMs = ptr(now.Sub(d.d.StartedAt.Time).Milliseconds())
	}
	for i := range d.d.Steps {
		if st := &d.d.Steps[i]; st.Status == api.StepPending || st.Status == api.StepRunning {
			st.Status = api.StepCancelled
		}
	}
	s, ok := f.sites[d.d.Site]
	switch status {
	case api.DeploySucceeded:
		f.deployLineLocked(d, api.StreamSystem, "Deploy succeeded")
	case api.DeployFailed:
		d.d.Error = &api.DeployError{Code: "build_failed", Step: ptr(failStep), Message: "The build failed. The previous version is still running."}
		f.deployLineLocked(d, api.StreamSystem, "The build failed.")
	case api.DeployCancelled:
		f.deployLineLocked(d, api.StreamSystem, "Deploy cancelled")
	}
	if ok {
		s.site.ActiveDeploy = nil
		s.site.LastDeploy = summary(d.d)
		if status == api.DeploySucceeded {
			var rel api.Release
			if d.d.Trigger == api.TriggerRollback && d.d.RollbackOf != nil {
				for _, r := range s.releases {
					if r.ID == d.d.RollbackOf.ReleaseID {
						rel = r
					}
				}
			} else {
				rel = api.Release{ID: f.id(), Number: d.d.Number, Commit: d.d.Source.Commit, CreatedAt: api.T(now)}
				if servesLive(s.site) {
					dir := s.site.Source.Path
					rel.LiveFolder = &dir
				}
				s.releases = append(s.releases, rel)
				if len(s.releases) > 4 {
					s.releases = slices.Clone(s.releases[len(s.releases)-4:])
				}
			}
			d.d.ReleaseID = ptr(rel.ID)
			s.site.Release = &rel
			s.site.Pending = nil
			s.site.Serving = true
			s.site.Crash = nil
			f.setStateLocked(s, api.StateRunning)
			if s.site.Type != api.TypeStatic {
				s.site.Process = &api.Process{PID: 30000 + f.nextID, Port: 4000 + f.nextID%1000, StartedAt: api.T(now), MemoryBytes: 120 << 20}
			}
			f.appendLogLocked(s, api.LogLine{Time: api.T(now), Stream: api.StreamSystem, Text: "Started version " + fmt.Sprint(rel.Number)})
		} else {
			switch {
			case s.site.Release == nil:
				f.setStateLocked(s, api.StateStopped)
			case s.site.Type != api.TypeStatic && s.site.Process == nil:
				f.setStateLocked(s, api.StateStopped)
			default:
				f.setStateLocked(s, api.StateRunning)
			}
		}
	}
	f.emitDeployLocked(d)
	for _, sub := range f.deploySubs {
		if sub.id == d.d.ID {
			sub.sink.End()
		}
	}
	if ok {
		f.emitSiteLocked(s)
	}
}

// ---- tickers -----------------------------------------------------------------

func (f *Fake) ticker() {
	defer f.wg.Done()
	var logC, statsC <-chan time.Time
	if f.opts.LogEvery > 0 {
		t := time.NewTicker(f.opts.LogEvery)
		defer t.Stop()
		logC = t.C
	}
	if f.opts.StatsEvery > 0 {
		t := time.NewTicker(f.opts.StatsEvery)
		defer t.Stop()
		statsC = t.C
	}
	n := 0
	for {
		select {
		case <-f.stop:
			return
		case <-logC:
			n++
			f.mu.Lock()
			for _, s := range f.sites {
				if s.site.State == api.StateRunning && s.site.Type != api.TypeStatic {
					f.appendLogLocked(s, api.LogLine{Time: api.T(time.Now()), Stream: api.StreamOut,
						Text: fmt.Sprintf("GET /page/%d 200 in %dms", n, 5+n%40)})
				}
			}
			f.mu.Unlock()
		case <-statsC:
			f.mu.Lock()
			st := api.Stats{Sites: []api.SiteStats{}}
			for _, name := range slices.Sorted(maps.Keys(f.sites)) {
				s := f.sites[name]
				if p := s.site.Process; p != nil {
					np := *p
					np.MemoryBytes += int64(n%7) << 20
					np.CPUPercent = float64(n%5) * 0.7
					s.site.Process = &np
					st.Sites = append(st.Sites, api.SiteStats{Name: name, MemoryBytes: np.MemoryBytes, CPUPercent: np.CPUPercent})
				}
			}
			f.emitLocked(api.EventStats, st)
			f.mu.Unlock()
		}
	}
}

// ---- Backend: system and settings ----------------------------------------------

// System implements api.Backend.
func (f *Fake) System(ctx context.Context) (api.System, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.systemLocked(), nil
}

func (f *Fake) systemLocked() api.System {
	var users []string
	for _, n := range slices.Sorted(maps.Keys(f.sites)) {
		if f.sites[n].site.Type != api.TypeStatic {
			users = append(users, n)
		}
	}
	return api.System{
		Version: f.opts.Version, StartedAt: api.T(f.started), ProxyPort: f.settings.ProxyPort, Proxy: f.proxyLocked(), AdminPort: f.settings.AdminPort,
		Tools: []api.Tool{
			{Name: "node", Version: "22.12.0", SizeBytes: 98566144, UsedBy: users},
			{Name: "pnpm", Version: "10.4.1", SizeBytes: 61865984, UsedBy: []string{"shop"}},
		},
		Downloads: []api.Download{},
	}
}

// proxyLocked is the fake's proxy state: always listening.
func (f *Fake) proxyLocked() api.ProxyState {
	return api.ProxyState{Port: f.settings.ProxyPort, Listening: true}
}

// Settings implements api.Backend.
func (f *Fake) Settings(ctx context.Context) (api.Settings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.settingsLocked(), nil
}

func (f *Fake) settingsLocked() api.Settings {
	s := f.settings
	s.Proxy = f.proxyLocked()
	return s
}

// UpdateSettings implements api.Backend. Port 1 is treated as "in use".
func (f *Fake) UpdateSettings(ctx context.Context, p api.SettingsPatch) (api.Settings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p.ProxyPort != nil && *p.ProxyPort == 1 {
		return api.Settings{}, api.ErrPortInUse("proxyPort")
	}
	if p.AdminPort != nil && *p.AdminPort == 1 {
		return api.Settings{}, api.ErrPortInUse("adminPort")
	}
	proxyChanged := p.ProxyPort != nil && *p.ProxyPort != f.settings.ProxyPort
	if p.ProxyPort != nil {
		f.settings.ProxyPort = *p.ProxyPort
	}
	if p.AdminPort != nil {
		f.settings.AdminPort = *p.AdminPort
	}
	if p.MaxFileMB != nil {
		f.settings.Logs.MaxFileMB = *p.MaxFileMB
	}
	if p.KeepFiles != nil {
		f.settings.Logs.KeepFiles = *p.KeepFiles
	}
	if proxyChanged {
		for _, s := range f.sites {
			s.site.LocalURL = f.localURL(s.site.Name)
			f.emitSiteLocked(s)
		}
	}
	if p.ProxyPort != nil || p.AdminPort != nil {
		f.emitLocked(api.EventSystem, f.systemLocked())
	}
	return f.settingsLocked(), nil
}

// Inspect implements api.Backend.
func (f *Fake) Inspect(ctx context.Context, src api.SourceInput, rootDir *string) (api.Inspection, error) {
	return inspect(src, rootDir), nil
}

func inspect(src api.SourceInput, rootDir *string) api.Inspection {
	hint := strings.ToLower(src.URL + src.Path)
	out := api.Inspection{
		Source: api.SourceWithCommit{Source: api.Source{Kind: src.Kind, Path: src.Path, URL: src.URL}},
		Type:   ptr(api.TypeNextJS), PackageManager: "pnpm", PackageManagerVersion: ptr("10.4.1"),
		NodeVersion: "22", NodeVersionFrom: "nvmrc", RootDir: rootDir,
		InstallCommand: "pnpm install --frozen-lockfile", BuildCommand: ptr("pnpm run build"), StartCommand: ptr("next start"),
		HealthPath: "/", EnvKeys: []string{"DATABASE_URL", "NEXT_PUBLIC_SITE_URL"}, Problems: []api.Problem{},
		Requirements: fakeInspectRequirements(hint),
	}
	if src.Kind == api.KindGitHub {
		out.Source.Branch = "main"
		if src.Branch != nil {
			out.Source.Branch = *src.Branch
		}
		out.Source.Commit = &api.Commit{SHA: "9f2c1e7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e", Message: "Fix header", Author: "Ana", CommittedAt: api.T(time.Now().Add(-time.Hour))}
	}
	switch {
	case strings.Contains(hint, "static"):
		out.Type = ptr(api.TypeStatic)
		out.PackageManager, out.PackageManagerVersion = "npm", nil
		out.InstallCommand, out.BuildCommand, out.StartCommand, out.OutputDir = "npm ci", ptr("npm run build"), nil, ptr("dist")
		out.EnvKeys = []string{}
	case strings.Contains(hint, "node"):
		out.Type = ptr(api.TypeNode)
		out.PackageManager, out.PackageManagerVersion = "npm", nil
		out.InstallCommand, out.BuildCommand, out.StartCommand = "npm ci", nil, ptr("node server.js")
		out.NodeVersionFrom = "engines"
	case strings.Contains(hint, "monorepo"):
		out.Workspace = &api.Workspace{Turbo: true, Apps: []api.WorkspaceApp{
			{Name: "@acme/web", Folder: "apps/web", Type: api.TypeNextJS},
			{Name: "@acme/admin", Folder: "apps/admin", Type: api.TypeNextJS},
		}}
		app := out.Workspace.Apps[0]
		if rootDir != nil && *rootDir == "apps/admin" {
			app = out.Workspace.Apps[1]
		}
		out.RootDir = &app.Folder
		out.BuildCommand = ptr("pnpm exec turbo run build --filter=" + app.Name + "... --env-mode=loose")
	}
	if (strings.Contains(hint, "queue") || strings.Contains(hint, "redis")) && out.Type != nil && *out.Type != api.TypeStatic {
		// A project that uses BullMQ and lists REDIS_URL.
		out.NeedsRedis, out.RedisReason = true, ptr("bullmq")
		out.EnvKeys = append(out.EnvKeys, "REDIS_URL")
	}
	block := func(code, msg string) {
		out.Problems = append([]api.Problem{{Code: code, Blocking: true, Message: msg}}, out.Problems...)
	}
	if strings.Contains(hint, "old-lock") {
		out.Problems = append(out.Problems, api.Problem{Code: "lockfile_mismatch", Message: "The lockfile was made with a different pnpm version, so installs may fail."})
	}
	switch {
	case strings.Contains(hint, "missing"), strings.Contains(hint, "private"):
		out.Type = nil
		if src.Kind == api.KindFolder {
			block("not_found", "There's no folder at that path.")
		} else {
			block("not_found", "That repo doesn't exist or isn't public.")
		}
	case strings.Contains(hint, "submodule"):
		block("submodules", "This repo uses Git submodules, which NextServer can't fetch.")
	case strings.Contains(hint, "yarn"):
		out.Type = nil
		block("yarn_not_supported", "This project uses Yarn. NextServer supports pnpm and npm.")
	}
	return out
}

// ---- Backend: sites ------------------------------------------------------------

// ListSites implements api.Backend.
func (f *Fake) ListSites(ctx context.Context) ([]api.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]api.Site, 0, len(f.sites))
	for _, s := range f.sites {
		out = append(out, cloneSite(s.site))
	}
	return out, nil
}

// GetSite implements api.Backend.
func (f *Fake) GetSite(ctx context.Context, name string) (api.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return api.Site{}, err
	}
	return cloneSite(s.site), nil
}

// SiteStorage implements api.Backend: an empty storage folder under a
// made-up root.
func (f *Fake) SiteStorage(ctx context.Context, name string) (api.Storage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.site(name); err != nil {
		return api.Storage{}, err
	}
	return api.Storage{Path: `C:\NextServer\sites\` + name + `\storage`, Complete: true}, nil
}

// SetSiteLabel implements api.Backend.
func (f *Fake) SetSiteLabel(ctx context.Context, name string, displayName, group *string) (api.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return api.Site{}, err
	}
	if displayName != nil {
		d := strings.TrimSpace(*displayName)
		if d == s.site.Name {
			d = ""
		}
		s.site.DisplayName = d
	}
	if group != nil {
		s.site.Group = strings.TrimSpace(*group)
	}
	out := cloneSite(s.site)
	f.emitSiteLocked(s)
	return out, nil
}

// SetSiteRedirects implements api.Backend.
func (f *Fake) SetSiteRedirects(ctx context.Context, name string, rules []api.SiteRedirect) (api.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return api.Site{}, err
	}
	cp := make([]api.SiteRedirect, len(rules))
	for i, r := range rules {
		r.ID = int64(i + 1)
		cp[i] = r
	}
	s.site.Redirects = cp
	out := cloneSite(s.site)
	f.emitSiteLocked(s)
	return out, nil
}

// RenameGroup implements api.Backend.
func (f *Fake) RenameGroup(ctx context.Context, from, to string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	found := false
	for _, s := range f.sites {
		if strings.EqualFold(s.site.Group, from) {
			s.site.Group = to
			found = true
			f.emitSiteLocked(s)
		}
	}
	if !found {
		return api.ErrNotFound("There is no group with that name.")
	}
	return nil
}

func (f *Fake) domainOwnerLocked(domain, except string) bool {
	for n, s := range f.sites {
		if n != except && slices.Contains(s.site.Domains, domain) {
			return true
		}
	}
	return false
}

func applyConfig(cfg *api.SiteConfig, p api.ConfigPatch) {
	set := func(dst **string, v api.ConfigValue) {
		if v.Set {
			*dst = v.Value
		}
	}
	set(&cfg.RootDir, p.RootDir)
	set(&cfg.BuildCommand, p.BuildCommand)
	set(&cfg.StartCommand, p.StartCommand)
	set(&cfg.ReleaseCommand, p.ReleaseCommand)
	set(&cfg.OutputDir, p.OutputDir)
	if p.InstallCommand.Set && p.InstallCommand.Value != nil {
		cfg.InstallCommand = *p.InstallCommand.Value
	}
	if p.NodeVersion.Set && p.NodeVersion.Value != nil {
		cfg.NodeVersion = *p.NodeVersion.Value
	}
	if p.HealthPath.Set && p.HealthPath.Value != nil {
		cfg.HealthPath = *p.HealthPath.Value
	}
	if p.AutoDeploy != nil {
		cfg.AutoDeploy = *p.AutoDeploy
	}
	if p.CopyAllFiles != nil {
		cfg.CopyAllFiles = *p.CopyAllFiles
	}
	if p.LegacyOpenSSL != nil {
		cfg.LegacyOpenSSL = *p.LegacyOpenSSL
	}
	if p.Standalone != nil {
		cfg.Standalone = *p.Standalone
	}
	if p.LiveFolder != nil {
		cfg.LiveFolder = *p.LiveFolder
	}
}

// servesLive mirrors store.Site.ServesLive.
func servesLive(s api.Site) bool {
	return s.Config.LiveFolder && liveAllowed(s.Type, s.Source, s.Config) == ""
}

// liveAllowed returns why "Serve live from this folder" can't apply, or "".
func liveAllowed(typ string, src api.Source, cfg api.SiteConfig) string {
	switch {
	case typ != api.TypeStatic:
		return "Only static sites can be served live from their folder."
	case src.Kind != api.KindFolder:
		return "Only sites from a folder on this computer can be served live from it."
	case cfg.BuildCommand != nil && *cfg.BuildCommand != "":
		return "A site with a build command can't be served live from its folder; clear the build command first."
	}
	return ""
}

// syncAutoDeploy sets the site's auto-deploy view from its config.
func syncAutoDeploy(s *api.Site) {
	if s.Source.Kind != api.KindGitHub && (s.Source.Kind != api.KindFolder || servesLive(*s)) {
		s.Config.AutoDeploy, s.AutoDeploy = false, nil
		return
	}
	if !s.Config.AutoDeploy {
		s.AutoDeploy = &api.AutoDeploy{State: "off"}
		return
	}
	s.AutoDeploy = &api.AutoDeploy{State: "on", CheckedAt: api.T(time.Now())}
}

func checkTypeRules(typ string, p api.ConfigPatch) error {
	if typ != api.TypeStatic && p.StartCommand.Set && p.StartCommand.Value == nil {
		return api.ErrInvalidInput("config.startCommand", "Enter the command that starts the site.")
	}
	if typ == api.TypeStatic && p.OutputDir.Set && p.OutputDir.Value == nil {
		return api.ErrInvalidInput("config.outputDir", "Enter the folder the build writes to.")
	}
	return nil
}

func sourceFromInput(in api.SourceInput, ins api.Inspection) api.Source {
	if in.Kind == api.KindFolder {
		return api.Source{Kind: api.KindFolder, Path: in.Path}
	}
	return api.Source{Kind: api.KindGitHub, URL: in.URL, Branch: ins.Source.Branch}
}

// CreateSite implements api.Backend.
func (f *Fake) CreateSite(ctx context.Context, req api.CreateSiteRequest) (api.Site, api.Deploy, error) {
	ins := inspect(req.Source, req.Config.RootDir.Value)
	if p := ins.BlockingProblem(); p != nil {
		return api.Site{}, api.Deploy{}, api.ErrSourceProblem(p.Message)
	}
	if msg := blockedBy(ins.Requirements, req.NotNeeded); msg != "" {
		return api.Site{}, api.Deploy{}, api.ErrSourceProblem(msg)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sites[req.Name]; ok {
		return api.Site{}, api.Deploy{}, api.ErrNameTaken()
	}
	for _, d := range req.Domains {
		if f.domainOwnerLocked(d, "") {
			return api.Site{}, api.Deploy{}, api.ErrDomainTaken(d)
		}
	}
	typ := *ins.Type
	if err := checkTypeRules(typ, req.Config); err != nil {
		return api.Site{}, api.Deploy{}, err
	}
	cfg := api.SiteConfig{RootDir: ins.RootDir, InstallCommand: ins.InstallCommand, BuildCommand: ins.BuildCommand,
		StartCommand: ins.StartCommand, OutputDir: ins.OutputDir, NodeVersion: ins.NodeVersion, HealthPath: ins.HealthPath,
		AutoDeploy: req.Source.Kind == api.KindGitHub}
	if req.Config.AutoDeploy != nil && *req.Config.AutoDeploy && req.Source.Kind != api.KindGitHub && req.Source.Kind != api.KindFolder {
		return api.Site{}, api.Deploy{}, api.ErrInvalidInput("config.autoDeploy", "Only sites from GitHub or a local folder can deploy automatically.")
	}
	applyConfig(&cfg, req.Config)
	if cfg.LiveFolder {
		if msg := liveAllowed(typ, sourceFromInput(req.Source, ins), cfg); msg != "" {
			return api.Site{}, api.Deploy{}, api.ErrInvalidInput("config.liveFolder", msg)
		}
		if cfg.AutoDeploy {
			return api.Site{}, api.Deploy{}, api.ErrInvalidInput("config.autoDeploy", "This site is served live from its folder, so it doesn't need automatic deploys.")
		}
	}
	now := time.Now()
	s := &fsite{env: map[string]envVal{}, site: api.Site{
		Name: req.Name, Type: typ, State: api.StateDeploying, StateChangedAt: api.T(now), LocalURL: f.localURL(req.Name),
		Domains: slices.Clone(req.Domains), Source: sourceFromInput(req.Source, ins), Config: cfg, CreatedAt: api.T(now),
		Redis: api.SiteRedis{State: "off", Needed: ins.NeedsRedis, Reason: ins.RedisReason},
	}}
	if req.Redis {
		if typ == api.TypeStatic {
			return api.Site{}, api.Deploy{}, api.ErrInvalidInput("redis", "A static site has no server code, so it can't use Redis.")
		}
		f.redisOnLocked(s, 0)
	}
	syncAutoDeploy(&s.site)
	for k, v := range req.Env {
		s.env[k] = envVal{v, now}
	}
	f.sites[req.Name] = s
	s.deployCount++
	d := f.newDeployLocked(s, api.TriggerCreate, ins.Source.Commit)
	f.startDeployLocked(s, d)
	return cloneSite(s.site), cloneDeploy(d.d), nil
}

func (f *Fake) setPendingLocked(s *fsite, action, reason string) {
	if s.site.State == api.StateStopped && action == "restart" {
		return
	}
	p := api.Pending{Action: action, Reasons: []string{reason}}
	if old := s.site.Pending; old != nil {
		if old.Action == "rebuild" {
			p.Action = "rebuild"
		}
		p.Reasons = slices.Clone(old.Reasons)
		if !slices.Contains(p.Reasons, reason) {
			p.Reasons = append(p.Reasons, reason)
		}
	}
	s.site.Pending = &p
}

// UpdateSite implements api.Backend.
func (f *Fake) UpdateSite(ctx context.Context, name string, req api.UpdateSiteRequest) (api.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return api.Site{}, err
	}
	if req.Domains != nil {
		for _, d := range *req.Domains {
			if f.domainOwnerLocked(d, name) {
				return api.Site{}, api.ErrDomainTaken(d)
			}
		}
	}
	if err := checkTypeRules(s.site.Type, req.Config); err != nil {
		return api.Site{}, err
	}
	var newSource *api.Source
	if req.Source != nil {
		root := s.site.Config.RootDir
		if req.Config.RootDir.Set {
			root = req.Config.RootDir.Value
		}
		ins := inspect(*req.Source, root)
		if p := ins.BlockingProblem(); p != nil {
			return api.Site{}, api.ErrSourceProblem(p.Message)
		}
		src := sourceFromInput(*req.Source, ins)
		newSource = &src
	}
	{
		next := s.site
		applyConfig(&next.Config, req.Config)
		if newSource != nil {
			next.Source = *newSource
		}
		if next.Config.LiveFolder {
			if msg := liveAllowed(next.Type, next.Source, next.Config); msg != "" {
				switch {
				case req.Config.LiveFolder != nil:
					return api.Site{}, api.ErrInvalidInput("config.liveFolder", msg)
				case servesLive(s.site) && next.Source.Kind != api.KindFolder:
					return api.Site{}, api.ErrInvalidInput("source", "This site is served live from its folder. Turn off Serve live from this folder to deploy it from GitHub.")
				case servesLive(s.site):
					return api.Site{}, api.ErrInvalidInput("config.buildCommand", "This site is served live from its folder, so it has no build step. Turn off Serve live from this folder to add a build command.")
				}
			}
		}
	}
	wasLive := servesLive(s.site)
	// All checks passed: apply.
	if req.Domains != nil {
		s.site.Domains = slices.Clone(*req.Domains)
	}
	rebuild := newSource != nil
	if newSource != nil {
		s.site.Source = *newSource
	}
	c := req.Config
	for _, v := range []api.ConfigValue{c.RootDir, c.InstallCommand, c.BuildCommand, c.ReleaseCommand, c.OutputDir, c.NodeVersion} {
		rebuild = rebuild || v.Set
	}
	if c.AutoDeploy != nil && *c.AutoDeploy && s.site.Source.Kind != api.KindGitHub && s.site.Source.Kind != api.KindFolder {
		return api.Site{}, api.ErrInvalidInput("config.autoDeploy", "Only sites from GitHub or a local folder can deploy automatically.")
	}
	applyConfig(&s.site.Config, c)
	if servesLive(s.site) && s.site.Config.AutoDeploy {
		if c.AutoDeploy != nil && *c.AutoDeploy {
			return api.Site{}, api.ErrInvalidInput("config.autoDeploy", "This site is served live from its folder, so it doesn't need automatic deploys.")
		}
		s.site.Config.AutoDeploy = false
	}
	f.syncAutoLocked(s)
	if live := servesLive(s.site); (live != wasLive || (live && rebuild)) && s.site.State != api.StateStopped {
		// Turning live on or off takes effect at once (a deploy).
		if s.site.State == api.StateDeploying {
			f.setPendingLocked(s, "rebuild", "settings")
		} else {
			s.deployCount++
			d := f.newDeployLocked(s, api.TriggerManual, nil)
			f.startDeployLocked(s, d)
		}
	} else if rebuild {
		f.setPendingLocked(s, "rebuild", "settings")
	} else if c.StartCommand.Set {
		f.setPendingLocked(s, "restart", "settings")
	}
	f.emitSiteLocked(s)
	return cloneSite(s.site), nil
}

// DeleteSite implements api.Backend.
func (f *Fake) DeleteSite(ctx context.Context, name string, dropDatabase bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return err
	}
	if a := s.site.ActiveDeploy; a != nil {
		if d, ok := f.deploys[a.ID]; ok && !d.d.Finished() {
			f.finishLocked(d, api.DeployCancelled, "")
		}
	}
	delete(f.sites, name)
	delete(f.redis, name) // its Redis data goes with the site folder
	if dropDatabase {
		delete(f.dbs, name)
	}
	for id, d := range f.deploys {
		if d.d.Site == name {
			delete(f.deploys, id)
		}
	}
	f.emitLocked(api.EventSiteDeleted, api.SiteDeleted{Name: name})
	return nil
}

// SiteAction implements api.Backend.
func (f *Fake) SiteAction(ctx context.Context, name, action string) (api.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return api.Site{}, err
	}
	state := s.site.State
	now := time.Now()
	start := func() {
		s.site.Crash = nil
		s.site.Serving = true
		if s.site.Pending != nil && s.site.Pending.Action == "restart" {
			s.site.Pending = nil
		}
		if s.site.Type != api.TypeStatic {
			s.site.Process = &api.Process{PID: 40000 + f.nextID, Port: 4100 + f.nextID%500, StartedAt: api.T(now), MemoryBytes: 90 << 20}
			f.nextID++
		}
		f.setStateLocked(s, api.StateRunning)
		f.appendLogLocked(s, api.LogLine{Time: api.T(now), Stream: api.StreamSystem, Text: "Started"})
	}
	switch action {
	case api.ActionStart:
		if state != api.StateStopped && state != api.StateCrashed {
			return api.Site{}, api.ErrInvalidState("The site can only be started when it is stopped or crashed.")
		}
		if s.site.Release == nil {
			return api.Site{}, api.ErrNoRelease()
		}
		s.userStopped = false
		start()
	case api.ActionStop:
		if state != api.StateStarting && state != api.StateRunning && state != api.StateCrashed {
			return api.Site{}, api.ErrInvalidState("The site isn't running.")
		}
		s.userStopped = true
		s.site.Crash, s.site.Process, s.site.Serving = nil, nil, false
		if s.site.Pending != nil && s.site.Pending.Action == "restart" {
			s.site.Pending = nil
		}
		f.setStateLocked(s, api.StateStopped)
		f.appendLogLocked(s, api.LogLine{Time: api.T(now), Stream: api.StreamSystem, Text: "Stopped"})
	case api.ActionRestart:
		if state != api.StateStarting && state != api.StateRunning && state != api.StateCrashed {
			return api.Site{}, api.ErrInvalidState("The site isn't running.")
		}
		if s.site.Release == nil {
			return api.Site{}, api.ErrNoRelease()
		}
		start()
	case api.ActionClearBuildCache:
		if state == api.StateDeploying {
			return api.Site{}, api.ErrInvalidState("The build cache can't be cleared while the site is deploying.")
		}
	default:
		return api.Site{}, fmt.Errorf("unknown action %q", action)
	}
	f.emitSiteLocked(s)
	return cloneSite(s.site), nil
}

// Deploy implements api.Backend.
func (f *Fake) Deploy(ctx context.Context, name string, req api.DeployRequest) (api.Site, api.Deploy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return api.Site{}, api.Deploy{}, err
	}
	switch s.site.State {
	case api.StateDeploying:
		return api.Site{}, api.Deploy{}, api.ErrDeployInProgress()
	case api.StateStopping:
		return api.Site{}, api.Deploy{}, api.ErrInvalidState("Wait until the site has stopped.")
	}
	var commit *api.Commit
	var target *api.Release
	switch req.Trigger {
	case api.TriggerManual:
		if s.site.Source.Kind == api.KindGitHub {
			commit = &api.Commit{SHA: fmt.Sprintf("%x", sha1.Sum([]byte(time.Now().String()))), Message: "Latest commit", Author: "Ana", CommittedAt: api.T(time.Now())}
		}
	case api.TriggerRedeploy:
		if s.site.Release == nil {
			return api.Site{}, api.Deploy{}, api.ErrNoRelease()
		}
		commit = s.site.Release.Commit
	case api.TriggerRollback:
		if servesLive(s.site) {
			return api.Site{}, api.Deploy{}, api.ErrInvalidState("This site is served live from its folder, so there are no earlier versions to go back to.")
		}
		for i := range s.releases {
			if s.releases[i].ID == req.ReleaseID {
				target = &s.releases[i]
			}
		}
		if target == nil {
			return api.Site{}, api.Deploy{}, api.ErrNotFound("That version is no longer kept.")
		}
		if s.site.Release != nil && s.site.Release.ID == target.ID {
			return api.Site{}, api.Deploy{}, api.ErrInvalidInput("releaseId", "This version is already the current one.")
		}
		commit = target.Commit
	default:
		return api.Site{}, api.Deploy{}, fmt.Errorf("unknown trigger %q", req.Trigger)
	}
	s.deployCount++
	d := f.newDeployLocked(s, req.Trigger, commit)
	if target != nil {
		d.d.RollbackOf = &api.RollbackRef{ReleaseID: target.ID, Number: target.Number}
		d.d.ReleaseID = ptr(target.ID)
	}
	f.startDeployLocked(s, d)
	return cloneSite(s.site), cloneDeploy(d.d), nil
}

// CancelDeploy implements api.Backend.
func (f *Fake) CancelDeploy(ctx context.Context, name, id string) (api.Deploy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.deploy(name, id)
	if err != nil {
		return api.Deploy{}, err
	}
	cancellable := d.d.Status == api.DeployQueued
	if d.d.Status == api.DeployRunning {
		cancellable = true
		for _, st := range d.d.Steps {
			if st.Name == "swap" && st.Status != api.StepPending {
				cancellable = false
			}
		}
	}
	if !cancellable {
		return api.Deploy{}, api.ErrInvalidState("This deploy can no longer be cancelled.")
	}
	f.finishLocked(d, api.DeployCancelled, "")
	return cloneDeploy(d.d), nil
}

// ListReleases implements api.Backend.
func (f *Fake) ListReleases(ctx context.Context, name string) ([]api.ReleaseItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return nil, err
	}
	out := []api.ReleaseItem{}
	if servesLive(s.site) {
		return out, nil
	}
	for i := len(s.releases) - 1; i >= 0; i-- {
		r := s.releases[i]
		out = append(out, api.ReleaseItem{Release: r, Current: s.site.Release != nil && s.site.Release.ID == r.ID})
	}
	return out, nil
}

// ListDeploys implements api.Backend.
func (f *Fake) ListDeploys(ctx context.Context, name string, limit, before int) ([]api.Deploy, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.site(name); err != nil {
		return nil, false, err
	}
	var all []api.Deploy
	for _, d := range f.deploys {
		if d.d.Site == name && (before == 0 || d.d.Number < before) {
			all = append(all, cloneDeploy(d.d))
		}
	}
	slices.SortFunc(all, func(a, b api.Deploy) int { return b.Number - a.Number })
	more := len(all) > limit
	if more {
		all = all[:limit]
	}
	return all, more, nil
}

// GetDeploy implements api.Backend.
func (f *Fake) GetDeploy(ctx context.Context, name, id string) (api.Deploy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.deploy(name, id)
	if err != nil {
		return api.Deploy{}, err
	}
	return cloneDeploy(d.d), nil
}

// DeployLog implements api.Backend.
func (f *Fake) DeployLog(ctx context.Context, name, id string, fn func(api.LogLine) error) error {
	f.mu.Lock()
	d, err := f.deploy(name, id)
	var lines []api.LogLine
	if err == nil {
		lines = slices.Clone(d.lines)
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	for _, l := range lines {
		if err := fn(l); err != nil {
			return err
		}
	}
	return nil
}

// FollowDeploy implements api.Backend.
func (f *Fake) FollowDeploy(ctx context.Context, name, id string, sink api.DeploySink) (api.DeploySnapshot, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.deploy(name, id)
	if err != nil {
		return api.DeploySnapshot{}, nil, err
	}
	snap := api.DeploySnapshot{Deploy: cloneDeploy(d.d), Lines: slices.Clone(d.lines), Finished: d.d.Finished()}
	if snap.Finished {
		return snap, nil, nil
	}
	f.nextSub++
	k := f.nextSub
	f.deploySubs[k] = deploySub{id: id, sink: sink}
	return snap, f.unsub(func() { delete(f.deploySubs, k) }), nil
}

func (f *Fake) unsub(del func()) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			del()
			f.mu.Unlock()
		})
	}
}

// ---- Backend: logs -------------------------------------------------------------

// TailLogs implements api.Backend.
func (f *Fake) TailLogs(ctx context.Context, name string, n int, process string) ([]api.LogLine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return nil, err
	}
	lines := filterLines(s.logs, process)
	return slices.Clone(lines[max(0, len(lines)-n):]), nil
}

// filterLines keeps the lines of one process ("" all, "web" the website).
func filterLines(ls []api.LogLine, process string) []api.LogLine {
	if process == "" {
		return ls
	}
	var out []api.LogLine
	for _, l := range ls {
		p := ""
		if l.Process != nil {
			p = *l.Process
		}
		if p == process || (process == "web" && p == "") {
			out = append(out, l)
		}
	}
	return out
}

// RestartProcess implements api.Backend; the fake's sites have no
// background processes.
func (f *Fake) RestartProcess(ctx context.Context, name, process string) (api.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.site(name); err != nil {
		return api.Site{}, err
	}
	return api.Site{}, api.ErrNotFound("This site has no background process with that name.")
}

// SearchLogs implements api.Backend.
func (f *Fake) SearchLogs(ctx context.Context, name, q string, limit int, process string) ([]api.LogLine, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return nil, false, err
	}
	q = strings.ToLower(q)
	var out []api.LogLine
	for _, l := range filterLines(s.logs, process) {
		if strings.Contains(strings.ToLower(l.Text), q) {
			out = append(out, l)
		}
	}
	truncated := len(out) > limit
	if truncated {
		out = out[len(out)-limit:]
	}
	return slices.Clone(out), truncated, nil
}

// ExportLogs implements api.Backend.
func (f *Fake) ExportLogs(ctx context.Context, name string, fn func(api.LogLine) error) error {
	f.mu.Lock()
	s, err := f.site(name)
	var lines []api.LogLine
	if err == nil {
		lines = slices.Clone(s.logs)
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	for _, l := range lines {
		if err := fn(l); err != nil {
			return err
		}
	}
	return nil
}

// FollowLogs implements api.Backend.
func (f *Fake) FollowLogs(ctx context.Context, name string, tail int, process string, sink api.LogSink) ([]api.LogLine, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return nil, nil, err
	}
	lines := filterLines(s.logs, process)
	initial := slices.Clone(lines[max(0, len(lines)-tail):])
	f.nextSub++
	k := f.nextSub
	f.logSubs[k] = logSub{site: name, sink: sink}
	return initial, f.unsub(func() { delete(f.logSubs, k) }), nil
}

// ---- Backend: environment ------------------------------------------------------

func buildTime(typ, key string) bool {
	return typ == api.TypeStatic || typ == api.TypeNextJS && strings.HasPrefix(key, "NEXT_PUBLIC_")
}

func (f *Fake) envListLocked(s *fsite) api.EnvList {
	out := api.EnvList{Vars: []api.EnvVar{}, Pending: s.site.Pending}
	for k, v := range s.env {
		out.Vars = append(out.Vars, api.EnvVar{Key: k, BuildTime: buildTime(s.site.Type, k), UpdatedAt: api.T(v.updated)})
	}
	return out
}

// ListEnv implements api.Backend.
func (f *Fake) ListEnv(ctx context.Context, name string) (api.EnvList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return api.EnvList{}, err
	}
	return f.envListLocked(s), nil
}

// RevealEnv implements api.Backend.
func (f *Fake) RevealEnv(ctx context.Context, name, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return "", err
	}
	v, ok := s.env[key]
	if !ok {
		return "", api.ErrNotFound("There's no variable with that name.")
	}
	return v.value, nil
}

// PatchEnv implements api.Backend.
func (f *Fake) PatchEnv(ctx context.Context, name string, set map[string]string, del []string) (api.EnvPatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return api.EnvPatchResult{}, err
	}
	for _, k := range del {
		if _, ok := s.env[k]; !ok {
			return api.EnvPatchResult{}, api.ErrNotFound("There's no variable named "+k+".").WithField("delete", "There's no variable named "+k+".")
		}
	}
	now := time.Now()
	var changed []string
	for k, v := range set {
		if old, ok := s.env[k]; ok && old.value == v {
			continue
		}
		s.env[k] = envVal{v, now}
		changed = append(changed, k)
	}
	for _, k := range del {
		delete(s.env, k)
		changed = append(changed, k)
	}
	rebuildKeys := []string{}
	for _, k := range changed {
		if buildTime(s.site.Type, k) {
			rebuildKeys = append(rebuildKeys, k)
		}
	}
	if len(changed) > 0 && s.site.Release != nil {
		if len(rebuildKeys) > 0 {
			f.setPendingLocked(s, "rebuild", "env")
		} else {
			f.setPendingLocked(s, "restart", "env")
		}
		f.emitSiteLocked(s)
	}
	return api.EnvPatchResult{EnvList: f.envListLocked(s), RebuildKeys: rebuildKeys}, nil
}

// ImportEnvFiles implements api.Backend: the fake has no folders to read.
func (f *Fake) ImportEnvFiles(ctx context.Context, name string, overwrite bool) (api.EnvImportResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.site(name); err != nil {
		return api.EnvImportResult{}, err
	}
	return api.EnvImportResult{}, api.ErrNotFound("There are no env files with settings in the site's folder.")
}

// SetHiddenEnv implements api.Backend: the fake's sites have no example
// file unless a test gives one, so this only marks its lines.
func (f *Fake) SetHiddenEnv(ctx context.Context, name string, names []string) (api.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(name)
	if err != nil {
		return api.Site{}, err
	}
	if p := s.site.ProjectEnv; p != nil {
		c := *p
		c.Lines = slices.Clone(p.Lines)
		for i, l := range c.Lines {
			if l.Kind == "variable" {
				c.Lines[i].Hidden = slices.Contains(names, l.Name) && !l.Set && !l.Provided
			}
		}
		s.site.ProjectEnv = &c
		f.emitSiteLocked(s)
	}
	return cloneSite(s.site), nil
}

// Subscribe implements api.Backend.
func (f *Fake) Subscribe(ctx context.Context, sink api.EventSink) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextSub++
	k := f.nextSub
	f.eventSubs[k] = sink
	return f.unsub(func() { delete(f.eventSubs, k) }), nil
}
