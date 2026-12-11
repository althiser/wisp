// Package store is NextServer's persistent state: one SQLite database
// (data/state.db) accessed through the pure-Go modernc.org/sqlite driver.
//
// The schema is created and upgraded by numbered migrations (migrations.go)
// that run inside a transaction when [Open] is called; a database written by
// a newer NextServer is refused rather than modified. A [Store] is safe for
// concurrent use: it uses WAL mode, a busy timeout and IMMEDIATE write
// transactions.
//
// Exported surface (all methods take a context.Context):
//   - [Open], [Store.Close], [ErrNotFound], [ErrConflict].
//   - Settings: GetSetting, SetSetting, DeleteSetting, ListSettings.
//   - Sites ([Site], [SiteType], [SourceKind], [DesiredState], [Commands],
//     [PortRange]): CreateSite (allocates a free port block when PortBase is
//     0), GetSite, GetSiteByName, ListSites, UpdateSite, SetSiteDesiredState,
//     SetSiteCurrentRelease, SetSiteMeta, DeleteSite (cascades to
//     everything below).
//   - Domains ([Domain]): AddDomain, RemoveDomain, ListDomains,
//     ListAllDomains, FindDomain. Hostnames are normalised and unique.
//   - Environment variables ([EnvVar]): SetEnvVar, DeleteEnvVar,
//     ListEnvVars, ReplaceEnvVars. Only ciphertext is stored; encryption is
//     the caller's job (package secrets).
//   - Releases ([Release], [ReleaseStatus]): CreateRelease, GetRelease,
//     ListReleases, SetReleaseStatus, UpdateRelease, DeleteRelease.
//   - Deploys ([Deploy], [DeployTrigger], [DeployStatus]): CreateDeploy
//     (assigns the per-site Number), GetDeploy, ListDeploys,
//     ListDeploysBefore, ListUnfinishedDeploys, UpdateDeploy,
//     FailInterruptedDeploys.
//
// Sites, releases and deploys carry a Meta string: JSON owned by the engine
// and deployer, opaque to this package.
//   - Events ([Event], [EventFilter]): AddEvent, ListEvents, PruneEvents.
//
// Times are stored as Unix milliseconds in UTC; a zero time.Time is NULL.
package store
