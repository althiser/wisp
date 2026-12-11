package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The pinned Redis build (spike S10): the redis-windows community build of
// Redis 8.10.3, msys2 flavour (not the -with-Service zip). The checksum is
// pinned here, not read from the release, so a replaced asset cannot pass.
const (
	RedisVersion = "8.10.3"
	// RedisSHA256 is the SHA-256 of RedisAsset (GitHub's asset digest,
	// verified locally in spike S10).
	RedisSHA256 = "af16df340525b431e9ec8dabfd625d5e7a233f82805b5418819904ea909c447f"
	RedisAsset  = "Redis-" + RedisVersion + "-Windows-x64-msys2.zip"
	// DefaultRedisURL is the release download folder of RedisVersion.
	DefaultRedisURL = "https://github.com/redis-windows/redis-windows/releases/download/" + RedisVersion
	// RedisZipBytes is the asset's size, for progress when the server sends
	// no length.
	RedisZipBytes = 14036243
)

// redisTools are the programs that must be in an install. redis-check-aof
// repairs an AOF that a crash truncated beyond what the server accepts.
var redisTools = []string{"redis-server.exe", "redis-cli.exe", "redis-check-aof.exe"}

// redisKeep reports whether a file of the release zip is kept: the programs
// above, the msys2 runtime DLLs they load, and the README (which names the
// build's source). Benchmark, sentinel, sample configs and start.bat go.
func redisKeep(name string) bool {
	l := strings.ToLower(name)
	for _, t := range redisTools {
		if l == t {
			return true
		}
	}
	return l == "readme.md" || strings.HasPrefix(l, "msys-") && strings.HasSuffix(l, ".dll")
}

// Redis is an installed Redis build.
type Redis struct {
	Version string
	Dir     string // tools\redis\<version>: redis-server.exe, redis-cli.exe, msys-*.dll
	Server  string // Dir\redis-server.exe
	CLI     string // Dir\redis-cli.exe
}

// RedisDir is where RedisVersion is installed (tools\redis\<version>).
func (m *Manager) RedisDir(version string) string {
	return m.layout.RedisDir(version)
}

// InstalledRedis returns the installed pinned build, if present and
// complete.
func (m *Manager) InstalledRedis() (Redis, bool) {
	dir := m.RedisDir(RedisVersion)
	mk, ok := readMarker(dir)
	if !ok || mk.Tool != "redis" || mk.Version != RedisVersion {
		return Redis{}, false
	}
	for _, t := range append(redisTools, "msys-2.0.dll") {
		if _, err := os.Stat(filepath.Join(dir, t)); err != nil {
			return Redis{}, false
		}
	}
	return Redis{Version: RedisVersion, Dir: dir, Server: filepath.Join(dir, "redis-server.exe"), CLI: filepath.Join(dir, "redis-cli.exe")}, true
}

// EnsureRedis installs the pinned Redis build into tools\redis\<version> if
// it is not there yet: download the zip from DefaultRedisURL, check it
// against RedisSHA256, unpack into staging (dropping the zip's top folder
// and the files NextServer does not use) and rename into place. Concurrent
// callers share one download. Options.RedisURL and Options.RedisSHA256
// replace the pinned source (tests serve their own).
func (m *Manager) EnsureRedis(ctx context.Context, progress ProgressFunc) (Redis, error) {
	return m.EnsureRedisFrom(ctx, m.redisURL, m.redisSHA, progress)
}

// EnsureRedisFrom is EnsureRedis with the download folder and expected
// checksum given.
func (m *Manager) EnsureRedisFrom(ctx context.Context, baseURL, sha string, progress ProgressFunc) (Redis, error) {
	if r, ok := m.InstalledRedis(); ok {
		return r, nil
	}
	baseURL = strings.TrimRight(baseURL, "/")
	sha = strings.ToLower(sha)
	err := m.do(ctx, "redis@"+RedisVersion, progress, func(report ProgressFunc) error {
		if _, ok := m.InstalledRedis(); ok {
			return nil
		}
		return m.installRedis(ctx, baseURL, sha, report)
	})
	if err != nil {
		return Redis{}, fmt.Errorf("install Redis %s: %w", RedisVersion, err)
	}
	r, ok := m.InstalledRedis()
	if !ok {
		return Redis{}, fmt.Errorf("install Redis %s: not present after install", RedisVersion)
	}
	return r, nil
}

func (m *Manager) installRedis(ctx context.Context, baseURL, sha string, report ProgressFunc) error {
	url := baseURL + "/" + RedisAsset
	p := Progress{Tool: "redis", Version: RedisVersion}
	staging, err := m.newStaging("redis-" + RedisVersion)
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	zipPath := filepath.Join(staging, RedisAsset)
	h := sha256.New()
	if err := m.download(ctx, url, zipPath, h, func(pp Progress) {
		if pp.Phase == PhaseDownload && pp.Total <= 0 {
			pp.Total = RedisZipBytes
		}
		report(pp)
	}, p); err != nil {
		return err
	}
	p.Phase = PhaseVerify
	report(p)
	got := hex.EncodeToString(h.Sum(nil))
	if got != sha {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", RedisAsset, got, sha)
	}
	p.Phase = PhaseUnpack
	report(p)
	mk := marker{Tool: "redis", Version: RedisVersion, Source: url, Digest: "sha256:" + got, InstalledAt: time.Now().UTC()}
	if err := install(staging, m.RedisDir(RedisVersion), mk, func(dir string) error {
		if err := unzipStrip(zipPath, dir); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.IsDir() || !redisKeep(e.Name()) {
				if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
					return err
				}
			}
		}
		for _, t := range append(redisTools, "msys-2.0.dll") {
			if _, err := os.Stat(filepath.Join(dir, t)); err != nil {
				return fmt.Errorf("%s has no %s", RedisAsset, t)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	p.Phase = PhaseDone
	report(p)
	m.log.Info("installed Redis", "version", RedisVersion, "dir", m.RedisDir(RedisVersion))
	return nil
}
