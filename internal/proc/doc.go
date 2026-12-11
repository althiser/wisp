// Package proc is the single boundary through which NextServer runs anything
// that touches site code: installs, builds, release commands and the site
// processes themselves.
//
// Callers depend on the [Runner] interface, never on a concrete launcher.
// In console mode ("nextserver run") the [Direct] runner starts processes as
// the current user. In service mode a worker-backed Runner (a later
// milestone: a per-site worker service on a virtual account, spike S8) will
// satisfy the same interface; [Spec.Site] exists so it can route each start
// to the right worker.
//
// Every started process runs in its own kill-on-close Job Object (package
// winjob), started suspended, assigned, then resumed. The job covers the
// whole tree, so [Process.Terminate] kills grandchildren too. When the root
// process exits on its own, the tree is terminated as well (SPEC section 5:
// orphans would otherwise hold the port and the output pipes), and only then
// does the process count as done.
//
// Children never inherit NextServer's environment. Build it with
// [BuildEnv] (from-scratch environment per spike S1: SystemRoot, PATH with
// the Node and pnpm folders, redirected USERPROFILE/APPDATA/LOCALAPPDATA/
// TEMP/TMP, per-site pnpm and npm folders, NEXT_TELEMETRY_DISABLED=1, then
// the site's variables), adjust it with the [Env] methods, and pass
// [Env.Slice] as [Spec.Env].
//
// Exported surface:
//   - [Runner], [Process], [Spec], [ExitStatus], [Stats]; [Run] runs a Spec
//     to completion and kills the tree if the context ends.
//   - [Direct], [NewDirect]: the current-user implementation.
//   - [Env], [NewEnv], [BaseEnv], [SiteBaseEnv], [BuildEnv],
//     [IsReservedEnv], [WindowsDir].
//   - [CleanStopExitCode] tells whether an exit code after a requested stop
//     is clean (0, 130, 143).
package proc
