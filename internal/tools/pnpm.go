package tools

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PackageManager says how a project installs its dependencies.
type PackageManager struct {
	Name    string // "pnpm" or "npm"
	Version string // pnpm version to install ("" for npm: the one bundled with Node)
	Source  string // "packageManager", "pnpm-lock.yaml", "default" or "no lockfile"
}

// Pnpm is an installed standalone pnpm.
type Pnpm struct {
	Version string
	Dir     string // folder holding pnpm.exe (put on PATH)
	Exe     string
}

// DetectPackageManager inspects projectDir (SPEC section 4): pnpm if
// pnpm-lock.yaml exists or packageManager names pnpm, otherwise npm. The
// pnpm version comes from packageManager ("pnpm@12.18.0+sha512..."), else
// DefaultPnpmVersion. The corepack hash suffix is ignored: it covers the
// JavaScript "pnpm" package, not the standalone exe NextServer installs,
// which is verified against the registry's integrity value instead.
func DetectPackageManager(projectDir string) (PackageManager, error) {
	b, err := os.ReadFile(filepath.Join(projectDir, "package.json"))
	if err != nil {
		b = nil
	}
	_, lockErr := os.Stat(filepath.Join(projectDir, "pnpm-lock.yaml"))
	return PackageManagerFrom(b, lockErr == nil)
}

// PackageManagerFrom is DetectPackageManager for a project whose
// package.json content is pkgJSON (nil when it has none or it can't be
// read) and which has a pnpm-lock.yaml when hasLock is true.
func PackageManagerFrom(pkgJSON []byte, hasLock bool) (PackageManager, error) {
	var pkg struct {
		PackageManager string `json:"packageManager"`
	}
	if pkgJSON != nil {
		if err := json.Unmarshal(pkgJSON, &pkg); err != nil {
			return PackageManager{}, fmt.Errorf("read package.json: %w", err)
		}
	}
	name, ver, _ := strings.Cut(strings.TrimSpace(pkg.PackageManager), "@")
	ver, _, _ = strings.Cut(ver, "+")
	switch {
	case name == "pnpm":
		if _, err := parseVersion(ver); err != nil {
			return PackageManager{}, fmt.Errorf("packageManager %q: pnpm version must be exact: %w", pkg.PackageManager, err)
		}
		return PackageManager{Name: "pnpm", Version: ver, Source: "packageManager"}, nil
	case hasLock:
		return PackageManager{Name: "pnpm", Version: DefaultPnpmVersion, Source: "pnpm-lock.yaml"}, nil
	case name == "npm":
		return PackageManager{Name: "npm", Source: "packageManager"}, nil
	case name != "":
		return PackageManager{}, fmt.Errorf("packageManager %q is not supported (pnpm and npm only)", pkg.PackageManager)
	default:
		return PackageManager{Name: "npm", Source: "no lockfile"}, nil
	}
}

// How pnpm is packaged for Windows x64, read from the registry tarballs on
// 2026-11-14 at 9.15.9, 10.34.9, 11.0.0, 11.10.0, 11.28.12, 12.0.0 and
// 12.21.0. "@pnpm/exe" is the package whose install script places the
// platform binary into its own folder:
//
//	major  pnpm.exe comes from     what pnpm.exe needs beside it
//	9.x    @pnpm/win-x64           nothing; @pnpm/exe holds only shims
//	10.x   @pnpm/win-x64           nothing; @pnpm/exe holds only shims
//	11.x   @pnpm/win-x64           @pnpm/exe's dist/ (pnpm.mjs, worker.js,
//	                               node_modules, ...): pnpm.exe is a Node
//	                               single-executable that loads
//	                               dist/pnpm.mjs from its own folder
//	12.x   @pnpm/exe.win32-x64     nothing to start (native exe); @pnpm/exe
//	                               holds dist/ (node-gyp) and JS wrappers
//
// Each platform package holds only pnpm.exe plus package.json, licence and
// readme files. @pnpm/exe 11.x also depends on @reflink/reflink, which is
// not installed: pnpm only loads it for packageImportMethod "clone", which
// "auto" never picks on Windows.
//
// So for every version the installer does what @pnpm/exe's own install
// script does: unpack the whole @pnpm/exe package, then add pnpm.exe from
// the Windows x64 package that @pnpm/exe names in optionalDependencies.
// Nothing depends on the major version. If a platform package ever ships
// more than pnpm.exe the install fails, and the deployer runs
// pnpm --version after every install, so a layout change fails loudly.
const pnpmMainPackage = "@pnpm/exe"

// pnpmWinX64Packages are the names @pnpm/exe has used for its Windows x64
// binary package.
var pnpmWinX64Packages = []string{"@pnpm/exe.win32-x64", "@pnpm/win-x64"}

// pnpmLayout is recorded in the marker of a pnpm folder installed as above.
// Folders from older installers (pnpm.exe only) lack it and are replaced.
const pnpmLayout = 2

// pnpmPlatformPackage picks the Windows x64 package from @pnpm/exe's
// optionalDependencies; it must have the same version.
func pnpmPlatformPackage(main pkgMeta) (string, error) {
	for _, name := range pnpmWinX64Packages {
		if ver, ok := main.OptionalDependencies[name]; ok {
			if ver != main.Version {
				return "", fmt.Errorf("%s@%s wants %s@%s, expected the same version", main.Name, main.Version, name, ver)
			}
			return name, nil
		}
	}
	return "", fmt.Errorf("%s@%s names no Windows x64 package (looked for %s)", main.Name, main.Version, strings.Join(pnpmWinX64Packages, ", "))
}

// InstalledPnpm returns the installed pnpm version, if present.
func (m *Manager) InstalledPnpm(version string) (Pnpm, bool) {
	v, err := parseVersion(version)
	if err != nil {
		return Pnpm{}, false
	}
	dir := m.layout.PnpmDir(v.String())
	if mk, ok := readMarker(dir); !ok || mk.Layout != pnpmLayout {
		return Pnpm{}, false
	}
	exe := filepath.Join(dir, "pnpm.exe")
	if _, err := os.Stat(exe); err != nil {
		return Pnpm{}, false
	}
	return Pnpm{Version: v.String(), Dir: dir, Exe: exe}, true
}

// EnsurePnpm installs the standalone pnpm of version (exact, e.g.
// "12.18.0") into tools/pnpm from the npm registry (see pnpmMainPackage),
// verifying each tarball against the registry's sha512 integrity value. A
// folder left by an older installer is replaced. Concurrent callers share
// one download.
func (m *Manager) EnsurePnpm(ctx context.Context, version string, progress ProgressFunc) (Pnpm, error) {
	v, err := parseVersion(version)
	if err != nil {
		return Pnpm{}, fmt.Errorf("pnpm version %q: %w", version, err)
	}
	if p, ok := m.InstalledPnpm(v.String()); ok {
		return p, nil
	}
	err = m.do(ctx, "pnpm@"+v.String(), progress, func(report ProgressFunc) error {
		if _, ok := m.InstalledPnpm(v.String()); ok {
			return nil
		}
		return m.installPnpm(ctx, v, report)
	})
	if err != nil {
		return Pnpm{}, fmt.Errorf("install pnpm %s: %w", v, err)
	}
	p, ok := m.InstalledPnpm(v.String())
	if !ok {
		return Pnpm{}, fmt.Errorf("install pnpm %s: not present after install", v)
	}
	return p, nil
}

// RemovePnpm deletes an installed pnpm version (used when it does not run),
// so the next EnsurePnpm installs it again.
func (m *Manager) RemovePnpm(version string) error {
	v, err := parseVersion(version)
	if err != nil {
		return fmt.Errorf("pnpm version %q: %w", version, err)
	}
	return m.removeToolDir(m.layout.PnpmDir(v.String()))
}

// pkgMeta is the registry's document for one package version.
type pkgMeta struct {
	Name                 string            `json:"name"`
	Version              string            `json:"version"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
	Dist                 struct {
		Tarball   string `json:"tarball"`
		Integrity string `json:"integrity"`
	} `json:"dist"`
}

// lookup fetches pkg@v from the registry and checks its tarball's origin and
// integrity value. It returns the sha512 digest the tarball must have.
func (m *Manager) lookup(ctx context.Context, pkg string, v version) (pkgMeta, []byte, error) {
	metaURL := m.registry + "/" + strings.Replace(pkg, "/", "%2f", 1) + "/" + v.String()
	var meta pkgMeta
	if err := m.getJSON(ctx, metaURL, "application/json", 8<<20, &meta); err != nil {
		return meta, nil, fmt.Errorf("look up %s@%s: %w", pkg, v, err)
	}
	if meta.Name != pkg || meta.Version != v.String() {
		return meta, nil, fmt.Errorf("registry returned %s@%s for %s@%s", meta.Name, meta.Version, pkg, v)
	}
	want, err := sha512Integrity(meta.Dist.Integrity)
	if err != nil {
		return meta, nil, fmt.Errorf("%s@%s: %w", pkg, v, err)
	}
	if err := sameOrigin(m.registry, meta.Dist.Tarball); err != nil {
		return meta, nil, fmt.Errorf("%s@%s: %w", pkg, v, err)
	}
	return meta, want, nil
}

// fetchTarball downloads meta's tarball to path and verifies it.
func (m *Manager) fetchTarball(ctx context.Context, meta pkgMeta, want []byte, path string, report ProgressFunc, p Progress) error {
	h := sha512.New()
	if err := m.download(ctx, meta.Dist.Tarball, path, h, report, p); err != nil {
		return err
	}
	p.Phase = PhaseVerify
	report(p)
	if got := h.Sum(nil); string(got) != string(want) {
		return fmt.Errorf("integrity mismatch for %s: got sha512-%s, registry says %s",
			meta.Dist.Tarball, base64.StdEncoding.EncodeToString(got), meta.Dist.Integrity)
	}
	return nil
}

func (m *Manager) installPnpm(ctx context.Context, v version, report ProgressFunc) error {
	main, mainSum, err := m.lookup(ctx, pnpmMainPackage, v)
	if err != nil {
		return err
	}
	plat, err := pnpmPlatformPackage(main)
	if err != nil {
		return err
	}
	platMeta, platSum, err := m.lookup(ctx, plat, v)
	if err != nil {
		return err
	}

	p := Progress{Tool: "pnpm", Version: v.String()}
	staging, err := m.newStaging("pnpm-" + v.String())
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	// The binary first: it is by far the larger download.
	platTgz := filepath.Join(staging, "platform.tgz")
	if err := m.fetchTarball(ctx, platMeta, platSum, platTgz, report, p); err != nil {
		return err
	}
	mainTgz := filepath.Join(staging, "main.tgz")
	if err := m.fetchTarball(ctx, main, mainSum, mainTgz, report, p); err != nil {
		return err
	}
	p.Phase = PhaseUnpack
	report(p)
	final := m.layout.PnpmDir(v.String())
	// A folder from an older installer, or one that did not run: replace it.
	if err := m.removeToolDir(final); err != nil {
		return err
	}
	mk := marker{Tool: "pnpm", Version: v.String(), Source: platMeta.Dist.Tarball, Digest: platMeta.Dist.Integrity,
		Layout: pnpmLayout, InstalledAt: time.Now().UTC(),
		Packages: []markerPackage{
			{Name: main.Name + "@" + main.Version, Tarball: main.Dist.Tarball, Integrity: main.Dist.Integrity},
			{Name: platMeta.Name + "@" + platMeta.Version, Tarball: platMeta.Dist.Tarball, Integrity: platMeta.Dist.Integrity},
		}}
	if err := install(staging, final, mk, func(dir string) error {
		return assemblePnpm(dir, filepath.Join(staging, "platform"), mainTgz, platTgz, plat, v)
	}); err != nil {
		return err
	}
	p.Phase = PhaseDone
	report(p)
	m.log.Info("installed pnpm", "version", v.String(), "package", plat, "dir", final)
	return nil
}

// assemblePnpm builds a pnpm folder in dir: the whole @pnpm/exe package plus
// pnpm.exe from the platform package plat (unpacked into platDir first).
func assemblePnpm(dir, platDir, mainTgz, platTgz, plat string, v version) error {
	if err := untgzPackage(mainTgz, dir); err != nil {
		return fmt.Errorf("unpack %s@%s: %w", pnpmMainPackage, v, err)
	}
	if err := untgzPackage(platTgz, platDir); err != nil {
		return fmt.Errorf("unpack %s@%s: %w", plat, v, err)
	}
	var extra []string
	err := filepath.WalkDir(platDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(platDir, path)
		if !strings.EqualFold(rel, "pnpm.exe") && !packageMetadataFile(rel) {
			extra = append(extra, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(extra) > 0 {
		return fmt.Errorf("%s@%s ships files besides pnpm.exe (%s); NextServer does not know this pnpm layout", plat, v, strings.Join(extra, ", "))
	}
	exe := filepath.Join(dir, "pnpm.exe")
	if _, err := os.Lstat(exe); err == nil {
		return fmt.Errorf("%s@%s already contains pnpm.exe; NextServer does not know this pnpm layout", pnpmMainPackage, v)
	}
	if err := os.Rename(filepath.Join(platDir, "pnpm.exe"), exe); err != nil {
		return fmt.Errorf("%s@%s has no pnpm.exe", plat, v)
	}
	// "pnpm" without an extension is a placeholder that @pnpm/exe's install
	// script replaces with the binary. Do the same, so a shell that finds
	// "pnpm" first runs pnpm and not a text file.
	placeholder := filepath.Join(dir, "pnpm")
	if fi, err := os.Lstat(placeholder); err == nil && fi.Mode().IsRegular() {
		if err := os.Remove(placeholder); err != nil {
			return err
		}
		if err := os.Link(exe, placeholder); err != nil {
			return fmt.Errorf("link %s: %w", placeholder, err)
		}
	}
	return nil
}

// packageMetadataFile reports whether rel (relative to a package root) is
// package metadata rather than something a program could load.
func packageMetadataFile(rel string) bool {
	if strings.ContainsAny(rel, `\/`) {
		return false
	}
	low := strings.ToLower(rel)
	return low == "package.json" || low == ".npmignore" || low == ".gitignore" ||
		strings.HasSuffix(low, ".md") || strings.HasPrefix(low, "license")
}

// sha512Integrity extracts the sha512 digest from an SRI string, which may
// list several algorithms separated by spaces.
func sha512Integrity(sri string) ([]byte, error) {
	for _, part := range strings.Fields(sri) {
		if b64, ok := strings.CutPrefix(part, "sha512-"); ok {
			b64, _, _ = strings.Cut(b64, "?")
			d, err := base64.StdEncoding.DecodeString(b64)
			if err != nil || len(d) != sha512.Size {
				return nil, fmt.Errorf("bad sha512 integrity %q", part)
			}
			return d, nil
		}
	}
	return nil, fmt.Errorf("no sha512 integrity value (got %q)", sri)
}

// sameOrigin requires the tarball to come from the registry's own origin.
func sameOrigin(registry, tarball string) error {
	r, err1 := url.Parse(registry)
	t, err2 := url.Parse(tarball)
	if err1 != nil || err2 != nil || t.Scheme != r.Scheme || !strings.EqualFold(t.Host, r.Host) {
		return fmt.Errorf("tarball URL %q is not on the registry %q", tarball, registry)
	}
	return nil
}
