package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The pinned cloudflared build (SPEC section 10, spike S4): the
// cloudflared-windows-amd64.exe asset of the GitHub release. The checksum
// is pinned here (it matched both the release notes and GitHub's asset
// digest in spike S4), so a replaced release asset cannot pass.
const (
	CloudflaredVersion = "2026.11.0"
	// CloudflaredSHA256 is the SHA-256 of CloudflaredAsset.
	CloudflaredSHA256 = "d5c1d82031da6253dcdcff64c944cd0fe063016edeb2e4fd088075fc9bd52d0a"
	CloudflaredAsset  = "cloudflared-windows-amd64.exe"
	// DefaultCloudflaredURL is the release download folder of
	// CloudflaredVersion.
	DefaultCloudflaredURL = "https://github.com/cloudflare/cloudflared/releases/download/" + CloudflaredVersion
	// CloudflaredBytes is the asset's size, for progress when the server
	// sends no length.
	CloudflaredBytes = 55397592
	// cloudflaredExe is the installed file name.
	cloudflaredExe = "cloudflared.exe"
)

// Cloudflared is an installed cloudflared build.
type Cloudflared struct {
	Version string
	Dir     string // tools\cloudflared\<version>
	Exe     string // Dir\cloudflared.exe
}

// InstalledCloudflared returns the installed build of version ("" means
// the pinned one), if present and complete.
func (m *Manager) InstalledCloudflared(version string) (Cloudflared, bool) {
	if version == "" {
		version = CloudflaredVersion
	}
	dir := m.layout.CloudflaredDir(version)
	mk, ok := readMarker(dir)
	if !ok || mk.Tool != "cloudflared" || mk.Version != version {
		return Cloudflared{}, false
	}
	c := Cloudflared{Version: version, Dir: dir, Exe: filepath.Join(dir, cloudflaredExe)}
	if fi, err := os.Stat(c.Exe); err != nil || fi.IsDir() {
		return Cloudflared{}, false
	}
	return c, true
}

// EnsureCloudflared installs the pinned cloudflared build into
// tools\cloudflared\<version> if it is not there yet: download the exe,
// check it against the pinned SHA-256 and rename it into place.
// Concurrent callers share one download.
func (m *Manager) EnsureCloudflared(ctx context.Context, progress ProgressFunc) (Cloudflared, error) {
	if c, ok := m.InstalledCloudflared(""); ok {
		return c, nil
	}
	err := m.do(ctx, "cloudflared@"+CloudflaredVersion, progress, func(report ProgressFunc) error {
		if _, ok := m.InstalledCloudflared(""); ok {
			return nil
		}
		return m.installCloudflared(ctx, report)
	})
	if err != nil {
		return Cloudflared{}, fmt.Errorf("install cloudflared %s: %w", CloudflaredVersion, err)
	}
	c, ok := m.InstalledCloudflared("")
	if !ok {
		return Cloudflared{}, fmt.Errorf("install cloudflared %s: not present after install", CloudflaredVersion)
	}
	return c, nil
}

// RemoveCloudflared deletes an installed cloudflared version (an older one
// after an update). Removing the pinned version or a missing one is
// allowed.
func (m *Manager) RemoveCloudflared(version string) error {
	if version == "" {
		return nil
	}
	return m.removeToolDir(m.layout.CloudflaredDir(version))
}

func (m *Manager) installCloudflared(ctx context.Context, report ProgressFunc) error {
	url := m.cloudflaredURL + "/" + CloudflaredAsset
	p := Progress{Tool: "cloudflared", Version: CloudflaredVersion}
	staging, err := m.newStaging("cloudflared-" + CloudflaredVersion)
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	exePath := filepath.Join(staging, CloudflaredAsset)
	h := sha256.New()
	if err := m.download(ctx, url, exePath, h, func(pp Progress) {
		if pp.Phase == PhaseDownload && pp.Total <= 0 {
			pp.Total = CloudflaredBytes
		}
		report(pp)
	}, p); err != nil {
		return err
	}
	p.Phase = PhaseVerify
	report(p)
	got := hex.EncodeToString(h.Sum(nil))
	if got != m.cloudflaredSHA {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", CloudflaredAsset, got, m.cloudflaredSHA)
	}
	p.Phase = PhaseUnpack
	report(p)
	mk := marker{Tool: "cloudflared", Version: CloudflaredVersion, Source: url, Digest: "sha256:" + got, InstalledAt: time.Now().UTC()}
	if err := install(staging, m.layout.CloudflaredDir(CloudflaredVersion), mk, func(dir string) error {
		return os.Rename(exePath, filepath.Join(dir, cloudflaredExe))
	}); err != nil {
		return err
	}
	p.Phase = PhaseDone
	report(p)
	m.log.Info("installed cloudflared", "version", CloudflaredVersion, "dir", m.layout.CloudflaredDir(CloudflaredVersion))
	return nil
}
