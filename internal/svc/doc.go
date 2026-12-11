// Package svc manages NextServer's Windows services and the install-folder
// security that service mode relies on (SPEC section 3, spike S8).
//
// Two kinds of service exist:
//
//   - The control service "NextServer" ([ControlServiceName]): LocalSystem,
//     automatic start (not delayed), restart-on-failure recovery with backoff
//     (5 s, 30 s, 2 min, reset after a day, also for failure exits).
//     [InstallControl] (creates or updates), [StartControl], [StopControl],
//     [ControlStatus], [Uninstall] (all NextServer services, data untouched).
//     [Run] wraps a [RunFunc] as the service body: StartPending, Running
//     (Stop and Shutdown accepted), then StopPending with rising checkpoints
//     until the function returns. A failure on its own becomes
//     [ErrorExitCode] so recovery restarts the service; an error during a
//     requested stop does not.
//   - One worker service per site, [WorkerPrefix]+site ([WorkerServiceName],
//     reversed by [SiteFromWorkerServiceName]): demand start, running as the
//     virtual account NT SERVICE\<same name> ([WorkerAccount]) with an
//     unrestricted service SID and SeChangeNotifyPrivilege as its only
//     privilege. [EnsureWorker] (creates or repairs), [StartWorker] (returns
//     the PID as soon as the SCM has one; the pipe name is a start
//     argument), [StopWorker], [DeleteWorker], [WorkerStatus], [ListWorkers].
//     The account's SID is computed before the service exists:
//     [ServiceSIDString], [ServiceSID], [SiteSIDString], [SiteSID].
//
// Install-folder security: [BasePlan] protects the root from inheriting its
// parent's permissions and grants SYSTEM and Administrators full control
// (data\ is protected the same way, so later root grants never reach it).
// [ToolsPlan] grants the built-in Users group Read+Execute on tools\ once
// (the tools are public downloads; every site account's token has Users).
// [SitePlan] gives one site account ReadAttr+Traverse on the root and sites\
// (this folder only, so Node's lstat of each ancestor works), Modify on its
// own sites\<site>\ only, and Read+Execute on the exe; data\, logs\,
// backups\ and other sites stay unreachable. [SecureInstallRoot] (install)
// makes Administrators the owner of the root and of data\ ([SetOwner]) and
// applies the base and tools plans. [ApplyProtections] and [ApplyRules] are
// idempotent and write nothing when a DACL already matches; an entry
// children do not inherit is written without walking the tree below it.
// [PrepareSite] creates a site's folders and applies its plan;
// [RemoveSitePlan] revokes it. [DescribeDACL] prints a DACL as SDDL.
//
// [CheckInstallRoot] refuses an install folder under a user profile, the
// Windows folder or a temp folder, a drive root, a network path or a
// non-fixed disk, with a one-sentence reason; [ProposedInstallRoot] is
// C:\NextServer.
//
// [ProfileCleaner] removes the Windows profile Windows creates for each site
// account once the site is deleted. [ProfileCleaner.Remove] only records the
// SID in data\pending-profiles.json and returns; [ProfileCleaner.Run], started
// with the control service, removes queued profiles (unloading their registry
// hives on a sharing violation) and retries failures with backoff.
//
// Windows often keeps a profile folder until it restarts. [FindLeftovers]
// scans %SystemRoot%\ServiceProfiles for real NextServer-site-* folders and
// the one NextServer-postgres folder (no junctions, nothing special to
// cmd.exe in the name) whose service no longer exists, with the ProfileList
// entry that points at each.
// [SiteLauncher.Sweep], run once in the background at every service start,
// removes them and any worker service whose site is not in the store, and
// never touches a site that is. After uninstall, [RemoveLeftovers] tries at
// once and [ScheduleCleanup] registers the one-time startup task
// [CleanupTaskName] (SYSTEM, a generated .cmd in [CleanupDir], writable by
// SYSTEM and Administrators only) that removes the rest, skipping any folder
// whose service exists again, then deletes itself. Install removes it first
// ([RemoveCleanupTask]).
//
// [SiteLauncher] is the worker.Launcher of the control service: on a site's
// first launch it applies the site plan, takes the account off the pending
// profile list ([ProfileCleaner.Forget]) and creates or repairs the site's
// service; each launch starts it with the pipe name as a start argument.
// [SiteLauncher.RemoveSite] is the delete path: [DeleteWorker] (stop and
// remove), [ApplyRules] with [RemoveSitePlan] except the site folder (which
// the caller deletes next), then [ProfileCleaner.Remove].
//
// The managed PostgreSQL server runs in one more worker service,
// [PostgresServiceName] ("NextServer-postgres", "<exe> worker --postgres",
// account [PostgresAccount]), because postgres.exe refuses administrator
// rights: [EnsurePostgresWorker], [StartPostgresWorker],
// [StopPostgresWorker], [DeletePostgresWorker], [PostgresWorkerStatus];
// [PostgresLauncher] is its worker.Launcher. [PreparePostgres] applies
// [PostgresPlan] (ReadAttr on the root, Modify on postgres\ and the data
// folder, RX on the exe; a data folder outside the root is protected like
// data\ first) and [RemovePostgres] undoes it at uninstall, keeping the
// data. Its name has no "site-" part, so site listing and Sweep's service
// pass never see it; its profile folder is a leftover like a site's once
// the service is gone.
//
// The Cloudflare Tunnel client runs the same way in [TunnelServiceName]
// ("NextServer-tunnel", "<exe> worker --tunnel", account [TunnelAccount]),
// because it needs only outbound network access and its own files:
// [EnsureTunnelWorker], [StartTunnelWorker], [StopTunnelWorker],
// [DeleteTunnelWorker], [TunnelWorkerStatus]; [TunnelLauncher] is its
// worker.Launcher. [PrepareTunnel] applies [TunnelPlan] (ReadAttr on the
// root, Modify on tunnel\, RX on the exe) and [RemoveTunnel] undoes it at
// uninstall. Its profile folder is a leftover by its exact name.
//
// [SaveInstallInfo] / [LoadInstallInfo] / [DeleteInstallInfo] keep the
// install folder and admin address in HKLM\SOFTWARE\NextServer, readable by
// every user; [InstalledRoot] reads the root from the registered service.
//
// Every function that changes services needs an elevated or SYSTEM caller
// and otherwise fails with a one-sentence error matching [ErrNotAdmin];
// folder permissions and profile removal fail the same way when Windows
// denies access. Naming, SIDs, plans, status queries and the location check
// need no rights.
package svc
