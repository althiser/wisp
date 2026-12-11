// Package paths resolves the NextServer root folder and derives every file
// and folder location from it, following the layout in SPEC section 3.
//
// Nothing else in NextServer should join path segments under the root by
// hand: ask a [Layout] instead, so the layout lives in one place.
//
// Exported surface:
//   - [ResolveRoot] picks the root: --root flag, else NEXTSERVER_ROOT, else the
//     executable's folder. [New] wraps an absolute root in a [Layout].
//   - [Layout] methods return locations (DataDir, StateDB, SecretsKey,
//     SiteDir, ReleaseDir, SiteHome, SiteStore, AppLog, DeployLog, NodeDir,
//     PnpmDir, ShimDir, StagingDir, ...). They never touch the disk.
//   - [Layout.EnsureBase] and [Layout.EnsureSite] create folders.
//   - [ValidateSiteName] guards every site name before it becomes a folder.
//
// Per-site tool state (USERPROFILE, TEMP, pnpm store/cache/state/home, npm
// cache) lives inside sites/<site>/, so a site never shares writable state
// with another site (SPEC section 4, "Caches"; spike S8).
package paths
