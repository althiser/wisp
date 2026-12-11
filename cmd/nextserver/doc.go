// Command nextserver is the single NextServer executable.
//
// Subcommands:
//
//	(none)     double-click: install the service if needed (the Windows
//	           permission prompt, "install" through ShellExecute runas;
//	           in this process when already elevated), then open the
//	           admin page in the default browser
//	run        foreground console mode as the current user (development,
//	           tests); --helpers runs sites through helper processes
//	version    print the version
//	service    entry point the service manager starts for the NextServer
//	           service (LocalSystem)
//	worker     a site's worker: started by Windows as the site's service
//	           (pipe name as a start argument) or directly as a helper
//	install    install or upgrade in place (administrator)
//	uninstall  remove the services, keep the data folder (administrator)
//
// Each subcommand is a func(ctx, args, stdout, stderr) int in the commands
// table in main.go; adding one does not touch the others.
//
// "run" (run.go) resolves the root (--root, NEXTSERVER_ROOT, exe folder),
// places the process in a kill-on-close job and runs internal/app until
// Ctrl+C.
//
// "service" (service.go) runs under svc.Run with the root taken from the
// exe's folder: it places itself in a kill-on-close job, starts the app in
// service mode with a worker.Runner over svc.SiteLauncher (one service per
// site, each on its own virtual account) and the profile-cleanup loop, and
// publishes the admin address in HKLM\SOFTWARE\NextServer. On a stop
// request it closes the admin listener, stops the sites gracefully, stops
// the workers and their services, closes the store and ends the cleanup
// loop, in that order.
//
// With the real site launcher it also sweeps leftovers of earlier runs once,
// in the background (svc.SiteLauncher.Sweep).
//
// "uninstall" removes site and PostgreSQL account folders Windows has let go of; for the
// rest it registers the one-time "NextServer cleanup" startup task and
// offers to restart (only when stdin is a console; --restart restarts
// without asking, --no-restart-prompt never asks). "install" removes that
// task first.
//
// "install" and "uninstall" (install.go) go through the installOps
// interface so their step order is tested with a fake; launch.go holds the
// double-click path.
package main
