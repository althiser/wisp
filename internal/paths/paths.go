package paths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// EnvRoot is the environment variable consulted when no --root flag is given.
const EnvRoot = "NEXTSERVER_ROOT"

// ResolveRoot returns the absolute, cleaned root folder. Precedence: flagValue
// (from --root), then the NEXTSERVER_ROOT variable from getenv, then the
// folder that contains the running executable. getenv may be nil, in which
// case os.Getenv is used.
func ResolveRoot(flagValue string, getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	root := strings.TrimSpace(flagValue)
	if root == "" {
		root = strings.TrimSpace(getenv(EnvRoot))
	}
	if root == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("resolve root from executable path: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		root = filepath.Dir(exe)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve root %q: %w", root, err)
	}
	return filepath.Clean(abs), nil
}

// Layout maps the NextServer root to every location in the folder layout.
// The zero value is not usable; construct it with [New].
type Layout struct {
	root string
}

// New returns a Layout for root, which must be an absolute path.
func New(root string) (Layout, error) {
	if !filepath.IsAbs(root) {
		return Layout{}, fmt.Errorf("layout root %q is not absolute", root)
	}
	return Layout{root: filepath.Clean(root)}, nil
}

// Root is the NextServer root folder.
func (l Layout) Root() string { return l.root }

func (l Layout) join(parts ...string) string {
	return filepath.Join(append([]string{l.root}, parts...)...)
}

// ---- data ----

// DataDir holds the state database, the wrapped secrets key and config.
func (l Layout) DataDir() string { return l.join("data") }

// StateDB is the SQLite state database.
func (l Layout) StateDB() string { return l.join("data", "state.db") }

// SecretsKey is the DPAPI-wrapped data key file.
func (l Layout) SecretsKey() string { return l.join("data", "secrets.key") }

// ConfigFile is reserved for bootstrap configuration that must be readable
// before the database is opened (none exists yet).
func (l Layout) ConfigFile() string { return l.join("data", "config.json") }

// ---- sites ----

// SitesDir contains one folder per site.
func (l Layout) SitesDir() string { return l.join("sites") }

// SiteDir is the folder of one site.
func (l Layout) SiteDir(site string) string { return l.join("sites", site) }

// ReleasesDir contains one folder per deployed build of a site.
func (l Layout) ReleasesDir(site string) string { return l.join("sites", site, "releases") }

// ReleaseDir is the folder of one release. id is usually the commit SHA or,
// for local-folder sites, a generated release identifier.
func (l Layout) ReleaseDir(site, id string) string {
	return l.join("sites", site, "releases", id)
}

// SharedDir holds files that persist across a site's releases.
func (l Layout) SharedDir(site string) string { return l.join("sites", site, "shared") }

// SiteHome is the redirected USERPROFILE for every process of the site.
// APPDATA and LOCALAPPDATA live beneath it.
func (l Layout) SiteHome(site string) string { return l.join("sites", site, "home") }

// SiteAppData is the redirected APPDATA (roaming) folder.
func (l Layout) SiteAppData(site string) string {
	return l.join("sites", site, "home", "AppData", "Roaming")
}

// SiteLocalAppData is the redirected LOCALAPPDATA folder.
func (l Layout) SiteLocalAppData(site string) string {
	return l.join("sites", site, "home", "AppData", "Local")
}

// SiteTemp is the redirected TEMP and TMP folder.
func (l Layout) SiteTemp(site string) string { return l.join("sites", site, "tmp") }

// SiteCacheDir groups the package-manager state of a site.
func (l Layout) SiteCacheDir(site string) string { return l.join("sites", site, "cache") }

// SiteStore is the site's own pnpm content-addressable store. It sits on the
// same volume as the releases so pnpm hard-links instead of copying, and it
// is never shared with another site.
func (l Layout) SiteStore(site string) string { return l.join("sites", site, "cache", "pnpm-store") }

// SitePnpmCache is PNPM_CONFIG_CACHE_DIR for the site.
func (l Layout) SitePnpmCache(site string) string {
	return l.join("sites", site, "cache", "pnpm-cache")
}

// SitePnpmState is PNPM_CONFIG_STATE_DIR for the site.
func (l Layout) SitePnpmState(site string) string {
	return l.join("sites", site, "cache", "pnpm-state")
}

// SitePnpmHome is PNPM_HOME for the site; pnpm downloads self-switched
// versions (packageManager) here.
func (l Layout) SitePnpmHome(site string) string {
	return l.join("sites", site, "cache", "pnpm-home")
}

// SiteNpmCache is npm_config_cache for the site (npm-based sites).
func (l Layout) SiteNpmCache(site string) string {
	return l.join("sites", site, "cache", "npm-cache")
}

// SiteBuildCache holds build work kept between a site's releases (the
// Next.js compiler cache and Turborepo's cache). Only builds use it, never
// a running release; it is created when first needed.
func (l Layout) SiteBuildCache(site string) string {
	return l.join("sites", site, "cache", "build")
}

// SiteRedisDir is the site's own Redis server folder (redis.conf,
// users.acl, data\ and tmp\). It lives in the site folder, so the site's
// account can write it and deleting the site deletes it; no release or
// cache cleanup touches it.
func (l Layout) SiteRedisDir(site string) string { return l.join("sites", site, "redis") }

// SiteStorage is the site's storage folder: files the site keeps between
// deploys (uploads, generated secrets, an SQLite file), what a Docker
// project keeps in a volume. Every process of the site gets its path as
// NEXTSERVER_STORAGE. It lives in the site folder, so the site's account can
// write it and deleting the site deletes it; no release pruning, cache
// trimming or deploy cleanup touches it.
func (l Layout) SiteStorage(site string) string { return l.join("sites", site, "storage") }

// SiteRedisLog is the site's Redis server output (rotated).
func (l Layout) SiteRedisLog(site string) string { return l.join("logs", site, "redis.log") }

// ---- logs ----

// LogsDir contains the service log and one folder per site.
func (l Layout) LogsDir() string { return l.join("logs") }

// ServiceLog is NextServer's own log file.
func (l Layout) ServiceLog() string { return l.join("logs", "service.log") }

// SiteLogsDir is the log folder of one site.
func (l Layout) SiteLogsDir(site string) string { return l.join("logs", site) }

// AppLog is the rotated stdout/stderr log of a site's running processes.
func (l Layout) AppLog(site string) string { return l.join("logs", site, "app.log") }

// DeployLog is the log file of one deploy.
func (l Layout) DeployLog(site string, deployID int64) string {
	return l.join("logs", site, "deploy-"+strconv.FormatInt(deployID, 10)+".log")
}

// ---- tools ----

// ToolsDir contains the portable tool builds.
func (l Layout) ToolsDir() string { return l.join("tools") }

// NodeDir is the unpacked portable Node build for version (for example
// "v26.13.1"); node.exe sits directly inside it.
func (l Layout) NodeDir(version string) string { return l.join("tools", "node", version) }

// PnpmDir is the unpacked pnpm package for version (for example "12.18.0");
// pnpm.exe sits directly inside it.
func (l Layout) PnpmDir(version string) string { return l.join("tools", "pnpm", version) }

// PostgresDir is the unpacked PostgreSQL build for version.
func (l Layout) PostgresDir(version string) string { return l.join("tools", "postgres", version) }

// CloudflaredDir is the cloudflared build for version.
func (l Layout) CloudflaredDir(version string) string {
	return l.join("tools", "cloudflared", version)
}

// RedisDir is the unpacked Redis build for version (redis-server.exe and
// its msys2 DLLs sit directly inside it).
func (l Layout) RedisDir(version string) string { return l.join("tools", "redis", version) }

// ShimDir holds the graceful-shutdown preload script.
func (l Layout) ShimDir() string { return l.join("tools", "shim") }

// StagingDir is where downloads are unpacked before being renamed into
// place. It is inside tools/ so the final rename stays on one volume.
func (l Layout) StagingDir() string { return l.join("tools", ".staging") }

// ---- other ----

// PgData is the default PostgreSQL data folder.
func (l Layout) PgData() string { return l.join("pgdata") }

// PostgresRunDir is the PostgreSQL server account's own folder: its TEMP
// (tmp\) and, in service mode, its worker's log. The data folder is
// separate (PgData by default).
func (l Layout) PostgresRunDir() string { return l.join("postgres") }

// PostgresTemp is TEMP and TMP for PostgreSQL's processes.
func (l Layout) PostgresTemp() string { return l.join("postgres", "tmp") }

// PostgresLog is the PostgreSQL server's own output (rotated).
func (l Layout) PostgresLog() string { return l.join("logs", "postgres", "server.log") }

// TunnelRunDir is the Cloudflare Tunnel client's own folder: its config
// (config.yml), the tunnel credentials it runs with, its HOME (home\),
// TEMP (tmp\) and, in service mode, its worker's log. In service mode only
// SYSTEM, Administrators and the tunnel account can read it.
func (l Layout) TunnelRunDir() string { return l.join("tunnel") }

// TunnelHome is HOME and USERPROFILE for the running tunnel client, so it
// never reads a .cloudflared folder of the service's or a user's profile.
func (l Layout) TunnelHome() string { return l.join("tunnel", "home") }

// TunnelTemp is TEMP and TMP for the running tunnel client.
func (l Layout) TunnelTemp() string { return l.join("tunnel", "tmp") }

// CloudflareDir is where cloudflared's sign-in and management commands
// run (their HOME and the short-lived certificate copies they need). It is
// inside data\, which only SYSTEM and Administrators can read in service
// mode; the tunnel account never sees it.
func (l Layout) CloudflareDir() string { return l.join("data", "cloudflare") }

// TunnelLog is the tunnel client's own output (rotated).
func (l Layout) TunnelLog() string { return l.join("logs", "cloudflare", "tunnel.log") }

// BackupsDir is the default backup destination.
func (l Layout) BackupsDir() string { return l.join("backups") }

// BackupStaging is where a backup is dumped and checked before it is copied
// to its destination, and where a restore's file is copied first. It is
// inside data\, which only SYSTEM and Administrators can read in service
// mode, because dumps hold every row of a site's database.
func (l Layout) BackupStaging() string { return l.join("data", "backup-staging") }

// EnsureBase creates the folders every run needs: data, sites, logs, tools,
// tools/shim, tools/.staging and backups. pgdata is created only when
// PostgreSQL is enabled.
func (l Layout) EnsureBase() error {
	for _, d := range []string{
		l.root, l.DataDir(), l.SitesDir(), l.LogsDir(), l.ToolsDir(),
		l.ShimDir(), l.StagingDir(), l.BackupsDir(),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("create folder %s: %w", d, err)
		}
	}
	return nil
}

// EnsureSite creates every folder a site's processes need: releases, shared,
// home (with AppData\Roaming and AppData\Local), tmp, the pnpm and npm cache
// folders, storage, and the site's log folder.
func (l Layout) EnsureSite(site string) error {
	if err := ValidateSiteName(site); err != nil {
		return err
	}
	for _, d := range []string{
		l.ReleasesDir(site), l.SharedDir(site), l.SiteAppData(site), l.SiteLocalAppData(site),
		l.SiteTemp(site), l.SiteStore(site), l.SitePnpmCache(site), l.SitePnpmState(site),
		l.SitePnpmHome(site), l.SiteNpmCache(site), l.SiteStorage(site), l.SiteLogsDir(site),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("create folder %s for site %q: %w", d, site, err)
		}
	}
	return nil
}

// siteNameRE is compiled once and never modified.
var siteNameRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,38}[a-z0-9])?$`)

// isDeviceName reports Windows device names, which cannot be folder names.
func isDeviceName(name string) bool {
	switch name {
	case "con", "prn", "aux", "nul":
		return true
	}
	if len(name) == 4 && (strings.HasPrefix(name, "com") || strings.HasPrefix(name, "lpt")) {
		return name[3] >= '1' && name[3] <= '9'
	}
	return false
}

// ErrInvalidSiteName is wrapped by [ValidateSiteName] failures.
var ErrInvalidSiteName = errors.New("invalid site name")

// ValidateSiteName accepts 1 to 40 characters of lower-case letters, digits
// and inner hyphens, excluding Windows device names. The same name is used as
// a folder name, as the default <name>.localhost hostname and, in service
// mode, inside the worker service name, so the rule is deliberately strict.
func ValidateSiteName(name string) error {
	if !siteNameRE.MatchString(name) || strings.Contains(name, "--") {
		return fmt.Errorf("%w %q: use 1 to 40 lower-case letters, digits and single hyphens, starting and ending with a letter or digit", ErrInvalidSiteName, name)
	}
	if isDeviceName(name) {
		return fmt.Errorf("%w %q: reserved by Windows", ErrInvalidSiteName, name)
	}
	return nil
}
