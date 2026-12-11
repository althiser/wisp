//go:build windows

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"nextserver/internal/logs"
	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/proxy"
	"nextserver/internal/shim"
)

// Status is a site's process state (docs/api.md section 5.3).
type Status string

// Statuses.
const (
	StatusStopped  Status = "stopped"
	StatusStarting Status = "starting"
	StatusRunning  Status = "running"
	StatusStopping Status = "stopping"
	StatusCrashed  Status = "crashed"
)

// ErrInvalidState is returned when an action is not valid in the site's
// current status.
var ErrInvalidState = errors.New("supervisor: action not valid in the site's current state")

// ErrUnknownSite is returned for a site that was never registered.
var ErrUnknownSite = errors.New("supervisor: unknown site")

// Launch says how to run one release. The supervisor adds PORT, the shim
// variables and (for next start) -p/-H.
type Launch struct {
	ReleaseID int64
	// Label names the release in log lines ("version 12"); default
	// "release <id>".
	Label      string
	Exe        string // absolute
	Args       []string
	Dir        string
	Env        *proc.Env
	NextStart  bool
	// Standalone: the app is a Next.js standalone server (node server.js).
	Standalone bool
	HealthPath string
	// Degraded: the app runs under a wrapper that may swallow the shutdown
	// signal (logged once per start).
	Degraded bool
	// Wrapped: the root process starts the app in a child (a package
	// manager or tsx), so the shutdown pipe accepts the first descendant
	// that connects. Implied by Degraded.
	Wrapped bool
}

// Resolver builds the Launch for a site's release. It is called for every
// start, including restarts after a crash.
type Resolver interface {
	Launch(ctx context.Context, site string, releaseID int64) (Launch, error)
}

// ResolverFunc adapts a function to Resolver.
type ResolverFunc func(ctx context.Context, site string, releaseID int64) (Launch, error)

// Launch implements Resolver.
func (f ResolverFunc) Launch(ctx context.Context, site string, releaseID int64) (Launch, error) {
	return f(ctx, site, releaseID)
}

// Options configure a Supervisor. Zero durations use the SPEC defaults.
type Options struct {
	Layout   paths.Layout
	Runner   proc.Runner
	Proxy    *proxy.Proxy
	ShimPath string // installed preload script (shim.Install)
	// SiteAccount, if set, returns the account a site's processes run as
	// when that is not this process's own (service mode: the site's service
	// account). The shutdown pipe admits it. nil, or a nil SID, adds none.
	SiteAccount func(site string) (*windows.SID, error)
	Resolver    Resolver
	// Background launches background processes; nil uses Resolver when it
	// implements BackgroundResolver.
	Background BackgroundResolver
	Logger     *slog.Logger
	// LogOptions returns the rotation settings for app logs; nil uses
	// logs.DefaultOptions.
	LogOptions func() logs.Options
	// OnChange is called (never under a lock, never concurrently for one
	// site's transitions in a way that reorders them) after a site's state
	// changes. It must not block.
	OnChange func(site string)
	// OnStats receives each stats tick. It must not block.
	OnStats func([]Stat)

	StopTimeout   time.Duration // shim grace period before terminate, 30 s
	DrainTimeout  time.Duration // retire drain budget, 30 s
	HealthTimeout time.Duration // 60 s
	BackoffBase   time.Duration // 1 s
	BackoffMax    time.Duration // 30 s
	CrashWindow   time.Duration // 2 min
	CrashLimit    int           // 5
	StatsInterval time.Duration // 5 s
	// ShimWait (2 s) is how long stopping a just-started background process
	// waits for its shim to connect before giving up on a graceful stop.
	ShimWait time.Duration
}

func (o *Options) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&o.StopTimeout, 30*time.Second)
	set(&o.DrainTimeout, 30*time.Second)
	set(&o.HealthTimeout, 60*time.Second)
	set(&o.BackoffBase, time.Second)
	set(&o.BackoffMax, 30*time.Second)
	set(&o.CrashWindow, 2*time.Minute)
	set(&o.StatsInterval, 5*time.Second)
	set(&o.ShimWait, 2*time.Second)
	if o.CrashLimit <= 0 {
		o.CrashLimit = 5
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.LogOptions == nil {
		o.LogOptions = logs.DefaultOptions
	}
	if o.OnChange == nil {
		o.OnChange = func(string) {}
	}
	if o.OnStats == nil {
		o.OnStats = func([]Stat) {}
	}
}

// SiteConfig registers a site.
type SiteConfig struct {
	Name      string
	Static    bool
	PortBase  int
	PortCount int
	// HealthHost is the Host header for health checks ("<name>.localhost"
	// if empty).
	HealthHost string
	// Background names the site's background processes, in order. A
	// changed list applies at the next start, restart or StartBackground.
	Background []string
}

// Crash describes repeated failures (docs/api.md site.crash).
type Crash struct {
	ExitCode int
	At       time.Time
	Count    int
	RetryAt  time.Time // zero once crashed (no more retries)
	// Output is the process's last lines before this failure (oldest
	// first; nil when it never started), for suggestions (SPEC 21).
	Output []string
}

// outputLines is the text of an instance's last lines.
func outputLines(inst *Instance) []string {
	var out []string
	for _, l := range inst.Output() {
		out = append(out, l.Text)
	}
	return out
}

// ProcessInfo describes the supervised process (docs/api.md site.process).
type ProcessInfo struct {
	PID         int
	Port        int
	StartedAt   time.Time
	MemoryBytes uint64
	CPUPercent  float64
	Restarts    int
}

// State is a snapshot of a site.
type State struct {
	Status    Status
	ChangedAt time.Time
	Serving   bool
	ReleaseID int64 // release the supervisor runs or last ran
	Process   *ProcessInfo
	Crash     *Crash
	// Background is every background process: the configured ones in
	// order, then any still stopping that are no longer configured.
	Background []ProcessState
}

// Stat is one site's resource sample: the website's numbers, and every
// running process's (website "" first) in Processes.
type Stat struct {
	Site        string
	MemoryBytes uint64
	CPUPercent  float64
	Processes   []ProcessStat
}

// ProcessStat is one process's resource sample ("" is the website).
type ProcessStat struct {
	Name        string
	MemoryBytes uint64
	CPUPercent  float64
}

// Instance is one started release process.
type Instance struct {
	Site      string
	ReleaseID int64
	Port      int
	PID       int
	StartedAt time.Time
	// HealthPath is the release's health check path.
	HealthPath string
	// Label names the release in log lines.
	Label string
	// Process is the background process name ("" for the website).
	Process string
	// NextStart and Standalone say how the website was started (Launch).
	NextStart, Standalone bool

	bg       *bgProc // nil for the website
	owner    *site
	lastLine *lastLine
	proc     proc.Process
	pipe     *shim.Pipe
	up       *proxy.Upstream
	out, err *logs.StreamWriter
	stopping atomic.Bool
	stopOnce sync.Once
	stopped  chan struct{}
}

// Upstream is the proxy upstream of the instance.
func (i *Instance) Upstream() *proxy.Upstream { return i.up }

// Output returns the last lines the process printed (both streams, oldest
// first, bounded by OutputTailLines and OutputTailBytes).
func (i *Instance) Output() []OutputLine { return i.lastLine.output() }

// Done is closed when the process tree has exited.
func (i *Instance) Done() <-chan struct{} { return i.proc.Done() }

type site struct {
	cfg SiteConfig
	log *logs.Log

	mu        sync.Mutex
	status    Status
	changedAt time.Time
	gen       uint64
	cancel    context.CancelFunc // current start attempt
	retry     *time.Timer
	releaseID int64
	current   *Instance
	instances map[*Instance]bool // every live instance (current, candidates, retiring)
	reserved  map[int]bool       // ports picked by a spawn in progress
	staticDir string
	restarts  int
	failures  []time.Time
	crash     *Crash

	lastCPU time.Duration
	lastAt  time.Time
	cpuPct  float64
	mem     uint64

	bg   map[string]*bgProc // background processes by name
	cond *sync.Cond         // on mu: a background process's live count changed
}

// Supervisor supervises every site's processes.
type Supervisor struct {
	o     Options
	log   *slog.Logger
	mu    sync.Mutex
	sites map[string]*site
	wg    sync.WaitGroup // background goroutines
	ctx   context.Context
	stop  context.CancelFunc
	ncpu  int
}

// New returns a Supervisor and starts its stats ticker. Call Close.
func New(o Options) *Supervisor {
	o.defaults()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Supervisor{o: o, log: o.Logger, sites: map[string]*site{}, ctx: ctx, stop: cancel, ncpu: runtime.NumCPU()}
	s.wg.Add(1)
	go s.statsLoop()
	return s
}

// Register adds or updates a site. A new site starts stopped.
func (s *Supervisor) Register(cfg SiteConfig) error {
	if err := paths.ValidateSiteName(cfg.Name); err != nil {
		return err
	}
	if cfg.HealthHost == "" {
		cfg.HealthHost = cfg.Name + ".localhost"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.sites[cfg.Name]; ok {
		st.mu.Lock()
		st.cfg = cfg
		st.mu.Unlock()
		return nil
	}
	l, err := logs.Open(s.o.Layout.AppLog(cfg.Name), s.o.LogOptions())
	if err != nil {
		return err
	}
	st := &site{cfg: cfg, log: l, status: StatusStopped, changedAt: time.Now(), instances: map[*Instance]bool{}, reserved: map[int]bool{},
		bg: map[string]*bgProc{}}
	st.cond = sync.NewCond(&st.mu)
	s.sites[cfg.Name] = st
	return nil
}

func (s *Supervisor) site(name string) (*site, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.sites[name]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownSite, name)
	}
	return st, nil
}

// Log returns the site's app log (nil if unknown).
func (s *Supervisor) Log(name string) *logs.Log {
	st, err := s.site(name)
	if err != nil {
		return nil
	}
	return st.log
}

func (st *site) sys(format string, args ...any) {
	st.log.WriteLine("sys", fmt.Sprintf(format, args...))
}

// setStatus must be called with st.mu held; it reports whether it changed.
func (st *site) setStatus(v Status) bool {
	if st.status == v {
		return false
	}
	st.status, st.changedAt = v, time.Now()
	return true
}

// bump invalidates any start attempt or pending retry. st.mu held.
func (st *site) bump() uint64 {
	st.gen++
	if st.cancel != nil {
		st.cancel()
		st.cancel = nil
	}
	if st.retry != nil {
		st.retry.Stop()
		st.retry = nil
	}
	return st.gen
}

func (s *Supervisor) changed(name string) { s.o.OnChange(name) }

// Snapshot returns the site's state.
func (s *Supervisor) Snapshot(name string) (State, error) {
	st, err := s.site(name)
	if err != nil {
		return State{}, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	out := State{Status: st.status, ChangedAt: st.changedAt, ReleaseID: st.releaseID}
	if c := st.crash; c != nil {
		cc := *c
		out.Crash = &cc
	}
	switch {
	case st.cfg.Static:
		out.Serving = st.staticDir != "" && st.status == StatusRunning
	case st.current != nil:
		out.Serving = st.status == StatusRunning
		inst := st.current
		out.Process = &ProcessInfo{PID: inst.PID, Port: inst.Port, StartedAt: inst.StartedAt,
			MemoryBytes: st.mem, CPUPercent: st.cpuPct, Restarts: st.restarts}
	}
	out.Background = st.backgroundStatesLocked()
	return out, nil
}

// Current returns the supervised instance (nil if none).
func (s *Supervisor) Current(name string) *Instance {
	st, err := s.site(name)
	if err != nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.current
}

// ---- user actions ----

// Start starts releaseID from stopped or crashed. It returns once the
// attempt has begun (status starting).
func (s *Supervisor) Start(name string, releaseID int64) error {
	st, err := s.site(name)
	if err != nil {
		return err
	}
	if st.cfg.Static {
		return fmt.Errorf("supervisor: %s is static; use ServeStatic", name)
	}
	st.mu.Lock()
	if st.status != StatusStopped && st.status != StatusCrashed {
		st.mu.Unlock()
		return ErrInvalidState
	}
	gen := st.bump()
	st.releaseID, st.restarts, st.crash, st.failures = releaseID, 0, nil, nil
	st.setStatus(StatusStarting)
	st.sys("Starting.")
	st.mu.Unlock()
	s.changed(name)
	s.goAttempt(st, gen, releaseID)
	s.goBackground(st, releaseID, false)
	return nil
}

// Stop stops the site from starting, running or crashed. It returns at
// once (status stopping, or stopped if nothing was running); done, if not
// nil, is closed when the stop has finished.
func (s *Supervisor) Stop(name string) (done <-chan struct{}, err error) {
	st, err := s.site(name)
	if err != nil {
		return nil, err
	}
	st.mu.Lock()
	switch st.status {
	case StatusStarting, StatusRunning, StatusCrashed:
	default:
		st.mu.Unlock()
		return nil, ErrInvalidState
	}
	return s.stopLocked(st), nil
}

// stopLocked takes everything down, the website and every background
// process; st.mu is held on entry and released. The channel is closed when
// all of them have stopped.
func (s *Supervisor) stopLocked(st *site) <-chan struct{} {
	web := s.stopWebLocked(st)
	bg := s.goStopBackground(st)
	ch := make(chan struct{})
	go func() {
		<-web
		<-bg
		close(ch)
	}()
	return ch
}

// stopWebLocked stops the website; st.mu is held on entry and released.
func (s *Supervisor) stopWebLocked(st *site) <-chan struct{} {
	name := st.cfg.Name
	gen := st.bump()
	st.crash, st.failures, st.restarts = nil, nil, 0
	ch := make(chan struct{})
	if st.cfg.Static {
		st.staticDir = ""
		s.o.Proxy.SetTarget(name, nil)
		st.setStatus(StatusStopped)
		st.mu.Unlock()
		s.changed(name)
		close(ch)
		return ch
	}
	inst := st.current
	st.current = nil
	if inst == nil {
		st.setStatus(StatusStopped)
		st.mu.Unlock()
		s.changed(name)
		close(ch)
		return ch
	}
	st.setStatus(StatusStopping)
	st.mu.Unlock()
	s.changed(name)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(ch)
		s.stopInstance(st, inst, false)
		st.mu.Lock()
		changed := false
		if st.gen == gen {
			changed = st.setStatus(StatusStopped)
		}
		st.mu.Unlock()
		if changed {
			s.changed(name)
		}
	}()
	return ch
}

// Restart stops and starts the site's release (from starting, running or
// crashed).
func (s *Supervisor) Restart(name string) error {
	st, err := s.site(name)
	if err != nil {
		return err
	}
	if st.cfg.Static {
		return fmt.Errorf("supervisor: %s is static", name)
	}
	st.mu.Lock()
	switch st.status {
	case StatusStarting, StatusRunning, StatusCrashed:
	default:
		st.mu.Unlock()
		return ErrInvalidState
	}
	if st.releaseID == 0 {
		st.mu.Unlock()
		return ErrInvalidState
	}
	gen := st.bump()
	rel := st.releaseID
	inst := st.current
	st.current = nil
	st.crash, st.failures, st.restarts = nil, nil, 0
	st.setStatus(StatusStopping)
	st.sys("Restarting.")
	st.mu.Unlock()
	s.changed(name)
	s.goBackground(st, rel, true)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if inst != nil {
			s.stopInstance(st, inst, false)
		}
		st.mu.Lock()
		if st.gen != gen {
			st.mu.Unlock()
			return
		}
		st.setStatus(StatusStarting)
		st.mu.Unlock()
		s.changed(name)
		s.goAttempt(st, gen, rel)
	}()
	return nil
}

// ServeStatic routes a static site to dir (its release folder's output) and
// marks it running.
func (s *Supervisor) ServeStatic(name string, releaseID int64, dir string) error {
	st, err := s.site(name)
	if err != nil {
		return err
	}
	st.mu.Lock()
	st.bump()
	st.releaseID, st.staticDir = releaseID, dir
	s.o.Proxy.SetTarget(name, proxy.NewStaticTarget(dir))
	st.setStatus(StatusRunning)
	st.mu.Unlock()
	s.changed(name)
	return nil
}

// Unregister stops everything of the site, waits, and forgets it.
func (s *Supervisor) Unregister(ctx context.Context, name string) error {
	st, err := s.site(name)
	if err != nil {
		return nil
	}
	st.mu.Lock()
	done := s.stopLocked(st)
	select {
	case <-done:
	case <-ctx.Done():
	}
	st.mu.Lock()
	var rest []*Instance
	for inst := range st.instances {
		rest = append(rest, inst)
	}
	st.mu.Unlock()
	for _, inst := range rest {
		s.Discard(inst)
	}
	s.o.Proxy.RemoveSite(name)
	s.mu.Lock()
	delete(s.sites, name)
	s.mu.Unlock()
	return st.log.Close()
}

// Close stops every site in parallel (graceful, bounded by ctx) and the
// stats ticker. Desired states are not touched: the caller decides what
// runs at the next boot.
func (s *Supervisor) Close(ctx context.Context) error {
	s.mu.Lock()
	sites := make([]*site, 0, len(s.sites))
	for _, st := range s.sites {
		sites = append(sites, st)
	}
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, st := range sites {
		wg.Add(1)
		go func(st *site) {
			defer wg.Done()
			st.mu.Lock()
			done := s.stopLocked(st)
			select {
			case <-done:
			case <-ctx.Done():
			}
			st.mu.Lock()
			var rest []*Instance
			for inst := range st.instances {
				rest = append(rest, inst)
			}
			st.mu.Unlock()
			for _, inst := range rest {
				s.Discard(inst)
			}
		}(st)
	}
	wg.Wait()
	s.stop()
	s.wg.Wait()
	for _, st := range sites {
		st.log.Close()
	}
	return nil
}

// ---- deploy hooks ----

// Launch starts a candidate instance of releaseID on a free port of the
// site's block. It is not routed and not crash-supervised until Promote.
func (s *Supervisor) Launch(ctx context.Context, name string, releaseID int64) (*Instance, error) {
	st, err := s.site(name)
	if err != nil {
		return nil, err
	}
	return s.spawn(ctx, st, releaseID)
}

// Promote atomically routes the site to inst and makes it the supervised
// instance; any start attempt or retry in progress is abandoned. It returns
// the previously supervised instance (nil if none), which the caller must
// Retire.
func (s *Supervisor) Promote(name string, inst *Instance) (*Instance, error) {
	st, err := s.site(name)
	if err != nil {
		return nil, err
	}
	select {
	case <-inst.proc.Done():
		return nil, errors.New("the new version exited before it could be switched to")
	default:
	}
	st.mu.Lock()
	st.bump()
	old := st.current
	st.current = inst
	st.releaseID = inst.ReleaseID
	st.crash, st.failures, st.restarts = nil, nil, 0
	st.lastCPU, st.lastAt, st.cpuPct, st.mem = 0, time.Time{}, 0, 0
	s.o.Proxy.SetTarget(name, proxy.NewUpstreamTarget(inst.up))
	st.setStatus(StatusRunning)
	st.sys("Now serving %s on port %d.", inst.Label, inst.Port)
	st.mu.Unlock()
	s.changed(name)
	s.watch(st, inst)
	return old, nil
}

// Retire drains old (until no request is in flight, up to DrainTimeout)
// and then stops it. It returns how many requests were still in flight
// when the drain gave up.
func (s *Supervisor) Retire(ctx context.Context, old *Instance) int64 {
	if old == nil {
		return 0
	}
	st, err := s.site(old.Site)
	if err != nil {
		old.proc.Terminate()
		return 0
	}
	return s.stopInstance(st, old, true)
}

// Discard kills an instance at once (a failed candidate).
func (s *Supervisor) Discard(inst *Instance) {
	if inst == nil {
		return
	}
	inst.stopping.Store(true)
	s.unroute(inst)
	inst.proc.Terminate()
	<-inst.proc.Done()
	s.finish(inst)
}

// ---- internals ----

func (s *Supervisor) goAttempt(st *site, gen uint64, releaseID int64) {
	st.mu.Lock()
	if st.gen != gen {
		st.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	st.cancel = cancel
	st.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		s.attempt(ctx, st, gen, releaseID)
	}()
}

// attempt launches releaseID, waits for it to be healthy and routes to it.
func (s *Supervisor) attempt(ctx context.Context, st *site, gen uint64, releaseID int64) {
	name := st.cfg.Name
	inst, err := s.spawn(ctx, st, releaseID)
	if err != nil {
		if ctx.Err() == nil {
			st.sys("Could not start: %v", err)
			s.failed(st, gen, -1, nil)
		}
		return
	}
	st.mu.Lock()
	if st.gen != gen {
		st.mu.Unlock()
		s.Discard(inst)
		return
	}
	st.current = inst
	st.mu.Unlock()

	err = WaitHealthy(ctx, inst, st.cfg.HealthHost, inst.HealthPath, s.o.HealthTimeout, nil)
	st.mu.Lock()
	if st.gen != gen || st.current != inst {
		mine := st.current == inst
		if mine {
			st.current = nil
		}
		st.mu.Unlock()
		if mine {
			s.Discard(inst)
		}
		return
	}
	if err != nil {
		st.current = nil
		st.mu.Unlock()
		st.sys("%v", err)
		code := -1
		select {
		case <-inst.proc.Done():
			if es, e := inst.proc.Wait(context.Background()); e == nil {
				code = es.Code
			}
		default:
		}
		s.Discard(inst)
		s.failed(st, gen, code, outputLines(inst))
		return
	}
	s.o.Proxy.SetTarget(name, proxy.NewUpstreamTarget(inst.up))
	st.lastCPU, st.lastAt, st.cpuPct, st.mem = 0, time.Time{}, 0, 0
	st.setStatus(StatusRunning)
	st.cancel = nil
	st.sys("Started %s on port %d.", inst.Label, inst.Port)
	st.mu.Unlock()
	s.changed(name)
	s.watch(st, inst)
}

// watch supervises a routed instance: an exit that nobody asked for is a
// crash.
func (s *Supervisor) watch(st *site, inst *Instance) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		select {
		case <-inst.proc.Done():
		case <-s.ctx.Done():
			return
		}
		if inst.stopping.Load() {
			return
		}
		es, _ := inst.proc.Wait(context.Background())
		st.mu.Lock()
		if st.current != inst {
			st.mu.Unlock()
			return
		}
		st.current = nil
		gen := st.gen
		st.mu.Unlock()
		st.sys("Exited with code %d.", es.Code)
		s.Discard(inst) // unroute and make sure the whole tree is gone
		s.failed(st, gen, es.Code, outputLines(inst))
	}()
}

// failed records a failed start or a crash and schedules a retry, or marks
// the site crashed.
func (s *Supervisor) failed(st *site, gen uint64, code int, output []string) {
	name := st.cfg.Name
	st.mu.Lock()
	if st.gen != gen {
		st.mu.Unlock()
		return
	}
	now := time.Now()
	keep := st.failures[:0]
	for _, t := range st.failures {
		if now.Sub(t) < s.o.CrashWindow {
			keep = append(keep, t)
		}
	}
	st.failures = append(keep, now)
	n := len(st.failures)
	rel := st.releaseID
	if n >= s.o.CrashLimit {
		st.crash = &Crash{ExitCode: code, At: now, Count: n, Output: output}
		st.setStatus(StatusCrashed)
		st.sys("Failed %d times in %s. NextServer stopped trying; start the site again when it is fixed.", n, s.o.CrashWindow)
		st.mu.Unlock()
		s.log.Warn("site crashed", "site", name, "failures", n, "exitCode", code)
		s.changed(name)
		return
	}
	delay := s.o.BackoffBase << (n - 1)
	if delay > s.o.BackoffMax || delay <= 0 {
		delay = s.o.BackoffMax
	}
	st.crash = &Crash{ExitCode: code, At: now, Count: n, RetryAt: now.Add(delay), Output: output}
	st.setStatus(StatusStarting)
	st.sys("Restarting in %s.", delay.Round(100*time.Millisecond))
	st.retry = time.AfterFunc(delay, func() {
		st.mu.Lock()
		if st.gen != gen {
			st.mu.Unlock()
			return
		}
		st.retry = nil
		st.restarts++
		st.mu.Unlock()
		s.changed(name)
		s.goAttempt(st, gen, rel)
	})
	st.mu.Unlock()
	s.changed(name)
}

// spawn starts a process for releaseID on a free port of the block.
func (s *Supervisor) spawn(ctx context.Context, st *site, releaseID int64) (*Instance, error) {
	return s.spawnProcess(ctx, st, releaseID, nil)
}

// spawnProcess starts the website (bp nil: on a free port of the block) or
// the background process bp (no port, not routed) for releaseID.
func (s *Supervisor) spawnProcess(ctx context.Context, st *site, releaseID int64, bp *bgProc) (*Instance, error) {
	name := st.cfg.Name
	var l Launch
	var err error
	if bp == nil {
		l, err = s.o.Resolver.Launch(ctx, name, releaseID)
	} else if br := s.background(); br == nil {
		err = errors.New("background processes are not supported here")
	} else {
		l, err = br.LaunchBackground(ctx, name, bp.name, releaseID)
	}
	if err != nil {
		return nil, err
	}
	port := 0
	if bp == nil {
		if port, err = s.freePort(st); err != nil {
			return nil, err
		}
		defer func() {
			st.mu.Lock()
			delete(st.reserved, port)
			st.mu.Unlock()
		}()
	}
	env := l.Env.Clone()
	if bp == nil {
		env.Set("PORT", strconv.Itoa(port))
	}
	popts := shim.Options{Logger: s.log, AllowDescendants: l.Degraded || l.Wrapped}
	if s.o.SiteAccount != nil {
		sid, err := s.o.SiteAccount(name)
		if err != nil {
			return nil, fmt.Errorf("site account for the shutdown pipe: %w", err)
		}
		if sid != nil {
			popts.ExtraSIDs = []*windows.SID{sid}
		}
	}
	tag := name + "-" + strconv.FormatInt(releaseID, 10)
	if bp != nil {
		tag = name + "-" + bp.name + "-" + strconv.FormatInt(releaseID, 10)
	}
	pipe, err := shim.Listen(tag, popts)
	if err != nil {
		return nil, err
	}
	if s.o.ShimPath != "" {
		pipe.Apply(env, s.o.ShimPath)
	}
	args := l.Args
	if l.NextStart && bp == nil {
		// Use "localhost" (not "127.0.0.1"): Next.js compares middleware rewrite
		// URLs against its bound hostname and otherwise treats internal rewrites
		// as external proxies to https://localhost:<port> behind HTTPS proxies.
		args = append(append([]string(nil), args...), "-p", strconv.Itoa(port), "-H", "localhost")
	}
	if l.HealthPath == "" {
		l.HealthPath = "/"
	}
	if l.Label == "" {
		l.Label = "release " + strconv.FormatInt(releaseID, 10)
	}
	inst := &Instance{Site: name, ReleaseID: releaseID, Port: port, pipe: pipe, HealthPath: l.HealthPath, Label: l.Label,
		stopped: make(chan struct{}), owner: st, bg: bp, lastLine: &lastLine{}}
	if bp == nil {
		inst.NextStart, inst.Standalone = l.NextStart, l.Standalone
		inst.up = proxy.NewUpstream("localhost:" + strconv.Itoa(port))
		inst.out, inst.err = st.log.Stream("out"), st.log.Stream("err")
		if l.NextStart {
			inst.out.SetRewrite(NextStandaloneNote)
			inst.err.SetRewrite(NextStandaloneNote)
			inst.lastLine.rewrite = NextStandaloneNote
		}
	} else {
		inst.Process = bp.name
		inst.out, inst.err = st.log.Stream("out:"+bp.name), st.log.Stream("err:"+bp.name)
	}
	stdout, stderr := io.MultiWriter(inst.out, inst.lastLine.writer(false)), io.MultiWriter(inst.err, inst.lastLine.writer(true))
	st.mu.Lock()
	st.instances[inst] = true
	if bp != nil {
		bp.live++ // until finish; the attempt's own count is handed over
	}
	st.mu.Unlock()
	if l.Degraded {
		st.sysFor(inst.Process, "The start command runs through a wrapper; NextServer sends the graceful stop to the first Node process inside it.")
	}
	p, err := s.o.Runner.Start(ctx, proc.Spec{Site: name, Path: l.Exe, Args: args, Dir: l.Dir, Env: env.Slice(), Stdout: stdout, Stderr: stderr})
	if err != nil {
		st.mu.Lock()
		delete(st.instances, inst)
		if bp != nil {
			bp.live--
			st.cond.Broadcast()
		}
		st.mu.Unlock()
		pipe.Close()
		return nil, fmt.Errorf("start the app: %w", err)
	}
	pipe.SetRootPID(p.PID())
	inst.proc, inst.PID, inst.StartedAt = p, p.PID(), time.Now()
	s.log.Info("process started", "site", name, "process", inst.Process, "release", releaseID, "pid", inst.PID, "port", port)
	return inst, nil
}

// freePort picks a port of the block that no live instance of the site
// uses and that can be bound on loopback right now.
// The port is reserved until releasePort, so concurrent spawns (a deploy
// candidate and a crash restart) never pick the same one.
func (s *Supervisor) freePort(st *site) (int, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	used := map[int]bool{}
	for inst := range st.instances {
		used[inst.Port] = true
	}
	for p := range st.reserved {
		used[p] = true
	}
	base, count := st.cfg.PortBase, st.cfg.PortCount
	for p := base; p < base+count; p++ {
		if used[p] {
			continue
		}
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			continue
		}
		ln.Close()
		ln, err = net.Listen("tcp", "localhost:"+strconv.Itoa(p))
		if err != nil {
			continue
		}
		ln.Close()
		st.reserved[p] = true
		return p, nil
	}
	return 0, fmt.Errorf("no free port in the site's ports %d-%d", base, base+count-1)
}

func (s *Supervisor) unroute(inst *Instance) {
	if inst.up == nil {
		return // background processes are never routed
	}
	if t := s.o.Proxy.Target(inst.Site); t != nil && t.Upstream == inst.up {
		s.o.Proxy.SetTarget(inst.Site, nil)
	}
}

// stopInstance runs the stop sequence (SPEC section 5): stop routing,
// optionally drain, shim shutdown, wait up to StopTimeout, terminate. It
// returns the requests still in flight when the drain gave up.
func (s *Supervisor) stopInstance(st *site, inst *Instance, drain bool) (left int64) {
	inst.stopping.Store(true)
	s.unroute(inst)
	drainFor := func() {
		if inst.up == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), s.o.DrainTimeout)
		defer cancel()
		left = inst.up.Drain(ctx)
	}
	if drain {
		drainFor()
	}
	if inst.bg != nil {
		// A background process that was just started may not have
		// connected its shim yet; give it a moment before the stop.
		t := time.NewTimer(s.o.ShimWait)
		select {
		case <-inst.pipe.Ready():
		case <-inst.proc.Done():
		case <-t.C:
		}
		t.Stop()
	}
	select {
	case <-inst.proc.Done():
	default:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := inst.pipe.Shutdown(ctx)
		cancel()
		if errors.Is(err, shim.ErrNotConnected) {
			if !drain {
				drainFor()
			}
		} else {
			t := time.NewTimer(s.o.StopTimeout)
			select {
			case <-inst.proc.Done():
			case <-t.C:
				st.sysFor(inst.Process, "Did not stop within %s; ending it.", s.o.StopTimeout)
			}
			t.Stop()
		}
	}
	inst.proc.Terminate()
	<-inst.proc.Done()
	if es, err := inst.proc.Wait(context.Background()); err == nil {
		if es.Terminated {
			st.sysFor(inst.Process, "Stopped %s.", inst.Label)
		} else if proc.CleanStopExitCode(es.Code) {
			st.sysFor(inst.Process, "Stopped %s (exit code %d).", inst.Label, es.Code)
		} else {
			st.sysFor(inst.Process, "%s exited with code %d while stopping.", inst.Label, es.Code)
		}
	}
	s.finish(inst)
	return left
}

// finish releases an exited instance's resources.
func (s *Supervisor) finish(inst *Instance) {
	inst.stopOnce.Do(func() {
		inst.out.Flush()
		inst.err.Flush()
		inst.pipe.Close()
		if st := inst.owner; st != nil {
			st.mu.Lock()
			delete(st.instances, inst)
			if inst.bg != nil {
				inst.bg.live--
				st.cond.Broadcast()
			}
			st.mu.Unlock()
		}
		if inst.up != nil {
			s.o.Proxy.CloseIdleUpstreamConnections()
		}
		close(inst.stopped)
	})
}

// ---- health ----

var healthClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		DialContext:       (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// HealthError explains a failed health check in one sentence.
type HealthError struct {
	Exited   bool
	ExitCode int
	Msg      string
	// Status is the last HTTP status the app answered with (0: it never
	// answered), so "nothing listening" and "the app returns an error"
	// can be told apart.
	Status int
	// Stopped: the stop function of WaitHealthyStop ended the wait early.
	Stopped bool
}

func (e *HealthError) Error() string { return e.Msg }

// HealthProbe is the state of a health wait after one try, for the stop
// function of WaitHealthyStop.
type HealthProbe struct {
	N       int           // tries so far
	Elapsed time.Duration // since the wait started
	// Status is the last HTTP status answered (0: never answered).
	Status int
	// Errors is how many tries in a row ended with an answer of 500 or
	// more (0 after a try that got no answer).
	Errors int
}

// WaitHealthy polls GET http://localhost:<port><path> (Host: host) until it
// answers below 500, the process exits, timeout passes or ctx ends.
// attempt, if not nil, is told about each try (for deploy step detail).
func WaitHealthy(ctx context.Context, inst *Instance, host, path string, timeout time.Duration, attempt func(n int, last string)) error {
	return WaitHealthyStop(ctx, inst, host, path, timeout, attempt, nil)
}

// WaitHealthyStop is WaitHealthy that also ends when stop (if not nil)
// returns true after a failed try; the error is then a HealthError with
// Stopped set.
func WaitHealthyStop(ctx context.Context, inst *Instance, host, path string, timeout time.Duration, attempt func(n int, last string), stop func(HealthProbe) bool) error {
	if path == "" || path[0] != '/' {
		path = "/" + path
	}
	t0 := time.Now()
	deadline := t0.Add(timeout)
	url := "http://localhost:" + strconv.Itoa(inst.Port) + path
	wait := 200 * time.Millisecond
	last := "no answer yet"
	status, errorsInRow := 0, 0
	for n := 1; ; n++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		req.Host = host
		req.Header.Set("User-Agent", "NextServer-HealthCheck")
		resp, err := healthClient.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 500 {
				return nil
			}
			status, errorsInRow = resp.StatusCode, errorsInRow+1
			last = "answered " + strconv.Itoa(resp.StatusCode)
		} else if ctx.Err() == nil {
			errorsInRow = 0
			var ne net.Error
			switch {
			case errors.As(err, &ne) && ne.Timeout() && status != 0:
				last = fmt.Sprintf("no answer within %s; before that it answered %d", healthClient.Timeout, status)
			case errors.As(err, &ne) && ne.Timeout():
				last = fmt.Sprintf("no answer within %s", healthClient.Timeout)
			case status != 0:
				last = fmt.Sprintf("not answering; before that it answered %d", status)
			default:
				last = "not answering yet"
			}
		}
		if attempt != nil {
			attempt(n, last)
		}
		if time.Now().After(deadline) {
			return &HealthError{Status: status, Msg: fmt.Sprintf("The app did not answer %s with a success within %s (last: %s).", path, timeout.Round(time.Second), last)}
		}
		if stop != nil && ctx.Err() == nil && stop(HealthProbe{N: n, Elapsed: time.Since(t0), Status: status, Errors: errorsInRow}) {
			return &HealthError{Status: status, Stopped: true, Msg: fmt.Sprintf("The app answered %s with an error %d times in a row (last: %s).", path, errorsInRow, last)}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-inst.proc.Done():
			code := -1
			if es, err := inst.proc.Wait(context.Background()); err == nil {
				code = es.Code
			}
			return &HealthError{Exited: true, ExitCode: code, Status: status, Msg: fmt.Sprintf("The app exited with code %d before it answered.", code)}
		case <-time.After(wait):
		}
		if wait < time.Second {
			wait += 100 * time.Millisecond
		}
	}
}

// ---- stats ----

func (s *Supervisor) statsLoop() {
	defer s.wg.Done()
	t := time.NewTicker(s.o.StatsInterval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.sample()
		}
	}
}

func (s *Supervisor) sample() {
	s.mu.Lock()
	sites := make([]*site, 0, len(s.sites))
	for _, st := range s.sites {
		sites = append(sites, st)
	}
	s.mu.Unlock()
	var out []Stat
	for _, st := range sites {
		st.mu.Lock()
		inst := st.current
		running := st.status == StatusRunning
		var bgs []*bgProc
		var bgInst []*Instance
		for _, bp := range st.bg {
			if bp.current != nil && bp.status == StatusRunning {
				bgs, bgInst = append(bgs, bp), append(bgInst, bp.current)
			}
		}
		st.mu.Unlock()
		stat := Stat{Site: st.cfg.Name}
		have := false
		if inst != nil && running {
			if ps, err := inst.proc.Stats(); err == nil {
				now := time.Now()
				st.mu.Lock()
				if st.current == inst {
					st.cpuPct, st.mem = s.cpuMem(ps, now, &st.lastCPU, &st.lastAt, st.cpuPct)
					stat.MemoryBytes, stat.CPUPercent, have = st.mem, st.cpuPct, true
					stat.Processes = append(stat.Processes, ProcessStat{MemoryBytes: st.mem, CPUPercent: st.cpuPct})
				}
				st.mu.Unlock()
			}
		}
		for i, bp := range bgs {
			ps, err := bgInst[i].proc.Stats()
			if err != nil {
				continue
			}
			now := time.Now()
			st.mu.Lock()
			if bp.current == bgInst[i] {
				bp.cpuPct, bp.mem = s.cpuMem(ps, now, &bp.lastCPU, &bp.lastAt, bp.cpuPct)
				stat.Processes = append(stat.Processes, ProcessStat{Name: bp.name, MemoryBytes: bp.mem, CPUPercent: bp.cpuPct})
				have = true
			}
			st.mu.Unlock()
		}
		if have {
			out = append(out, stat)
		}
	}
	if len(out) > 0 {
		s.o.OnStats(out)
	}
}

// cpuMem turns a stats sample into CPU percent (of the whole machine,
// since the previous sample) and memory.
func (s *Supervisor) cpuMem(ps proc.Stats, now time.Time, lastCPU *time.Duration, lastAt *time.Time, prevPct float64) (float64, uint64) {
	pct := prevPct
	if !lastAt.IsZero() && now.After(*lastAt) {
		p := float64(ps.CPU-*lastCPU) / float64(now.Sub(*lastAt)) / float64(s.ncpu) * 100
		if p < 0 {
			p = 0
		}
		if p > 100 {
			p = 100
		}
		pct = float64(int(p*10+0.5)) / 10
	}
	*lastCPU, *lastAt = ps.CPU, now
	mem := ps.WorkingSetBytes
	if mem == 0 {
		mem = ps.CommitBytes
	}
	return pct, mem
}
