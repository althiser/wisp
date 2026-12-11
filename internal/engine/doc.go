// Package engine is the single facade over NextServer's site runtime:
// detection and source inspection (packages detect and source), the deploy
// pipeline (deploy), process supervision (supervisor), the public proxy
// (proxy), the state store and encrypted variables. The HTTP layer and cmd
// use only this package.
//
// The whole contract is in api.go: the list of *Engine methods and every
// type they return, with JSON tags that match docs/api.md, so the API
// adapter can encode results directly. Errors are *Error values whose Code
// is a docs/api.md error code (invalid_input, not_found, name_taken,
// domain_taken, invalid_state, deploy_in_progress, no_release,
// port_in_use, source_problem); use AsError to map anything else to
// "internal".
//
// Lifecycle: New(Options) wires everything; Start(ctx) recovers deploys a
// previous run left unfinished, registers every site, binds the proxy (the
// "proxy.port" setting, else Options.ProxyPort, else 80; ProxyPort wins when
// Options.ForceProxyPort is set) and starts every
// enabled site that has a release and was not stopped by the user. A
// sites port that cannot be bound does not fail Start: Proxy reports it
// (reason, holder, a suggested free port) and SetProxyPort binds another
// one live, letting requests on the old listener finish. Close
// cancels deploys, stops every site gracefully and closes the proxy.
//
// State: a site's state is the supervisor's (stopped, starting, running,
// stopping, crashed), overlaid with "deploying" while a deploy is queued or
// running. Pending restart/rebuild markers (docs/api.md section 5.6) and
// the per-site Server Actions key are kept by the engine: the marker in the
// site row's Meta, the key sealed in the settings table under
// "site/<id>/actions-key". Variables are sealed with AAD
// "env/<siteID>/<key>".
//
// Events: Subscribe returns typed Events (site, site.deleted, stats,
// deploy, system, redis, import, import.deleted). Callbacks from the supervisor and deployer are queued
// onto one notifier goroutine, so the engine never blocks on readers; a
// subscriber whose buffer fills is dropped (its channel closes) and should
// reconnect and reload, as docs/api.md section 9 expects.
//
// Import from Docker (imports.go, importjob.go, switchover.go,
// importcopy.go): the import record and its state machine, the import
// job, Switch over and Switch back, over package dockerimport's scan and
// Options.Imports (the Docker client, the database server, Cloudflare).
//
// Settings read by the engine: "proxy.port" (SetProxyPort writes it),
// "logs.maxFileMB" and "logs.keepFiles" (app log rotation, applied when a
// site's log is opened).
package engine
