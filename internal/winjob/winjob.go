//go:build windows

package winjob

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Lazy DLL procs are immutable after construction; they are the standard
// x/sys pattern and hold no program state.
var (
	modkernel32              = windows.NewLazySystemDLL("kernel32.dll")
	modntdll                 = windows.NewLazySystemDLL("ntdll.dll")
	procIsProcessInJob       = modkernel32.NewProc("IsProcessInJob")
	procGetProcessMemoryInfo = modkernel32.NewProc("K32GetProcessMemoryInfo")
	procNtResumeProcess      = modntdll.NewProc("NtResumeProcess")
)

// jobObjectMemoryUsageInformation is JOBOBJECTINFOCLASS 28
// (JOBOBJECT_MEMORY_USAGE_INFORMATION). In winnt.h, not on the docs page.
const jobObjectMemoryUsageInformation = 28

// TerminatedExitCode is the exit code given to processes killed by
// [Job.Terminate] when the caller passes 0. It is distinctive so logs can
// tell a NextServer kill from an application exit.
const TerminatedExitCode = 0xE0E0_0001

// ErrClosed is returned by operations on a closed job.
var ErrClosed = errors.New("winjob: job is closed")

// Job is a kill-on-close Job Object. It is safe for concurrent use.
type Job struct {
	mu sync.RWMutex
	h  windows.Handle
}

// New creates an anonymous kill-on-close job without breakaway.
func New() (*Job, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(h)
		return nil, fmt.Errorf("set job object limits: %w", err)
	}
	return &Job{h: h}, nil
}

// with runs fn with the live handle under a read lock, so Close cannot
// release (and Windows cannot reuse) the handle value mid-call.
func (j *Job) with(fn func(windows.Handle) error) error {
	j.mu.RLock()
	defer j.mu.RUnlock()
	if j.h == 0 {
		return ErrClosed
	}
	return fn(j.h)
}

// Handle returns the raw handle for advanced use while the job is open. The
// caller must not close it or use it after Close.
func (j *Job) Handle() windows.Handle {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.h
}

// Assign adds the process behind handle h to the job.
func (j *Job) Assign(h windows.Handle) error {
	return j.with(func(job windows.Handle) error {
		if err := windows.AssignProcessToJobObject(job, h); err != nil {
			return fmt.Errorf("assign process to job: %w", err)
		}
		return nil
	})
}

// Terminate kills every process in the job (and nested jobs). exitCode 0
// means [TerminatedExitCode]. Terminating an empty job is not an error.
func (j *Job) Terminate(exitCode uint32) error {
	if exitCode == 0 {
		exitCode = TerminatedExitCode
	}
	return j.with(func(job windows.Handle) error {
		if err := windows.TerminateJobObject(job, exitCode); err != nil {
			return fmt.Errorf("terminate job: %w", err)
		}
		return nil
	})
}

// Close releases the handle; because the job is kill-on-close, any process
// still in it dies (unless someone else holds a handle). Close is idempotent.
func (j *Job) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		return nil
	}
	err := windows.CloseHandle(j.h)
	j.h = 0
	if err != nil {
		return fmt.Errorf("close job: %w", err)
	}
	return nil
}

// Contains reports whether the process behind h is in this job.
func (j *Job) Contains(h windows.Handle) (bool, error) {
	var in bool
	err := j.with(func(job windows.Handle) error {
		var err error
		in, err = isProcessInJob(h, job)
		return err
	})
	return in, err
}

func isProcessInJob(proc, job windows.Handle) (bool, error) {
	var res int32
	r, _, e := procIsProcessInJob.Call(uintptr(proc), uintptr(job), uintptr(unsafe.Pointer(&res)))
	if r == 0 {
		return false, fmt.Errorf("IsProcessInJob: %w", e)
	}
	return res != 0, nil
}

// InAnyJob reports whether the current process is already in some job (for
// example a service host's or a terminal's).
func InAnyJob() (bool, error) {
	return isProcessInJob(windows.CurrentProcess(), 0)
}

// PlaceSelfInJob creates a kill-on-close job and assigns the current process
// to it. The returned job must stay open for the life of the process: when
// the process exits for any reason Windows closes the handle and kills every
// remaining descendant. It works when the process is already in another job
// (nesting, Windows 8+).
func PlaceSelfInJob() (*Job, error) {
	return placeSelfInJob(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
}

// PlaceSelfInJobAllowBreakaway is like PlaceSelfInJob, but allows child
// processes started explicitly with CREATE_BREAKAWAY_FROM_JOB (such as the
// self-updater installer) to run independently of this process's lifetime.
func PlaceSelfInJobAllowBreakaway() (*Job, error) {
	return placeSelfInJob(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK)
}

func placeSelfInJob(limitFlags uint32) (*Job, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = limitFlags
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(h)
		return nil, fmt.Errorf("set job object limits: %w", err)
	}
	j := &Job{h: h}
	if err := j.Assign(windows.CurrentProcess()); err != nil {
		j.Close()
		return nil, fmt.Errorf("place self in job: %w", err)
	}
	return j, nil
}

// StartInJob starts cmd suspended, assigns it to j and resumes it, so the
// child cannot run (or create processes) before it is a job member. On any
// failure the still-suspended child is killed and reaped. cmd must not have
// been started.
func StartInJob(cmd *exec.Cmd, j *Job) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", cmd.Path, err)
	}
	var err error
	if herr := cmd.Process.WithHandle(func(h uintptr) {
		if err = j.Assign(windows.Handle(h)); err != nil {
			return
		}
		if st, _, _ := procNtResumeProcess.Call(h); st != 0 {
			err = fmt.Errorf("resume process: NTSTATUS 0x%08x", st)
		}
	}); herr != nil {
		err = fmt.Errorf("access process handle: %w", herr)
	}
	if err != nil {
		cmd.Process.Kill() // still suspended: nothing ran
		cmd.Wait()
		return fmt.Errorf("start %s in job: %w", cmd.Path, err)
	}
	return nil
}

// Stats is a cheap snapshot of a job's accounting.
type Stats struct {
	CPU                time.Duration // total user+kernel time of all processes, past and present
	ActiveProcesses    uint32
	TotalProcesses     uint32 // every process ever assigned
	TerminatedByLimits uint32
	CommitBytes        uint64 // current committed (private) memory of the job
	PeakCommitBytes    uint64
}

type basicAccounting struct {
	TotalUserTime             int64 // 100 ns units
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// Stats returns CPU, process counts and commit for the job. Compute CPU% from
// the CPU delta between two polls.
func (j *Job) Stats() (Stats, error) {
	var s Stats
	err := j.with(func(job windows.Handle) error {
		var a basicAccounting
		if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&a)), uint32(unsafe.Sizeof(a)), nil); err != nil {
			return fmt.Errorf("query job accounting: %w", err)
		}
		s.CPU = time.Duration(a.TotalUserTime+a.TotalKernelTime) * 100
		s.ActiveProcesses, s.TotalProcesses, s.TerminatedByLimits = a.ActiveProcesses, a.TotalProcesses, a.TotalTerminatedProcesses
		var m struct{ JobMemory, PeakJobMemoryUsed uint64 }
		if err := windows.QueryInformationJobObject(job, jobObjectMemoryUsageInformation,
			uintptr(unsafe.Pointer(&m)), uint32(unsafe.Sizeof(m)), nil); err == nil {
			s.CommitBytes, s.PeakCommitBytes = m.JobMemory, m.PeakJobMemoryUsed
			return nil
		}
		// Fallback (class 28 unavailable): peak from the extended limits, current
		// from the per-process sum.
		var x windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		if err := windows.QueryInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&x)), uint32(unsafe.Sizeof(x)), nil); err == nil {
			s.PeakCommitBytes = uint64(x.PeakJobMemoryUsed)
		}
		pids, err := pidsOf(job)
		if err != nil {
			return err
		}
		for _, pid := range pids {
			if pm, ok := processMemory(pid); ok {
				s.CommitBytes += uint64(pm.PagefileUsage)
			}
		}
		return nil
	})
	return s, err
}

// PIDs returns the IDs of the processes currently in the job.
func (j *Job) PIDs() ([]uint32, error) {
	var out []uint32
	err := j.with(func(job windows.Handle) error {
		var err error
		out, err = pidsOf(job)
		return err
	})
	return out, err
}

func pidsOf(job windows.Handle) ([]uint32, error) {
	n := 32
	for {
		// Layout: DWORD NumberOfAssignedProcesses, DWORD NumberOfProcessIdsInList,
		// ULONG_PTR ProcessIdList[n].
		buf := make([]uintptr, 1+n)
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(&buf[0])), uint32(len(buf))*uint32(unsafe.Sizeof(buf[0])), nil)
		assigned := uint32(buf[0])
		inList := uint32(uint64(buf[0]) >> 32)
		if err == windows.ERROR_MORE_DATA || (err == nil && assigned > inList) {
			n = int(assigned) + 16
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("query job process list: %w", err)
		}
		out := make([]uint32, inList)
		for i := range out {
			out[i] = uint32(buf[1+i])
		}
		return out, nil
	}
}

type processMemoryCounters struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr // private commit
	PeakPagefileUsage          uintptr
}

func processMemory(pid uint32) (processMemoryCounters, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return processMemoryCounters{}, false // exited meanwhile, or not accessible
	}
	defer windows.CloseHandle(h)
	m := processMemoryCounters{CB: uint32(unsafe.Sizeof(processMemoryCounters{}))}
	r, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&m)), uintptr(m.CB))
	return m, r != 0
}

// WorkingSet returns the summed working set (resident memory) of the job's
// current processes. It opens each process, so prefer Stats for frequent
// polling of large trees.
func (j *Job) WorkingSet() (uint64, error) {
	pids, err := j.PIDs()
	if err != nil {
		return 0, err
	}
	var total uint64
	for _, pid := range pids {
		if pm, ok := processMemory(pid); ok {
			total += uint64(pm.WorkingSetSize)
		}
	}
	return total, nil
}
