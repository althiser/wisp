//go:build windows

package svc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const profileListKey = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList`

// ProfileRemover removes the Windows profile of an account. The real one is
// [SystemProfiles]; tests use a fake.
type ProfileRemover interface {
	// Exists reports whether a profile is registered for sid.
	Exists(sid string) (bool, error)
	// Delete removes the profile folder and its registration (DeleteProfileW).
	Delete(sid string) error
	// UnloadHives unloads the account's registry hives if still loaded.
	UnloadHives(sid string) error
}

// SystemProfiles is the real ProfileRemover. Delete and UnloadHives need
// administrator or SYSTEM rights; Exists does not.
type SystemProfiles struct{}

var (
	modUserenv        = windows.NewLazySystemDLL("userenv.dll")
	procDeleteProfile = modUserenv.NewProc("DeleteProfileW")
	modAdvapi         = windows.NewLazySystemDLL("advapi32.dll")
	procRegUnLoadKey  = modAdvapi.NewProc("RegUnLoadKeyW")

	procAdjustTokenPrivileges = modAdvapi.NewProc("AdjustTokenPrivileges")
)

// Exists implements ProfileRemover.
func (SystemProfiles) Exists(sid string) (bool, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, profileListKey+`\`+sid, registry.QUERY_VALUE)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, wrapErr("checking the Windows profile of "+sid, err)
	}
	k.Close()
	return true, nil
}

// Delete implements ProfileRemover.
func (SystemProfiles) Delete(sid string) error {
	if err := procDeleteProfile.Find(); err != nil {
		return err
	}
	s, err := windows.UTF16PtrFromString(sid)
	if err != nil {
		return err
	}
	if r, _, e := procDeleteProfile.Call(uintptr(unsafe.Pointer(s)), 0, 0); r == 0 {
		return wrapErr("removing the Windows profile of "+sid, e)
	}
	return nil
}

// UnloadHives implements ProfileRemover: HKU\<sid>_Classes, then HKU\<sid>.
// The backup and restore privileges it needs are enabled on an impersonation
// token of this thread only, never on the process.
func (SystemProfiles) UnloadHives(sid string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.ImpersonateSelf(windows.SecurityImpersonation); err != nil {
		return fmt.Errorf("impersonate self: %w", err)
	}
	defer windows.RevertToSelf()
	var tok windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, true, &tok); err != nil {
		return fmt.Errorf("open thread token: %w", err)
	}
	defer tok.Close()
	for _, p := range []string{"SeBackupPrivilege", "SeRestorePrivilege"} {
		if err := enablePrivilege(tok, p); err != nil {
			return err
		}
	}
	var errs []error
	for _, h := range []string{sid + "_Classes", sid} {
		k, err := registry.OpenKey(registry.USERS, h, registry.QUERY_VALUE)
		if err != nil {
			continue // not loaded
		}
		k.Close()
		n, err := windows.UTF16PtrFromString(h)
		if err != nil {
			return err
		}
		if r, _, _ := procRegUnLoadKey.Call(uintptr(registry.USERS), uintptr(unsafe.Pointer(n))); r != 0 {
			errs = append(errs, wrapErr(`unloading HKU\`+h, windows.Errno(r)))
		}
	}
	return errors.Join(errs...)
}

func enablePrivilege(tok windows.Token, name string) error {
	var luid windows.LUID
	if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr(name), &luid); err != nil {
		return fmt.Errorf("look up %s: %w", name, err)
	}
	tp := windows.Tokenprivileges{PrivilegeCount: 1}
	tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}
	// Called directly: only GetLastError tells ERROR_NOT_ALL_ASSIGNED apart.
	r, _, e := procAdjustTokenPrivileges.Call(uintptr(tok), 0, uintptr(unsafe.Pointer(&tp)), 0, 0, 0)
	if r == 0 {
		return wrapErr("enabling "+name, e)
	}
	if errors.Is(e, windows.ERROR_NOT_ALL_ASSIGNED) {
		return adminError{"unloading a site account's registry hives"}
	}
	return nil
}

// removeProfileOnce makes one attempt: delete, and on a sharing violation
// unload the hives and delete again. nil means the profile is gone.
func removeProfileOnce(r ProfileRemover, sid string) error {
	exists, err := r.Exists(sid)
	if err != nil || !exists {
		return err
	}
	derr := r.Delete(sid)
	if gone, eerr := r.Exists(sid); eerr == nil && !gone {
		return nil
	}
	if derr == nil {
		return errors.New("the profile is still registered after it was removed")
	}
	if errors.Is(derr, windows.ERROR_SHARING_VIOLATION) {
		if uerr := r.UnloadHives(sid); uerr != nil {
			return fmt.Errorf("%w (unloading its registry hives also failed: %v)", derr, uerr)
		}
		derr = r.Delete(sid)
		if gone, eerr := r.Exists(sid); eerr == nil && !gone {
			return nil
		}
	}
	if derr == nil {
		return errors.New("the profile is still registered after it was removed")
	}
	return derr
}

// PendingProfile is one entry of the pending list.
type PendingProfile struct {
	SID       string    `json:"sid"`
	Account   string    `json:"account,omitempty"`
	Since     time.Time `json:"since"`
	Attempts  int       `json:"attempts"`
	LastError string    `json:"lastError,omitempty"`
}

// defaultBackoff is the retry schedule of Run; the last value repeats.
var defaultBackoff = []time.Duration{5 * time.Second, 15 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// ProfileCleaner removes the profiles Windows creates for site accounts
// (%SystemRoot%\ServiceProfiles\<name>). Spike S8 saw removal fail with a
// sharing violation right after a worker stopped, so removal is queued: the
// SID is recorded in a small JSON file and [ProfileCleaner.Run] works through
// the list in the background, at once, then with backoff, and again at every
// service start. The caller never waits for Windows. Safe for concurrent use.
type ProfileCleaner struct {
	path    string
	rm      ProfileRemover
	log     *slog.Logger
	now     func() time.Time
	backoff []time.Duration

	mu   sync.Mutex // guards the list file; never held during a removal attempt
	kick chan struct{}
}

// NewProfileCleaner keeps its list at path (paths.Layout.PendingProfiles).
// rm nil means SystemProfiles; log may be nil.
func NewProfileCleaner(path string, rm ProfileRemover, log *slog.Logger) *ProfileCleaner {
	if rm == nil {
		rm = SystemProfiles{}
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &ProfileCleaner{path: path, rm: rm, log: log, now: time.Now, backoff: defaultBackoff, kick: make(chan struct{}, 1)}
}

// Remove queues the profile of the account with this SID (account is only
// for messages) and wakes Run. It returns at once; the only error is failing
// to write the list file. Queueing a SID twice keeps one entry.
func (c *ProfileCleaner) Remove(sid, account string) error {
	if _, err := windows.StringToSid(sid); err != nil {
		return fmt.Errorf("profile removal: %q is not a security identifier", sid)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	list, err := c.loadLocked()
	if err != nil {
		return fmt.Errorf("reading the pending profile list %s: %w", c.path, err)
	}
	found := false
	for _, p := range list {
		if p.SID == sid {
			found = true
		}
	}
	if !found {
		list = append(list, PendingProfile{SID: sid, Account: account, Since: c.now()})
		if err := c.saveLocked(list); err != nil {
			return fmt.Errorf("recording the pending profile removal in %s: %w", c.path, err)
		}
	}
	select {
	case c.kick <- struct{}{}:
	default:
	}
	return nil
}

// Forget drops sid from the pending list, if it is there. Site accounts are
// derived from the site name, so a site created again under a deleted
// site's name gets the same account; its profile must then not be removed
// while the new worker uses it. Call it before a site's worker first runs.
func (c *ProfileCleaner) Forget(sid string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	list, err := c.loadLocked()
	if err != nil {
		return fmt.Errorf("reading the pending profile list %s: %w", c.path, err)
	}
	keep := list[:0]
	for _, p := range list {
		if p.SID != sid {
			keep = append(keep, p)
		}
	}
	if len(keep) == len(list) {
		return nil
	}
	if err := c.saveLocked(keep); err != nil {
		return fmt.Errorf("updating the pending profile list %s: %w", c.path, err)
	}
	return nil
}

// RetryNow makes one removal attempt for every pending profile and returns
// how many remain. Run does this on its own schedule; RetryNow is for a
// caller without one (uninstall).
func (c *ProfileCleaner) RetryNow() int { return c.retryPending() }

// Pending returns the current pending list.
func (c *ProfileCleaner) Pending() ([]PendingProfile, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.load()
}

// retryPending makes one attempt for every pending profile, outside the
// lock, records the results and returns how many remain.
func (c *ProfileCleaner) retryPending() int {
	c.mu.Lock()
	list, err := c.loadLocked()
	c.mu.Unlock()
	if err != nil {
		c.log.Warn("read pending profile list", "path", c.path, "err", err)
		return 1 // unknown: keep retrying with backoff
	}
	results := make(map[string]error, len(list))
	for _, p := range list {
		if !c.stillPending(p.SID) {
			continue // forgotten meanwhile (the site was created again)
		}
		err := removeProfileOnce(c.rm, p.SID)
		results[p.SID] = err
		if err != nil {
			c.log.Info("site account profile still pending removal", "sid", p.SID, "account", p.Account, "err", err)
		} else {
			c.log.Info("removed site account profile", "sid", p.SID, "account", p.Account)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, err := c.loadLocked() // entries queued meanwhile are kept
	if err != nil {
		c.log.Warn("read pending profile list", "path", c.path, "err", err)
		return max(len(list), 1)
	}
	var keep []PendingProfile
	for _, p := range cur {
		err, tried := results[p.SID]
		if tried && err == nil {
			continue
		}
		if tried {
			p.Attempts++
			p.LastError = err.Error()
		}
		keep = append(keep, p)
	}
	if err := c.saveLocked(keep); err != nil {
		c.log.Warn("write pending profile list", "path", c.path, "err", err)
	}
	return len(keep)
}

func (c *ProfileCleaner) stillPending(sid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	list, err := c.load()
	if err != nil {
		return true
	}
	for _, p := range list {
		if p.SID == sid {
			return true
		}
	}
	return false
}

// Run retries pending profiles at once, then with backoff (restarting the
// schedule when a profile is queued), until ctx ends. Start one Run per
// cleaner, at service start.
func (c *ProfileCleaner) Run(ctx context.Context) {
	step := 0
	for {
		if c.retryPending() == 0 {
			step = 0
			select {
			case <-ctx.Done():
				return
			case <-c.kick:
				continue
			}
		}
		t := time.NewTimer(c.backoff[min(step, len(c.backoff)-1)])
		step++
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-c.kick:
			t.Stop()
			step = 0
		case <-t.C:
		}
	}
}

func (c *ProfileCleaner) load() ([]PendingProfile, error) {
	b, err := os.ReadFile(c.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []PendingProfile
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", errDamagedList, c.path, err)
	}
	return list, nil
}

var errDamagedList = errors.New("the pending profile list is damaged")

// loadLocked is load for writers: a damaged file is moved aside (so the next
// save does not silently destroy it) and treated as empty; any other read
// error is returned so nothing is overwritten.
func (c *ProfileCleaner) loadLocked() ([]PendingProfile, error) {
	list, err := c.load()
	if errors.Is(err, errDamagedList) {
		c.log.Warn("pending profile list was damaged and has been set aside", "path", c.path, "err", err)
		if rerr := os.Rename(c.path, c.path+".damaged"); rerr != nil {
			return nil, fmt.Errorf("%w (and could not be set aside: %v)", err, rerr)
		}
		return nil, nil
	}
	return list, err
}

func (c *ProfileCleaner) saveLocked(list []PendingProfile) error {
	if len(list) == 0 {
		if err := os.Remove(c.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	sort.Slice(list, func(i, j int) bool { return list[i].SID < list[j].SID })
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}
