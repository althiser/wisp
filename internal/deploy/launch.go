//go:build windows

package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"nextserver/internal/detect"
	"nextserver/internal/proc"
	"nextserver/internal/store"
	"nextserver/internal/supervisor"
	"nextserver/internal/tools"
)

// Toolchain is the part of *tools.Manager the deployer uses.
type Toolchain interface {
	ResolveNodeVersion(ctx context.Context, projectDir, override string) (tools.NodeResolution, error)
	EnsureNode(ctx context.Context, version string, progress tools.ProgressFunc) (tools.Node, error)
	EnsurePnpm(ctx context.Context, version string, progress tools.ProgressFunc) (tools.Pnpm, error)
	// RemovePnpm deletes an installed pnpm version that does not run.
	RemovePnpm(version string) error
}

// EnvSource supplies a site's decrypted variables and generated secrets.
type EnvSource interface {
	// SiteVars returns the site's variables (plaintext, never logged).
	SiteVars(ctx context.Context, site store.Site) (map[string]string, error)
	// ActionsKey returns the site's stable NEXT_SERVER_ACTIONS_ENCRYPTION_KEY.
	ActionsKey(ctx context.Context, site store.Site) (string, error)
	// HiddenEnv returns the example-file names the user hid on the
	// environment page (left out of the "no value yet" sentence).
	HiddenEnv(ctx context.Context, site store.Site) []string
	// SuppliedEnv returns variables NextServer supplies to the site besides
	// its own (REDIS_URL while the site's Redis is on; plaintext, never
	// logged). A site variable of the same name wins. With start, what they
	// point at is started first if it is not running (the site's Redis
	// server, before the install, build and app); a failure to start is the
	// supplier's to report, not the caller's.
	SuppliedEnv(ctx context.Context, site store.Site, start bool) (map[string]string, error)
}

// EnvActionsKey is the Next.js Server Actions key variable (SPEC section 7).
const EnvActionsKey = "NEXT_SERVER_ACTIONS_ENCRYPTION_KEY"

// EnvReleaseID carries the release ID to the app.
const EnvReleaseID = "NEXTSERVER_RELEASE_ID"

// toolset is the resolved tools for one release.
type toolset struct {
	site string
	node tools.Node
	pnpm *tools.Pnpm
	note func(string) // log lines about the tools (nil: none)
}

// projectDir is the folder with package.json inside a release.
func projectDir(rel store.Release, rootDir string) string {
	if rootDir == "" {
		return rel.Folder
	}
	return filepath.Join(rel.Folder, filepath.FromSlash(rootDir))
}

// hoistedNext points "next start" at the release top's node_modules when
// the app folder has no next of its own: npm workspaces (and pnpm with
// node-linker=hoisted) install next once at the top. The app still runs
// in its own folder.
func hoistedNext(inv detect.Invocation, dir, top string) detect.Invocation {
	if !inv.NextStart || len(inv.Args) == 0 || filepath.IsAbs(inv.Args[0]) || dir == top {
		return inv
	}
	if _, err := os.Stat(filepath.Join(dir, inv.Args[0])); err == nil {
		return inv
	}
	alt := filepath.Join(top, inv.Args[0])
	if _, err := os.Stat(alt); err != nil {
		return inv
	}
	out := inv
	out.Args = append([]string{alt}, inv.Args[1:]...)
	return out
}

// env builds a child environment for the site: from-scratch base, the
// site's variables, then NextServer's own variables.
func (d *Deployer) env(ctx context.Context, site store.Site, rel store.Release, ts toolset) (*proc.Env, []string, error) {
	vars, err := d.o.Env.SiteVars(ctx, site)
	if err != nil {
		return nil, nil, fmt.Errorf("read the site's variables: %w", err)
	}
	pnpmDir := ""
	if ts.pnpm != nil {
		pnpmDir = ts.pnpm.Dir
	}
	if err := d.o.Layout.EnsureSite(site.Name); err != nil {
		return nil, nil, err
	}
	// Settings that point into the storage folder find their folder there
	// (on every install, build, release command and start).
	if err := EnsureStorageFolders(d.o.Layout.SiteStorage(site.Name), vars); err != nil {
		d.log.Warn("create folders in the storage folder", "site", site.Name, "err", err)
	}
	base := proc.SiteBaseEnv(d.o.Layout, site.Name, ts.node.Dir, pnpmDir)
	// Folders of programs the app needs that are off the PATH sites get
	// (SPEC section 21), when the variable source knows them.
	if p, ok := d.o.Env.(interface {
		ExtraPath(ctx context.Context, site store.Site) []string
	}); ok {
		base.ExtraPath = p.ExtraPath(ctx, site)
	}
	env, ignored, err := proc.BuildEnv(base, vars)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := env.Get(EnvActionsKey); !ok {
		key, err := d.o.Env.ActionsKey(ctx, site)
		if err != nil {
			return nil, nil, fmt.Errorf("read the Server Actions key: %w", err)
		}
		env.Set(EnvActionsKey, key)
	}
	supplied, err := d.o.Env.SuppliedEnv(ctx, site, true)
	if err != nil {
		return nil, nil, fmt.Errorf("read the variables NextServer supplies: %w", err)
	}
	for k, v := range supplied {
		if _, ok := env.Get(k); !ok {
			env.Set(k, v)
		}
	}
	env.Set(EnvReleaseID, strconv.FormatInt(rel.ID, 10))
	if site.LegacyOpenSSL && legacyOpenSSLSupported(ts.node.Version) {
		withLegacyOpenSSL(env)
	}
	return env, ignored, nil
}

// exe maps a planned invocation to an executable and arguments.
func (d *Deployer) exe(ctx context.Context, inv detect.Invocation, ts *toolset) (string, []string, error) {
	switch inv.Program {
	case detect.ProgNode:
		return ts.node.Exe, inv.Args, nil
	case detect.ProgNpm:
		if ts.node.NpmCLI == "" {
			return "", nil, fmt.Errorf("npm is missing from Node %s", ts.node.Version)
		}
		return ts.node.Exe, append([]string{ts.node.NpmCLI}, inv.Args...), nil
	case detect.ProgNpx:
		npx := filepath.Join(ts.node.Dir, "node_modules", "npm", "bin", "npx-cli.js")
		if _, err := os.Stat(npx); err != nil {
			return "", nil, fmt.Errorf("npx is missing from Node %s", ts.node.Version)
		}
		return ts.node.Exe, append([]string{npx}, inv.Args...), nil
	case detect.ProgPnpm:
		if ts.pnpm == nil {
			p, err := d.pnpmFor(ctx, *ts, tools.DefaultPnpmVersion, nil)
			if err != nil {
				return "", nil, err
			}
			ts.pnpm = &p
		}
		return ts.pnpm.Exe, inv.Args, nil
	case detect.ProgShell:
		sysroot, err := proc.WindowsDir()
		if err != nil {
			return "", nil, err
		}
		return filepath.Join(sysroot, "System32", "cmd.exe"), []string{"/d", "/s", "/c", inv.Line}, nil
	}
	return "", nil, fmt.Errorf("unknown program %q", inv.Program)
}

// toolsFor ensures the release's Node (and pnpm if it uses pnpm) for site.
// note receives log lines about the tools (nil: none).
func (d *Deployer) toolsFor(ctx context.Context, site, nodeVersion, pnpmVersion string, progress tools.ProgressFunc, note func(string)) (toolset, error) {
	n, err := d.o.Tools.EnsureNode(ctx, nodeVersion, progress)
	if err != nil {
		return toolset{}, err
	}
	ts := toolset{site: site, node: n, note: note}
	if pnpmVersion != "" {
		p, err := d.pnpmFor(ctx, ts, pnpmVersion, progress)
		if err != nil {
			return toolset{}, err
		}
		ts.pnpm = &p
	}
	return ts, nil
}

// pnpmCheckTimeout bounds pnpm --version.
const pnpmCheckTimeout = 2 * time.Minute

// pnpmFor ensures pnpm version and checks that it runs: pnpm --version, in
// the site's deploy environment and through the deploy's runner, must print
// the version. A folder that fails (for example a pnpm 11 folder left
// incomplete by an older NextServer) is removed and installed once more; if
// that fails too it is removed again and a plain step error is returned. A
// passing check is remembered per site and version until restart.
func (d *Deployer) pnpmFor(ctx context.Context, ts toolset, version string, progress tools.ProgressFunc) (tools.Pnpm, error) {
	key := ts.site + "\x00" + version
	for attempt := 1; ; attempt++ {
		p, err := d.o.Tools.EnsurePnpm(ctx, version, progress)
		if err != nil {
			return tools.Pnpm{}, err
		}
		if _, ok := d.pnpmOK.Load(key); ok {
			return p, nil
		}
		cerr := d.checkPnpm(ctx, ts, p)
		if cerr == nil {
			d.pnpmOK.Store(key, true)
			return p, nil
		}
		if ctx.Err() != nil {
			return tools.Pnpm{}, ctx.Err()
		}
		d.log.Warn("pnpm does not run", "site", ts.site, "version", p.Version, "dir", p.Dir, "attempt", attempt, "err", cerr)
		rerr := d.o.Tools.RemovePnpm(p.Version)
		if attempt == 1 && rerr == nil {
			if ts.note != nil {
				ts.note(fmt.Sprintf("pnpm %s in %s does not run (%v). Installing it again.", p.Version, p.Dir, cerr))
			}
			continue
		}
		msg := fmt.Sprintf("pnpm %s was installed but does not run, so NextServer removed it again.", p.Version)
		if rerr != nil {
			msg = fmt.Sprintf("pnpm %s was installed but does not run, and NextServer could not remove its folder %s.", p.Version, p.Dir)
		}
		return tools.Pnpm{}, fail(ErrToolDownloadFailed, msg, errors.Join(cerr, rerr))
	}
}

// checkPnpm runs pnpm --version as the deploy would run pnpm (same base
// environment, runner and site) and requires it to print p.Version. It runs
// in the site's home folder, away from any packageManager field.
func (d *Deployer) checkPnpm(ctx context.Context, ts toolset, p tools.Pnpm) error {
	if err := d.o.Layout.EnsureSite(ts.site); err != nil {
		return err
	}
	env, _, err := proc.BuildEnv(proc.SiteBaseEnv(d.o.Layout, ts.site, ts.node.Dir, p.Dir), nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, pnpmCheckTimeout)
	defer cancel()
	var stdout, stderr tailBuffer
	st, err := proc.Run(ctx, d.o.Runner, proc.Spec{Site: ts.site, Path: p.Exe, Args: []string{"--version"}, Dir: d.o.Layout.SiteHome(ts.site),
		Env: env.Slice(), Stdout: &stdout, Stderr: &stderr})
	if err != nil {
		return fmt.Errorf("run pnpm --version: %w", err)
	}
	got := strings.TrimSpace(stdout.String())
	if st.Code == 0 && got == p.Version {
		return nil
	}
	text := strings.TrimSpace(got + "\n" + strings.TrimSpace(stderr.String()))
	if len(text) > 400 {
		text = text[:400] + "..."
	}
	return fmt.Errorf("pnpm --version exited with code %d and printed %q, expected %s", st.Code, text, p.Version)
}

// Launch implements supervisor.Resolver: how to run a built release of a
// site with the site's current start command and variables.
func (d *Deployer) Launch(ctx context.Context, siteName string, releaseID int64) (supervisor.Launch, error) {
	site, err := d.o.Store.GetSiteByName(ctx, siteName)
	if err != nil {
		return supervisor.Launch{}, err
	}
	rel, err := d.o.Store.GetRelease(ctx, releaseID)
	if err != nil {
		return supervisor.Launch{}, err
	}
	if rel.SiteID != site.ID {
		return supervisor.Launch{}, fmt.Errorf("release %d does not belong to site %s", releaseID, siteName)
	}
	rm := ParseReleaseMeta(rel.Meta)
	if rel.NodeVersion == "" {
		return supervisor.Launch{}, fmt.Errorf("release %d was never built", releaseID)
	}
	dir := projectDir(rel, rm.RootDir)
	start := site.Commands.Start
	if start == "" {
		start = "next start"
		if site.Type != store.SiteNext {
			return supervisor.Launch{}, fmt.Errorf("site %s has no start command", siteName)
		}
	}
	var inv detect.Invocation
	standalone := ""
	if rm.Standalone != "" && standaloneEligible(site) && d.useStandalone(site, rel.ID) {
		server := filepath.Join(rel.Folder, filepath.FromSlash(rm.Standalone))
		if fi, err := os.Stat(server); err == nil && fi.Mode().IsRegular() {
			// A release built while the setting was off has no static
			// files next to server.js yet.
			if err := prepareStandaloneAssets(dir, server); err != nil {
				d.log.Warn("prepare the standalone server; starting with next start", "site", siteName, "release", rel.ID, "err", err)
			} else {
				standalone, dir = server, filepath.Dir(server)
				inv = detect.Invocation{Program: detect.ProgNode, Args: []string{server}}
			}
		}
	}
	if standalone == "" {
		inv, err = detect.PlanStartIn(dir, rel.Folder, start)
		if err != nil {
			return supervisor.Launch{}, err
		}
		inv = hoistedNext(inv, dir, rel.Folder)
	}
	ts, err := d.toolsFor(ctx, siteName, rel.NodeVersion, rm.PnpmVersion, nil, nil)
	if err != nil {
		return supervisor.Launch{}, err
	}
	exe, args, err := d.exe(ctx, inv, &ts)
	if err != nil {
		return supervisor.Launch{}, err
	}
	env, _, err := d.env(ctx, site, rel, ts)
	if err != nil {
		return supervisor.Launch{}, err
	}
	if _, ok := env.Get("NODE_ENV"); !ok {
		env.Set("NODE_ENV", "production")
	}
	if standalone != "" {
		// The standalone server listens on PORT (set by the supervisor) and
		// HOSTNAME; only the proxy may reach it. Use "localhost" (not 127.0.0.1)
		// so Next.js internal rewrites match its own hostname behind HTTPS proxies.
		env.Set("HOSTNAME", "localhost")
	}
	health := site.HealthPath
	if health == "" {
		health = "/"
	}
	label := "release " + strconv.FormatInt(rel.ID, 10)
	if rm.Number > 0 {
		label = "version " + strconv.FormatInt(rm.Number, 10)
	}
	return supervisor.Launch{ReleaseID: rel.ID, Label: label, Exe: exe, Args: args, Dir: dir, Env: env,
		NextStart: inv.NextStart, Standalone: standalone != "", HealthPath: health, Degraded: inv.Degraded, Wrapped: inv.Runner == "tsx"}, nil
}

// EnvProcess names a background process to itself (SPEC section 5).
const EnvProcess = "NEXTSERVER_PROCESS"

// LaunchBackground implements supervisor.BackgroundResolver: how to run a
// site's background process from a built release, with the site's current
// command for it and its variables plus NEXTSERVER_PROCESS. There is no
// PORT.
func (d *Deployer) LaunchBackground(ctx context.Context, siteName, process string, releaseID int64) (supervisor.Launch, error) {
	site, err := d.o.Store.GetSiteByName(ctx, siteName)
	if err != nil {
		return supervisor.Launch{}, err
	}
	bp := site.FindBackground(process)
	if bp == nil {
		return supervisor.Launch{}, fmt.Errorf("site %s has no background process %q", siteName, process)
	}
	rel, err := d.o.Store.GetRelease(ctx, releaseID)
	if err != nil {
		return supervisor.Launch{}, err
	}
	if rel.SiteID != site.ID {
		return supervisor.Launch{}, fmt.Errorf("release %d does not belong to site %s", releaseID, siteName)
	}
	if rel.NodeVersion == "" {
		return supervisor.Launch{}, fmt.Errorf("release %d was never built", releaseID)
	}
	rm := ParseReleaseMeta(rel.Meta)
	dir := projectDir(rel, bp.Dir)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return supervisor.Launch{}, fmt.Errorf("the folder %s is not in this version", displayDir(bp.Dir))
	}
	inv, err := detect.PlanStartIn(dir, rel.Folder, bp.Command)
	if err != nil {
		return supervisor.Launch{}, err
	}
	inv = hoistedNext(inv, dir, rel.Folder)
	// A file run with plain node that is not there would only crash and
	// restart: say where it was looked for (and where it is) instead.
	if inv.Program == detect.ProgNode && inv.Runner == "" && !inv.NextStart && len(inv.Args) > 0 && !strings.HasPrefix(inv.Args[0], "-") &&
		!filepath.IsAbs(inv.Args[0]) {
		if _, err := os.Stat(filepath.Join(dir, inv.Args[0])); err != nil {
			exists := FileExists(rel.Folder)
			fp := detect.PlaceNodeFiles(exists, uniqueDirs(bp.Dir, rm.RootDir, ""), "node "+inv.Args[0])
			if fp.File == "" {
				fp = detect.FilePlace{File: inv.Args[0]}
			}
			return supervisor.Launch{}, errors.New(detect.FileProblem("The background process "+process, inv.Args[0], bp.Dir, fp))
		}
	}
	if inv.Runner != "" && len(inv.Args) > 0 {
		bin := inv.Args[0]
		if !filepath.IsAbs(bin) {
			bin = filepath.Join(dir, bin)
		}
		if _, err := os.Stat(bin); err != nil {
			return supervisor.Launch{}, fmt.Errorf("%s is not installed in %s; add it to the dependencies", inv.Runner, displayDir(bp.Dir))
		}
	}
	ts, err := d.toolsFor(ctx, siteName, rel.NodeVersion, rm.PnpmVersion, nil, nil)
	if err != nil {
		return supervisor.Launch{}, err
	}
	exe, args, err := d.exe(ctx, inv, &ts)
	if err != nil {
		return supervisor.Launch{}, err
	}
	env, _, err := d.env(ctx, site, rel, ts)
	if err != nil {
		return supervisor.Launch{}, err
	}
	if _, ok := env.Get("NODE_ENV"); !ok {
		env.Set("NODE_ENV", "production")
	}
	env.Set(EnvProcess, process)
	label := process + " (release " + strconv.FormatInt(rel.ID, 10) + ")"
	if rm.Number > 0 {
		label = process + " (version " + strconv.FormatInt(rm.Number, 10) + ")"
	}
	return supervisor.Launch{ReleaseID: rel.ID, Label: label, Exe: exe, Args: args, Dir: dir, Env: env,
		Degraded: inv.Degraded, Wrapped: inv.Runner == "tsx"}, nil
}

func displayDir(d string) string {
	if d == "" {
		return "the top folder"
	}
	return d
}
