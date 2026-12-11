// Package app is the NextServer application: everything between "a root
// folder" and "a running admin UI and proxy". Console mode ("nextserver
// run") and the Windows service both start it the same way:
//
//	a, err := app.New(app.Config{Root: root, Version: version, LogTo: os.Stderr})
//	if err != nil { ... }
//	err = a.Run(ctx) // blocks until ctx ends, then shuts down in order
//
// Run opens the service log (logs/service.log), the state store, the
// secrets key, the shutdown shim, the tool manager and the runner, starts
// the engine (which recovers interrupted deploys, binds the proxy and
// starts every site that should run), binds the admin listener and serves
// the admin API and UI on it. When ctx ends it closes the admin listener
// (ending event streams), stops the engine (graceful site stops, about 60
// seconds at most) and closes the store, in that order.
//
// Startup failures a person can fix are typed: *PortError says that the
// admin listener could not bind its port, so the caller can name its own
// flag or setting in the message. A taken sites (proxy) port is not a
// failure: everything else runs, Info.Proxy and the API report it, and the
// admin UI offers another port.
//
// How site code runs: Config.Runner (default proc.NewDirect), or
// Config.NewRuntime, which builds a Runtime once the log is open: a runner,
// its per-site side (engine.SiteIsolation: the account the shutdown pipe
// admits, cleanup when a site is deleted) and a Close that runs after the
// engine stopped. HelperRuntime runs sites through helper processes of the
// current user (run --helpers); the service builds one on site services.
//
// The process-wide kill-on-close job (winjob.PlaceSelfInJob) is the
// caller's: it belongs to the process, not to the application.
//
// The engine-to-API adapter (backend.go, convert.go) lives here too: it
// implements api.Backend on top of *engine.Engine.
package app
