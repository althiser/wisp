//go:build windows

package postgres

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// pidFile is what postmaster.pid says (spike S2, finding C).
type pidFile struct {
	PID    int
	Status string // "starting", "ready" or "stopping" (trimmed)
}

// readPidFile reads dataDir\postmaster.pid; ok is false when it is missing
// or unreadable.
func readPidFile(dataDir string) (pidFile, bool) {
	b, err := os.ReadFile(filepath.Join(dataDir, "postmaster.pid"))
	if err != nil {
		return pidFile{}, false
	}
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	pid, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil {
		return pidFile{}, false
	}
	pf := pidFile{PID: pid}
	if len(lines) >= 8 {
		pf.Status = strings.TrimSpace(lines[7])
	}
	return pf, true
}

// imageOf returns the full image path of a live process ("" if it is gone
// or cannot be opened).
func imageOf(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) == nil && code != 259 { // STILL_ACTIVE
		return ""
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return ""
	}
	return windows.UTF16ToString(buf[:n])
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// removeStalePidFile deletes postmaster.pid unless its PID is a live
// postgres.exe from serverExe. pg_ctl trusts a stale file (spike S2,
// pitfall 1), and so would postgres itself after a crash. It reports
// whether a live server owns the file.
func removeStalePidFile(dataDir, serverExe string) (live bool, err error) {
	pf, ok := readPidFile(dataDir)
	if !ok {
		if _, err := os.Stat(filepath.Join(dataDir, "postmaster.pid")); err == nil {
			return false, os.Remove(filepath.Join(dataDir, "postmaster.pid"))
		}
		return false, nil
	}
	if img := imageOf(uint32(pf.PID)); img != "" && samePath(img, serverExe) {
		return true, nil
	}
	if err := os.Remove(filepath.Join(dataDir, "postmaster.pid")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("remove stale postmaster.pid: %w", err)
	}
	return false, nil
}

// killOrphans ends every process whose image is serverExe (spike S2,
// pitfall 2: a child frozen after a hard kill keeps the log and shared
// memory). It returns how many it ended.
func killOrphans(serverExe string) (int, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, fmt.Errorf("list processes: %w", err)
	}
	defer windows.CloseHandle(snap)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	var pids []uint32
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		if strings.EqualFold(windows.UTF16ToString(pe.ExeFile[:]), "postgres.exe") {
			pids = append(pids, pe.ProcessID)
		}
	}
	n := 0
	var errs []error
	for _, pid := range pids {
		if img := imageOf(pid); img == "" || !samePath(img, serverExe) {
			continue
		}
		h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
		if err != nil {
			errs = append(errs, fmt.Errorf("open leftover postgres.exe %d: %w", pid, err))
			continue
		}
		if err := windows.TerminateProcess(h, 1); err != nil {
			// A process that is already exiting refuses termination with
			// access denied; it is gone a moment later.
			if ev, _ := windows.WaitForSingleObject(h, 2000); ev != windows.WAIT_OBJECT_0 {
				errs = append(errs, fmt.Errorf("end leftover postgres.exe %d: %w", pid, err))
			}
		} else {
			windows.WaitForSingleObject(h, 5000)
			n++
		}
		windows.CloseHandle(h)
	}
	return n, errors.Join(errs...)
}

// runtimeDLLs are the Visual C++ runtime files the build needs (spike S2,
// finding B: ICU needs all three).
var runtimeDLLs = []string{"vcruntime140.dll", "vcruntime140_1.dll", "msvcp140.dll"}

// minRuntimeMajor: the 2015 to 2022 runtimes are all 14.x. There is no
// minor floor. The build reports msvc 19.51, but on the Docker PC
// (2026-11-16) the 14.44 runtime ran postgres, initdb, pg_ctl and
// pg_restore, including pgcrypto. So an older 14.x is left to the
// functional check ("postgres --version" exiting with STATUS_DLL_NOT_FOUND
// or STATUS_ENTRYPOINT_NOT_FOUND), which tests what actually matters.
const minRuntimeMajor = 14

// RuntimeDownloadURL is Microsoft's permanent link to the current Visual
// C++ runtime installer for x64.
const RuntimeDownloadURL = "https://aka.ms/vs/17/release/vc_redist.x64.exe"

// MissingRuntime returns the Visual C++ runtime DLLs that are missing from
// System32, unreadable, or from before the 14.x runtimes (none: the files
// are there; whether they are new enough is decided by starting postgres).
func MissingRuntime() []string {
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return runtimeDLLs
	}
	var missing []string
	for _, dll := range runtimeDLLs {
		p := filepath.Join(sys, dll)
		major, _, ok := fileVersion(p)
		if !ok || major < minRuntimeMajor {
			missing = append(missing, dll)
		}
	}
	return missing
}

// fileVersion reads the fixed file version of a DLL.
func fileVersion(path string) (major, minor uint32, ok bool) {
	if _, err := os.Stat(path); err != nil {
		return 0, 0, false
	}
	size, err := windows.GetFileVersionInfoSize(path, nil)
	if err != nil || size == 0 {
		return 0, 0, false
	}
	buf := make([]byte, size)
	if err := windows.GetFileVersionInfo(path, 0, size, unsafe.Pointer(&buf[0])); err != nil {
		return 0, 0, false
	}
	var fixed *windows.VS_FIXEDFILEINFO
	var n uint32
	if err := windows.VerQueryValue(unsafe.Pointer(&buf[0]), `\`, unsafe.Pointer(&fixed), &n); err != nil || fixed == nil {
		return 0, 0, false
	}
	return fixed.FileVersionMS >> 16, fixed.FileVersionMS & 0xffff, true
}

// dllNotFound is STATUS_DLL_NOT_FOUND, and entryNotFound
// STATUS_ENTRYPOINT_NOT_FOUND (an old msvcp140), as exit codes.
const (
	dllNotFound   = 0xC0000135
	entryNotFound = 0xC0000139
)

// runtimeExitCode reports whether a tool's exit code means the runtime is
// missing or too old.
func runtimeExitCode(code int) bool {
	return uint32(code) == dllNotFound || uint32(code) == entryNotFound
}

// windowsDir is the Windows folder.
func windowsDir() string {
	d, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return `C:\Windows`
	}
	return d
}

// driveFixed reports whether vol ("D:") is a local fixed disk.
func driveFixed(vol string) bool {
	p, err := windows.UTF16PtrFromString(vol + `\`)
	if err != nil {
		return false
	}
	return windows.GetDriveType(p) == windows.DRIVE_FIXED
}
