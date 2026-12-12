//go:build windows

package engine

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/deploy"
	"nextserver/internal/detect"
	"nextserver/internal/logs"
	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/proxy"
	"nextserver/internal/redis"
	"nextserver/internal/secrets"
	"nextserver/internal/source"
	"nextserver/internal/store"
	"nextserver/internal/supervisor"
	"nextserver/internal/tools"
)

// Setting keys the engine reads and writes in the store.
const (
	SettingProxyPort   = "proxy.port"
	SettingLogMaxMB    = "logs.maxFileMB"
	SettingLogKeep     = "logs.keepFiles"
	DefaultProxyPort   = 80
	settingActionsKeyF = "site/%d/actions-key"
)

// Options configure an Engine.
type Options struct {
	Layout  paths.Layout
	Store   *store.Store
	Secrets *secrets.Box
	Runner  proc.Runner
	// Tools is normally *tools.Manager.
	Tools  deploy.Toolchain
	Logger *slog.Logger
	// ShimPath is the installed shutdown preload script (shim.Install).
	ShimPath string
	// ProxyHost is the proxy's bind host ("" = all interfaces). The port
	// comes from the proxy.port setting, else ProxyPort, else 80.
	ProxyHost string
	ProxyPort int
	// ForceProxyPort makes ProxyPort win over the saved setting for this
	// run (an explicit --proxy-port). The setting is not changed.
	ForceProxyPort bool
	// AdminPort, if set, returns the admin listener's port, which a
	// suggested proxy port never is.
	AdminPort func() int
	// PortRange is where site port blocks come from (default
	// store.DefaultPortRange).
	PortRange store.PortRange
	// Sources overrides the source fetchers (tests); default anonymous
	// GitHub plus local folders.
	Sources *source.Sources
	// Isolation, if set, is the runner's per-site side (helper processes
	// or, in service mode, one service per site). nil: sites run as this
	// process's account and need no per-site cleanup.
	Isolation SiteIsolation
	// Supervisor overrides supervisor timings (tests). Layout, Runner,
	// Proxy, ShimPath, Resolver and callbacks are always set by the engine.
	Supervisor supervisor.Options
	// HealthTimeout bounds the deploy health step (default 60 s).
	HealthTimeout time.Duration
	// InspectTimeout bounds Inspect, the add-site form's preview (default
	// 14 s; the API promises 15).
	InspectTimeout time.Duration
	// WorkInspectTimeout bounds the inspections that create or change a
	// site, including the import job's (default 10 minutes): a large
	// repository that has to be downloaded to be checked takes what it
	// takes.
	WorkInspectTimeout time.Duration
	// BackgroundSettle is how long a deploy watches new background processes
	// for an exit right after their start (default 10 s).
	BackgroundSettle time.Duration
	// GitHub, if set, is polled for new commits of GitHub sites with
	// auto-deploy on (SPEC section 7, "Triggers"). nil: no auto-deploy.
	GitHub Watcher
	// PollInterval is how often each branch is checked (default 60 s).
	PollInterval time.Duration
	// FolderPollInterval is how often watched local folders are scanned for
	// changes (default DefaultFolderPollInterval).
	FolderPollInterval time.Duration
	// FolderSettle is how long a local folder must stay quiet after a change
	// before a deploy starts (default DefaultFolderSettle; negative disables).
	FolderSettle time.Duration

	// Per-site Redis (SPEC section 9a; redis.go).
	// RedisTools provides the Redis build; nil uses Tools when it has the
	// methods (*tools.Manager does), else Redis can't be turned on.
	RedisTools RedisTools
	// NewRedis builds a site's server; nil uses redis.New (tests fake it).
	NewRedis func(redis.Options) (RedisServer, error)
	// ReservedPorts returns ports a site's Redis must not take besides the
	// sites port and the site port blocks (the admin and database ports).
	ReservedPorts func() []int
	// RedisPorts is the range Redis ports are picked from (zero: 6380-6479).
	RedisPorts [2]int
	// RedisCheckPort reports whether a port can be bound now; nil uses
	// redis.CheckPort.
	RedisCheckPort func(port int) error
	// RedisReadyWait bounds how long site code waits at start for its Redis
	// (default 60 s); RedisStatsEvery is how often memory and keys are
	// measured (default 30 s); RedisBackoff is the wait before restart n
	// after a crash (default 1 s doubling to 30 s).
	RedisReadyWait  time.Duration
	RedisStatsEvery time.Duration
	RedisBackoff    func(failure int) time.Duration

	// Imports is what Import from Docker needs besides the engine (SPEC
	// section 14; imports.go). Zero: Docker import is not available.
	Imports ImportDeps

	// Requirements is what checking an app's requirements needs (SPEC
	// section 21; requirements.go). Zero checks less.
	Requirements RequirementsDeps
}

// SiteIsolation is implemented by a runner that runs each site's processes
// somewhere of their own (worker.Runner).
type SiteIsolation interface {
	// Account returns the account the site's processes run as; nil means
	// this process's own. The site's shutdown pipes admit it.
	Account(site string) (*windows.SID, error)
	// RemoveSite is called while a site is deleted, after its processes
	// have stopped and before its folders are removed: it stops the site's
	// worker and removes what was set up for it (service mode: the site's
	// service, folder permissions and account profile).
	RemoveSite(ctx context.Context, site string) error
}

// RemoveSiteTimeout bounds SiteIsolation.RemoveSite during a delete.
const RemoveSiteTimeout = 90 * time.Second

// Engine is the facade over supervisor, deployer, proxy and store.
type Engine struct {
	o       Options
	log     *slog.Logger
	st      *store.Store
	layout  paths.Layout
	proxy   *proxy.Proxy
	sup     *supervisor.Supervisor
	dep     *deploy.Deployer
	sources *source.Sources
	poll    *poller
	fwatch  *folderWatcher
	bus     *bus
	notify  *notifier

	mu        sync.Mutex
	names     map[int64]string // site ID -> name
	siteLocks map[string]*sync.Mutex
	port      int   // the configured proxy port, listening or not
	listenErr error // why the proxy does not listen on port (nil: it does)
	started   bool
	closed    bool
	downloads map[string]*Download
	dlAt      map[string]time.Time
	toolSizes map[string]int64
	redis     map[string]*redisRun   // site name -> its Redis at run time
	redisInst map[string]RedisServer // site name -> its running server
	restoring map[string]bool        // sites a backup restore holds (no deploys)
	imp       *importer              // imports from Docker (imports.go)
	inst      *installs              // winget runs (requirements.go)
}

// New builds an engine. Call Start, then Close.
func New(o Options) (*Engine, error) {
	if o.Store == nil || o.Secrets == nil || o.Runner == nil || o.Tools == nil {
		return nil, errors.New("engine: Store, Secrets, Runner and Tools are required")
	}
	if o.Layout.Root() == "" {
		return nil, errors.New("engine: Layout is required")
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.PortRange == (store.PortRange{}) {
		o.PortRange = store.DefaultPortRange()
	}
	if o.InspectTimeout <= 0 {
		o.InspectTimeout = 14 * time.Second
	}
	if o.WorkInspectTimeout <= 0 {
		o.WorkInspectTimeout = 10 * time.Minute
	}
	if o.NewRedis == nil {
		o.NewRedis = func(ro redis.Options) (RedisServer, error) {
			in, err := redis.New(ro)
			if err != nil {
				return nil, err
			}
			return in, nil
		}
	}
	if o.RedisCheckPort == nil {
		o.RedisCheckPort = redis.CheckPort
	}
	if o.RedisReadyWait <= 0 {
		o.RedisReadyWait = 60 * time.Second
	}
	if o.RedisStatsEvery <= 0 {
		o.RedisStatsEvery = 30 * time.Second
	}
	if o.RedisBackoff == nil {
		o.RedisBackoff = func(n int) time.Duration { return min(time.Second<<min(n-1, 5), 30*time.Second) }
	}
	e := &Engine{o: o, log: o.Logger, st: o.Store, layout: o.Layout, bus: newBus(), notify: newNotifier(),
		names: map[int64]string{}, siteLocks: map[string]*sync.Mutex{}, downloads: map[string]*Download{},
		dlAt: map[string]time.Time{}, toolSizes: map[string]int64{}, redis: map[string]*redisRun{}, redisInst: map[string]RedisServer{}, restoring: map[string]bool{}}
	e.imp = newImporter(o.Imports)
	e.inst = &installs{byID: map[string]*RequirementInstall{}}
	e.sources = o.Sources
	if e.sources == nil {
		e.sources = source.NewSources()
	}
	if e.sources.Folder != nil {
		e.sources.Folder.SkipAbs = append(e.sources.Folder.SkipAbs, o.Layout.Root())
	}
	e.proxy = proxy.New(proxy.Options{Logger: o.Logger.With("component", "proxy")})

	so := o.Supervisor
	so.Layout, so.Runner, so.Proxy, so.ShimPath = o.Layout, o.Runner, e.proxy, o.ShimPath
	so.SiteAccount = nil
	if o.Isolation != nil {
		so.SiteAccount = o.Isolation.Account
	}
	so.Logger = o.Logger.With("component", "supervisor")
	so.Resolver = supervisor.ResolverFunc(func(ctx context.Context, site string, releaseID int64) (supervisor.Launch, error) {
		return e.dep.Launch(ctx, site, releaseID)
	})
	so.Background = bgResolver{e}
	so.OnChange = func(name string) { e.notify.siteChanged(name, e.publishSite) }
	so.OnStats = func(stats []supervisor.Stat) {
		out := make([]SiteStat, 0, len(stats))
		for _, s := range stats {
			ss := SiteStat{Name: s.Site, MemoryBytes: s.MemoryBytes, CPUPercent: s.CPUPercent, Processes: []ProcessStat{}}
			for _, p := range s.Processes {
				n := p.Name
				if n == "" {
					n = WebProcess
				}
				ss.Processes = append(ss.Processes, ProcessStat{Name: n, MemoryBytes: p.MemoryBytes, CPUPercent: p.CPUPercent})
			}
			out = append(out, ss)
		}
		e.bus.publish(Event{Kind: EventStats, Stats: out})
	}
	so.LogOptions = e.logOptions
	e.sup = supervisor.New(so)
	if o.GitHub != nil {
		e.poll = newPoller(e, o.GitHub, o.PollInterval)
	}
	e.fwatch = newFolderWatcher(e, o.FolderPollInterval, o.FolderSettle)
	e.dep = deploy.New(deploy.Options{
		Layout: o.Layout, Store: o.Store, Runner: o.Runner, Tools: o.Tools, Sources: e.sources, Supervisor: e.sup,
		Env: envSource{e}, Logger: o.Logger.With("component", "deploy"), HealthTimeout: o.HealthTimeout, BackgroundSettle: o.BackgroundSettle,
		OnDeploy: func(d store.Deploy, m deploy.Meta) {
			e.notify.do(func() { e.publishDeploy(d, m) })
		},
		OnFinished: func(d store.Deploy, m deploy.Meta) {
			e.notify.do(func() { e.deployFinished(d, m) })
		},
		OnToolProgress: e.toolProgress,
		OnFetched: func(ctx context.Context, site store.Site, releaseDir string, det detect.Result, first bool) []string {
			return e.releaseRequirements(ctx, site, releaseDir, det, first)
		},
		DockerBuildCommand: e.dockerBuildCommand,
	})
	return e, nil
}

// logOptions reads the app-log rotation settings.
func (e *Engine) logOptions() logs.Options {
	o := logs.DefaultOptions()
	ctx := context.Background()
	if v, err := e.st.GetSetting(ctx, SettingLogMaxMB); err == nil {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 1000 {
			o.MaxBytes = int64(n) << 20
		}
	}
	if v, err := e.st.GetSetting(ctx, SettingLogKeep); err == nil {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 50 {
			o.MaxFiles = n
		}
	}
	return o
}

// Start recovers interrupted deploys, registers every site, binds the
// proxy and starts every enabled site the user did not stop.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return errors.New("engine: already started")
	}
	e.started = true
	e.mu.Unlock()
	if err := e.recoverImports(ctx); err != nil {
		return err
	}
	if n, err := e.dep.Recover(ctx); err != nil {
		return err
	} else if n > 0 {
		e.log.Warn("marked interrupted deploys as failed", "count", n)
	}
	if entries, err := os.ReadDir(e.layout.SitesDir()); err == nil {
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), ".inspect-") {
				os.RemoveAll(filepath.Join(e.layout.SitesDir(), ent.Name()))
			}
		}
	}
	sites, err := e.st.ListSites(ctx)
	if err != nil {
		return err
	}
	for _, s := range sites {
		if err := e.register(ctx, s); err != nil {
			return err
		}
	}
	// A taken port is not fatal: sites run, and the admin UI offers
	// another port (SetProxyPort).
	port := e.ConfiguredProxyPort(ctx)
	err = e.proxy.Listen(proxy.ListenAddr(e.o.ProxyHost, port))
	e.mu.Lock()
	if err == nil {
		port = e.proxy.Addr().(*net.TCPAddr).Port
	}
	e.port, e.listenErr = port, err
	e.mu.Unlock()
	if err != nil {
		e.log.Warn("the sites port can't be used; sites are not reachable until another port is chosen in Settings",
			"port", port, "reason", proxy.BindReason(err), "heldBy", proxy.PortHolder(port), "err", err)
	}
	for _, s := range sites {
		if !s.Enabled || s.DesiredState != store.DesiredRunning || s.CurrentReleaseID == 0 {
			continue
		}
		if err := e.startRelease(ctx, s); err != nil {
			e.log.Warn("start site at boot", "site", s.Name, "err", err)
		}
	}
	if e.poll != nil {
		e.poll.start()
	}
	if e.fwatch != nil {
		e.fwatch.start()
	}
	return nil
}

// ConfiguredProxyPort is the port Start binds: Options.ProxyPort when
// ForceProxyPort is set, else the proxy.port setting, else
// Options.ProxyPort, else 80.
func (e *Engine) ConfiguredProxyPort(ctx context.Context) int {
	port := e.o.ProxyPort
	if !e.o.ForceProxyPort || port == 0 {
		if v, err := e.st.GetSetting(ctx, SettingProxyPort); err == nil {
			if p, err := strconv.Atoi(v); err == nil && p > 0 && p < 65536 {
				port = p
			}
		}
	}
	if port == 0 {
		port = DefaultProxyPort
	}
	return port
}

// register tells supervisor and proxy about a site.
func (e *Engine) register(ctx context.Context, s store.Site) error {
	if err := e.sup.Register(supervisor.SiteConfig{Name: s.Name, Static: s.Type == store.SiteStatic, PortBase: s.PortBase, PortCount: s.PortCount,
		Background: backgroundNamesOf(s.Background)}); err != nil {
		return err
	}
	ds, err := e.st.ListDomains(ctx, s.ID)
	if err != nil {
		return err
	}
	var hosts []string
	for _, d := range ds {
		hosts = append(hosts, d.Hostname)
	}
	e.proxy.SetSite(s.Name, hosts)
	if rs, err := e.st.ListSiteRedirects(ctx, s.ID); err == nil {
		e.proxy.SetRedirects(s.Name, toProxyRedirects(rs))
	}
	e.mu.Lock()
	e.names[s.ID] = s.Name
	if e.siteLocks[s.Name] == nil {
		e.siteLocks[s.Name] = &sync.Mutex{}
	}
	e.mu.Unlock()
	return nil
}

// lockSite serialises user actions on one site.
func (e *Engine) lockSite(name string) func() {
	e.mu.Lock()
	m := e.siteLocks[name]
	if m == nil {
		m = &sync.Mutex{}
		e.siteLocks[name] = m
	}
	e.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// startRelease starts the site's current release (process or folder).
func (e *Engine) startRelease(ctx context.Context, s store.Site) error {
	if s.Type == store.SiteStatic {
		rel, err := e.st.GetRelease(ctx, s.CurrentReleaseID)
		if err != nil {
			return err
		}
		rm := deploy.ParseReleaseMeta(rel.Meta)
		if rm.Live != "" {
			// A live-folder release serves the site's source folder itself
			// (its release folder is an empty placeholder; deploy/live.go).
			return e.sup.ServeStatic(s.Name, rel.ID, rm.Live)
		}
		dir := rel.Folder
		if rm.RootDir != "" {
			dir = filepath.Join(dir, filepath.FromSlash(rm.RootDir))
		}
		return e.sup.ServeStatic(s.Name, rel.ID, filepath.Join(dir, filepath.FromSlash(rm.OutputDir)))
	}
	return e.sup.Start(s.Name, s.CurrentReleaseID)
}

// Close cancels deploys, stops every site (graceful, bounded by ctx) and
// the proxy, and ends every subscription. Desired states are kept, so the
// same sites start at the next Start.
func (e *Engine) Close(ctx context.Context) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	e.mu.Unlock()
	if e.poll != nil {
		e.poll.stop()
	}
	if e.fwatch != nil {
		e.fwatch.stop()
	}
	// Import jobs stop first; one cut off here is marked interrupted at the
	// next start (recoverImports).
	e.imp.close()
	derr := e.dep.Close(ctx)
	serr := e.sup.Close(ctx)
	// Each site's Redis stops after its site (it saves its data).
	e.closeRedis()
	perr := e.proxy.Close(ctx)
	e.notify.close()
	e.bus.close()
	return errors.Join(derr, serr, perr)
}

// Subscribe returns a subscription to engine events. buffer is the number
// of events it may fall behind before it is dropped (minimum 16).
func (e *Engine) Subscribe(buffer int) *Subscription { return e.bus.subscribe(buffer) }

// AppLog returns the site's app log for tail, search and follow.
func (e *Engine) AppLog(name string) (*logs.Log, error) {
	if l := e.sup.Log(name); l != nil {
		return l, nil
	}
	return nil, errf(CodeNotFound, "There is no site with that name.")
}

// ---- settings and system ----

// ProxyPort is the configured proxy port, whether the proxy listens on it
// or not (see Proxy).
func (e *Engine) ProxyPort() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.port
}

// Proxy returns the proxy listener's state. When it does not listen, it
// names the reason and, if it can be found, the program holding the port,
// and suggests a port the proxy could bind now.
func (e *Engine) Proxy() ProxyState {
	e.mu.Lock()
	port, err := e.port, e.listenErr
	e.mu.Unlock()
	st := ProxyState{Port: port, Listening: err == nil}
	if err != nil {
		st.Reason = proxy.BindReason(err)
		st.HeldBy = proxy.PortHolder(port)
		avoid := []int{port}
		if e.o.AdminPort != nil {
			avoid = append(avoid, e.o.AdminPort())
		}
		st.SuggestedPort = proxy.SuggestPort(e.o.ProxyHost, avoid...)
	}
	return st
}

// SetProxyPort binds the proxy to port and saves the setting. The old
// listener closes after the new one is bound and lets its in-flight
// requests finish (Proxy.Listen). If port cannot be bound, nothing
// changes. Asking for the current port again retries it when the proxy
// does not listen. Every site's localUrl changes, so a site event is sent
// for each.
func (e *Engine) SetProxyPort(ctx context.Context, port int) error {
	if port < 1 || port > 65535 {
		return fieldErr(CodeInvalidInput, "proxyPort", "Use a port from 1 to 65535.")
	}
	e.mu.Lock()
	same := port == e.port && e.listenErr == nil
	e.mu.Unlock()
	if same {
		return nil
	}
	if err := e.proxy.Listen(proxy.ListenAddr(e.o.ProxyHost, port)); err != nil {
		m := fmt.Sprintf("Port %d is taken by another program.", port)
		if h := proxy.PortHolder(port); h != "" {
			m = fmt.Sprintf("Port %d is in use by %s.", port, h)
		} else if proxy.BindReason(err) == proxy.ReasonNotAllowed {
			m = fmt.Sprintf("Windows doesn't allow port %d to be used.", port)
		}
		return &Error{Code: CodePortInUse, Message: m, Fields: map[string]string{"proxyPort": m}, Err: err}
	}
	e.mu.Lock()
	e.port, e.listenErr = port, nil
	e.mu.Unlock()
	e.log.Info("sites port changed", "port", port)
	if err := e.st.SetSetting(ctx, SettingProxyPort, strconv.Itoa(port)); err != nil {
		return err
	}
	sites, _ := e.st.ListSites(ctx)
	for _, s := range sites {
		e.notify.siteChanged(s.Name, e.publishSite)
	}
	e.notify.do(func() { e.publishSystem() })
	return nil
}

// LogSettings returns the app-log rotation settings: the file size in MB
// and the number of files kept.
func (e *Engine) LogSettings() (maxFileMB, keepFiles int) {
	o := e.logOptions()
	return int(o.MaxBytes >> 20), o.MaxFiles
}

// SetLogSettings saves the app-log rotation settings (nil = unchanged;
// maxFileMB 1-1000, keepFiles 1-50) and applies them to every open app log
// at its next rotation.
func (e *Engine) SetLogSettings(ctx context.Context, maxFileMB, keepFiles *int) error {
	if maxFileMB != nil && (*maxFileMB < 1 || *maxFileMB > 1000) {
		return fieldErr(CodeInvalidInput, "logs.maxFileMB", "Use a size from 1 to 1000 MB.")
	}
	if keepFiles != nil && (*keepFiles < 1 || *keepFiles > 50) {
		return fieldErr(CodeInvalidInput, "logs.keepFiles", "Keep from 1 to 50 files.")
	}
	if maxFileMB != nil {
		if err := e.st.SetSetting(ctx, SettingLogMaxMB, strconv.Itoa(*maxFileMB)); err != nil {
			return err
		}
	}
	if keepFiles != nil {
		if err := e.st.SetSetting(ctx, SettingLogKeep, strconv.Itoa(*keepFiles)); err != nil {
			return err
		}
	}
	o := e.logOptions()
	e.mu.Lock()
	names := make([]string, 0, len(e.names))
	for _, n := range e.names {
		names = append(names, n)
	}
	e.mu.Unlock()
	for _, n := range names {
		if l := e.sup.Log(n); l != nil {
			l.SetRotation(o.MaxBytes, o.MaxFiles)
		}
	}
	return nil
}

// toolProgress tracks downloads for System and system events.
func (e *Engine) toolProgress(p tools.Progress) {
	key := p.Tool + "@" + p.Version
	e.mu.Lock()
	d := e.downloads[key]
	if d == nil {
		d = &Download{Name: p.Tool, Version: strings.TrimPrefix(p.Version, "v")}
		e.downloads[key] = d
	}
	switch p.Phase {
	case tools.PhaseDownload:
		d.State, d.ReceivedBytes = "downloading", p.Done
		if p.Total > 0 {
			t := p.Total
			d.TotalBytes = &t
		}
	case tools.PhaseVerify:
		d.State = "verifying"
	case tools.PhaseUnpack:
		d.State = "extracting"
	case tools.PhaseDone:
		delete(e.downloads, key)
	}
	throttle := p.Phase == tools.PhaseDownload && time.Since(e.dlAt[key]) < 500*time.Millisecond
	if !throttle {
		e.dlAt[key] = time.Now()
	}
	e.mu.Unlock()
	if !throttle {
		e.notify.do(func() { e.publishSystem() })
	}
}

func (e *Engine) publishSystem() {
	s := e.System(context.Background())
	e.bus.publish(Event{Kind: EventSystem, System: &s})
}

// System returns the proxy port, installed tools and downloads.
func (e *Engine) System(ctx context.Context) System {
	out := System{ProxyPort: e.ProxyPort(), Proxy: e.Proxy(), Tools: []Tool{}, Downloads: []Download{}}
	used := map[string][]string{}
	if sites, err := e.st.ListSites(ctx); err == nil {
		for _, s := range sites {
			if s.CurrentReleaseID == 0 {
				continue
			}
			if r, err := e.st.GetRelease(ctx, s.CurrentReleaseID); err == nil {
				if r.NodeVersion != "" {
					k := "node@" + strings.TrimPrefix(r.NodeVersion, "v")
					used[k] = append(used[k], s.Name)
				}
				if v, ok := strings.CutPrefix(r.PackageManager, "pnpm@"); ok {
					used["pnpm@"+v] = append(used["pnpm@"+v], s.Name)
				}
			}
		}
		if rs, err := e.st.ListSiteRedis(ctx); err == nil {
			names := map[int64]string{}
			for _, s := range sites {
				names[s.ID] = s.Name
			}
			for _, r := range rs {
				if r.Enabled && names[r.SiteID] != "" {
					used["redis@"+tools.RedisVersion] = append(used["redis@"+tools.RedisVersion], names[r.SiteID])
				}
			}
		}
	}
	for _, tool := range []string{"node", "pnpm", "postgres", "cloudflared", "redis"} {
		dir := filepath.Join(e.layout.ToolsDir(), tool)
		entries, _ := os.ReadDir(dir)
		for _, ent := range entries {
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, ent.Name(), ".nextserver-install.json")); err != nil {
				continue
			}
			v := strings.TrimPrefix(ent.Name(), "v")
			k := tool + "@" + v
			users := used[k]
			if users == nil {
				users = []string{}
			}
			sort.Strings(users)
			out.Tools = append(out.Tools, Tool{Name: tool, Version: v, SizeBytes: e.toolSize(filepath.Join(dir, ent.Name())), UsedBy: users})
		}
	}
	e.mu.Lock()
	for key, d := range e.downloads {
		// The tool manager reports no failures: a download that has not
		// moved for two minutes failed (its deploy says why); it stays
		// listed as failed for ten minutes (docs/api.md section 3).
		idle := time.Since(e.dlAt[key])
		if d.State != "failed" && idle > 2*time.Minute {
			d.State, d.Error = "failed", "The download stopped. Check the server's internet connection."
		}
		if d.State == "failed" && idle > 10*time.Minute {
			delete(e.downloads, key)
			delete(e.dlAt, key)
			continue
		}
		out.Downloads = append(out.Downloads, *d)
	}
	e.mu.Unlock()
	sort.Slice(out.Downloads, func(i, j int) bool {
		return out.Downloads[i].Name+out.Downloads[i].Version < out.Downloads[j].Name+out.Downloads[j].Version
	})
	return out
}

func (e *Engine) toolSize(dir string) int64 {
	e.mu.Lock()
	if n, ok := e.toolSizes[dir]; ok {
		e.mu.Unlock()
		return n
	}
	e.mu.Unlock()
	var n int64
	filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	e.mu.Lock()
	e.toolSizes[dir] = n
	e.mu.Unlock()
	return n
}

// bgResolver launches background processes through the deployer.
type bgResolver struct{ e *Engine }

func (r bgResolver) LaunchBackground(ctx context.Context, site, process string, releaseID int64) (supervisor.Launch, error) {
	return r.e.dep.LaunchBackground(ctx, site, process, releaseID)
}

// ---- secrets ----

type envSource struct{ e *Engine }

func envAAD(siteID int64, key string) []byte { return []byte(fmt.Sprintf("env/%d/%s", siteID, key)) }

// SiteVars implements deploy.EnvSource.
func (s envSource) SiteVars(ctx context.Context, site store.Site) (map[string]string, error) {
	vars, err := s.e.st.ListEnvVars(ctx, site.ID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(vars))
	for _, v := range vars {
		pt, err := s.e.o.Secrets.Open(v.Ciphertext, envAAD(site.ID, v.Key))
		if err != nil {
			return nil, fmt.Errorf("decrypt variable %s: %w", v.Key, err)
		}
		out[v.Key] = string(pt)
	}
	return out, nil
}

// HiddenEnv implements deploy.EnvSource: the names hidden on the
// environment page, read from the site's current row.
func (s envSource) HiddenEnv(ctx context.Context, site store.Site) []string {
	if cur, err := s.e.st.GetSite(ctx, site.ID); err == nil {
		site = cur
	}
	return parseSiteMeta(site.Meta).EnvHidden
}

// ActionsKey implements deploy.EnvSource: a 32-byte key generated once per
// site, stored sealed in the settings table.
func (s envSource) ActionsKey(ctx context.Context, site store.Site) (string, error) {
	return s.e.actionsKey(ctx, site.ID)
}

func (e *Engine) actionsKey(ctx context.Context, siteID int64) (string, error) {
	name := fmt.Sprintf(settingActionsKeyF, siteID)
	aad := []byte(name)
	if v, err := e.st.GetSetting(ctx, name); err == nil {
		ct, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return "", err
		}
		pt, err := e.o.Secrets.Open(ct, aad)
		if err != nil {
			return "", err
		}
		return string(pt), nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	key := base64.StdEncoding.EncodeToString(raw[:])
	ct, err := e.o.Secrets.Seal([]byte(key), aad)
	if err != nil {
		return "", err
	}
	if err := e.st.SetSetting(ctx, name, base64.StdEncoding.EncodeToString(ct)); err != nil {
		return "", err
	}
	return key, nil
}
