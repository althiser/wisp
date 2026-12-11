//go:build windows

package postgres

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"nextserver/internal/tools"
)

// Automatic TimescaleDB version-matched restore + in-place upgrade.
//
// TimescaleDB's timescaledb.dll is a version-dispatching loader: it loads
// timescaledb-<version>.dll per database. When a dump or remote server uses
// a different TimescaleDB version (e.g. 2.27.2) than this server's pack
// (2.32.1), NextServer downloads ONLY the versioned DLLs and install SQL
// for that source version from the official timescale/timescaledb GitHub
// release (verified against GitHub's SHA-256 digest), restores into
// CREATE EXTENSION timescaledb VERSION '<source>', runs
// timescaledb_post_restore(), and upgrades in place with
// ALTER EXTENSION timescaledb UPDATE TO '<target>'.
// No Postgres restart and no temporary Postgres server are needed.

var (
	reSemverStrict   = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	reTimescaleVerIn = regexp.MustCompile(`\b(2\.[0-9]+\.[0-9]+)\b`)
)

// ParseTimescaleMetadataVersion extracts the TimescaleDB version from the
// SQL output of `pg_restore -n _timescaledb_catalog -t metadata --data-only -f -`.
func ParseTimescaleMetadataVersion(sqlOut string) string {
	inCopy := false
	fallback := ""
	for _, raw := range strings.Split(strings.ReplaceAll(sqlOut, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(strings.ToUpper(line), "COPY _TIMESCALEDB_CATALOG.METADATA") ||
			strings.HasPrefix(strings.ToUpper(line), `COPY "_TIMESCALEDB_CATALOG"."METADATA"`) {
			inCopy = true
			continue
		}
		if inCopy {
			if line == `\.` {
				inCopy = false
				continue
			}
			fields := strings.Split(raw, "\t")
			if len(fields) >= 2 {
				key := strings.ToLower(strings.TrimSpace(fields[0]))
				val := strings.TrimSpace(fields[1])
				if reSemverStrict.MatchString(val) {
					if key == "timescaledb_version" || key == "update_version" {
						return val
					}
					if strings.Contains(key, "version") && fallback == "" {
						fallback = val
					}
				}
				if m := reTimescaleVerIn.FindStringSubmatch(val); len(m) == 2 && strings.Contains(key, "version") && fallback == "" {
					fallback = m[1]
				}
			}
		}
	}
	return fallback
}

// detectDumpTimescaleVersion inspects a custom/tar/directory dump for its
// TimescaleDB version using `pg_restore -n _timescaledb_catalog -t metadata --data-only -f -`.
func (f *Manager) detectDumpTimescaleVersion(ctx context.Context, srv *server, effPath string, format DumpFormat) string {
	if format == FormatPlain {
		raw, err := os.ReadFile(effPath)
		if err != nil {
			return ""
		}
		return ParseTimescaleMetadataVersion(string(raw))
	}
	client, _, err := f.newestClient()
	if err != nil {
		return ""
	}
	res, err := srv.client.Run(ctx, client.Exe("pg_restore"),
		[]string{"-n", "_timescaledb_catalog", "-t", "metadata", "--data-only", "-f", "-", effPath},
		srv.env(client.Bin), "")
	if err != nil || res.Code != 0 {
		return ""
	}
	return ParseTimescaleMetadataVersion(res.Stdout)
}

// ParseTimescaleJobOwners extracts distinct owner role names from the SQL
// output of `pg_restore -t bgw_job --data-only -f -`.
// TimescaleDB stores bgw_job in _timescaledb_catalog (2.x) or
// _timescaledb_config (older) and validates that every bgw_job.owner exists
// in pg_roles during COPY even when pg_restore runs with --no-owner.
func ParseTimescaleJobOwners(sqlOut string) []string {
	inCopy := false
	ownerIdx := -1
	seen := map[string]bool{}
	var out []string
	for _, raw := range strings.Split(strings.ReplaceAll(sqlOut, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		upper := strings.ToUpper(line)
		if strings.HasPrefix(upper, "COPY _TIMESCALEDB_CATALOG.BGW_JOB") ||
			strings.HasPrefix(upper, `COPY "_TIMESCALEDB_CATALOG"."BGW_JOB"`) ||
			strings.HasPrefix(upper, "COPY _TIMESCALEDB_CONFIG.BGW_JOB") ||
			strings.HasPrefix(upper, `COPY "_TIMESCALEDB_CONFIG"."BGW_JOB"`) {
			ownerIdx = -1
			if l := strings.Index(line, "("); l >= 0 {
				if r := strings.Index(line[l+1:], ")"); r >= 0 {
					cols := strings.Split(line[l+1:l+1+r], ",")
					for i, c := range cols {
						if strings.EqualFold(strings.Trim(strings.TrimSpace(c), `"`), "owner") {
							ownerIdx = i
							break
						}
					}
				}
			}
			inCopy = ownerIdx >= 0
			continue
		}
		if inCopy {
			if line == `\.` {
				inCopy = false
				continue
			}
			fields := strings.Split(raw, "\t")
			if ownerIdx < len(fields) {
				owner := unquotePGRegrole(strings.TrimSpace(fields[ownerIdx]))
				if owner != "" && owner != `\N` && owner != "postgres" && !seen[owner] {
					seen[owner] = true
					out = append(out, owner)
				}
			}
		}
	}
	return out
}

// unquotePGRegrole strips the surrounding double quotes PostgreSQL's
// regroleout adds to mixed-case or special role names (e.g.
// `"MtgDeckManagerProdUser"` -> `MtgDeckManagerProdUser`).
func unquotePGRegrole(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return s
}

// detectDumpTimescaleJobOwners reads distinct bgw_job owner roles from file.
func (m *server) detectDumpTimescaleJobOwners(ctx context.Context, pg tools.Postgres, file string) []string {
	res, err := m.client.Run(ctx, pg.Exe("pg_restore"),
		[]string{"-t", "bgw_job", "--data-only", "-f", "-", file},
		m.env(pg.Bin), "")
	if err != nil || res.Code != 0 {
		return nil
	}
	return ParseTimescaleJobOwners(res.Stdout)
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name        string `json:"name"`
	DownloadURL string `json:"browser_download_url"`
	Digest      string `json:"digest"` // e.g. "sha256:..."
}

// findTimescaleReleaseAsset queries the official timescale/timescaledb
// GitHub release for version and returns the Windows zip asset for pgMajor,
// plus any other PG majors that DO have a Windows zip in that release.
func findTimescaleReleaseAsset(ctx context.Context, version string, pgMajor int) (asset ghAsset, otherMajors []int, found bool, err error) {
	if !reSemverStrict.MatchString(version) {
		return ghAsset{}, nil, false, fmt.Errorf("invalid TimescaleDB version %q", version)
	}
	apiURL := "https://api.github.com/repos/timescale/timescaledb/releases/tags/" + version
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return ghAsset{}, nil, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "NextServer")

	hc := &http.Client{Timeout: 20 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return ghAsset{}, nil, false, fmt.Errorf("check TimescaleDB %s release on GitHub: %w", version, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ghAsset{}, nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return ghAsset{}, nil, false, fmt.Errorf("GitHub returned %d for TimescaleDB %s", resp.StatusCode, version)
	}
	var rel ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return ghAsset{}, nil, false, err
	}
	wantName := fmt.Sprintf("timescaledb-postgresql-%d-windows-amd64.zip", pgMajor)
	reWinZip := regexp.MustCompile(`^timescaledb-postgresql-(\d+)-windows-amd64\.zip$`)
	for _, a := range rel.Assets {
		if strings.EqualFold(a.Name, wantName) {
			asset = a
			found = true
		} else if m := reWinZip.FindStringSubmatch(a.Name); len(m) == 2 {
			var maj int
			fmt.Sscanf(m[1], "%d", &maj)
			if maj > 0 {
				otherMajors = append(otherMajors, maj)
			}
		}
	}
	return asset, otherMajors, found, nil
}

// stageTimescaleVersion downloads the official TimescaleDB zip for sourceVer
// and pgMajor, verifies its SHA-256 digest when GitHub provides one, and
// copies ONLY the versioned DLLs (timescaledb-<ver>.dll, timescaledb-tsl-<ver>.dll)
// and install SQL (timescaledb--<ver>.sql) into the Postgres build directory
// alongside the server's installed version. Returns a cleanup function that
// removes only the newly added files.
func (f *Manager) stageTimescaleVersion(ctx context.Context, srv *server, sourceVer string) (cleanup func(), err error) {
	noop := func() {}
	pg, ok := srv.installed()
	if !ok {
		return noop, invalidState("PostgreSQL isn't installed.")
	}
	// If the versioned DLL and SQL are already present, nothing to download.
	wantDLL := filepath.Join(pg.Dir, "lib", "timescaledb-"+sourceVer+".dll")
	wantSQL := filepath.Join(pg.Dir, "share", "extension", "timescaledb--"+sourceVer+".sql")
	if fileExists(wantDLL) && fileExists(wantSQL) {
		return noop, nil
	}

	asset, otherMajors, found, err := findTimescaleReleaseAsset(ctx, sourceVer, srv.major)
	if err != nil {
		return noop, err
	}
	if !found {
		if len(otherMajors) > 0 {
			return noop, &Error{
				Kind: KindPackMissing,
				Message: fmt.Sprintf("This backup uses TimescaleDB %s, which has no Windows build for PostgreSQL %d (available for PostgreSQL %v). Install one of those versions in Settings → Database, restore there, then Move to version %d.",
					sourceVer, srv.major, otherMajors, srv.major),
			}
		}
		return noop, &Error{
			Kind:    KindPackMissing,
			Message: fmt.Sprintf("This backup uses TimescaleDB %s, which has no official Windows build on GitHub Releases.", sourceVer),
		}
	}

	// Download zip to temp file and verify SHA-256 digest.
	tmpZip, err := os.CreateTemp("", "nextserver-tsdb-*.zip")
	if err != nil {
		return noop, err
	}
	tmpPath := tmpZip.Name()
	defer os.Remove(tmpPath)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.DownloadURL, nil)
	if err != nil {
		tmpZip.Close()
		return noop, err
	}
	req.Header.Set("User-Agent", "NextServer")
	hc := &http.Client{Timeout: 5 * time.Minute}
	resp, err := hc.Do(req)
	if err != nil {
		tmpZip.Close()
		return noop, fmt.Errorf("download TimescaleDB %s: %w", sourceVer, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		tmpZip.Close()
		return noop, fmt.Errorf("download TimescaleDB %s: HTTP %d", sourceVer, resp.StatusCode)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmpZip, h), resp.Body); err != nil {
		tmpZip.Close()
		return noop, fmt.Errorf("download TimescaleDB %s: %w", sourceVer, err)
	}
	tmpZip.Close()

	if wantDigest, ok := strings.CutPrefix(strings.ToLower(asset.Digest), "sha256:"); ok && wantDigest != "" {
		gotDigest := hex.EncodeToString(h.Sum(nil))
		if gotDigest != wantDigest {
			return noop, fmt.Errorf("TimescaleDB %s download checksum mismatch", sourceVer)
		}
	}

	// Extract ONLY version-specific files (never overwrite timescaledb.dll loader or timescaledb.control).
	zr, err := zip.OpenReader(tmpPath)
	if err != nil {
		return noop, fmt.Errorf("open TimescaleDB %s zip: %w", sourceVer, err)
	}
	defer zr.Close()

	var added []string
	removeAdded := func() {
		for _, p := range added {
			_ = os.Remove(p)
		}
	}

	wantFiles := map[string]string{
		strings.ToLower("timescaledb-" + sourceVer + ".dll"):     filepath.Join(pg.Dir, "lib", "timescaledb-"+sourceVer+".dll"),
		strings.ToLower("timescaledb-tsl-" + sourceVer + ".dll"): filepath.Join(pg.Dir, "lib", "timescaledb-tsl-"+sourceVer+".dll"),
		strings.ToLower("timescaledb--" + sourceVer + ".sql"):    filepath.Join(pg.Dir, "share", "extension", "timescaledb--"+sourceVer+".sql"),
	}

	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		base := strings.ToLower(path.Base(strings.ReplaceAll(zf.Name, "\\", "/")))
		dst, ok := wantFiles[base]
		if !ok || fileExists(dst) {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			removeAdded()
			return noop, err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			rc.Close()
			removeAdded()
			return noop, err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			rc.Close()
			removeAdded()
			return noop, err
		}
		_, copyErr := io.Copy(out, rc)
		rc.Close()
		closeErr := out.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(dst)
			removeAdded()
			if copyErr != nil {
				return noop, copyErr
			}
			return noop, closeErr
		}
		added = append(added, dst)
	}

	if !fileExists(wantDLL) || !fileExists(wantSQL) {
		removeAdded()
		return noop, fmt.Errorf("TimescaleDB %s zip did not contain expected versioned files", sourceVer)
	}
	f.log.Info("staged TimescaleDB version for restore", "version", sourceVer, "server", srv.major, "files", len(added))
	return removeAdded, nil
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// timescaleRestorePack returns a copy of pack adjusted to restore from
// sourceVer and immediately upgrade in place to pack.Version.
func timescaleRestorePack(p Pack, sourceVer string) Pack {
	if sourceVer == "" || sourceVer == p.Version || !strings.EqualFold(p.Extension, "timescaledb") {
		return p
	}
	q := p
	q.PreRestore = []string{
		fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS timescaledb VERSION '%s';", sourceVer),
		"SELECT timescaledb_pre_restore();",
	}
	q.PostRestore = []string{
		"SELECT timescaledb_post_restore();",
		fmt.Sprintf("ALTER EXTENSION timescaledb UPDATE TO '%s';", p.Version),
	}
	return q
}

// pickBridgeMajor returns the highest PostgreSQL major version present in
// otherMajors that NextServer knows how to install (tools.PostgresBuildFor).
func pickBridgeMajor(otherMajors []int) int {
	sorted := append([]int(nil), otherMajors...)
	sort.Sort(sort.Reverse(sort.IntSlice(sorted)))
	for _, m := range sorted {
		if _, ok := tools.PostgresBuildFor(m); ok {
			return m
		}
	}
	return 0
}

// pickCommonBridgeMajor returns the highest installable PostgreSQL major
// that appears in both sourceMajors and targetMajors (0 if none).
func pickCommonBridgeMajor(sourceMajors, targetMajors []int) int {
	tset := map[int]bool{}
	for _, m := range targetMajors {
		tset[m] = true
	}
	var common []int
	for _, m := range sourceMajors {
		if tset[m] {
			common = append(common, m)
		}
	}
	return pickBridgeMajor(common)
}

// releaseWinMajors extracts the PostgreSQL major versions that have a
// Windows amd64 zip in rel.
func releaseWinMajors(rel ghRelease) []int {
	reWinZip := regexp.MustCompile(`^timescaledb-postgresql-(\d+)-windows-amd64\.zip$`)
	var out []int
	for _, a := range rel.Assets {
		if m := reWinZip.FindStringSubmatch(a.Name); len(m) == 2 {
			var maj int
			fmt.Sscanf(m[1], "%d", &maj)
			if maj > 0 {
				out = append(out, maj)
			}
		}
	}
	return out
}

// pickSteppingStone finds the newest TimescaleDB release in releases whose
// Windows zips cover BOTH a major in sourceMajors (installable by NextServer)
// AND targetMajor (or a major in targetMajors). Returns the stepping-stone
// version, the bridge major for hop 1, and whether it directly reaches targetMajor.
func pickSteppingStone(releases []ghRelease, sourceMajors []int, targetMajor int, targetMajors []int) (stepVer string, hop1Major int, reachesTarget bool) {
	for _, rel := range releases {
		ver := strings.TrimPrefix(rel.TagName, "v")
		if !reSemverStrict.MatchString(ver) {
			continue
		}
		majors := releaseWinMajors(rel)
		h1 := pickCommonBridgeMajor(sourceMajors, majors)
		if h1 == 0 {
			continue
		}
		for _, m := range majors {
			if m == targetMajor {
				return ver, h1, true
			}
		}
		if pickCommonBridgeMajor(majors, targetMajors) > 0 && stepVer == "" {
			stepVer, hop1Major, reachesTarget = ver, h1, false
		}
	}
	return stepVer, hop1Major, reachesTarget
}

// findSteppingStoneTimescale queries the official timescale/timescaledb
// GitHub releases to find an intermediate TimescaleDB version that bridges
// sourceMajors to targetMajor / targetMajors.
func findSteppingStoneTimescale(ctx context.Context, sourceMajors []int, targetMajor int, targetMajors []int) (stepVer string, hop1Major int, reachesTarget bool, err error) {
	apiURL := "https://api.github.com/repos/timescale/timescaledb/releases?per_page=100"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", 0, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "NextServer")

	hc := &http.Client{Timeout: 20 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, false, fmt.Errorf("list TimescaleDB releases on GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, false, fmt.Errorf("GitHub returned %d listing TimescaleDB releases", resp.StatusCode)
	}
	var rels []ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&rels); err != nil {
		return "", 0, false, err
	}
	stepVer, hop1Major, reachesTarget = pickSteppingStone(rels, sourceMajors, targetMajor, targetMajors)
	return stepVer, hop1Major, reachesTarget, nil
}

// timescaleReleaseMajors returns every PostgreSQL major version that has a
// Windows zip for version on GitHub Releases.
func timescaleReleaseMajors(ctx context.Context, version string) ([]int, error) {
	_, others, found, err := findTimescaleReleaseAsset(ctx, version, 0)
	if err != nil {
		return nil, err
	}
	_ = found
	return others, nil
}

// installFullTimescaleRelease downloads the official TimescaleDB zip for
// version and pgMajor and extracts all DLLs, control and SQL files into
// pgDir (used for a temporary bridge server).
func installFullTimescaleRelease(ctx context.Context, version string, pgMajor int, pgDir string) error {
	asset, _, found, err := findTimescaleReleaseAsset(ctx, version, pgMajor)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("TimescaleDB %s has no Windows build for PostgreSQL %d", version, pgMajor)
	}
	tmpZip, err := os.CreateTemp("", "nextserver-tsdb-bridge-*.zip")
	if err != nil {
		return err
	}
	tmpPath := tmpZip.Name()
	defer os.Remove(tmpPath)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.DownloadURL, nil)
	if err != nil {
		tmpZip.Close()
		return err
	}
	req.Header.Set("User-Agent", "NextServer")
	hc := &http.Client{Timeout: 5 * time.Minute}
	resp, err := hc.Do(req)
	if err != nil {
		tmpZip.Close()
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		tmpZip.Close()
		return fmt.Errorf("download TimescaleDB %s (PG %d): HTTP %d", version, pgMajor, resp.StatusCode)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmpZip, h), resp.Body); err != nil {
		tmpZip.Close()
		return err
	}
	tmpZip.Close()
	if wantDigest, ok := strings.CutPrefix(strings.ToLower(asset.Digest), "sha256:"); ok && wantDigest != "" {
		if hex.EncodeToString(h.Sum(nil)) != wantDigest {
			return fmt.Errorf("TimescaleDB %s (PG %d) checksum mismatch", version, pgMajor)
		}
	}

	zr, err := zip.OpenReader(tmpPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		base := path.Base(strings.ReplaceAll(zf.Name, "\\", "/"))
		lower := strings.ToLower(base)
		var dstDir string
		switch {
		case strings.HasSuffix(lower, ".dll"):
			dstDir = filepath.Join(pgDir, "lib")
		case strings.HasSuffix(lower, ".control"), strings.HasSuffix(lower, ".sql"):
			dstDir = filepath.Join(pgDir, "share", "extension")
		default:
			continue
		}
		dst := filepath.Join(dstDir, base)
		if err := os.MkdirAll(dstDir, 0o755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		rc.Close()
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

// bridgeTimescaleDump handles the rare case where a dump's TimescaleDB
// version (e.g. 2.18.0) has no Windows build for the target Postgres major
// (e.g. 18), but DOES have one for an older Postgres major (e.g. 17 or 16).
// It temporarily installs that Postgres major, installs the target + source
// TimescaleDB builds into it, restores the dump, upgrades TimescaleDB in
// place to targetPack.Version, dumps the upgraded database with the newest
// pg_dump, and cleans up the temporary Postgres server completely.
func (f *Manager) bridgeTimescaleDump(ctx context.Context, dumpPath string, format DumpFormat, sourceVer string, targetPack Pack, bridgeMajor int) (upgradedDump string, cleanup func(), err error) {
	noop := func() {}
	f.log.Info("bridging old TimescaleDB dump via temporary Postgres server",
		"sourceTimescale", sourceVer, "targetTimescale", targetPack.Version, "bridgeMajor", bridgeMajor)

	bridgeSrv, existed := f.get(bridgeMajor)
	if !existed {
		if _, err := f.InstallServer(ctx, bridgeMajor, 0); err != nil {
			return "", noop, fmt.Errorf("install temporary PostgreSQL %d for upgrade: %w", bridgeMajor, err)
		}
		defer func() {
			if rerr := f.RemoveServer(context.WithoutCancel(ctx), bridgeMajor); rerr != nil {
				f.log.Warn("remove temporary bridge Postgres server", "major", bridgeMajor, "err", rerr)
			}
		}()
		var ok bool
		bridgeSrv, ok = f.get(bridgeMajor)
		if !ok {
			return "", noop, fmt.Errorf("temporary PostgreSQL %d did not register", bridgeMajor)
		}
	}

	// Wait for bridgeSrv to reach StateRunning.
	waitRunning := func() error {
		deadline := time.Now().Add(3 * time.Minute)
		for time.Now().Before(deadline) {
			st := bridgeSrv.Status()
			switch st.State {
			case StateRunning:
				return nil
			case StateFailed, StateCrashed, StateRuntimeMissing:
				return fmt.Errorf("temporary PostgreSQL %d failed to start: %v", bridgeMajor, st.Error)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
		return fmt.Errorf("temporary PostgreSQL %d did not start in time", bridgeMajor)
	}
	if err := waitRunning(); err != nil {
		return "", noop, err
	}

	pg, ok := bridgeSrv.installed()
	if !ok {
		return "", noop, fmt.Errorf("temporary PostgreSQL %d binaries missing", bridgeMajor)
	}

	// Install targetPack.Version (full loader + upgrade scripts) onto bridgeSrv.
	if err := installFullTimescaleRelease(ctx, targetPack.Version, bridgeMajor, pg.Dir); err != nil {
		return "", noop, err
	}
	// Ensure shared_preload_libraries includes timescaledb on bridgeSrv.
	cfg := bridgeSrv.config()
	if len(missingPreload(cfg, []Pack{targetPack})) > 0 {
		list := preloadList(cfg.Preload)
		list = append(list, targetPack.Preload)
		cfg.Preload = strings.Join(list, ",")
		if err := bridgeSrv.saveConfig(ctx, cfg); err != nil {
			return "", noop, err
		}
		if _, err := bridgeSrv.Restart(ctx); err != nil {
			return "", noop, fmt.Errorf("restart temporary PostgreSQL %d for TimescaleDB preload: %w", bridgeMajor, err)
		}
		if err := waitRunning(); err != nil {
			return "", noop, err
		}
	}

	// Stage sourceVer's versioned DLL + SQL side-by-side on bridgeSrv.
	cleanupStage, err := f.stageTimescaleVersion(ctx, bridgeSrv, sourceVer)
	if err != nil {
		return "", noop, err
	}
	defer cleanupStage()

	// Create a temporary work DB on bridgeSrv, restore + upgrade it, then dump it.
	_, bc, bpw, err := bridgeSrv.running(ctx)
	if err != nil {
		return "", noop, err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmpDB := "ns__bridge_" + hex.EncodeToString(rnd[:])
	tmpID, _ := quoteIdent(tmpDB)
	defer func() {
		_, _ = bridgeSrv.psql(context.WithoutCancel(ctx), pg, bc.Port, bpw, "postgres", "DROP DATABASE IF EXISTS "+tmpID+" WITH (FORCE);\n")
	}()
	if _, err := bridgeSrv.psql(ctx, pg, bc.Port, bpw, "postgres",
		fmt.Sprintf("CREATE DATABASE %s ENCODING 'UTF8' TEMPLATE template0;\n", tmpID)); err != nil {
		return "", noop, fmt.Errorf("create bridge database: %w", err)
	}

	adjPack := timescaleRestorePack(targetPack, sourceVer)
	if format == FormatPlain {
		if err := bridgeSrv.restorePlainSQL(ctx, tmpDB, dumpPath, []Pack{adjPack}); err != nil {
			return "", noop, fmt.Errorf("bridge restore: %w", err)
		}
	} else {
		if err := bridgeSrv.pgRestore(ctx, pg, bc.Port, bpw, tmpDB, "", dumpPath, restoreOpts{foreign: true, client: pg, packs: []Pack{adjPack}}); err != nil {
			return "", noop, fmt.Errorf("bridge restore: %w", err)
		}
	}

	// Dump the upgraded database with the newest pg_dump (e.g. PG 18).
	newest, _, err := f.newestClient()
	if err != nil {
		return "", noop, err
	}
	outFile, err := os.CreateTemp("", "nextserver-upgraded-*.dump")
	if err != nil {
		return "", noop, err
	}
	outPath := outFile.Name()
	outFile.Close()
	if err := bridgeSrv.dump(ctx, newest, tmpDB, outPath); err != nil {
		os.Remove(outPath)
		return "", noop, fmt.Errorf("dump upgraded bridge database: %w", err)
	}
	f.log.Info("bridge upgrade complete", "fromTimescale", sourceVer, "toTimescale", targetPack.Version, "bridgeMajor", bridgeMajor)
	return outPath, func() { os.Remove(outPath) }, nil
}
