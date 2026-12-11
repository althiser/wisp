//go:build windows

package svc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"

	"nextserver/internal/paths"
)

// TunnelServiceName is the worker service the Cloudflare Tunnel client
// runs in (SPEC section 10). The client needs only outbound network access
// and its own files, so it does not run as the LocalSystem control
// service: like PostgreSQL it gets a demand-start worker service on its
// own virtual account, NT SERVICE\NextServer-tunnel, with
// SeChangeNotifyPrivilege only. The name has no "site-" part, so it never
// collides with a site's worker, and FindLeftovers covers its profile
// folder by this exact name once the service is gone.
const TunnelServiceName = "NextServer-tunnel"

// TunnelWorkerArgs is the tunnel worker's command line after the exe.
var TunnelWorkerArgs = []string{"worker", "--tunnel"}

// TunnelAccount is the virtual account the tunnel client runs as.
const TunnelAccount = `NT SERVICE\` + TunnelServiceName

// TunnelSID returns the SID of TunnelAccount (computable before the service
// exists).
func TunnelSID() (*windows.SID, error) { return ServiceSID(TunnelServiceName) }

func tunnelConfig() mgr.Config {
	return mgr.Config{
		ServiceType:      windows.SERVICE_WIN32_OWN_PROCESS,
		DisplayName:      "NextServer Cloudflare Tunnel",
		Description:      "Runs NextServer's Cloudflare Tunnel client under its own account. Started and stopped by NextServer.",
		StartType:        mgr.StartManual,
		ErrorControl:     mgr.ErrorNormal,
		ServiceStartName: TunnelAccount,
		SidType:          windows.SERVICE_SID_TYPE_UNRESTRICTED,
	}
}

// EnsureTunnelWorker creates or repairs the tunnel worker service
// ("<exe> worker --tunnel"; the pipe name is a start argument). Needs
// administrator rights.
func EnsureTunnelWorker(exe string) (bool, error) {
	return ensureWorkerService(TunnelServiceName, exe, TunnelWorkerArgs, tunnelConfig(), "registering the Cloudflare Tunnel service")
}

// StartTunnelWorker starts the tunnel worker with "--pipe <pipe>" and
// returns its process ID as soon as the SCM has one.
func StartTunnelWorker(pipe string, timeout time.Duration) (uint32, error) {
	if pipe == "" {
		return 0, errors.New("the worker pipe name is empty")
	}
	st, err := start(TunnelServiceName, timeout, false, false, "--pipe", pipe)
	if err != nil {
		return 0, err
	}
	return st.PID, nil
}

// StopTunnelWorker stops the tunnel worker, ending its process after
// timeout. A missing or stopped service is a success.
func StopTunnelWorker(timeout time.Duration) error { return stop(TunnelServiceName, timeout, true) }

// DeleteTunnelWorker stops and deletes the tunnel worker service.
func DeleteTunnelWorker(timeout time.Duration) error { return remove(TunnelServiceName, timeout) }

// TunnelWorkerStatus returns the tunnel worker's status (no rights needed).
func TunnelWorkerStatus() (Status, error) { return query(TunnelServiceName) }

// TunnelPlan grants the tunnel account what the client needs and nothing
// else: ReadAttr+Traverse on the root (this folder only), Modify on its
// own folder (tunnel\: config, run credentials, HOME, TEMP and the
// worker's log; inheritable), and Read+Execute on the executable (the
// worker runs it). cloudflared in tools\ is readable through [ToolsPlan].
// data\ (where the sign-in certificates are handled), logs\, sites\ and
// backups\ get nothing.
func TunnelPlan(l paths.Layout, sid *windows.SID) []Rule {
	return []Rule{
		{Path: l.Root(), SID: sid, Mask: MaskReadAttr, Inherit: InheritNone},
		{Path: l.TunnelRunDir(), SID: sid, Mask: MaskModify, Inherit: InheritAll},
		{Path: filepath.Join(l.Root(), ExeName), SID: sid, Mask: MaskRX, Inherit: InheritNone},
	}
}

// PrepareTunnel creates the tunnel folder and applies [TunnelPlan].
// Idempotent; needs administrator rights.
func PrepareTunnel(l paths.Layout) error {
	sid, err := TunnelSID()
	if err != nil {
		return err
	}
	for _, d := range []string{l.TunnelRunDir(), l.TunnelHome(), l.TunnelTemp()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create folder %s: %w", d, err)
		}
	}
	rules := TunnelPlan(l, sid)
	if _, err := os.Stat(filepath.Join(l.Root(), ExeName)); err != nil {
		rules = rules[:len(rules)-1] // console or test roots may not hold the exe
	}
	return ApplyRules(rules)
}

// RemoveTunnel undoes the service setup at uninstall: it deletes the
// tunnel worker service, revokes the account's entries and makes one
// attempt to remove the account's Windows profile. It continues past
// failures and returns them all.
func RemoveTunnel(l paths.Layout, timeout time.Duration) error {
	sid, err := TunnelSID()
	if err != nil {
		return err
	}
	var errs []error
	if err := DeleteTunnelWorker(timeout); err != nil {
		errs = append(errs, err)
	}
	var rules []Rule
	for _, r := range TunnelPlan(l, sid) {
		if _, err := os.Stat(r.Path); err == nil {
			r.Remove = true
			rules = append(rules, r)
		}
	}
	if err := ApplyRules(rules); err != nil {
		errs = append(errs, err)
	}
	if err := removeProfileOnce(SystemProfiles{}, sid.String()); err != nil {
		errs = append(errs, fmt.Errorf("the Windows profile of the Cloudflare Tunnel account could not be removed yet: %w", err))
	}
	return errors.Join(errs...)
}

// TunnelLauncher is the worker.Launcher for the tunnel client in service
// mode: every launch makes sure the service exists, stops a stale
// instance and starts the service with the pipe name. Folder permissions
// are applied separately, before every client start ([PrepareTunnel]).
type TunnelLauncher struct {
	exe string
	log *slog.Logger

	mu      sync.Mutex
	ensured bool
}

// NewTunnelLauncher returns the launcher for the install root l, whose
// executable must be l.Root()\nextserver.exe.
func NewTunnelLauncher(l paths.Layout, log *slog.Logger) (*TunnelLauncher, error) {
	exe := filepath.Join(l.Root(), ExeName)
	if _, err := os.Stat(exe); err != nil {
		return nil, fmt.Errorf("the Cloudflare Tunnel service runs %s, which is missing: %w", exe, err)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &TunnelLauncher{exe: exe, log: log}, nil
}

// Account returns TunnelSID.
func (t *TunnelLauncher) Account(string) (*windows.SID, error) { return TunnelSID() }

// Launch implements worker.Launcher.
func (t *TunnelLauncher) Launch(ctx context.Context, _ string, pipe string) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	t.mu.Lock()
	if !t.ensured {
		created, err := EnsureTunnelWorker(t.exe)
		if err != nil {
			t.mu.Unlock()
			return 0, err
		}
		if created {
			t.log.Info("created the Cloudflare Tunnel service", "account", TunnelAccount)
		}
		t.ensured = true
	}
	t.mu.Unlock()
	if err := StopTunnelWorker(WorkerStopTimeout); err != nil {
		return 0, err
	}
	return StartTunnelWorker(pipe, WorkerStartTimeout)
}

// Stop implements worker.Launcher.
func (t *TunnelLauncher) Stop(string) error { return StopTunnelWorker(WorkerStopTimeout) }
