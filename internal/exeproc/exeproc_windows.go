//go:build windows

// Package exeproc finds, waits for and ends the processes that run one
// executable, matched by its full image path (never by file name alone),
// and asks the Windows Restart Manager which programs hold a file. The
// installer uses it to make sure nothing runs the installed nextserver.exe
// before it replaces that file.
//
// Exported surface: [Process] (Role, Describe, IsPostgresWorker), [List],
// [WaitExit], [End], [Children], [EnableDebugPrivilege], [Holder],
// [Holders], [IsInUse].
package exeproc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Process is one running process of the executable.
type Process struct {
	PID         uint32
	ParentPID   uint32
	Path        string // full image path
	CommandLine string // "" when it could not be read
}

// args returns the command-line arguments after the program.
func (p Process) args() []string {
	if p.CommandLine == "" {
		return nil
	}
	a, err := windows.DecomposeCommandLine(p.CommandLine)
	if err != nil || len(a) == 0 {
		return nil
	}
	return a[1:]
}

// Role says in plain words what a nextserver.exe process is, from its
// command line: "the NextServer service", "the PostgreSQL worker (service
// NextServer-postgres)", ...
func (p Process) Role() string {
	if p.CommandLine == "" {
		return "a NextServer process"
	}
	a := p.args()
	flag := func(name string) (string, bool) {
		for i, s := range a {
			if s == name || s == "-"+strings.TrimPrefix(name, "--") {
				if i+1 < len(a) {
					return a[i+1], true
				}
				return "", true
			}
			if v, ok := strings.CutPrefix(s, name+"="); ok {
				return v, true
			}
		}
		return "", false
	}
	if len(a) == 0 {
		return "the NextServer window"
	}
	switch a[0] {
	case "service":
		return "the NextServer service"
	case "worker":
		if v, ok := flag("--postgres"); ok {
			if v != "" && !strings.HasPrefix(v, "-") {
				return "the PostgreSQL " + v + " worker, service NextServer-postgres-" + v
			}
			return "the PostgreSQL worker, service NextServer-postgres"
		}
		if _, ok := flag("--tunnel"); ok {
			return "the Cloudflare Tunnel worker, service NextServer-tunnel"
		}
		site, _ := flag("--site")
		if _, ok := flag("--pipe"); ok {
			return "the worker of site " + site + ", console mode"
		}
		return "the worker of site " + site + ", service NextServer-site-" + site
	case "run":
		return "NextServer running in a console window"
	case "install", "uninstall":
		return "another NextServer " + a[0]
	}
	return "a NextServer process (" + strings.Join(a, " ") + ")"
}

// IsPostgresWorker reports whether p is the PostgreSQL worker.
func (p Process) IsPostgresWorker() bool {
	a := p.args()
	if len(a) == 0 || a[0] != "worker" {
		return false
	}
	for _, s := range a[1:] {
		if s == "--postgres" || s == "-postgres" {
			return true
		}
	}
	return false
}

// Describe is "process 1234: the NextServer service".
func (p Process) Describe() string { return fmt.Sprintf("process %d: %s", p.PID, p.Role()) }

// snapshot lists every process with its parent and file name.
func snapshot() ([]windows.ProcessEntry32, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	defer windows.CloseHandle(snap)
	var out []windows.ProcessEntry32
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		out = append(out, e)
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	return out, nil
}

// List returns the processes whose image is exe (compared as full paths,
// ignoring case), leaving out this process and the processes that started
// it (the NextServer window that runs an elevated install waits for it).
// A process that cannot be opened to read its path is left out.
func List(exe string) ([]Process, error) {
	exe = filepath.Clean(exe)
	entries, err := snapshot()
	if err != nil {
		return nil, err
	}
	parent := map[uint32]uint32{}
	for _, e := range entries {
		parent[e.ProcessID] = e.ParentProcessID
	}
	skip := map[uint32]bool{}
	for pid, i := uint32(os.Getpid()), 0; pid != 0 && i < 32 && !skip[pid]; i++ {
		skip[pid] = true
		pid = parent[pid]
	}
	base := filepath.Base(exe)
	var out []Process
	for _, e := range entries {
		if skip[e.ProcessID] || !strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), base) {
			continue
		}
		path, cmd, err := query(e.ProcessID)
		if err != nil || !strings.EqualFold(filepath.Clean(path), exe) {
			continue
		}
		out = append(out, Process{PID: e.ProcessID, ParentPID: e.ParentProcessID, Path: path, CommandLine: cmd})
	}
	return out, nil
}

// Children returns the file names and IDs of pid's direct child processes
// ("postgres.exe 4321").
func Children(pid uint32) []string {
	entries, err := snapshot()
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.ParentProcessID == pid && e.ProcessID != pid {
			out = append(out, fmt.Sprintf("%s %d", windows.UTF16ToString(e.ExeFile[:]), e.ProcessID))
		}
	}
	return out
}

// Query returns a process's image path and command line (any program, not
// only NextServer's). Import from IIS reads the command line of the
// process listening on an upstream port.
func Query(pid uint32) (path, cmd string, err error) { return query(pid) }

// query reads a process's image path and command line.
func query(pid uint32) (path, cmd string, err error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", "", err
	}
	defer windows.CloseHandle(h)
	path, err = imagePath(h)
	if err != nil {
		return "", "", err
	}
	return path, commandLine(h), nil
}

func imagePath(h windows.Handle) (string, error) {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:n]), nil
}

// commandLine reads it with ProcessCommandLineInformation (Windows 8.1 and
// later), which needs only PROCESS_QUERY_LIMITED_INFORMATION.
func commandLine(h windows.Handle) string {
	buf := make([]byte, 16<<10)
	for range 3 {
		var n uint32
		err := windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, unsafe.Pointer(&buf[0]), uint32(len(buf)), &n)
		if err == nil {
			us := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0]))
			if us.Buffer == nil || us.Length == 0 {
				return ""
			}
			return windows.UTF16ToString(unsafe.Slice(us.Buffer, us.Length/2))
		}
		if n <= uint32(len(buf)) {
			return ""
		}
		buf = make([]byte, n)
	}
	return ""
}

// WaitExit waits up to d for every process in ps to exit and returns those
// still running. A process that cannot be opened has exited (or is
// unreachable, and is then reported by the next List).
func WaitExit(ps []Process, d time.Duration) []Process {
	type open struct {
		p Process
		h windows.Handle
	}
	var hs []open
	for _, p := range ps {
		h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, p.PID)
		if err != nil {
			continue
		}
		// The ID may have been reused since List: keep only the same program.
		if path, err := imagePath(h); err != nil || !strings.EqualFold(path, p.Path) {
			windows.CloseHandle(h)
			continue
		}
		hs = append(hs, open{p, h})
	}
	defer func() {
		for _, o := range hs {
			windows.CloseHandle(o.h)
		}
	}()
	deadline := time.Now().Add(d)
	for {
		var still []Process
		for _, o := range hs {
			if ev, _ := windows.WaitForSingleObject(o.h, 0); ev != windows.WAIT_OBJECT_0 {
				still = append(still, o.p)
			}
		}
		if len(still) == 0 || !time.Now().Before(deadline) {
			return still
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// End terminates p (after checking it still runs the same program) and
// waits up to wait for it to exit. A process that has exited already is a
// success. Ending a worker ends its kill-on-close jobs, so the programs it
// ran stop with it.
func End(p Process, wait time.Duration) error {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, p.PID)
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil // gone
		}
		return fmt.Errorf("open process %d: %w", p.PID, err)
	}
	defer windows.CloseHandle(h)
	if path, err := imagePath(h); err != nil || !strings.EqualFold(path, p.Path) {
		return nil // exited, and the ID now belongs to another program
	}
	if ev, _ := windows.WaitForSingleObject(h, 0); ev == windows.WAIT_OBJECT_0 {
		return nil
	}
	if err := windows.TerminateProcess(h, 1); err != nil {
		return fmt.Errorf("end process %d: %w", p.PID, err)
	}
	if ev, _ := windows.WaitForSingleObject(h, uint32(wait.Milliseconds())); ev != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("process %d was ended but has not exited after %s", p.PID, wait)
	}
	return nil
}

// EnableDebugPrivilege enables SeDebugPrivilege in this process's token
// when the token holds it (an elevated administrator's does), so the
// installer can read, wait for and end the service processes of other
// accounts. Without it those processes may not open.
func EnableDebugPrivilege() error {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer tok.Close()
	var luid windows.LUID
	if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr("SeDebugPrivilege"), &luid); err != nil {
		return err
	}
	tp := windows.Tokenprivileges{PrivilegeCount: 1}
	tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}
	r, _, e := procAdjustTokenPrivileges.Call(uintptr(tok), 0, uintptr(unsafe.Pointer(&tp)), 0, 0, 0)
	if r == 0 {
		return e
	}
	if errors.Is(e, windows.ERROR_NOT_ALL_ASSIGNED) {
		return e
	}
	return nil
}

// IsInUse reports whether err (from replacing a file) means something holds
// the file: a running program (access denied on a mapped image), a sharing
// or lock violation.
func IsInUse(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_USER_MAPPED_FILE)
}

// ---- Restart Manager ----

var (
	modAdvapi                 = windows.NewLazySystemDLL("advapi32.dll")
	procAdjustTokenPrivileges = modAdvapi.NewProc("AdjustTokenPrivileges")
	modRstrtmgr               = windows.NewLazySystemDLL("rstrtmgr.dll")
	procRmStartSession        = modRstrtmgr.NewProc("RmStartSession")
	procRmRegisterResources   = modRstrtmgr.NewProc("RmRegisterResources")
	procRmGetList             = modRstrtmgr.NewProc("RmGetList")
	procRmEndSession          = modRstrtmgr.NewProc("RmEndSession")
)

// Holder is a program the Restart Manager says uses a file.
type Holder struct {
	PID     uint32
	App     string // the program's display name
	Service string // short service name, when it is a service
}

func (h Holder) String() string {
	s := fmt.Sprintf("%s (process %d", h.App, h.PID)
	if h.Service != "" {
		s += ", service " + h.Service
	}
	return s + ")"
}

// rmProcessInfo is RM_PROCESS_INFO.
type rmProcessInfo struct {
	PID              uint32
	StartTime        windows.Filetime
	AppName          [256]uint16
	ServiceShortName [64]uint16
	ApplicationType  uint32
	AppStatus        uint32
	TSSessionID      uint32
	Restartable      int32
}

// Holders asks the Restart Manager which processes use path (it reports
// programs that run or load the file, and many that keep it open).
func Holders(path string) ([]Holder, error) {
	if err := modRstrtmgr.Load(); err != nil {
		return nil, err
	}
	var session uint32
	key := make([]uint16, 33) // CCH_RM_SESSION_KEY + 1
	if r, _, _ := procRmStartSession.Call(uintptr(unsafe.Pointer(&session)), 0, uintptr(unsafe.Pointer(&key[0]))); r != 0 {
		return nil, fmt.Errorf("Restart Manager: %w", windows.Errno(r))
	}
	defer procRmEndSession.Call(uintptr(session))
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	files := []*uint16{p}
	if r, _, _ := procRmRegisterResources.Call(uintptr(session), 1, uintptr(unsafe.Pointer(&files[0])), 0, 0, 0, 0); r != 0 {
		return nil, fmt.Errorf("Restart Manager: %w", windows.Errno(r))
	}
	var infos []rmProcessInfo
	for range 5 {
		var needed, n, reasons uint32
		n = uint32(len(infos))
		var first uintptr
		if n > 0 {
			first = uintptr(unsafe.Pointer(&infos[0]))
		}
		r, _, _ := procRmGetList.Call(uintptr(session), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&n)), first, uintptr(unsafe.Pointer(&reasons)))
		switch windows.Errno(r) {
		case 0:
			out := make([]Holder, 0, n)
			for _, i := range infos[:n] {
				out = append(out, Holder{PID: i.PID, App: windows.UTF16ToString(i.AppName[:]), Service: windows.UTF16ToString(i.ServiceShortName[:])})
			}
			return out, nil
		case windows.ERROR_MORE_DATA:
			infos = make([]rmProcessInfo, needed+2)
		default:
			return nil, fmt.Errorf("Restart Manager: %w", windows.Errno(r))
		}
	}
	return nil, errors.New("Restart Manager: the list kept changing")
}
