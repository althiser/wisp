//go:build windows

package worker

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"

	"nextserver/internal/proc"
	"nextserver/internal/winjob"
)

var (
	modntdll            = windows.NewLazySystemDLL("ntdll.dll")
	procNtResumeProcess = modntdll.NewProc("NtResumeProcess")
)

// resumeProcess resumes every thread of a process started suspended.
func resumeProcess(h windows.Handle) error {
	if st, _, _ := procNtResumeProcess.Call(uintptr(h)); st != 0 {
		return fmt.Errorf("resume process: NTSTATUS 0x%08x", st)
	}
	return nil
}

// identity is what the main process checks about a worker and its
// children before trusting a process ID.
type identity struct {
	parent  uint32
	created int64 // FILETIME as 100 ns ticks
	user    string
}

func identityOf(h windows.Handle) (identity, error) {
	var id identity
	var pbi windows.PROCESS_BASIC_INFORMATION
	if err := windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation,
		unsafe.Pointer(&pbi), uint32(unsafe.Sizeof(pbi)), nil); err != nil {
		return id, fmt.Errorf("query process: %w", err)
	}
	id.parent = uint32(pbi.InheritedFromUniqueProcessId)
	var c, e, k, u windows.Filetime
	if err := windows.GetProcessTimes(h, &c, &e, &k, &u); err != nil {
		return id, fmt.Errorf("query process times: %w", err)
	}
	id.created = int64(c.HighDateTime)<<32 | int64(c.LowDateTime)
	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return id, fmt.Errorf("open process token: %w", err)
	}
	defer tok.Close()
	tu, err := tok.GetTokenUser()
	if err != nil {
		return id, fmt.Errorf("query process token: %w", err)
	}
	id.user = tu.User.Sid.String()
	return id, nil
}

// childAccess is what the main process needs on a site process: assign it
// to a job, wait for it, read its exit code and identity.
const childAccess = windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE | windows.SYNCHRONIZE |
	windows.PROCESS_QUERY_LIMITED_INFORMATION

// openChildOf opens pid and confirms it is a process the worker created:
// its parent is the worker, it was created after the worker, and it runs as
// the worker's account. A worker (or site code that took it over) can
// therefore never make the main process put an unrelated process in a job
// or terminate it.
func openChildOf(pid uint32, w identity, workerPID uint32) (windows.Handle, error) {
	h, err := windows.OpenProcess(childAccess, false, pid)
	if err != nil {
		return 0, fmt.Errorf("open process %d: %w", pid, err)
	}
	id, err := identityOf(h)
	if err == nil {
		switch {
		case id.parent != workerPID:
			err = fmt.Errorf("process %d is not a child of the worker (parent %d, worker %d)", pid, id.parent, workerPID)
		case id.created < w.created:
			err = fmt.Errorf("process %d is older than the worker", pid)
		case id.user != w.user:
			err = fmt.Errorf("process %d runs as %s, not as the worker's account %s", pid, id.user, w.user)
		}
	}
	if err != nil {
		windows.CloseHandle(h)
		return 0, err
	}
	return h, nil
}

func currentUserSID() (*windows.SID, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("query current user: %w", err)
	}
	return tu.User.Sid.Copy()
}

func jobStats(j *winjob.Job) (proc.Stats, error) {
	js, err := j.Stats()
	if err != nil {
		return proc.Stats{}, err
	}
	ws, _ := j.WorkingSet()
	return proc.Stats{CPU: js.CPU, Processes: js.ActiveProcesses, CommitBytes: js.CommitBytes,
		PeakCommitBytes: js.PeakCommitBytes, WorkingSetBytes: ws}, nil
}
