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

// The pinned PostgreSQL build (SPEC section 9, spike S2): theseus-rs
// postgresql-binaries, Windows x64. The checksum is pinned here rather than
// read from the release's .sha256 asset, so a replaced release asset cannot
// pass verification.
const (
	PostgresVersion = "18.7.0"
	// PostgresSHA256 is the SHA-256 of PostgresAsset (verified in spike S2
	// against the release's own .sha256 file).
	PostgresSHA256 = "64948bd862b2f9c253067d3476e971b8b31291376fb004c5c7d5d016509401f7"
	PostgresAsset  = "postgresql-" + PostgresVersion + "-x86_64-pc-windows-msvc.zip"
	// PostgresReleasesURL is theseus-rs's release download folder; a
	// version's assets are under PostgresReleasesURL/<version>.
	PostgresReleasesURL = "https://github.com/theseus-rs/postgresql-binaries/releases/download"
	// DefaultPostgresURL is the release download folder of PostgresVersion.
	DefaultPostgresURL = PostgresReleasesURL + "/" + PostgresVersion
	// PostgresZipBytes is the asset's size, for progress when the server
	// sends no length.
	PostgresZipBytes = 49797717
	// PostgresMajor is the managed (default) server's major version.
	PostgresMajor = 18
)

// PostgresBuild is one pinned theseus-rs build of a PostgreSQL major
// version (SPEC section 22). SHA256 and Size are GitHub's asset digest and
// size, checked against spike S11's own downloads for 18, 17 and 16.
type PostgresBuild struct {
	Major   int
	Version string
	SHA256  string
	Size    int64
}

// Asset is the build's zip name.
func (b PostgresBuild) Asset() string {
	return "postgresql-" + b.Version + "-x86_64-pc-windows-msvc.zip"
}

// PostgresBuilds are the versions NextServer can install, newest first. The
// default server is PostgresMajor; the others are installed on request.
var PostgresBuilds = []PostgresBuild{
	{Major: 18, Version: PostgresVersion, SHA256: PostgresSHA256, Size: PostgresZipBytes},
	{Major: 17, Version: "17.12.0", SHA256: "e45909100dd4d7309981054d5625e70612150999d106741d1c01a5443be918bf", Size: 49403508},
	{Major: 16, Version: "16.16.0", SHA256: "9bd12299e754ff546cc4ceafb284c39fc65722cb1d930ded114077517a6ed855", Size: 48747996},
	{Major: 15, Version: "15.20.0", SHA256: "d60356c5d111a953a0b69d98e2f009a987323ec1dca6b0bde77488fb32202f1f", Size: 83461667},
}

// PostgresBuildFor returns the pinned build of a major version.
func PostgresBuildFor(major int) (PostgresBuild, bool) {
	for _, b := range PostgresBuilds {
		if b.Major == major {
			return b, true
		}
	}
	return PostgresBuild{}, false
}

// postgresTools are the programs NextServer runs from the build's bin\.
var postgresTools = []string{"postgres.exe", "initdb.exe", "pg_ctl.exe", "psql.exe", "pg_isready.exe", "pg_dump.exe", "pg_restore.exe"}

// Postgres is an installed PostgreSQL build.
type Postgres struct {
	Version string
	Dir     string // tools\postgres\<version>
	Bin     string // Dir\bin: postgres.exe, initdb.exe, pg_ctl.exe, psql.exe, ...
}

// Major is the build's major version (0 if Version is not a version).
func (p Postgres) Major() int {
	v, _, _ := strings.Cut(p.Version, ".")
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// Exe returns the path of a program in Bin ("psql" or "psql.exe").
func (p Postgres) Exe(name string) string {
	if !strings.HasSuffix(name, ".exe") {
		name += ".exe"
	}
	return filepath.Join(p.Bin, name)
}

// InstalledPostgres returns the installed pinned build, if present and
// complete.
func (m *Manager) InstalledPostgres() (Postgres, bool) {
	return m.InstalledPostgresMajor(PostgresMajor)
}

// InstalledPostgresMajor returns the installed pinned build of a major
// version, if present and complete.
func (m *Manager) InstalledPostgresMajor(major int) (Postgres, bool) {
	b, ok := PostgresBuildFor(major)
	if !ok {
		return Postgres{}, false
	}
	dir := m.layout.PostgresDir(b.Version)
	mk, ok := readMarker(dir)
	if !ok || mk.Tool != "postgres" || mk.Version != b.Version {
		return Postgres{}, false
	}
	p := Postgres{Version: b.Version, Dir: dir, Bin: filepath.Join(dir, "bin")}
	for _, t := range postgresTools {
		if _, err := os.Stat(p.Exe(t)); err != nil {
			return Postgres{}, false
		}
	}
	return p, true
}

// EnsurePostgres installs the pinned PostgreSQL build into
// tools\postgres\<version> if it is not there yet: download the zip, check
// it against the pinned SHA-256, unpack into staging (dropping the zip's top
// folder) and rename into place. Concurrent callers share one download.
func (m *Manager) EnsurePostgres(ctx context.Context, progress ProgressFunc) (Postgres, error) {
	return m.EnsurePostgresMajor(ctx, PostgresMajor, progress)
}

// EnsurePostgresMajor is EnsurePostgres for any major version in
// PostgresBuilds.
func (m *Manager) EnsurePostgresMajor(ctx context.Context, major int, progress ProgressFunc) (Postgres, error) {
	b, ok := PostgresBuildFor(major)
	if !ok {
		return Postgres{}, fmt.Errorf("PostgreSQL %d is not available", major)
	}
	if p, ok := m.InstalledPostgresMajor(major); ok {
		return p, nil
	}
	url, sha := PostgresReleasesURL+"/"+b.Version, b.SHA256
	if major == PostgresMajor {
		url, sha = m.postgresURL, m.postgresSHA
	}
	err := m.do(ctx, "postgres@"+b.Version, progress, func(report ProgressFunc) error {
		if _, ok := m.InstalledPostgresMajor(major); ok {
			return nil
		}
		return m.installPostgres(ctx, b, url, sha, report)
	})
	if err != nil {
		return Postgres{}, fmt.Errorf("install PostgreSQL %s: %w", b.Version, err)
	}
	p, ok := m.InstalledPostgresMajor(major)
	if !ok {
		return Postgres{}, fmt.Errorf("install PostgreSQL %s: not present after install", b.Version)
	}
	return p, nil
}

func (m *Manager) installPostgres(ctx context.Context, b PostgresBuild, baseURL, sha string, report ProgressFunc) error {
	url := baseURL + "/" + b.Asset()
	p := Progress{Tool: "postgres", Version: b.Version}
	staging, err := m.newStaging("postgres-" + b.Version)
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	zipPath := filepath.Join(staging, b.Asset())
	h := sha256.New()
	if err := m.download(ctx, url, zipPath, h, func(pp Progress) {
		if pp.Phase == PhaseDownload && pp.Total <= 0 {
			pp.Total = b.Size
		}
		report(pp)
	}, p); err != nil {
		return err
	}
	p.Phase = PhaseVerify
	report(p)
	got := hex.EncodeToString(h.Sum(nil))
	if got != sha {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", b.Asset(), got, sha)
	}
	p.Phase = PhaseUnpack
	report(p)
	mk := marker{Tool: "postgres", Version: b.Version, Source: url, Digest: "sha256:" + got, InstalledAt: time.Now().UTC()}
	if err := install(staging, m.layout.PostgresDir(b.Version), mk, func(dir string) error {
		if err := unzipStrip(zipPath, dir); err != nil {
			return err
		}
		for _, t := range postgresTools {
			if _, err := os.Stat(filepath.Join(dir, "bin", t)); err != nil {
				return fmt.Errorf("%s has no bin\\%s", b.Asset(), t)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	p.Phase = PhaseDone
	report(p)
	m.log.Info("installed PostgreSQL", "version", b.Version, "dir", m.layout.PostgresDir(b.Version))
	return nil
}

// Download fetches url into path, checking it against sha (lower-case
// hex) and reporting progress as tool@version. A mismatch removes the file.
// Extension packs (package postgres) use it.
func (m *Manager) Download(ctx context.Context, url, path, sha string, size int64, tool, version string, progress ProgressFunc) error {
	if progress == nil {
		progress = func(Progress) {}
	}
	h := sha256.New()
	p := Progress{Tool: tool, Version: version}
	if err := m.download(ctx, url, path, h, func(pp Progress) {
		if pp.Phase == PhaseDownload && pp.Total <= 0 {
			pp.Total = size
		}
		progress(pp)
	}, p); err != nil {
		os.Remove(path)
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != strings.ToLower(sha) {
		os.Remove(path)
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", filepath.Base(path), got, sha)
	}
	return nil
}
