//go:build windows

package svc

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	wsvc "golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"nextserver/internal/firewall"
	"nextserver/internal/proc"
)

// ErrNotAdmin is matched (errors.Is) by every error returned because the
// caller lacks administrator rights.
var ErrNotAdmin = errors.New("administrator rights are required")

type adminError struct{ what string }

func (e adminError) Error() string {
	return e.what + " needs administrator rights, so run NextServer as administrator"
}
func (e adminError) Is(t error) bool { return t == ErrNotAdmin }

// isAdmin reports whether the process may change services: an elevated
// token or LocalSystem. Tests replace it.
var isAdmin = func() bool {
	t := windows.GetCurrentProcessToken()
	if t.IsElevated() {
		return true
	}
	ok, err := t.IsMember(mustSID(sidSystem))
	return err == nil && ok
}

// IsAdmin reports whether this process has the rights NextServer's service
// and folder-permission changes need: an elevated token or LocalSystem.
func IsAdmin() bool { return isAdmin() }

func requireAdmin(what string) error {
	if !isAdmin() {
		return adminError{what}
	}
	return nil
}

// wrapErr turns an access-denied failure into the administrator sentence and
// anything else into "what: cause".
func wrapErr(what string, err error) error {
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) ||
		errors.Is(err, windows.ERROR_INVALID_OWNER) {
		return adminError{what}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// Status describes one registered service.
type Status struct {
	Installed  bool
	State      wsvc.State
	PID        uint32
	BinaryPath string // command line the SCM runs
	Account    string // ServiceStartName
	ExitCode   uint32 // Win32 exit code of the last run
	Specific   uint32 // service-specific exit code of the last run
}

// StateName is the readable service state ("running", "stopped", ...).
func (s Status) StateName() string {
	if !s.Installed {
		return "not installed"
	}
	switch s.State {
	case wsvc.Stopped:
		return "stopped"
	case wsvc.StartPending:
		return "starting"
	case wsvc.StopPending:
		return "stopping"
	case wsvc.Running:
		return "running"
	case wsvc.ContinuePending:
		return "continuing"
	case wsvc.PausePending:
		return "pausing"
	case wsvc.Paused:
		return "paused"
	}
	return fmt.Sprintf("state %d", s.State)
}

func (s Status) String() string {
	out := s.StateName()
	if !s.Installed {
		return out
	}
	if s.PID != 0 {
		out += fmt.Sprintf(" (pid %d)", s.PID)
	}
	if s.State == wsvc.Stopped && (s.ExitCode != 0 || s.Specific != 0) {
		out += fmt.Sprintf(" (last exit %d, service code %d)", s.ExitCode, s.Specific)
	}
	return out
}

func statusOf(st wsvc.Status) Status {
	return Status{Installed: true, State: st.State, PID: st.ProcessId, ExitCode: st.Win32ExitCode, Specific: st.ServiceSpecificExitCode}
}

// connect opens the SCM with full access (callers have passed requireAdmin).
func connect(what string) (*mgr.Mgr, error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, wrapErr(what, err)
	}
	return m, nil
}

// connectRead opens the SCM with the rights every user has, so status and
// listing work without elevation.
func connectRead() (*mgr.Mgr, error) {
	h, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT|windows.SC_MANAGER_ENUMERATE_SERVICE)
	if err != nil {
		return nil, wrapErr("connecting to the service manager", err)
	}
	return &mgr.Mgr{Handle: h}, nil
}

// query returns the status of the named service with read-only access; a
// missing service is Installed=false with no error.
func query(name string) (Status, error) {
	m, err := connectRead()
	if err != nil {
		return Status{}, err
	}
	defer m.Disconnect()
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return Status{}, err
	}
	h, err := windows.OpenService(m.Handle, p, windows.SERVICE_QUERY_STATUS|windows.SERVICE_QUERY_CONFIG)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return Status{}, nil
		}
		return Status{}, wrapErr("reading service "+name, err)
	}
	s := &mgr.Service{Name: name, Handle: h}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return Status{}, wrapErr("reading service "+name, err)
	}
	out := statusOf(st)
	if c, err := s.Config(); err == nil {
		out.BinaryPath, out.Account = c.BinaryPathName, c.ServiceStartName
	}
	return out, nil
}

// start starts the named service and waits up to timeout. With needRunning
// it waits for Running; otherwise it returns as soon as the SCM reports a
// process ID. alreadyOK makes an already running service a success.
func start(name string, timeout time.Duration, needRunning, alreadyOK bool, args ...string) (Status, error) {
	what := "starting service " + name
	if err := requireAdmin(what); err != nil {
		return Status{}, err
	}
	m, err := connect(what)
	if err != nil {
		return Status{}, err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return Status{}, fmt.Errorf("service %s is not installed", name)
		}
		return Status{}, wrapErr(what, err)
	}
	defer s.Close()
	if err := s.Start(args...); err != nil {
		if !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) || !alreadyOK {
			if errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
				return Status{}, fmt.Errorf("service %s is already running: %w", name, err)
			}
			return Status{}, wrapErr(what, err)
		}
	}
	deadline := time.Now().Add(timeout)
	for {
		st, err := s.Query()
		if err != nil {
			return Status{}, wrapErr("reading service "+name, err)
		}
		out := statusOf(st)
		switch {
		case st.State == wsvc.Running, !needRunning && st.ProcessId != 0 && st.State == wsvc.StartPending:
			return out, nil
		case st.State == wsvc.Stopped:
			return out, fmt.Errorf("service %s stopped while starting (exit %d, service code %d)", name, st.Win32ExitCode, st.ServiceSpecificExitCode)
		case time.Now().After(deadline):
			return out, fmt.Errorf("service %s did not start within %s (it is %s)", name, timeout, out)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// stop asks the named service to stop and waits up to timeout. A missing or
// already stopped service is not an error. With kill, a service still
// running at the deadline has its process terminated.
func stop(name string, timeout time.Duration, kill bool) error {
	what := "stopping service " + name
	if err := requireAdmin(what); err != nil {
		return err
	}
	m, err := connect(what)
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return nil
		}
		return wrapErr(what, err)
	}
	defer s.Close()
	return stopOpen(s, name, timeout, kill)
}

// processExitWait bounds the wait for a stopped service's process to exit.
var processExitWait = 15 * time.Second

func stopOpen(s *mgr.Service, name string, timeout time.Duration, kill bool) error {
	st, err := s.Query()
	if err != nil {
		return wrapErr("reading service "+name, err)
	}
	if st.State == wsvc.Stopped {
		return nil
	}
	// A service reports STOPPED from inside its process, which then still
	// has to exit (golang.org/x/sys/windows/svc reports it before Run
	// returns). Callers replace or delete the program right after a stop, so
	// wait for the process itself, through a handle opened while it runs.
	pid := st.ProcessId
	var proc windows.Handle
	if pid != 0 {
		if h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, pid); err == nil {
			proc = h
		} else if h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid); err == nil {
			proc = h
		}
	}
	if proc != 0 {
		defer windows.CloseHandle(proc)
	}
	// exited waits for the process of a service that reported STOPPED. With
	// kill, one that does not exit in time is ended (it reported STOPPED, so
	// that triggers no recovery); without, it is left to the caller (the
	// installer ends what still runs from the install folder).
	exited := func() error {
		if proc == 0 {
			return nil
		}
		if ev, _ := windows.WaitForSingleObject(proc, uint32(processExitWait.Milliseconds())); ev == windows.WAIT_OBJECT_0 || !kill {
			return nil
		}
		if windows.TerminateProcess(proc, 1) == nil {
			if ev, _ := windows.WaitForSingleObject(proc, 5000); ev == windows.WAIT_OBJECT_0 {
				return nil
			}
		}
		return fmt.Errorf("service %s reported stopped but its process %d is still running", name, pid)
	}
	if st.State != wsvc.StopPending {
		if _, err := s.Control(wsvc.Stop); err != nil &&
			!errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) && !errors.Is(err, windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL) {
			return wrapErr("stopping service "+name, err)
		}
	}
	waitStopped := func(d time.Duration) (bool, error) {
		end := time.Now().Add(d)
		for {
			if st, err = s.Query(); err != nil {
				return false, wrapErr("reading service "+name, err)
			}
			if st.State == wsvc.Stopped {
				return true, nil
			}
			if time.Now().After(end) {
				return false, nil
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	if ok, err := waitStopped(timeout); err != nil {
		return err
	} else if ok {
		return exited()
	}
	if !kill || pid == 0 {
		return fmt.Errorf("service %s did not stop within %s", name, timeout)
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return fmt.Errorf("service %s did not stop within %s and its process %d could not be ended: %w", name, timeout, pid, err)
	}
	terr := windows.TerminateProcess(h, 1)
	windows.WaitForSingleObject(h, 5000)
	windows.CloseHandle(h)
	if ok, err := waitStopped(5 * time.Second); ok || err != nil {
		return err
	}
	if terr != nil {
		return fmt.Errorf("service %s did not stop within %s and its process %d could not be ended: %w", name, timeout, pid, terr)
	}
	return fmt.Errorf("service %s is still registered as running after its process was ended", name)
}

// remove stops (killing after timeout) and deletes the named service, then
// waits until the SCM no longer lists it. A missing service is not an error.
func remove(name string, timeout time.Duration) error {
	what := "removing service " + name
	if err := requireAdmin(what); err != nil {
		return err
	}
	m, err := connect(what)
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return nil
		}
		return wrapErr(what, err)
	}
	serr := stopOpen(s, name, timeout, true)
	derr := s.Delete()
	s.Close()
	if derr != nil && !errors.Is(derr, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		return errors.Join(serr, wrapErr(what, derr))
	}
	for i := 0; i < 100; i++ {
		s2, err := m.OpenService(name)
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return nil
		}
		if err == nil {
			s2.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.Join(serr, fmt.Errorf("service %s is marked for removal but still registered, which usually means the Services window holds it open", name))
}

func checkExe(exe string) error {
	if !filepath.IsAbs(exe) {
		return fmt.Errorf("the service program path %q must be absolute", exe)
	}
	return nil
}

func markedErr(name string, err error) error {
	if errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		return fmt.Errorf("service %s is still being removed by Windows; close the Services window and try again", name)
	}
	return nil
}

// ---- control service ----

const controlDescription = "Hosts Node.js, Next.js and static sites, with a local admin UI. Each site runs in its own " + WorkerPrefix + "* service."

// recoveryActions restart the control service after a failure with backoff
// (5 s, 30 s, then 2 min), counting resets after a day.
var recoveryActions = []mgr.RecoveryAction{
	{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
	{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
	{Type: mgr.ServiceRestart, Delay: 2 * time.Minute},
}

// controlConfig is the desired configuration of the control service.
func controlConfig() mgr.Config {
	return mgr.Config{
		ServiceType:      windows.SERVICE_WIN32_OWN_PROCESS,
		DisplayName:      "NextServer",
		Description:      controlDescription,
		StartType:        mgr.StartAutomatic,
		ErrorControl:     mgr.ErrorNormal,
		ServiceStartName: "LocalSystem",
		SidType:          windows.SERVICE_SID_TYPE_UNRESTRICTED,
	}
}

// InstallControl registers the NextServer service, or updates it when it
// exists: LocalSystem, automatic start without delay, and restart-on-failure
// recovery that also applies to a failure exit. exe (absolute) and args form
// the command line. It needs administrator rights.
func InstallControl(exe string, args ...string) error {
	if err := checkExe(exe); err != nil {
		return err
	}
	what := "registering the NextServer service"
	if err := requireAdmin(what); err != nil {
		return err
	}
	m, err := connect(what)
	if err != nil {
		return err
	}
	defer m.Disconnect()
	cfg := controlConfig()
	s, err := m.OpenService(ControlServiceName)
	switch {
	case err == nil:
		cur, cerr := s.Config()
		if cerr != nil {
			s.Close()
			return wrapErr(what, cerr)
		}
		cur.BinaryPathName = commandLine(exe, args)
		cur.ServiceType, cur.DisplayName, cur.Description = cfg.ServiceType, cfg.DisplayName, cfg.Description
		cur.StartType, cur.ErrorControl, cur.SidType = cfg.StartType, cfg.ErrorControl, cfg.SidType
		cur.ServiceStartName, cur.Password, cur.DelayedAutoStart = cfg.ServiceStartName, "", false
		if err := s.UpdateConfig(cur); err != nil {
			s.Close()
			if e := markedErr(ControlServiceName, err); e != nil {
				return e
			}
			return wrapErr(what, err)
		}
	case errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST):
		s, err = m.CreateService(ControlServiceName, exe, cfg, args...)
		if err != nil {
			if e := markedErr(ControlServiceName, err); e != nil {
				return e
			}
			return wrapErr(what, err)
		}
	default:
		return wrapErr(what, err)
	}
	defer s.Close()
	if err := s.SetRecoveryActions(recoveryActions, uint32((24 * time.Hour).Seconds())); err != nil {
		return wrapErr("setting the NextServer service's recovery actions", err)
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return wrapErr("setting the NextServer service's recovery actions", err)
	}
	return nil
}

// commandLine quotes like mgr.CreateService does.
func commandLine(exe string, args []string) string {
	s := windows.EscapeArg(exe)
	for _, a := range args {
		s += " " + windows.EscapeArg(a)
	}
	return s
}

// StartControl starts the NextServer service and waits up to timeout for it
// to run. An already running service is a success. Needs administrator rights.
func StartControl(timeout time.Duration) (Status, error) {
	return start(ControlServiceName, timeout, true, true)
}

// StopControl stops the NextServer service (which stops its sites first) and
// waits up to timeout. It never kills the process, since that would count as
// a failure and trigger a restart. A missing or stopped service is a
// success. Needs administrator rights.
func StopControl(timeout time.Duration) error {
	return stop(ControlServiceName, timeout, false)
}

// ControlStatus returns the NextServer service's status; it works without
// administrator rights.
func ControlStatus() (Status, error) { return query(ControlServiceName) }

// UninstallReport says what Uninstall removed.
type UninstallReport struct {
	ControlRemoved bool
	WorkersRemoved []string // site names
	ProfilesLeft   []string // SIDs of site account profiles Windows still holds
	Problems       []error
}

// Uninstall stops the control service (which stops its sites and workers in
// order), stops and deletes every worker service and makes one attempt to
// remove its account's profile, then deletes the control service. Data in
// the install folder is not touched. It continues past failures and reports
// each one. Each stop waits up to timeout. Needs administrator rights.
func Uninstall(timeout time.Duration) UninstallReport {
	var r UninstallReport
	if err := requireAdmin("removing the NextServer services"); err != nil {
		r.Problems = append(r.Problems, err)
		return r
	}
	if err := stop(ControlServiceName, timeout, true); err != nil {
		r.Problems = append(r.Problems, err)
	}
	sites, err := ListWorkers()
	if err != nil {
		r.Problems = append(r.Problems, err)
	}
	for _, site := range sites {
		if err := DeleteWorker(site, timeout); err != nil {
			r.Problems = append(r.Problems, err)
			continue
		}
		r.WorkersRemoved = append(r.WorkersRemoved, site)
		sid, _ := SiteSIDString(site)
		if err := removeProfileOnce(SystemProfiles{}, sid); err != nil {
			r.ProfilesLeft = append(r.ProfilesLeft, sid)
			r.Problems = append(r.Problems, fmt.Errorf("the Windows profile of site %s's account could not be removed yet: %w", site, err))
		}
	}
	// The Windows Firewall rules of HTTPS on this server (SPEC section 17).
	fwCtx, fwCancel := context.WithTimeout(context.Background(), time.Minute)
	if err := (&firewall.Firewall{Runner: proc.NewDirect(nil)}).RemoveAll(fwCtx); err != nil {
		r.Problems = append(r.Problems, fmt.Errorf("the Windows Firewall rules could not be removed: %w", err))
	}
	fwCancel()
	if st, err := query(ControlServiceName); err != nil {
		r.Problems = append(r.Problems, err)
	} else if st.Installed {
		if err := remove(ControlServiceName, timeout); err != nil {
			r.Problems = append(r.Problems, err)
		} else {
			r.ControlRemoved = true
		}
	}
	return r
}

// ---- worker services ----

// workerArgs is the worker's fixed command line after the exe.
func workerArgs(site string) []string { return []string{"worker", "--site", site} }

// workerConfig is the desired configuration of site's worker service.
func workerConfig(site, name string) mgr.Config {
	return mgr.Config{
		ServiceType:      windows.SERVICE_WIN32_OWN_PROCESS,
		DisplayName:      "NextServer site " + site,
		Description:      "Runs the installs, builds and processes of the NextServer site \"" + site + "\" under its own account. Started and stopped by NextServer.",
		StartType:        mgr.StartManual,
		ErrorControl:     mgr.ErrorNormal,
		ServiceStartName: `NT SERVICE\` + name,
		SidType:          windows.SERVICE_SID_TYPE_UNRESTRICTED,
	}
}

// workerPrivileges is the only privilege a worker keeps (spike S8).
var workerPrivileges = []string{"SeChangeNotifyPrivilege"}

// workerNeedsUpdate reports whether cur differs from the desired worker
// configuration in anything that matters for isolation or launch.
func workerNeedsUpdate(cur, want mgr.Config, wantCmd string) bool {
	return !strings.EqualFold(cur.BinaryPathName, wantCmd) ||
		!strings.EqualFold(cur.ServiceStartName, want.ServiceStartName) ||
		cur.ServiceType != want.ServiceType || cur.StartType != want.StartType ||
		cur.SidType != want.SidType || cur.DisplayName != want.DisplayName ||
		cur.Description != want.Description || cur.DelayedAutoStart
}

// EnsureWorker registers site's worker service, or brings an existing one
// back to the desired configuration: demand start, ServiceStartName
// NT SERVICE\<name> (a virtual account, no password), an unrestricted
// service SID and SeChangeNotifyPrivilege as the only privilege. The command
// line is "<exe> worker --site <site>"; the pipe name is a start argument
// ([StartWorker]). Needs administrator rights.
func EnsureWorker(site, exe string) (created bool, err error) {
	name, err := WorkerServiceName(site)
	if err != nil {
		return false, err
	}
	return ensureWorkerService(name, exe, workerArgs(site), workerConfig(site, name), "registering the service for site "+site)
}

// ensureWorkerService creates or repairs a worker service (a site's, or
// PostgreSQL's) with the given command line and configuration, then limits
// its privileges to workerPrivileges.
func ensureWorkerService(name, exe string, args []string, cfg mgr.Config, what string) (created bool, err error) {
	if err := checkExe(exe); err != nil {
		return false, err
	}
	if err := requireAdmin(what); err != nil {
		return false, err
	}
	m, err := connect(what)
	if err != nil {
		return false, err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	switch {
	case err == nil:
		cur, cerr := s.Config()
		if cerr != nil {
			s.Close()
			return false, wrapErr(what, cerr)
		}
		if want := commandLine(exe, args); workerNeedsUpdate(cur, cfg, want) {
			cur.BinaryPathName, cur.ServiceStartName, cur.Password = want, cfg.ServiceStartName, ""
			cur.ServiceType, cur.StartType, cur.SidType, cur.DelayedAutoStart = cfg.ServiceType, cfg.StartType, cfg.SidType, false
			cur.DisplayName, cur.Description, cur.ErrorControl = cfg.DisplayName, cfg.Description, cfg.ErrorControl
			if err := s.UpdateConfig(cur); err != nil {
				s.Close()
				if e := markedErr(name, err); e != nil {
					return false, e
				}
				return false, wrapErr(what, err)
			}
		}
	case errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST):
		s, err = m.CreateService(name, exe, cfg, args...)
		if err != nil {
			if e := markedErr(name, err); e != nil {
				return false, e
			}
			return false, wrapErr(what, err)
		}
		created = true
	default:
		return false, wrapErr(what, err)
	}
	defer s.Close()
	if err := setRequiredPrivileges(s.Handle, workerPrivileges); err != nil {
		return created, wrapErr("limiting the privileges of service "+name, err)
	}
	return created, nil
}

// privilegeBlock builds the REG_MULTI_SZ-style list SERVICE_REQUIRED_PRIVILEGES_INFO expects.
func privilegeBlock(privs []string) ([]uint16, error) {
	var ms []uint16
	for _, p := range privs {
		u, err := windows.UTF16FromString(p) // NUL-terminated
		if err != nil {
			return nil, err
		}
		ms = append(ms, u...)
	}
	return append(ms, 0), nil
}

func setRequiredPrivileges(h windows.Handle, privs []string) error {
	ms, err := privilegeBlock(privs)
	if err != nil {
		return err
	}
	// SERVICE_REQUIRED_PRIVILEGES_INFOW: one pointer to the multi-string.
	info := struct{ requiredPrivileges *uint16 }{&ms[0]}
	return windows.ChangeServiceConfig2(h, windows.SERVICE_CONFIG_REQUIRED_PRIVILEGES_INFO, (*byte)(unsafe.Pointer(&info)))
}

// StartWorker starts site's worker with "--pipe <pipe>" as start arguments
// and returns its process ID as soon as the SCM has one, waiting up to
// timeout. A worker that is already running is an error matching
// windows.ERROR_SERVICE_ALREADY_RUNNING, so a caller never talks to a stale
// instance by accident. Needs administrator rights.
func StartWorker(site, pipe string, timeout time.Duration) (uint32, error) {
	name, err := WorkerServiceName(site)
	if err != nil {
		return 0, err
	}
	if pipe == "" {
		return 0, errors.New("the worker pipe name is empty")
	}
	st, err := start(name, timeout, false, false, "--pipe", pipe)
	if err != nil {
		return 0, err
	}
	return st.PID, nil
}

// StopWorker stops site's worker service, ending its process after timeout.
// A missing or stopped service is a success. Needs administrator rights.
func StopWorker(site string, timeout time.Duration) error {
	name, err := WorkerServiceName(site)
	if err != nil {
		return err
	}
	return stop(name, timeout, true)
}

// DeleteWorker stops and deletes site's worker service. A missing service is
// a success. The caller then revokes the site's folder rules
// ([RemoveSitePlan]) and queues its profile ([ProfileCleaner.Remove]).
// Needs administrator rights.
func DeleteWorker(site string, timeout time.Duration) error {
	name, err := WorkerServiceName(site)
	if err != nil {
		return err
	}
	return remove(name, timeout)
}

// WorkerStatus returns site's worker service status; it works without
// administrator rights.
func WorkerStatus(site string) (Status, error) {
	name, err := WorkerServiceName(site)
	if err != nil {
		return Status{}, err
	}
	return query(name)
}

// ListWorkers returns the sites that have a worker service, sorted; it works
// without administrator rights.
func ListWorkers() ([]string, error) {
	m, err := connectRead()
	if err != nil {
		return nil, err
	}
	defer m.Disconnect()
	names, err := m.ListServices()
	if err != nil {
		return nil, wrapErr("listing services", err)
	}
	return workerSites(names), nil
}

func workerSites(names []string) []string {
	var out []string
	for _, n := range names {
		if site, ok := SiteFromWorkerServiceName(n); ok {
			out = append(out, site)
		}
	}
	sort.Strings(out)
	return out
}
