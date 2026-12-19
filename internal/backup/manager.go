package backup

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"wisp/internal/paths"
	"wisp/internal/secrets"
	"wisp/internal/store"
)

// Postgres is what backups need from the database server (normally
// *postgres.Manager). Dump, CheckArchive and RestoreDatabase run the
// client programs; the server must be running for Dump and RestoreDatabase.
type Postgres interface {
	ServerState() string // "running", "off", "crashed", ...
	Dump(ctx context.Context, db, file string) error
	CheckArchive(ctx context.Context, file string) (int, error)
	// RestoreDatabase replaces db with file's contents. A failure that left
	// the database missing has a RestoreState method returning "missing".
	RestoreDatabase(ctx context.Context, db, file string) error
}

// Optional parts of Postgres for several servers and extension packs
// (SPEC section 22; *postgres.Manager has them).

// DatabaseServers reports the state of the server a database lives on.
type DatabaseServers interface {
	DatabaseServerState(db string) string
}

// DatabaseDetailer returns the version of a database's server and its
// extension packs, recorded in the manifest.
type DatabaseDetailer interface {
	DatabaseDetails(ctx context.Context, db string) (version string, packs []string, err error)
}

// PackEnsurer installs the extension packs a backup's database recorded
// into the target database's server before a restore changes anything,
// or fails naming the missing pack.
type PackEnsurer interface {
	EnsurePacks(ctx context.Context, db string, packs []string) error
}

// Sites is what backups need from the sites (normally the engine, through
// package app). Values passed to and from Settings and ApplySettings are
// secrets: never log them.
type Sites interface {
	// StopForRestore stops the site's website and background processes
	// and waits until they are down. It reports whether the site was
	// running (or meant to be), so it is started again afterwards.
	StopForRestore(ctx context.Context, site string) (wasRunning bool, err error)
	StartAfterRestore(ctx context.Context, site string) error
	// BeginRestore refuses deploys of the site until end is called. It
	// fails (with an *Error) while a deploy is queued or running.
	BeginRestore(ctx context.Context, site string) (end func(), err error)
	// Settings returns the site's variables, without the managed database's
	// connection variable while it holds the value WISP set.
	Settings(ctx context.Context, site string) (map[string]string, error)
	// ApplySettings adds or replaces variables (as a settings change).
	ApplySettings(ctx context.Context, site string, set map[string]string) error
	// SnapshotRedis writes a fresh snapshot of the site's Redis to dst. ok
	// is false when there is nothing to save (Redis off).
	SnapshotRedis(ctx context.Context, site, dst string) (ok bool, err error)
	// RestoreRedis replaces the site's Redis data with the snapshot src
	// (stopping and starting Redis; turning it on with maxMemory if off).
	RestoreRedis(ctx context.Context, site, src string, maxMemory int64) error
	// ApplyConfig applies a site configuration (never the source).
	ApplyConfig(ctx context.Context, site string, c SiteConfig) error
	// CreateFromBackup makes a new, stopped site called name from c without
	// deploying it. warnings are plain sentences (domains left out).
	CreateFromBackup(ctx context.Context, name string, c SiteConfig) (warnings []string, err error)
	// CreateDatabase makes a database for a site that has none and returns
	// its name. An empty envKey uses the default connection variable name.
	CreateDatabase(ctx context.Context, site, envKey string) (string, error)
}

// Options configure a Manager.
type Options struct {
	Store    *store.Store
	Secrets  *secrets.Box
	Layout   paths.Layout
	Postgres Postgres
	Sites    Sites
	Logger   *slog.Logger
	// Version is WISP's version; PostgresVersion and RedisVersion the
	// pinned builds' (all recorded in manifests).
	Version, PostgresVersion, RedisVersion string
	// Network connects network destinations; nil means the Windows
	// networking API (WNet).
	Network Connector
	// DriveType reports a drive root's type; nil asks Windows.
	DriveType func(root string) uint32
	// Now and Location are the clock and the zone of "daily at" times
	// (tests); defaults time.Now and time.Local.
	Now      func() time.Time
	Location *time.Location
	// RunTimeout bounds one backup or restore; default 6 hours.
	RunTimeout time.Duration
	// History is how many runs are kept per site; default 50.
	History int
	// Export are the key derivation settings of the settings part (zero:
	// the secrets export defaults; tests make it cheap).
	Export secrets.ExportParams
}

// Manager runs scheduled and requested backups and restores one at a time,
// inside the main service. It is safe for concurrent use.
type Manager struct {
	o   Options
	log *slog.Logger

	settingsMu sync.Mutex // serialises settings changes
	netMu      sync.Mutex // one network connection at a time

	keyMu    sync.Mutex
	keyCache map[string]string // backup password fingerprint by salt

	sizeMu sync.Mutex
	sizes  map[string]sizeEntry // storage folder sizes by site

	mu      sync.Mutex
	queue   []*job
	active  *job
	closed  bool
	subs    map[*sub]struct{}
	wakeCh  chan struct{}
	workCh  chan struct{}
	stop    context.CancelFunc
	done    chan struct{}
	started bool
}

type sizeEntry struct {
	at   time.Time
	size StorageSize
}

type job struct {
	site     string
	kind     string // KindScheduled, KindManual or KindRestore
	file     string // restore: a file of the site's list
	path     string // restore: a full path chosen by the user
	parts    []string
	password string // restore: the password the user typed (never logged)
	newSite  bool   // restore into a site just made from the file
	status   string
	step     string
	started  time.Time
}

// New returns a Manager; call Start, and Close at shutdown.
func New(o Options) (*Manager, error) {
	if o.Store == nil || o.Secrets == nil || o.Postgres == nil || o.Sites == nil {
		return nil, errors.New("backup: Store, Secrets, Postgres and Sites are required")
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Network == nil {
		o.Network = defaultConnector()
	}
	if o.DriveType == nil {
		o.DriveType = defaultDriveType
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Location == nil {
		o.Location = time.Local
	}
	if o.RunTimeout <= 0 {
		o.RunTimeout = 6 * time.Hour
	}
	if o.History <= 0 {
		o.History = 50
	}
	return &Manager{o: o, log: o.Logger, subs: map[*sub]struct{}{}, wakeCh: make(chan struct{}, 1), workCh: make(chan struct{}, 1),
		keyCache: map[string]string{}, sizes: map[string]sizeEntry{}}, nil
}

func (m *Manager) now() time.Time { return m.o.Now() }

// sitesSinceKey records the first start of whole-site backups: a site's
// schedule never counts a slot before it as missed, so upgrading does not
// back up every site at once.
const sitesSinceKey = "backups.sitesSince"

// Start closes runs a previous process left unfinished and starts the
// scheduler and the worker. A slot missed while WISP was not running
// is run once, now.
func (m *Manager) Start(ctx context.Context) error {
	if n, err := m.o.Store.FailUnfinishedBackupRuns(ctx, CodeInterrupted, "WISP stopped during it."); err != nil {
		return err
	} else if n > 0 {
		m.log.Info("closed backups interrupted by a stop", "count", n)
	}
	if _, err := m.o.Store.GetSetting(ctx, sitesSinceKey); errors.Is(err, store.ErrNotFound) {
		if err := m.o.Store.SetSetting(ctx, sitesSinceKey, m.now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	m.mu.Lock()
	if m.started || m.closed {
		m.mu.Unlock()
		return nil
	}
	m.started = true
	rctx, cancel := context.WithCancel(context.Background())
	m.stop, m.done = cancel, make(chan struct{})
	m.mu.Unlock()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); m.schedulerLoop(rctx) }()
	go func() { defer wg.Done(); m.workerLoop(rctx) }()
	go func() { wg.Wait(); close(m.done) }()
	return nil
}

// Close stops the scheduler and cancels a running job (its run is recorded
// as failed) and waits for both.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	stop, done := m.stop, m.done
	m.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
}

func (m *Manager) wake() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

// ---- scheduler ---------------------------------------------------------------

func (m *Manager) schedulerLoop(ctx context.Context) {
	for {
		next := m.checkDue(ctx)
		wait := time.Minute
		if !next.IsZero() {
			if d := next.Sub(m.now()); d < wait {
				wait = max(d, time.Second)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wakeCh:
		case <-time.After(wait):
		}
	}
}

// checkDue queues every site whose next slot has come and returns the
// earliest slot still ahead (zero if none).
func (m *Manager) checkDue(ctx context.Context) time.Time {
	sites, err := m.o.Store.ListSites(ctx)
	if err != nil {
		m.log.Warn("backup schedule: list sites", "err", err)
		return time.Time{}
	}
	now := m.now()
	var earliest time.Time
	for _, s := range sites {
		next, err := m.nextRun(ctx, s)
		if err != nil {
			m.log.Warn("backup schedule", "site", s.Name, "err", err)
			continue
		}
		if next.IsZero() {
			continue
		}
		if !next.After(now) {
			if m.enqueue(&job{site: s.Name, kind: KindScheduled}) == nil {
				m.log.Info("scheduled backup due", "site", s.Name, "slot", next)
			}
			continue
		}
		if earliest.IsZero() || next.Before(earliest) {
			earliest = next
		}
	}
	return earliest
}

// nextRun is the site's next scheduled slot: the first one after the later
// of its last scheduled run, its creation, the last schedule change and the
// first start of whole-site backups. A slot in the past is due now; however
// many were missed, only one run follows. A site with nothing worth backing
// up is not scheduled by the default schedule.
func (m *Manager) nextRun(ctx context.Context, s store.Site) (time.Time, error) {
	g, err := m.loadGlobal(ctx)
	if err != nil {
		return time.Time{}, err
	}
	own, err := m.siteOverride(ctx, s.ID)
	if err != nil {
		return time.Time{}, err
	}
	eff, since := m.effective(g, own)
	if eff.Schedule.Kind == ScheduleOff {
		return time.Time{}, nil
	}
	if own.Schedule == nil {
		c, err := m.contents(ctx, s)
		if err != nil {
			return time.Time{}, err
		}
		if c.empty() {
			return time.Time{}, nil
		}
	}
	base := s.CreatedAt
	if since.After(base) {
		base = since
	}
	if v, err := m.o.Store.GetSetting(ctx, sitesSinceKey); err == nil {
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil && t.After(base) {
			base = t
		}
	}
	if last, err := m.o.Store.LastBackupRun(ctx, s.Name, KindScheduled); err == nil && last.StartedAt.After(base) {
		base = last.StartedAt
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return time.Time{}, err
	}
	return eff.Schedule.Next(base, m.o.Location), nil
}

// ---- contents ---------------------------------------------------------------

func (c Contents) empty() bool {
	return c.Database == "" && !c.Redis && c.Settings == 0 && c.Storage.Files == 0
}

// contents is what the site has now. The storage folder's size is counted
// for up to 3 seconds and kept for a minute.
func (m *Manager) contents(ctx context.Context, s store.Site) (Contents, error) {
	var c Contents
	if d, err := m.o.Store.GetSiteDatabase(ctx, s.ID); err == nil {
		c.Database = d.Name
	} else if !errors.Is(err, store.ErrNotFound) {
		return c, err
	}
	if r, err := m.o.Store.GetSiteRedis(ctx, s.ID); err == nil {
		c.Redis = r.Enabled
	} else if !errors.Is(err, store.ErrNotFound) {
		return c, err
	}
	vars, err := m.o.Store.ListEnvVars(ctx, s.ID)
	if err != nil {
		return c, err
	}
	c.Settings = len(vars)
	c.Storage = m.storageSize(s.Name)
	return c, nil
}

func (m *Manager) storageSize(site string) StorageSize {
	m.sizeMu.Lock()
	e, ok := m.sizes[site]
	m.sizeMu.Unlock()
	if ok && time.Since(e.at) < time.Minute {
		return e.size
	}
	out := StorageSize{Complete: true}
	dir := m.o.Layout.SiteStorage(site)
	deadline := time.Now().Add(3 * time.Second)
	stop := errors.New("stop")
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if time.Now().After(deadline) {
			return stop
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				out.Bytes += fi.Size()
				out.Files++
			}
		}
		return nil
	})
	if errors.Is(err, stop) {
		out.Complete = false
	}
	m.sizeMu.Lock()
	m.sizes[site] = sizeEntry{at: time.Now(), size: out}
	m.sizeMu.Unlock()
	return out
}

func (m *Manager) forgetSize(site string) {
	m.sizeMu.Lock()
	delete(m.sizes, site)
	m.sizeMu.Unlock()
}

// ---- queue and worker ----------------------------------------------------------

// enqueue adds j unless its site already has a job waiting or running.
func (m *Manager) enqueue(j *job) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return invalidState("WISP is stopping.")
	}
	if m.active != nil && m.active.site == j.site {
		m.mu.Unlock()
		return invalidState("A backup or restore of this site is already running.")
	}
	for _, q := range m.queue {
		if q.site == j.site {
			m.mu.Unlock()
			return invalidState("A backup or restore of this site is already waiting.")
		}
	}
	j.status = StatusQueued
	m.queue = append(m.queue, j)
	m.mu.Unlock()
	select {
	case m.workCh <- struct{}{}:
	default:
	}
	m.publish(context.Background(), j.site)
	return nil
}

// workerLoop runs queued jobs one at a time, in order.
func (m *Manager) workerLoop(ctx context.Context) {
	for {
		m.mu.Lock()
		var j *job
		if len(m.queue) > 0 {
			j, m.queue = m.queue[0], m.queue[1:]
			j.status, j.started = StatusRunning, m.now()
			m.active = j
		}
		m.mu.Unlock()
		if j == nil {
			select {
			case <-ctx.Done():
				return
			case <-m.workCh:
			}
			continue
		}
		m.publish(ctx, j.site)
		jctx, cancel := context.WithTimeout(ctx, m.o.RunTimeout)
		m.runJob(jctx, j)
		cancel()
		m.mu.Lock()
		m.active = nil
		m.mu.Unlock()
		if err := m.o.Store.PruneBackupRuns(context.Background(), j.site, m.o.History); err != nil {
			m.log.Warn("prune backup history", "site", j.site, "err", err)
		}
		m.publish(context.Background(), j.site)
		if ctx.Err() != nil {
			return
		}
	}
}

func (m *Manager) runJob(ctx context.Context, j *job) {
	if j.kind == KindRestore {
		m.restore(ctx, j)
	} else {
		m.backup(ctx, j, j.kind, nil)
	}
	j.password = ""
}

// setStep records the running job's step and publishes it.
func (m *Manager) setStep(j *job, step string) {
	m.mu.Lock()
	j.step = step
	m.mu.Unlock()
	m.publish(context.Background(), j.site)
}

// ---- requests ---------------------------------------------------------------

func (m *Manager) site(ctx context.Context, name string) (store.Site, error) {
	s, err := m.o.Store.GetSiteByName(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return store.Site{}, &Error{Kind: KindNotFound, Message: "There's no site with that name."}
	}
	return s, err
}

// siteDB returns the site's database name ("" for none).
func (m *Manager) siteDB(ctx context.Context, siteID int64) (string, error) {
	d, err := m.o.Store.GetSiteDatabase(ctx, siteID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	return d.Name, err
}

// BackUpNow queues a backup of the site.
func (m *Manager) BackUpNow(ctx context.Context, site string) (State, error) {
	if _, err := m.site(ctx, site); err != nil {
		return State{}, err
	}
	if err := m.enqueue(&job{site: site, kind: KindManual}); err != nil {
		return State{}, err
	}
	return m.State(ctx, site)
}

// Files lists the site's backups at its destination, newest first. A
// destination that cannot be read is a *Problem.
func (m *Manager) Files(ctx context.Context, site string) ([]File, error) {
	s, err := m.site(ctx, site)
	if err != nil {
		return nil, err
	}
	db, err := m.siteDB(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	eff, err := m.settingsOf(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	dest, msg := m.parseDestination(eff.Destination)
	if msg != "" {
		return nil, problem(CodeNotFound, msg)
	}
	var files []File
	err = m.withDestination(ctx, dest, func() error {
		var err error
		files, err = ownFiles(dest.Path, site, db)
		if errors.Is(err, errNotExist) {
			files, err = nil, nil
		}
		if err != nil {
			return writeProblem(err, dest.Path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range files {
		if files[i].KeyID == "" {
			continue
		}
		ok, err := m.storedMatches(ctx, files[i].KeySalt, files[i].KeyID)
		if err != nil {
			return nil, err
		}
		files[i].KeyMatches = &ok
	}
	if files == nil {
		files = []File{}
	}
	return files, nil
}

func (m *Manager) settingsOf(ctx context.Context, siteID int64) (Settings, error) {
	g, err := m.loadGlobal(ctx)
	if err != nil {
		return Settings{}, err
	}
	own, err := m.siteOverride(ctx, siteID)
	if err != nil {
		return Settings{}, err
	}
	eff, _ := m.effective(g, own)
	return eff, nil
}

// ---- state and events --------------------------------------------------------

// meta is the JSON in store.BackupRun.Meta.
type meta struct {
	Parts         []string     `json:"parts,omitempty"`
	Warnings      []string     `json:"warnings,omitempty"`
	PartResults   []PartResult `json:"partResults,omitempty"`
	DatabaseState string       `json:"databaseState,omitempty"`
	SafetyFile    string       `json:"safetyFile,omitempty"`
	// Warning is the single warning of runs recorded before whole-site
	// backups.
	Warning string `json:"warning,omitempty"`
}

func runOut(r store.BackupRun) Run {
	out := Run{ID: r.ID, Kind: r.Kind, Status: r.Status, File: r.File, Destination: r.Destination, SizeBytes: r.SizeBytes,
		StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, Parts: []string{}, Warnings: []string{}}
	if r.ErrorCode != "" || r.Error != "" {
		out.Error = &Problem{Code: r.ErrorCode, Message: r.Error}
	}
	var mt meta
	if r.Meta != "" && json.Unmarshal([]byte(r.Meta), &mt) == nil {
		out.DatabaseState, out.SafetyFile, out.PartResults = mt.DatabaseState, mt.SafetyFile, mt.PartResults
		if mt.Parts != nil {
			out.Parts = mt.Parts
		}
		out.Warnings = append(out.Warnings, mt.Warnings...)
		if mt.Warning != "" {
			out.Warnings = append(out.Warnings, mt.Warning)
		}
	}
	if len(out.Parts) == 0 && r.Kind != KindRestore && r.Status == StatusSucceeded && filepath.Ext(r.File) == fileExt {
		out.Parts = []string{PartDatabase} // a run from before whole-site backups
	}
	return out
}

// State returns the site's backup state with its recent runs.
func (m *Manager) State(ctx context.Context, site string) (State, error) {
	s, err := m.site(ctx, site)
	if err != nil {
		return State{}, err
	}
	return m.state(ctx, s, 20)
}

func (m *Manager) state(ctx context.Context, s store.Site, runs int) (State, error) {
	g, err := m.loadGlobal(ctx)
	if err != nil {
		return State{}, err
	}
	own, err := m.siteOverride(ctx, s.ID)
	if err != nil {
		return State{}, err
	}
	eff, _ := m.effective(g, own)
	c, err := m.contents(ctx, s)
	if err != nil {
		return State{}, err
	}
	pw, err := m.Password(ctx)
	if err != nil {
		return State{}, err
	}
	st := State{Site: s.Name, Settings: eff, Override: own.override(), IncludeStorage: !own.ExcludeStorage, Contents: c, Empty: c.empty(),
		PasswordSet: pw.Set, Runs: []Run{}}
	// The job first, then the history: a job that ends in between is then
	// seen finished in the history rather than gone from both.
	m.mu.Lock()
	var j *job
	if m.active != nil && m.active.site == s.Name {
		j = m.active
	}
	for _, q := range m.queue {
		if j == nil && q.site == s.Name {
			j = q
		}
	}
	if j != nil {
		file := j.file
		if j.path != "" {
			file = filepath.Base(j.path)
		}
		st.Active = &Active{Kind: j.kind, Status: j.status, Step: j.step, File: file, Parts: append([]string{}, j.parts...), StartedAt: j.started}
	}
	m.mu.Unlock()
	if next, err := m.nextRun(ctx, s); err == nil {
		st.NextAt = next
	}
	if dest, msg := m.parseDestination(eff.Destination); msg != "" {
		st.DestError = msg
	} else if dest.Network {
		user, ok, err := m.signin(ctx, dest.Server)
		if err != nil {
			return State{}, err
		}
		st.Network = &NetworkState{Server: dest.Server, SignedIn: ok, Username: user}
	}
	list, err := m.o.Store.ListBackupRuns(ctx, s.Name, runs)
	if err != nil {
		return State{}, err
	}
	for _, r := range list {
		st.Runs = append(st.Runs, runOut(r))
	}
	if last, err := m.o.Store.LastBackupRun(ctx, s.Name, KindScheduled, KindManual, KindSafety); err == nil {
		if last.Status == StatusFailed {
			r := runOut(last)
			st.Failing = &r
		}
	}
	if r, err := m.lastSucceeded(ctx, s.Name); err == nil {
		st.LastOK = r
	}
	return st, nil
}

func (m *Manager) lastSucceeded(ctx context.Context, site string) (*Run, error) {
	list, err := m.o.Store.ListBackupRuns(ctx, site, m.o.History)
	if err != nil {
		return nil, err
	}
	for _, r := range list {
		if r.Kind != KindRestore && r.Status == StatusSucceeded {
			x := runOut(r)
			return &x, nil
		}
	}
	return nil, nil
}

// States returns the backup state of every site (few runs each).
func (m *Manager) States(ctx context.Context) ([]State, error) {
	sites, err := m.o.Store.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	out := []State{}
	for _, s := range sites {
		st, err := m.state(ctx, s, 5)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

type sub struct {
	ch      chan Event
	dropped bool
}

// Subscribe returns a channel of events and a cancel function. A
// subscriber that falls behind is dropped: its channel closes and
// dropped() reports true.
func (m *Manager) Subscribe(buffer int) (<-chan Event, func() (dropped bool)) {
	s := &sub{ch: make(chan Event, max(buffer, 16))}
	m.mu.Lock()
	m.subs[s] = struct{}{}
	m.mu.Unlock()
	return s.ch, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, ok := m.subs[s]; ok {
			delete(m.subs, s)
			close(s.ch)
		}
		return s.dropped
	}
}

// publish sends the site's current state to every subscriber.
func (m *Manager) publish(ctx context.Context, site string) {
	s, err := m.o.Store.GetSiteByName(ctx, site)
	if err != nil {
		return
	}
	st, err := m.state(ctx, s, 20)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for sb := range m.subs {
		select {
		case sb.ch <- Event{State: st}:
		default:
			sb.dropped = true
			delete(m.subs, sb)
			close(sb.ch)
		}
	}
}

// publishAll publishes every site (after a change of the defaults, a
// sign-in or the password).
func (m *Manager) publishAll(ctx context.Context) {
	sites, err := m.o.Store.ListSites(ctx)
	if err != nil {
		return
	}
	for _, s := range sites {
		m.publish(ctx, s.Name)
	}
}
