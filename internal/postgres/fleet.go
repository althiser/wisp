//go:build windows

package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"nextserver/internal/proxy"
	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// Manager runs NextServer's PostgreSQL servers (one per installed major
// version; SPEC sections 9 and 22) and the sites' databases on them. The
// default server is the one earlier builds ran alone; the methods without
// a version (Status, Enable, Disable, Restart, Move) act on it, so
// /api/postgres keeps its meaning. A database records which server it
// lives on, and every database operation goes to that server. It is safe
// for concurrent use.
type Manager struct {
	o     Options
	log   *slog.Logger
	packs []Pack

	// opMu serialises version installs and removals, moves between
	// versions and pack installs.
	opMu sync.Mutex

	mu      sync.Mutex
	servers map[int]*server
	defMaj  int
	subs    map[*sub]struct{}
	closed  bool
}

// New returns a Manager. Call Start (it starts the enabled servers) and
// Close.
func New(o Options) (*Manager, error) {
	if o.Store == nil || o.Secrets == nil || o.Tools == nil || o.Host.Runner == nil || o.Env == nil {
		return nil, errors.New("postgres: Store, Secrets, Tools, Host.Runner and Env are required")
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.ReadyTimeout <= 0 {
		o.ReadyTimeout = 60 * time.Second
	}
	if o.StopTimeout <= 0 {
		o.StopTimeout = 60 * time.Second
	}
	if o.StatsEvery <= 0 {
		o.StatsEvery = time.Minute
	}
	if o.Backoff == nil {
		o.Backoff = func(n int) time.Duration {
			d := time.Second << min(n-1, 5)
			return min(d, 30*time.Second)
		}
	}
	if o.CheckPort == nil {
		o.CheckPort = func(p int) error { return proxy.CheckPort("", p) }
	}
	if o.MissingRuntime == nil {
		o.MissingRuntime = MissingRuntime
	}
	if o.FixedDisk == nil {
		o.FixedDisk = driveFixed
	}
	if o.Client == nil {
		o.Client = ExecClient{}
	}
	if o.PackFiles == nil {
		if pf, ok := o.Tools.(PackFetcher); ok {
			o.PackFiles = pf
		}
	}
	f := &Manager{o: o, log: o.Logger, packs: o.Packs, servers: map[int]*server{}, defMaj: tools.PostgresMajor, subs: map[*sub]struct{}{}}
	if f.packs == nil {
		f.packs = EmbeddedPacks()
	}
	def, err := newServer(f, f.defMaj, true, o.Host)
	if err != nil {
		return nil, err
	}
	f.servers[f.defMaj] = def
	return f, nil
}

// def returns the default server.
func (f *Manager) def() *server {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.servers[f.defMaj]
}

// get returns the server of a major version.
func (f *Manager) get(major int) (*server, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.servers[major]
	return s, ok
}

// list returns every server, the default first, then newest first.
func (f *Manager) list() []*server {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*server, 0, len(f.servers))
	for _, s := range f.servers {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].def != out[j].def {
			return out[i].def
		}
		return out[i].major > out[j].major
	})
	return out
}

// majorOf is the major version a database lives on.
func (f *Manager) majorOf(d store.Database) int {
	if d.Server == 0 {
		return f.defMaj
	}
	return d.Server
}

// serverOf returns the server a database lives on.
func (f *Manager) serverOf(d store.Database) (*server, error) {
	if s, ok := f.get(f.majorOf(d)); ok {
		return s, nil
	}
	return nil, invalidState(fmt.Sprintf("The database %s is on PostgreSQL %d, which isn't installed.", d.Name, f.majorOf(d)))
}

func (f *Manager) portUsedByOther(major, port int) bool {
	for _, s := range f.list() {
		if s.major != major && s.config().Port == port {
			return true
		}
	}
	return false
}

// Ports returns the ports of every server (so a site's Redis never takes
// one).
func (f *Manager) Ports() []int {
	var out []int
	for _, s := range f.list() {
		if p := s.config().Port; p != 0 {
			out = append(out, p)
		}
	}
	return out
}

func (f *Manager) hostFor(major int) (Host, error) {
	if f.o.HostFor != nil {
		return f.o.HostFor(major)
	}
	return f.o.Host, nil
}

// ---- events -----------------------------------------------------------------

type sub struct {
	ch      chan Event
	dropped bool
}

// Subscribe returns a channel of events and a cancel function. A
// subscriber that falls behind is dropped: its channel closes and dropped()
// reports true.
func (f *Manager) Subscribe(buffer int) (<-chan Event, func() (dropped bool)) {
	s := &sub{ch: make(chan Event, max(buffer, 16))}
	f.mu.Lock()
	f.subs[s] = struct{}{}
	f.mu.Unlock()
	return s.ch, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.subs[s]; ok {
			delete(f.subs, s)
			close(s.ch)
		}
		return s.dropped
	}
}

func (f *Manager) publish(e Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for s := range f.subs {
		select {
		case s.ch <- e:
		default:
			s.dropped = true
			delete(f.subs, s)
			close(s.ch)
		}
	}
}

// publishServer sends a server's status: as EventServer for every server,
// and also as EventPostgres for the default one.
func (f *Manager) publishServer(s Status) {
	if s.Default {
		c := s
		f.publish(Event{Kind: EventPostgres, Status: &c})
	}
	f.publish(Event{Kind: EventServer, Status: &s})
}

// ---- lifecycle --------------------------------------------------------------

// Start loads the saved servers and starts the enabled ones in the
// background. It waits up to wait for each to be running (so sites that
// start next can connect), then returns either way.
func (f *Manager) Start(ctx context.Context, wait time.Duration) error {
	rows, err := f.o.Store.ListPGServers(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Default {
			if r.Major != f.defMaj {
				f.log.Warn("the default PostgreSQL server is not the managed version", "major", r.Major)
			}
			continue
		}
		if _, ok := tools.PostgresBuildFor(r.Major); !ok {
			f.log.Warn("PostgreSQL version no longer offered; left off", "major", r.Major)
			continue
		}
		if _, err := f.addServer(r.Major); err != nil {
			f.log.Warn("set up PostgreSQL server", "major", r.Major, "err", err)
		}
	}
	var errs []error
	for _, s := range f.list() {
		if err := s.Start(ctx, wait); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (f *Manager) addServer(major int) (*server, error) {
	if s, ok := f.get(major); ok {
		return s, nil
	}
	h, err := f.hostFor(major)
	if err != nil {
		return nil, err
	}
	s, err := newServer(f, major, false, h)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.servers[major] = s
	f.mu.Unlock()
	return s, nil
}

// Close stops every server (they stay enabled and start again with
// NextServer); the default one last.
func (f *Manager) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	var errs []error
	list := f.list()
	for i := len(list) - 1; i >= 0; i-- {
		if err := list[i].Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ---- the default server (section 9's single server) --------------------------

// Status returns the default server's state.
func (f *Manager) Status() Status { return f.def().Status() }

// ServerState returns the default server's state (StateRunning, ...).
func (f *Manager) ServerState() string { return f.def().Status().State }

// Enable checks dataDir and port and turns the default server on.
func (f *Manager) Enable(ctx context.Context, dataDir string, port int) (Status, error) {
	return f.def().Enable(ctx, dataDir, port)
}

// Disable turns the default server off; its data folder stays.
func (f *Manager) Disable(ctx context.Context) (Status, error) { return f.def().Disable(ctx) }

// Restart stops and starts the default server.
func (f *Manager) Restart(ctx context.Context) (Status, error) { return f.def().Restart(ctx) }

// Move moves the default server's data folder.
func (f *Manager) Move(ctx context.Context, dataDir string) (Status, error) {
	return f.def().Move(ctx, dataDir)
}

// AvailableExtensions lists the extensions the default server's build has
// (nil when it is not installed).
func (f *Manager) AvailableExtensions() []string { return f.def().availableExtensions() }

// AvailableExtensionsOn lists the extensions the build of a major version
// has, including packs installed into it (nil when not installed).
func (f *Manager) AvailableExtensionsOn(major int) []string {
	if s, ok := f.get(major); ok {
		return s.availableExtensions()
	}
	return nil
}

// ---- servers ----------------------------------------------------------------

// ServerInfo is one server as the Databases page shows it.
type ServerInfo struct {
	Status
	DiskBytes   int64  // data folder size, -1 until measured
	MemoryBytes int64  // working set of the server's processes, -1 when not running
	Connections int    // open connections, -1 until measured
	Databases   int    // NextServer databases on it
	Packs       []string
}

// Servers lists every installed server, the default first.
func (f *Manager) Servers(ctx context.Context) []ServerInfo {
	dbs, _ := f.o.Store.ListDatabases(ctx)
	var out []ServerInfo
	for _, s := range f.list() {
		st := s.Status()
		in := ServerInfo{Status: st, DiskBytes: -1, MemoryBytes: -1, Connections: -1}
		s.mu.Lock()
		if st.State == StateRunning {
			in.DiskBytes = s.diskUse
			if len(s.measured) > 0 {
				in.Connections = 0
				for _, m := range s.measured {
					in.Connections += m.conns
				}
			}
		} else if s.diskUse >= 0 {
			in.DiskBytes = s.diskUse
		}
		p := s.proc
		s.mu.Unlock()
		if p != nil {
			if ps, err := p.Stats(); err == nil {
				in.MemoryBytes = int64(ps.WorkingSetBytes)
			}
		}
		for _, d := range dbs {
			if f.majorOf(d) == s.major {
				in.Databases++
			}
		}
		in.Packs, _ = f.o.Store.PGServerPacks(ctx, s.major)
		out = append(out, in)
	}
	return out
}

// AvailableVersion is a major version that can be installed.
type AvailableVersion struct {
	Major   int
	Version string
}

// AvailableVersions lists the versions not installed yet, newest first.
func (f *Manager) AvailableVersions() []AvailableVersion {
	var out []AvailableVersion
	for _, b := range tools.PostgresBuilds {
		if _, ok := f.get(b.Major); !ok {
			out = append(out, AvailableVersion{Major: b.Major, Version: b.Version})
		}
	}
	return out
}

// server returns the server of a major version or a not_found error.
func (f *Manager) server(major int) (*server, error) {
	if s, ok := f.get(major); ok {
		return s, nil
	}
	return nil, &Error{Kind: KindNotFound, Message: fmt.Sprintf("PostgreSQL %d isn't installed.", major)}
}

// InstallServer installs another major version as its own server (its own
// service, port, data folder and superuser password) and starts it. port 0
// picks the first free port after the default one. It returns at once; the
// download and start are reported with events.
func (f *Manager) InstallServer(ctx context.Context, major, port int) (Status, error) {
	f.opMu.Lock()
	defer f.opMu.Unlock()
	if _, ok := tools.PostgresBuildFor(major); !ok {
		return Status{}, fieldError("major", fmt.Sprintf("NextServer doesn't offer PostgreSQL %d.", major))
	}
	if _, ok := f.get(major); ok {
		return Status{}, invalidState(fmt.Sprintf("PostgreSQL %d is already installed.", major))
	}
	if f.def().config().DataDir == "" && f.def().Status().State == StateOff {
		return Status{}, invalidState("Turn on the built-in database server first.")
	}
	s, err := f.addServer(major)
	if err != nil {
		return Status{}, err
	}
	if port == 0 {
		port = f.freePort(s)
	}
	st, err := s.Enable(ctx, "", port)
	if err != nil {
		f.mu.Lock()
		delete(f.servers, major)
		f.mu.Unlock()
		s.Close()
		return st, err
	}
	f.log.Info("installing PostgreSQL", "major", major, "port", port)
	return st, nil
}

// freePort is the first port from DefaultPort+1 that no server, reserved
// port or other program uses.
func (f *Manager) freePort(s *server) int {
	for p := DefaultPort + 1; p < DefaultPort+200; p++ {
		if s.checkPort(p) == nil {
			return p
		}
	}
	return 0
}

// StartServer turns a server on.
func (f *Manager) StartServer(ctx context.Context, major int) (Status, error) {
	s, err := f.server(major)
	if err != nil {
		return Status{}, err
	}
	return s.Enable(ctx, "", 0)
}

// StopServer turns a server off (data kept). Its sites lose their database
// until it is started again.
func (f *Manager) StopServer(ctx context.Context, major int) (Status, error) {
	s, err := f.server(major)
	if err != nil {
		return Status{}, err
	}
	return s.Disable(ctx)
}

// RestartServer restarts a server.
func (f *Manager) RestartServer(ctx context.Context, major int) (Status, error) {
	s, err := f.server(major)
	if err != nil {
		return Status{}, err
	}
	return s.Restart(ctx)
}

// RemoveServer turns off and forgets a server other than the default that
// has no databases (old copies included). Its data folder is kept.
func (f *Manager) RemoveServer(ctx context.Context, major int) error {
	f.opMu.Lock()
	defer f.opMu.Unlock()
	s, err := f.server(major)
	if err != nil {
		return err
	}
	if s.def {
		return invalidState("The default database server can't be removed. Turn it off instead.")
	}
	dbs, err := f.o.Store.ListDatabases(ctx)
	if err != nil {
		return err
	}
	for _, d := range dbs {
		if f.majorOf(d) == major {
			return invalidState(fmt.Sprintf("PostgreSQL %d still has the database %s. Move or delete it first.", major, d.Name))
		}
	}
	old, _ := f.o.Store.ListOldDatabases(ctx)
	for _, o := range old {
		if o.Server == major {
			return invalidState(fmt.Sprintf("PostgreSQL %d still has the old copy of %s. Delete it first.", major, o.Name))
		}
	}
	if st := s.Status().State; st != StateOff {
		if _, err := s.Disable(ctx); err != nil {
			return err
		}
	}
	if err := f.o.Store.DeletePGServer(ctx, major); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	f.mu.Lock()
	delete(f.servers, major)
	f.mu.Unlock()
	return s.Close()
}

// ---- databases ----------------------------------------------------------------

// SiteDatabase returns the site's database, or nil.
func (f *Manager) SiteDatabase(ctx context.Context, siteName string) (*Database, error) {
	s, err := f.site(ctx, siteName)
	if err != nil {
		return nil, err
	}
	d, err := f.o.Store.GetSiteDatabase(ctx, s.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	srv, err := f.serverOf(d)
	if err != nil {
		return &Database{Name: d.Name, Role: d.Name, EnvKey: d.EnvKey, SizeBytes: -1, Connections: -1, CreatedAt: d.CreatedAt, Server: f.majorOf(d), Packs: d.Packs}, nil
	}
	return srv.view(d), nil
}

// CreateDatabase makes the site's database on the default server (see
// CreateDatabaseOn).
func (f *Manager) CreateDatabase(ctx context.Context, siteName, envKey string) (*Database, error) {
	return f.CreateDatabaseOn(ctx, siteName, envKey, false, 0)
}

// CreateDatabaseReplacing is CreateDatabase; with replace, the site's own
// envKey value is overwritten by the connection string.
func (f *Manager) CreateDatabaseReplacing(ctx context.Context, siteName, envKey string, replace bool) (*Database, error) {
	return f.CreateDatabaseOn(ctx, siteName, envKey, replace, 0)
}

// CreateDatabaseOn makes the site's database on the server of a major
// version (0: the default server).
func (f *Manager) CreateDatabaseOn(ctx context.Context, siteName, envKey string, replace bool, major int) (*Database, error) {
	s := f.def()
	if major != 0 {
		var err error
		if s, err = f.server(major); err != nil {
			return nil, err
		}
	}
	if err := s.notMoving(); err != nil {
		return nil, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.createDatabase(ctx, siteName, envKey, replace)
}

func (f *Manager) siteDB(ctx context.Context, siteName string) (store.Database, *server, error) {
	s, err := f.site(ctx, siteName)
	if err != nil {
		return store.Database{}, nil, err
	}
	d, err := f.o.Store.GetSiteDatabase(ctx, s.ID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Database{}, nil, &Error{Kind: KindNotFound, Message: "This site has no database."}
	}
	if err != nil {
		return store.Database{}, nil, err
	}
	srv, err := f.serverOf(d)
	return d, srv, err
}

// ConnectionString returns the site's connection string (for local tools).
func (f *Manager) ConnectionString(ctx context.Context, siteName string) (string, error) {
	d, srv, err := f.siteDB(ctx, siteName)
	if err != nil {
		return "", err
	}
	return srv.connectionString(d)
}

// DropDatabase drops the site's database and role; confirm must be the
// database name. The site variable is removed if it still holds the
// connection string.
func (f *Manager) DropDatabase(ctx context.Context, siteName, confirm string) error {
	d, srv, err := f.siteDB(ctx, siteName)
	if err != nil {
		return err
	}
	if err := srv.notMoving(); err != nil {
		return err
	}
	if confirm != d.Name {
		return fieldError("confirm", "Type the database's name to confirm.")
	}
	srv.opMu.Lock()
	defer srv.opMu.Unlock()
	return srv.drop(ctx, siteName, d)
}

// DropSiteDatabase drops the site's database, if it has one, without a
// confirmation (the site delete already had one).
func (f *Manager) DropSiteDatabase(ctx context.Context, siteName string) error {
	d, srv, err := f.siteDB(ctx, siteName)
	var e *Error
	if errors.As(err, &e) && e.Kind == KindNotFound && e.Message == "This site has no database." {
		return nil
	}
	if err != nil {
		return err
	}
	srv.opMu.Lock()
	defer srv.opMu.Unlock()
	return srv.drop(ctx, siteName, d)
}

// DatabaseInfo is one database on the Databases page.
type DatabaseInfo struct {
	Database
	Site string // owning site, "" for none
}

// OldDatabaseInfo is a database left on its old server by a move.
type OldDatabaseInfo struct {
	Name    string
	Server  int
	MovedTo int
	Site    string
	MovedAt time.Time
}

// Databases lists every NextServer database (with its server and packs)
// and the old copies kept after moves.
func (f *Manager) Databases(ctx context.Context) ([]DatabaseInfo, []OldDatabaseInfo, error) {
	dbs, err := f.o.Store.ListDatabases(ctx)
	if err != nil {
		return nil, nil, err
	}
	var out []DatabaseInfo
	for _, d := range dbs {
		in := DatabaseInfo{}
		if srv, err := f.serverOf(d); err == nil {
			in.Database = *srv.view(d)
		} else {
			in.Database = Database{Name: d.Name, Role: d.Name, EnvKey: d.EnvKey, SizeBytes: -1, Connections: -1, CreatedAt: d.CreatedAt, Server: f.majorOf(d), Packs: d.Packs}
		}
		if d.SiteID != 0 {
			if s, err := f.o.Store.GetSite(ctx, d.SiteID); err == nil {
				in.Site = s.Name
			}
		}
		out = append(out, in)
	}
	olds, err := f.o.Store.ListOldDatabases(ctx)
	if err != nil {
		return nil, nil, err
	}
	var old []OldDatabaseInfo
	for _, o := range olds {
		old = append(old, OldDatabaseInfo{Name: o.Name, Server: o.Server, MovedTo: o.MovedTo, Site: o.Site, MovedAt: o.MovedAt})
	}
	return out, old, nil
}

// ---- backups (package backup's Postgres) ---------------------------------------

// newestBuild returns the newest installed PostgreSQL build.
func (f *Manager) newestBuild() (tools.Postgres, bool) {
	for _, b := range tools.PostgresBuilds {
		if pg, ok := f.o.Tools.InstalledPostgresMajor(b.Major); ok {
			return pg, true
		}
	}
	return tools.Postgres{}, false
}

func (f *Manager) dbByName(ctx context.Context, db string) (store.Database, *server, error) {
	d, err := f.o.Store.GetDatabase(ctx, db)
	if errors.Is(err, store.ErrNotFound) {
		// Not a NextServer database (an import's target is always one; a
		// test may dump any): the default server.
		return store.Database{Name: db}, f.def(), nil
	}
	if err != nil {
		return store.Database{}, nil, err
	}
	srv, err := f.serverOf(d)
	return d, srv, err
}

// Dump writes database db to file in pg_dump's custom format with the
// newest installed pg_dump, whichever server db is on.
func (f *Manager) Dump(ctx context.Context, db, file string) error {
	return f.DumpFormat(ctx, db, "custom", file)
}

// DumpFormat writes db to file in "custom" (.dump) or "sql" (.sql) format.
func (f *Manager) DumpFormat(ctx context.Context, db, format, file string) error {
	_, srv, err := f.dbByName(ctx, db)
	if err != nil {
		return err
	}
	pg, ok := f.newestBuild()
	if !ok {
		return invalidState("Turn on the built-in database server first.")
	}
	return srv.dumpFormat(ctx, pg, db, format, file)
}

// CheckArchive reads file's table of contents with the newest installed
// pg_restore and returns how many entries it has.
func (f *Manager) CheckArchive(ctx context.Context, file string) (int, error) {
	pg, ok := f.newestBuild()
	if !ok {
		return 0, invalidState("Turn on the built-in database server first.")
	}
	return checkArchive(ctx, f.o.Client, f.def().env(pg.Bin), pg, file)
}

// restoreClient returns the build whose pg_restore restores file into srv:
// the server's own, unless it cannot read the archive (made by a newer
// pg_dump; spike S11: pg_restore 16 refuses an 18 archive), then the
// newest one.
func (f *Manager) restoreClient(ctx context.Context, srv *server, file string) (tools.Postgres, error) {
	own, ok := srv.installed()
	if !ok {
		return tools.Postgres{}, invalidState(fmt.Sprintf("PostgreSQL %d isn't installed.", srv.major))
	}
	if _, err := checkArchive(ctx, f.o.Client, srv.env(own.Bin), own, file); err == nil {
		return own, nil
	}
	if pg, ok := f.newestBuild(); ok {
		return pg, nil
	}
	return own, nil
}

func (f *Manager) packsOf(ids []string) []Pack {
	var out []Pack
	for _, id := range ids {
		if p, ok := packByID(f.packs, id); ok {
			out = append(out, p)
		}
	}
	return out
}

// RestoreDatabase replaces database db with the contents of the archive
// file, on the server db lives on (see server.restoreDatabase). The
// database's packs must already be installed (EnsurePacks).
func (f *Manager) RestoreDatabase(ctx context.Context, db, file string) error {
	return f.restore(ctx, db, file, false)
}

// RestoreForeignDatabase is RestoreDatabase for an archive made by another
// server (an import from Docker). Its owners and grants name roles this
// server does not have, so they are left out (--no-owner, --no-acl) and
// every object is created as the site's own role (--role; the role has
// the database's name), which then owns it. Extensions are created as that
// role too, so only trusted ones (such as pgcrypto) can be restored.
func (f *Manager) RestoreForeignDatabase(ctx context.Context, db, file string) error {
	return f.restore(ctx, db, file, true)
}

func (f *Manager) restore(ctx context.Context, db, file string, foreign bool) error {
	d, srv, err := f.dbByName(ctx, db)
	if err != nil {
		return &RestoreError{State: RestoreUnchanged, Err: err}
	}
	pg, err := f.restoreClient(ctx, srv, file)
	if err != nil {
		return &RestoreError{State: RestoreUnchanged, Err: err}
	}
	return srv.restoreDatabase(ctx, db, file, restoreOpts{foreign: foreign, client: pg, packs: f.packsOf(d.Packs)})
}

// DatabaseServerState returns the state of the server db lives on.
func (f *Manager) DatabaseServerState(db string) string {
	_, srv, err := f.dbByName(context.Background(), db)
	if err != nil {
		return StateOff
	}
	return srv.Status().State
}

// DatabaseDetails returns the version of the server db lives on and the
// database's packs (recorded in backups).
func (f *Manager) DatabaseDetails(ctx context.Context, db string) (version string, packs []string, err error) {
	d, srv, err := f.dbByName(ctx, db)
	if err != nil {
		return "", nil, err
	}
	if pg, ok := srv.installed(); ok {
		version = pg.Version
	}
	return version, append([]string(nil), d.Packs...), nil
}

// EnsurePacks makes sure the packs a backup of db recorded are installed in
// db's server (the same extension, for that server's version) before a
// restore changes anything. A pack with no build for that version, or one
// that needs the server restarted, stops the restore with a sentence
// naming it.
func (f *Manager) EnsurePacks(ctx context.Context, db string, packs []string) error {
	if len(packs) == 0 {
		return nil
	}
	d, srv, err := f.dbByName(ctx, db)
	if err != nil {
		return err
	}
	f.opMu.Lock()
	defer f.opMu.Unlock()
	want, err := f.mapPacks(packs, srv.major)
	if err != nil {
		return err
	}
	if err := f.installPackFiles(ctx, srv, want, false); err != nil {
		return err
	}
	ids := mergeIDs(d.Packs, want)
	if d.Name != "" && len(ids) != len(d.Packs) {
		if err := f.o.Store.SetDatabasePacks(ctx, d.Name, ids); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// mapPacks turns recorded pack IDs (of any version) into the packs of the
// same extensions for major, or an error naming the first missing one.
func (f *Manager) mapPacks(ids []string, major int) ([]Pack, error) {
	var out []Pack
	for _, id := range ids {
		ext, name := id, id
		if p, ok := packByID(f.packs, id); ok {
			ext, name = p.Extension, p.Name
		} else if i := strings.Index(id, "-"); i > 0 {
			ext = id[:i]
		}
		p, ok := packFor(f.packs, ext, major)
		if !ok {
			msg := fmt.Sprintf("The %s pack isn't available for PostgreSQL %d", name, major)
			if ms := majorsWith(f.packs, ext); len(ms) > 0 {
				msg += fmt.Sprintf("; it is for PostgreSQL %d", ms[0])
			}
			return nil, &Error{Kind: KindPackMissing, Message: msg + ". Nothing was changed."}
		}
		out = append(out, p)
	}
	return out, nil
}

func mergeIDs(have []string, add []Pack) []string {
	out := append([]string(nil), have...)
	for _, p := range add {
		found := false
		for _, h := range out {
			if h == p.ID {
				found = true
			}
		}
		if !found {
			out = append(out, p.ID)
		}
	}
	sort.Strings(out)
	return out
}

// packDir is where an unpacked pack is kept (tools\packs\<id>).
func (f *Manager) packDir(id string) string {
	return filepath.Join(f.o.Layout.ToolsDir(), "packs", id)
}

// reapplyPacks puts the files of the server's recorded packs back into its
// build (a build downloaded again has none of them). Packs not unpacked
// any more are fetched again.
func (f *Manager) reapplyPacks(ctx context.Context, s *server, pg tools.Postgres) error {
	ids, err := f.o.Store.PGServerPacks(ctx, s.major)
	if err != nil || len(ids) == 0 {
		return err
	}
	var errs []error
	for _, id := range ids {
		p, ok := packByID(f.packs, id)
		if !ok {
			continue
		}
		if err := f.fetchPack(ctx, p); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := applyPackFiles(f.packDir(id), pg.Dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
