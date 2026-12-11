// Package supervisor runs, watches and stops the processes of every site
// (SPEC section 5) and keeps the proxy pointed at the healthy one.
//
// Each registered site has a small state machine with the status names of
// docs/api.md section 5.3: stopped, starting, running, stopping and crashed
// ("deploying" is an overlay the engine adds while a deploy is queued or
// running). One [Instance] is one started release process on a port from
// the site's port block, in its own Job Object (through proc.Runner), with
// the shutdown shim (package shim) and its stdout and stderr in the site's
// app log.
//
//   - [Supervisor.Start] launches the current release, health-checks it
//     (GET the health path until it answers below 500, up to 60 s), then
//     routes the proxy to it. [Supervisor.Stop] stops routing, asks the app
//     to shut down over the shim pipe, waits up to 30 s and terminates the
//     job; if the app never connected to the pipe it drains in-flight
//     requests and terminates. [Supervisor.Restart] is stop then start.
//     These return at once; progress arrives through Options.OnChange.
//   - A process that exits on its own is a crash: the proxy stops routing,
//     the job is terminated (so leftover children cannot hold the port or
//     the log pipes), and the release is started again after an exponential
//     backoff (1 s doubling to 30 s). Five failures within two minutes mark
//     the site crashed and stop retrying until the user acts.
//   - The deployer uses [Supervisor.Launch] (start a candidate on a fresh
//     port, not routed), [WaitHealthy], [Supervisor.Promote] (atomic swap:
//     the candidate becomes the supervised, routed instance; the previous
//     one is returned) and [Supervisor.Retire] (drain until no request is in
//     flight or 30 s, then the stop sequence). [Supervisor.Discard] kills a
//     candidate that failed.
//   - Static sites have no process: [Supervisor.ServeStatic] routes the
//     proxy to a folder and the site is running.
//   - Every 5 s a stats tick samples memory and CPU of each running
//     instance from its Job Object ([Supervisor.Snapshot],
//     Options.OnStats).
//
// How to run a release (executable, arguments, environment) comes from the
// [Resolver] the engine supplies, so a restart after a crash picks up the
// current environment variables. Everything that starts a process goes
// through proc.Runner.
package supervisor
