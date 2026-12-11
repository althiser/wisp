package proc

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"nextserver/internal/paths"
)

// Env is a case-insensitive environment (Windows semantics: "Path" and
// "PATH" are one variable). The zero value is not usable; use NewEnv.
type Env struct {
	m map[string][2]string // upper-case key -> {key as first set, value}
}

// NewEnv returns an empty environment.
func NewEnv() *Env { return &Env{m: map[string][2]string{}} }

// Set sets k to v, keeping the spelling of k from the first Set.
func (e *Env) Set(k, v string) {
	u := strings.ToUpper(k)
	if old, ok := e.m[u]; ok {
		k = old[0]
	}
	e.m[u] = [2]string{k, v}
}

// Get returns the value of k.
func (e *Env) Get(k string) (string, bool) {
	kv, ok := e.m[strings.ToUpper(k)]
	return kv[1], ok
}

// Delete removes k.
func (e *Env) Delete(k string) { delete(e.m, strings.ToUpper(k)) }

// AppendSpaced appends v to k's current value separated by a space, or sets
// it if k is unset or empty (used for NODE_OPTIONS).
func (e *Env) AppendSpaced(k, v string) {
	if cur, ok := e.Get(k); ok && strings.TrimSpace(cur) != "" {
		e.Set(k, strings.TrimRight(cur, " ")+" "+v)
		return
	}
	e.Set(k, v)
}

// Clone returns an independent copy.
func (e *Env) Clone() *Env {
	c := NewEnv()
	for u, kv := range e.m {
		c.m[u] = kv
	}
	return c
}

// Slice returns "KEY=value" entries sorted by key, as Spec.Env expects.
func (e *Env) Slice() []string {
	us := make([]string, 0, len(e.m))
	for u := range e.m {
		us = append(us, u)
	}
	sort.Strings(us)
	out := make([]string, 0, len(us))
	for _, u := range us {
		kv := e.m[u]
		out = append(out, kv[0]+"="+kv[1])
	}
	return out
}

// BaseEnv is the NextServer-controlled part of a child's environment.
type BaseEnv struct {
	SystemRoot   string   // "" means the real Windows folder (WindowsDir)
	NodeDir      string   // folder holding node.exe; first on PATH
	PnpmDir      string   // folder holding pnpm.exe ("" if unused)
	ExtraPath    []string // further folders placed before the system folders
	Home         string   // USERPROFILE
	AppData      string   // APPDATA
	LocalAppData string   // LOCALAPPDATA
	Temp         string   // TEMP and TMP
	PnpmStore    string   // PNPM_CONFIG_STORE_DIR
	PnpmCache    string   // PNPM_CONFIG_CACHE_DIR
	PnpmState    string   // PNPM_CONFIG_STATE_DIR
	PnpmHome     string   // PNPM_HOME (pnpm self-switch downloads)
	NpmCache     string   // npm_config_cache
	Storage      string   // NEXTSERVER_STORAGE (the site's storage folder)
}

// EnvStorage carries the site's storage folder (files kept between
// deploys) to every process of the site. Like every NEXTSERVER_* name it
// cannot be set as a site variable.
const EnvStorage = "NEXTSERVER_STORAGE"

// SiteBaseEnv fills a BaseEnv with the site's folders from the layout.
func SiteBaseEnv(l paths.Layout, site, nodeDir, pnpmDir string) BaseEnv {
	return BaseEnv{
		NodeDir:      nodeDir,
		PnpmDir:      pnpmDir,
		Home:         l.SiteHome(site),
		AppData:      l.SiteAppData(site),
		LocalAppData: l.SiteLocalAppData(site),
		Temp:         l.SiteTemp(site),
		PnpmStore:    l.SiteStore(site),
		PnpmCache:    l.SitePnpmCache(site),
		PnpmState:    l.SitePnpmState(site),
		PnpmHome:     l.SitePnpmHome(site),
		NpmCache:     l.SiteNpmCache(site),
		Storage:      l.SiteStorage(site),
	}
}

// IsReservedEnv reports whether k is controlled by NextServer and cannot be
// set as a site variable (BuildEnv skips such names and reports them).
// Every NEXTSERVER_* name is reserved too.
func IsReservedEnv(k string) bool {
	u := strings.ToUpper(k)
	switch u {
	case "SYSTEMROOT", "WINDIR", "SYSTEMDRIVE", "COMSPEC", "PATHEXT", "PATH",
		"USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP",
		"PNPM_HOME", "PNPM_CONFIG_STORE_DIR", "PNPM_CONFIG_CACHE_DIR", "PNPM_CONFIG_STATE_DIR",
		"NPM_CONFIG_CACHE", "NEXT_TELEMETRY_DISABLED", "TURBO_TELEMETRY_DISABLED", "DO_NOT_TRACK",
		"TURBO_CACHE_DIR", "PORT":
		return true
	}
	return strings.HasPrefix(u, "NEXTSERVER_")
}

// BuildEnv constructs a child environment from scratch: the base variables,
// then the site's variables (siteVars may be nil). Reserved names in
// siteVars are skipped and returned in ignored. NODE_OPTIONS from the site is
// kept; the shutdown shim appends to it.
func BuildEnv(b BaseEnv, siteVars map[string]string) (env *Env, ignored []string, err error) {
	sysroot := b.SystemRoot
	if sysroot == "" {
		if sysroot, err = WindowsDir(); err != nil {
			return nil, nil, err
		}
	}
	for name, v := range map[string]string{"NodeDir": b.NodeDir, "Home": b.Home, "Temp": b.Temp} {
		if v == "" {
			return nil, nil, fmt.Errorf("build environment: %s is required", name)
		}
	}
	e := NewEnv()
	e.Set("SystemRoot", sysroot)
	e.Set("windir", sysroot)
	e.Set("SystemDrive", filepath.VolumeName(sysroot))
	e.Set("ComSpec", filepath.Join(sysroot, "System32", "cmd.exe"))
	e.Set("PATHEXT", ".COM;.EXE;.BAT;.CMD")
	pathParts := []string{b.NodeDir}
	if b.PnpmDir != "" {
		pathParts = append(pathParts, b.PnpmDir)
	}
	pathParts = append(pathParts, b.ExtraPath...)
	pathParts = append(pathParts, filepath.Join(sysroot, "System32"), sysroot, filepath.Join(sysroot, "System32", "Wbem"))
	e.Set("PATH", strings.Join(pathParts, ";"))
	e.Set("USERPROFILE", b.Home)
	setIf(e, "APPDATA", b.AppData)
	setIf(e, "LOCALAPPDATA", b.LocalAppData)
	e.Set("TEMP", b.Temp)
	e.Set("TMP", b.Temp)
	setIf(e, "PNPM_HOME", b.PnpmHome)
	setIf(e, "PNPM_CONFIG_STORE_DIR", b.PnpmStore)
	setIf(e, "PNPM_CONFIG_CACHE_DIR", b.PnpmCache)
	setIf(e, "PNPM_CONFIG_STATE_DIR", b.PnpmState)
	setIf(e, "npm_config_cache", b.NpmCache)
	setIf(e, EnvStorage, b.Storage)
	e.Set("PNPM_CONFIG_UPDATE_NOTIFIER", "false")
	// pnpm 11+ fails a frozen install when a dependency has a build script
	// the project never approved (ERR_PNPM_IGNORED_BUILDS), which breaks
	// most projects made with older pnpm (esbuild in every Vite app). Skip
	// those scripts with a warning instead, as pnpm 10 did; projects that
	// approve builds (allowBuilds / onlyBuiltDependencies) still run them.
	// A site variable can turn the check back on.
	e.Set("PNPM_CONFIG_STRICT_DEP_BUILDS", "false")
	e.Set("npm_config_update_notifier", "false")
	e.Set("npm_config_fund", "false")
	e.Set("NEXT_TELEMETRY_DISABLED", "1")
	e.Set("TURBO_TELEMETRY_DISABLED", "1")
	e.Set("DO_NOT_TRACK", "1")

	keys := make([]string, 0, len(siteVars))
	for k := range siteVars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := siteVars[k]
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return nil, nil, fmt.Errorf("build environment: invalid site variable %q", k)
		}
		if IsReservedEnv(k) {
			ignored = append(ignored, k)
			continue
		}
		e.Set(k, v)
	}
	return e, ignored, nil
}

func setIf(e *Env, k, v string) {
	if v != "" {
		e.Set(k, v)
	}
}

func hasKey(env []string, key string) bool {
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

func isAbs(p string) bool { return filepath.IsAbs(p) }
