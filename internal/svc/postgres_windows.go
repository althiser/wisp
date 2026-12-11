//go:build windows

package svc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"

	"nextserver/internal/paths"
)

// PostgresServiceName is the worker service the managed PostgreSQL server
// runs in (SPEC section 9). postgres.exe refuses to run with administrator
// rights, so it cannot run as the LocalSystem control service; like a
// site, it gets a demand-start worker service on its own virtual account,
// NT SERVICE\NextServer-postgres, with SeChangeNotifyPrivilege only. The
// name has no "site-" part, so it never collides with a site's worker and
// ListWorkers and Sweep never treat it as one. FindLeftovers does cover its
// profile folder, by this exact name, once the service is gone.
const PostgresServiceName = "NextServer-postgres"

// PostgresWorkerArgs is the PostgreSQL worker's command line after the exe.
var PostgresWorkerArgs = []string{"worker", "--postgres"}

// PostgresAccount is the virtual account the PostgreSQL server runs as.
const PostgresAccount = `NT SERVICE\` + PostgresServiceName

// PostgresSID returns the SID of PostgresAccount (computable before the
// service exists).
func PostgresSID() (*windows.SID, error) { return ServiceSID(PostgresServiceName) }

func postgresConfig() mgr.Config {
	return mgr.Config{
		ServiceType:      windows.SERVICE_WIN32_OWN_PROCESS,
		DisplayName:      "NextServer PostgreSQL",
		Description:      "Runs NextServer's built-in PostgreSQL server under its own account. Started and stopped by NextServer.",
		StartType:        mgr.StartManual,
		ErrorControl:     mgr.ErrorNormal,
		ServiceStartName: PostgresAccount,
		SidType:          windows.SERVICE_SID_TYPE_UNRESTRICTED,
	}
}

// EnsurePostgresWorker creates or repairs the PostgreSQL worker service
// ("<exe> worker --postgres"; the pipe name is a start argument). Needs
// administrator rights.
func EnsurePostgresWorker(exe string) (bool, error) {
	return ensureWorkerService(PostgresServiceName, exe, PostgresWorkerArgs, postgresConfig(), "registering the PostgreSQL service")
}

// StartPostgresWorker starts the PostgreSQL worker with "--pipe <pipe>"
// and returns its process ID as soon as the SCM has one.
func StartPostgresWorker(pipe string, timeout time.Duration) (uint32, error) {
	if pipe == "" {
		return 0, errors.New("the worker pipe name is empty")
	}
	st, err := start(PostgresServiceName, timeout, false, false, "--pipe", pipe)
	if err != nil {
		return 0, err
	}
	return st.PID, nil
}

// StopPostgresWorker stops the PostgreSQL worker, ending its process after
// timeout. A missing or stopped service is a success.
func StopPostgresWorker(timeout time.Duration) error { return stop(PostgresServiceName, timeout, true) }

// DeletePostgresWorker stops and deletes the PostgreSQL worker service.
func DeletePostgresWorker(timeout time.Duration) error { return remove(PostgresServiceName, timeout) }

// PostgresWorkerStatus returns the PostgreSQL worker's status (no rights
// needed).
func PostgresWorkerStatus() (Status, error) { return query(PostgresServiceName) }

// PostgresPlan grants the PostgreSQL account what the server needs and
// nothing else: ReadAttr+Traverse on the root (this folder only), Modify
// on its run folder (postgres\: TEMP and the worker's log) and on the data
// folder (inheritable), and Read+Execute on the executable (the worker
// runs it). The PostgreSQL build in tools\ is readable through
// [ToolsPlan]. data\, logs\, sites\ and backups\ get nothing.
func PostgresPlan(l paths.Layout, dataDir string, sid *windows.SID) []Rule {
	return []Rule{
		{Path: l.Root(), SID: sid, Mask: MaskReadAttr, Inherit: InheritNone},
		{Path: l.PostgresRunDir(), SID: sid, Mask: MaskModify, Inherit: InheritAll},
		{Path: dataDir, SID: sid, Mask: MaskModify, Inherit: InheritAll},
		{Path: filepath.Join(l.Root(), ExeName), SID: sid, Mask: MaskRX, Inherit: InheritNone},
	}
}

// within reports whether p is root or inside it.
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, `..\`) && !filepath.IsAbs(rel)
}

// PreparePostgres creates the run and data folders and applies
// [PostgresPlan]. A data folder outside the install root is first locked
// down like data\ (no inheritance from its parent; SYSTEM and
// Administrators full control, keeping service-account entries), so other
// accounts on the PC cannot read the databases. Idempotent; needs
// administrator rights.
func PreparePostgres(l paths.Layout, dataDir string) error {
	sid, err := PostgresSID()
	if err != nil {
		return err
	}
	for _, d := range []string{l.PostgresRunDir(), l.PostgresTemp(), dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create folder %s: %w", d, err)
		}
	}
	if !within(l.Root(), dataDir) {
		if err := ApplyProtections([]Protection{{Path: dataDir, Full: []*windows.SID{mustSID(sidSystem), mustSID(sidAdmins)}, KeepServiceSIDs: true}}); err != nil {
			return err
		}
	}
	rules := PostgresPlan(l, dataDir, sid)
	if _, err := os.Stat(filepath.Join(l.Root(), ExeName)); err != nil {
		rules = rules[:len(rules)-1] // console or test roots may not hold the exe
	}
	return ApplyRules(rules)
}

// RemovePostgres undoes the service setup at uninstall: it deletes the
// PostgreSQL worker service, revokes the account's entries on the root,
// the executable, the run folder and dataDir ("" skips it), and makes one
// attempt to remove the account's Windows profile. The data folder itself
// is kept. It continues past failures and returns them all.
func RemovePostgres(l paths.Layout, dataDir string, timeout time.Duration) error {
	sid, err := PostgresSID()
	if err != nil {
		return err
	}
	var errs []error
	if err := DeletePostgresWorker(timeout); err != nil {
		errs = append(errs, err)
	}
	var rules []Rule
	for _, r := range PostgresPlan(l, dataDir, sid) {
		if r.Path != "" {
			r.Remove = true
			rules = append(rules, r)
		}
	}
	if err := ApplyRules(rules); err != nil {
		errs = append(errs, err)
	}
	if err := removeProfileOnce(SystemProfiles{}, sid.String()); err != nil {
		errs = append(errs, fmt.Errorf("the Windows profile of the PostgreSQL account could not be removed yet: %w", err))
	}
	return errors.Join(errs...)
}

// PostgresLauncher is the worker.Launcher for the PostgreSQL server in
// service mode: every launch (whatever site key the Runner passes) makes
// sure the service exists, stops a stale instance and starts the service
// with the pipe name. Folder permissions are applied separately, before
// every server start ([PreparePostgres]), because the data folder can
// change.
type PostgresLauncher struct {
	exe string
	log *slog.Logger

	mu      sync.Mutex
	ensured bool
}

// NewPostgresLauncher returns the launcher for the install root l, whose
// executable must be l.Root()\nextserver.exe.
func NewPostgresLauncher(l paths.Layout, log *slog.Logger) (*PostgresLauncher, error) {
	exe := filepath.Join(l.Root(), ExeName)
	if _, err := os.Stat(exe); err != nil {
		return nil, fmt.Errorf("the PostgreSQL service runs %s, which is missing: %w", exe, err)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &PostgresLauncher{exe: exe, log: log}, nil
}

// Account returns PostgresSID.
func (p *PostgresLauncher) Account(string) (*windows.SID, error) { return PostgresSID() }

// Launch implements worker.Launcher.
func (p *PostgresLauncher) Launch(ctx context.Context, _ string, pipe string) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	p.mu.Lock()
	if !p.ensured {
		created, err := EnsurePostgresWorker(p.exe)
		if err != nil {
			p.mu.Unlock()
			return 0, err
		}
		if created {
			p.log.Info("created the PostgreSQL service", "account", PostgresAccount)
		}
		p.ensured = true
	}
	p.mu.Unlock()
	if err := StopPostgresWorker(WorkerStopTimeout); err != nil {
		return 0, err
	}
	return StartPostgresWorker(pipe, WorkerStartTimeout)
}

// Stop implements worker.Launcher.
func (p *PostgresLauncher) Stop(string) error { return StopPostgresWorker(WorkerStopTimeout) }

// ---- other major versions (SPEC section 22) ----------------------------------

// PostgresVersionPrefix starts the worker service name of every PostgreSQL
// server besides the default one: NextServer-postgres-<major>, each on its
// own virtual account, run folder (postgres-<major>\) and data folder.
const PostgresVersionPrefix = PostgresServiceName + "-"

// PostgresServiceNameFor is the worker service of a major version's server.
func PostgresServiceNameFor(major int) string { return PostgresVersionPrefix + strconv.Itoa(major) }

// PostgresMajorFromServiceName returns the major version of a
// NextServer-postgres-<major> service name.
func PostgresMajorFromServiceName(name string) (int, bool) {
	rest, ok := cutPrefixFold(name, PostgresVersionPrefix)
	if !ok || rest == "" || len(rest) > 3 {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 || strconv.Itoa(n) != rest {
		return 0, false
	}
	return n, true
}

func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return "", false
	}
	return s[len(prefix):], true
}

// PostgresRunDirFor is a major version's run folder (postgres-<major>\).
func PostgresRunDirFor(l paths.Layout, major int) string {
	return l.PostgresRunDir() + "-" + strconv.Itoa(major)
}

func postgresConfigFor(major int) mgr.Config {
	c := postgresConfig()
	c.DisplayName = "NextServer PostgreSQL " + strconv.Itoa(major)
	c.ServiceStartName = `NT SERVICE\` + PostgresServiceNameFor(major)
	return c
}

// PostgresVersionLauncher is the worker.Launcher of a major version's
// server (NextServer-postgres-<major>, "<exe> worker --postgres <major>").
type PostgresVersionLauncher struct {
	exe   string
	major int
	log   *slog.Logger

	mu      sync.Mutex
	ensured bool
}

// NewPostgresVersionLauncher returns the launcher of a major version's
// server for the install root l.
func NewPostgresVersionLauncher(l paths.Layout, major int, log *slog.Logger) (*PostgresVersionLauncher, error) {
	exe := filepath.Join(l.Root(), ExeName)
	if _, err := os.Stat(exe); err != nil {
		return nil, fmt.Errorf("the PostgreSQL service runs %s, which is missing: %w", exe, err)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &PostgresVersionLauncher{exe: exe, major: major, log: log}, nil
}

// Account returns the service's SID.
func (p *PostgresVersionLauncher) Account(string) (*windows.SID, error) {
	return ServiceSID(PostgresServiceNameFor(p.major))
}

// Launch implements worker.Launcher.
func (p *PostgresVersionLauncher) Launch(ctx context.Context, _ string, pipe string) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	name := PostgresServiceNameFor(p.major)
	p.mu.Lock()
	if !p.ensured {
		created, err := ensureWorkerService(name, p.exe, []string{"worker", "--postgres", strconv.Itoa(p.major)}, postgresConfigFor(p.major), "registering the PostgreSQL "+strconv.Itoa(p.major)+" service")
		if err != nil {
			p.mu.Unlock()
			return 0, err
		}
		if created {
			p.log.Info("created the PostgreSQL service", "service", name)
		}
		p.ensured = true
	}
	p.mu.Unlock()
	if err := stop(name, WorkerStopTimeout, true); err != nil {
		return 0, err
	}
	if pipe == "" {
		return 0, errors.New("the worker pipe name is empty")
	}
	st, err := start(name, WorkerStartTimeout, false, false, "--pipe", pipe)
	if err != nil {
		return 0, err
	}
	return st.PID, nil
}

// Stop implements worker.Launcher.
func (p *PostgresVersionLauncher) Stop(string) error {
	return stop(PostgresServiceNameFor(p.major), WorkerStopTimeout, true)
}

// PreparePostgresFor is PreparePostgres for a major version's server: its
// own account gets its run folder and data folder.
func PreparePostgresFor(l paths.Layout, major int, dataDir string) error {
	sid, err := ServiceSID(PostgresServiceNameFor(major))
	if err != nil {
		return err
	}
	run := PostgresRunDirFor(l, major)
	for _, d := range []string{run, filepath.Join(run, "tmp"), dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create folder %s: %w", d, err)
		}
	}
	if !within(l.Root(), dataDir) {
		if err := ApplyProtections([]Protection{{Path: dataDir, Full: []*windows.SID{mustSID(sidSystem), mustSID(sidAdmins)}, KeepServiceSIDs: true}}); err != nil {
			return err
		}
	}
	rules := []Rule{
		{Path: l.Root(), SID: sid, Mask: MaskReadAttr, Inherit: InheritNone},
		{Path: run, SID: sid, Mask: MaskModify, Inherit: InheritAll},
		{Path: dataDir, SID: sid, Mask: MaskModify, Inherit: InheritAll},
	}
	if _, err := os.Stat(filepath.Join(l.Root(), ExeName)); err == nil {
		rules = append(rules, Rule{Path: filepath.Join(l.Root(), ExeName), SID: sid, Mask: MaskRX, Inherit: InheritNone})
	}
	return ApplyRules(rules)
}

// PostgresVersionServices lists the installed NextServer-postgres-<major>
// services by major version.
func PostgresVersionServices() ([]int, error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, err
	}
	defer m.Disconnect()
	names, err := m.ListServices()
	if err != nil {
		return nil, err
	}
	var out []int
	for _, n := range names {
		if major, ok := PostgresMajorFromServiceName(n); ok {
			out = append(out, major)
		}
	}
	return out, nil
}

// StopPostgresVersionWorkers stops every NextServer-postgres-<major>
// service (upgrade and uninstall).
func StopPostgresVersionWorkers(timeout time.Duration) error {
	majors, err := PostgresVersionServices()
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range majors {
		if err := stop(PostgresServiceNameFor(m), timeout, true); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// RemovePostgresVersions deletes every NextServer-postgres-<major> service
// and revokes its account's entries on the root, the exe and its run
// folder (data folders are kept and keep their entries, like the default
// server's when its folder is not known). One attempt is made to remove
// each account's Windows profile.
func RemovePostgresVersions(l paths.Layout, timeout time.Duration) error {
	majors, err := PostgresVersionServices()
	if err != nil {
		return err
	}
	var errs []error
	for _, major := range majors {
		name := PostgresServiceNameFor(major)
		if err := remove(name, timeout); err != nil {
			errs = append(errs, err)
		}
		sid, err := ServiceSID(name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		rules := []Rule{
			{Path: l.Root(), SID: sid, Mask: MaskReadAttr, Inherit: InheritNone, Remove: true},
			{Path: PostgresRunDirFor(l, major), SID: sid, Mask: MaskModify, Inherit: InheritAll, Remove: true},
			{Path: filepath.Join(l.Root(), ExeName), SID: sid, Mask: MaskRX, Inherit: InheritNone, Remove: true},
		}
		if err := ApplyRules(rules); err != nil {
			errs = append(errs, err)
		}
		if err := removeProfileOnce(SystemProfiles{}, sid.String()); err != nil {
			errs = append(errs, fmt.Errorf("the Windows profile of %s could not be removed yet: %w", name, err))
		}
	}
	return errors.Join(errs...)
}
