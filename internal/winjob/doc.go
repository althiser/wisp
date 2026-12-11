// Package winjob wraps Windows Job Objects for process-tree supervision,
// following the approach proven race-free in spike S5.
//
// Every job made here is kill-on-close and does not allow breakaway, so
// closing the last handle (including by the process dying) kills every
// process in it, and no member can escape with CREATE_BREAKAWAY_FROM_JOB.
// Job handles are never inheritable.
//
// Exported surface:
//   - [New] creates a job; [Job.Terminate], [Job.Close], [Job.Handle].
//   - [Job.Assign] adds a process by handle; [Job.Contains] checks membership.
//   - [StartInJob] starts an *exec.Cmd suspended, assigns it, then resumes it
//     (ntdll!NtResumeProcess), so the child cannot create a process before it
//     is a member. This is the only supported way to launch into a job.
//   - [PlaceSelfInJob] is for main: it puts the current process in a new
//     kill-on-close job so every child dies with NextServer, even on a crash.
//   - [Job.Stats] (one cheap call pair: CPU, process counts, commit) and
//     [Job.WorkingSet] (per-process enumeration, still well under 1 ms for
//     tens of processes) for dashboard polling; [Job.PIDs].
package winjob
