//go:build windows

package postgres

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"wisp/internal/store"
	"wisp/internal/tools"
)

// Databases from elsewhere (SPEC section 24): one unified copy/restore engine
// for copying from a live PostgreSQL server by address and restoring from a
// dump file (custom, tar, directory, or plain .sql).

// DumpFormat identifies the format of a PostgreSQL dump file.
type DumpFormat string

const (
	FormatCustom    DumpFormat = "custom"
	FormatTar       DumpFormat = "tar"
	FormatDirectory DumpFormat = "directory"
	FormatPlain     DumpFormat = "plain"
)

// ExtensionStatus is one extension's readiness on the target server.
type ExtensionStatus struct {
	Name          string       `json:"name"`
	Status        string       `json:"status"` // "ready" | "pack_available" | "missing"
	SourceVersion string       `json:"sourceVersion,omitempty"`
	PackID        string       `json:"packId,omitempty"`
	PackName      string       `json:"packName,omitempty"`
	Preload       bool         `json:"preload,omitempty"`
	RestartNeeded bool         `json:"restartNeeded,omitempty"`
	License       *PackLicense `json:"license,omitempty"`
	Message       string       `json:"message,omitempty"`
}

// RemoteInspect is the pre-copy inspection of a live PostgreSQL server.
type RemoteInspect struct {
	Host          string            `json:"host"`
	Port          int               `json:"port"`
	Database      string            `json:"database"`
	MaskedURL     string            `json:"maskedUrl"`
	ServerVersion string            `json:"serverVersion"`
	ServerMajor   int               `json:"serverMajor"`
	SizeBytes     int64             `json:"sizeBytes"`
	TargetMajor   int               `json:"targetMajor"`
	Extensions    []ExtensionStatus `json:"extensions"`
	DockerOnly    bool              `json:"dockerOnly,omitempty"`
	Message       string            `json:"message,omitempty"`
}

// FileInspect is the pre-restore inspection of a dump file or folder.
type FileInspect struct {
	Path          string            `json:"path"`
	Format        DumpFormat        `json:"format"`
	SizeBytes     int64             `json:"sizeBytes"`
	SourceVersion string            `json:"sourceVersion"`
	SourceMajor   int               `json:"sourceMajor"`
	TargetMajor   int               `json:"targetMajor"`
	ObjectCount   int               `json:"objectCount"`
	Extensions    []ExtensionStatus `json:"extensions"`
}

// CopyRemoteRequest copies a live PostgreSQL database into this server.
type CopyRemoteRequest struct {
	RemoteURL      string `json:"remoteUrl"`
	SiteName       string `json:"siteName,omitempty"`
	EnvKey         string `json:"envKey,omitempty"`
	DatabaseName   string `json:"databaseName,omitempty"`
	TargetMajor    int    `json:"targetMajor,omitempty"`
	ConfirmRestart bool   `json:"confirmRestart,omitempty"`
}

// RestoreFileRequest restores a dump file into a new or existing database.
type RestoreFileRequest struct {
	Path           string `json:"path"`
	Mode           string `json:"mode"` // "new" (default) | "replace"
	DatabaseName   string `json:"databaseName,omitempty"`
	SiteName       string `json:"siteName,omitempty"`
	EnvKey         string `json:"envKey,omitempty"`
	TargetMajor    int    `json:"targetMajor,omitempty"`
	ConfirmRestart bool   `json:"confirmRestart,omitempty"`
}

// ElsewhereResult is returned after a successful copy or file restore.
type ElsewhereResult struct {
	Database        *Database `json:"database"`
	Server          int       `json:"server"`
	URL             string    `json:"url,omitempty"`          // set for standalone DBs
	SafetyBackup    string    `json:"safetyBackup,omitempty"` // set when replacing an existing DB
	PreviousAddress string    `json:"previousAddress,omitempty"`
	Site            string    `json:"site,omitempty"`
}

// PreviousAddress is a site's saved previous database address (masked).
type PreviousAddress struct {
	HasPrevious bool      `json:"hasPrevious"`
	EnvKey      string    `json:"envKey,omitempty"`
	MaskedURL   string    `json:"maskedUrl,omitempty"`
	SavedAt     time.Time `json:"savedAt,omitempty"`
}

type storedPreviousDB struct {
	EnvKey  string    `json:"envKey"`
	URL     string    `json:"url"`
	SavedAt time.Time `json:"savedAt"`
}

func prevDBAAD(siteID int64) []byte {
	return []byte(fmt.Sprintf("postgres/prev_db/site_id/%d", siteID))
}

// MaskPostgresURL replaces the password in a postgres:// URL with "••••".
func MaskPostgresURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	if u.User != nil {
		if _, hasPW := u.User.Password(); hasPW {
			u.User = url.UserPassword(u.User.Username(), "••••")
		}
	}
	return u.String()
}

// looksDockerOnlyHost reports whether host is a Docker-internal single-label
// name (like "db", "postgres", "timescaledb") that only resolves on a Docker
// network, not on the Windows host.
func looksDockerOnlyHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" || h == "localhost" || net.ParseIP(h) != nil {
		return false
	}
	if !strings.Contains(h, ".") {
		return true
	}
	return strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".docker")
}

// ParsePostgresURL validates and extracts host, port, user, password, database.
func ParsePostgresURL(raw string) (host string, port int, user, password, db string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, "", "", "", fieldError("remoteUrl", "Enter a PostgreSQL connection URL.")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "", 0, "", "", "", fieldError("remoteUrl", "Use a postgres:// or postgresql:// connection URL.")
	}
	host = u.Hostname()
	if host == "" {
		return "", 0, "", "", "", fieldError("remoteUrl", "The connection URL needs a host name or IP address.")
	}
	port = 5432
	if p := u.Port(); p != "" {
		n, perr := strconv.Atoi(p)
		if perr != nil || n < 1 || n > 65535 {
			return "", 0, "", "", "", fieldError("remoteUrl", "The port in the URL isn't valid.")
		}
		port = n
	}
	if u.User != nil {
		user = u.User.Username()
		password, _ = u.User.Password()
	}
	db = strings.TrimPrefix(u.Path, "/")
	if db == "" {
		return "", 0, "", "", "", fieldError("remoteUrl", "The connection URL needs a database name.")
	}
	return host, port, user, password, db, nil
}

// checkExtensions compares needed extension names against target server srv.
func (f *Manager) checkExtensions(ctx context.Context, srv *server, needed []string, sourceVersions map[string]string) ([]ExtensionStatus, []Pack) {
	avail := map[string]bool{}
	for _, e := range srv.availableExtensions() {
		avail[strings.ToLower(e)] = true
	}
	cfg := srv.config()
	var out []ExtensionStatus
	var packsNeeded []Pack
	seenPack := map[string]bool{}
	for _, raw := range needed {
		ext := strings.ToLower(strings.TrimSpace(raw))
		if ext == "" || ext == "plpgsql" {
			continue
		}
		srcVer := sourceVersions[ext]
		if avail[ext] {
			st := ExtensionStatus{
				Name:          ext,
				Status:        "ready",
				SourceVersion: srcVer,
				Message:       fmt.Sprintf("Available on PostgreSQL %d.", srv.major),
			}
			// Even when the pack is already installed on the server, keep its
			// PackID so restore runs its PreRestore/PostRestore steps (e.g. TimescaleDB).
			if p, ok := packFor(f.packs, ext, srv.major); ok {
				st.PackID = p.ID
				st.PackName = p.Name
				if srcVer != "" && srcVer != p.Version && strings.EqualFold(p.Extension, "timescaledb") {
					st.Message = fmt.Sprintf("Backup uses TimescaleDB %s; WISP will restore with %s and upgrade in place to %s.", srcVer, srcVer, p.Version)
				}
			}
			out = append(out, st)
			continue
		}
		if p, ok := packFor(f.packs, ext, srv.major); ok {
			restart := p.Preload != "" && len(missingPreload(cfg, []Pack{p})) > 0
			lic := p.License
			msg := fmt.Sprintf("Available via the %s extension pack.", p.Name)
			if srcVer != "" && srcVer != p.Version && strings.EqualFold(p.Extension, "timescaledb") {
				msg = fmt.Sprintf("Backup uses TimescaleDB %s; WISP will install the %s pack, restore with %s, and upgrade in place to %s.", srcVer, p.Name, srcVer, p.Version)
			}
			out = append(out, ExtensionStatus{
				Name:          ext,
				Status:        "pack_available",
				SourceVersion: srcVer,
				PackID:        p.ID,
				PackName:      p.Name,
				Preload:       p.Preload != "",
				RestartNeeded: restart,
				License:       &lic,
				Message:       msg,
			})
			if !seenPack[p.ID] {
				seenPack[p.ID] = true
				packsNeeded = append(packsNeeded, p)
			}
			continue
		}
		out = append(out, ExtensionStatus{
			Name:          ext,
			Status:        "missing",
			SourceVersion: srcVer,
			Message:       fmt.Sprintf("No Windows build of %s is available for PostgreSQL %d yet.", ext, srv.major),
		})
	}
	if out == nil {
		out = []ExtensionStatus{}
	}
	return out, packsNeeded
}

func (f *Manager) newestClient() (tools.Postgres, int, error) {
	var best tools.Postgres
	bestMajor := 0
	for _, s := range f.list() {
		if pg, ok := s.installed(); ok && s.major > bestMajor {
			best, bestMajor = pg, s.major
		}
	}
	if bestMajor == 0 {
		return tools.Postgres{}, 0, invalidState("Turn on the built-in database server first.")
	}
	return best, bestMajor, nil
}

func (f *Manager) targetServer(major int) (*server, error) {
	if major == 0 {
		return f.def(), nil
	}
	srv, ok := f.get(major)
	if !ok {
		return nil, fieldError("targetMajor", fmt.Sprintf("PostgreSQL %d isn't installed.", major))
	}
	return srv, nil
}

// InspectRemoteDatabase connects to remoteURL and reads its version, size,
// and extensions, checking extensions against targetMajor's server & packs.
func (f *Manager) InspectRemoteDatabase(ctx context.Context, remoteURL, siteName string, targetMajor int) (RemoteInspect, error) {
	if strings.TrimSpace(remoteURL) == "" && siteName != "" {
		remoteURL, _ = f.resolveSiteRemoteURL(ctx, siteName, "")
	}
	host, port, _, _, db, err := ParsePostgresURL(remoteURL)
	if err != nil {
		return RemoteInspect{}, err
	}
	srv, err := f.targetServer(targetMajor)
	if err != nil {
		return RemoteInspect{}, err
	}
	out := RemoteInspect{
		Host:        host,
		Port:        port,
		Database:    db,
		MaskedURL:   MaskPostgresURL(remoteURL),
		TargetMajor: srv.major,
		Extensions:  []ExtensionStatus{},
	}

	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	conn, err := pgx.Connect(cctx, strings.TrimSpace(remoteURL))
	if err != nil {
		if looksDockerOnlyHost(host) {
			out.DockerOnly = true
			out.Message = fmt.Sprintf("%s only works inside Docker's own network; WISP can't reach it from this PC. Use the database's published address on this PC, or export a dump file and use Restore from a file.", host)
			return out, nil
		}
		return RemoteInspect{}, fmt.Errorf("couldn't connect to %s:%d/%s: %w", host, port, db, err)
	}
	defer conn.Close(ctx)

	var verStr string
	var verNum int
	if err := conn.QueryRow(cctx, `SELECT current_setting('server_version'), current_setting('server_version_num')::int`).Scan(&verStr, &verNum); err != nil {
		return RemoteInspect{}, fmt.Errorf("read server version: %w", err)
	}
	out.ServerVersion = verStr
	out.ServerMajor = verNum / 10000

	_ = conn.QueryRow(cctx, `SELECT pg_database_size(current_database())`).Scan(&out.SizeBytes)

	rows, err := conn.Query(cctx, `SELECT extname, extversion FROM pg_extension WHERE extname <> 'plpgsql' ORDER BY extname`)
	if err != nil {
		return RemoteInspect{}, fmt.Errorf("list extensions: %w", err)
	}
	var exts []string
	extVers := map[string]string{}
	for rows.Next() {
		var name, ver string
		if rows.Scan(&name, &ver) == nil {
			exts = append(exts, name)
			extVers[strings.ToLower(name)] = ver
		}
	}
	rows.Close()

	out.Extensions, _ = f.checkExtensions(ctx, srv, exts, extVers)
	return out, nil
}

func (f *Manager) resolveSiteRemoteURL(ctx context.Context, siteName, envKey string) (string, string) {
	keys := []string{envKey}
	if envKey == "" {
		keys = []string{DefaultEnvKey, "POSTGRES_URL", "PG_URL"}
	}
	for _, k := range keys {
		if v, ok, err := f.o.Env.GetVar(ctx, siteName, k); err == nil && ok && strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), "postgres") {
			return strings.TrimSpace(v), k
		}
	}
	return "", envKey
}

// DetectDumpFormat inspects path on disk to classify it as custom (-Fc),
// directory, tar, or plain SQL. Gzip-compressed and UTF-16 dumps are also
// recognized via prepareDumpFile.
func DetectDumpFormat(path string) (DumpFormat, int64, error) {
	_, format, size, cleanup, err := prepareDumpFile(path)
	if cleanup != nil {
		cleanup()
	}
	return format, size, err
}

// prepareDumpFile classifies path and, when it is gzip-compressed or
// UTF-16 encoded (common when redirected in Windows PowerShell), unpacks
// or transcodes it to a temporary file that pg_restore or psql can read.
// Always call cleanup() when non-nil.
func prepareDumpFile(path string) (effectivePath string, format DumpFormat, size int64, cleanup func(), err error) {
	noop := func() {}
	st, err := os.Stat(path)
	if err != nil {
		return "", "", 0, noop, fmt.Errorf("can't open %s: %w", path, err)
	}
	if st.IsDir() {
		if _, err := os.Stat(filepath.Join(path, "toc.dat")); err == nil {
			var total int64
			_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					if fi, err := d.Info(); err == nil {
						total += fi.Size()
					}
				}
				return nil
			})
			return path, FormatDirectory, total, noop, nil
		}
		return "", "", 0, noop, errors.New("that folder doesn't look like a pg_dump directory archive (no toc.dat found)")
	}
	fh, err := os.Open(path)
	if err != nil {
		return "", "", 0, noop, err
	}
	var hdr [8192]byte
	n, _ := io.ReadFull(fh, hdr[:])
	fh.Close()
	buf := hdr[:n]

	// 1. pg_dump custom format (-Fc)
	if n >= 5 && string(buf[:5]) == "PGDMP" {
		return path, FormatCustom, st.Size(), noop, nil
	}
	// 2. Gzip-compressed dump (e.g. pg_dump | gzip > backup.dump or .sql.gz)
	if n >= 2 && buf[0] == 0x1f && buf[1] == 0x8b {
		tmp, err := gunzipToTemp(path)
		if err != nil {
			return "", "", 0, noop, fmt.Errorf("decompress gzip dump: %w", err)
		}
		eff, fmtInner, _, innerCleanup, err := prepareDumpFile(tmp)
		if err != nil {
			os.Remove(tmp)
			return "", "", 0, noop, err
		}
		return eff, fmtInner, st.Size(), func() {
			if innerCleanup != nil {
				innerCleanup()
			}
			os.Remove(tmp)
		}, nil
	}
	// 3. UTF-16LE / UTF-16BE plain SQL (PowerShell '>' redirection on Windows)
	if n >= 2 && ((buf[0] == 0xff && buf[1] == 0xfe) || (buf[0] == 0xfe && buf[1] == 0xff)) {
		tmp, err := utf16ToUTF8Temp(path, buf[0] == 0xfe)
		if err != nil {
			return "", "", 0, noop, fmt.Errorf("convert UTF-16 SQL file to UTF-8: %w", err)
		}
		return tmp, FormatPlain, st.Size(), func() { os.Remove(tmp) }, nil
	}
	// 4. POSIX tar archive
	if (n >= 263 && string(buf[257:262]) == "ustar") || strings.EqualFold(filepath.Ext(path), ".tar") {
		return path, FormatTar, st.Size(), noop, nil
	}
	// 5. ZIP archive (not directly a pg_dump format)
	if n >= 4 && string(buf[:4]) == "PK\x03\x04" {
		return "", "", 0, noop, errors.New("this is a ZIP archive; extract the .dump or .sql file inside it first")
	}
	// 6. Reject other unrecognized binary files before feeding them to psql
	for _, b := range buf {
		if b == 0x00 {
			return "", "", 0, noop, errors.New("this file is binary, not a pg_dump custom/tar archive or a plain UTF-8 SQL script")
		}
	}
	// Check UTF-8 validity (trimming up to 3 trailing bytes in case the 8 KB peek split a multi-byte char).
	check := buf
	for len(check) > 0 && len(buf)-len(check) < 4 && !utf8.Valid(check) {
		check = check[:len(check)-1]
	}
	if !utf8.Valid(check) {
		return "", "", 0, noop, errors.New("this file isn't valid UTF-8 SQL and doesn't start with a pg_dump header (PGDMP). If it was exported with PowerShell '>', re-export with pg_dump -f <file>.")
	}
	return path, FormatPlain, st.Size(), noop, nil
}

func gunzipToTemp(src string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	gr, err := gzip.NewReader(in)
	if err != nil {
		return "", err
	}
	defer gr.Close()
	out, err := os.CreateTemp("", "wisp-gunzip-*")
	if err != nil {
		return "", err
	}
	tmpPath := out.Name()
	if _, err := io.Copy(out, gr); err != nil {
		out.Close()
		os.Remove(tmpPath)
		return "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmpPath)
		return "", err
	}
	return tmpPath, nil
}

func utf16ToUTF8Temp(src string, bigEndian bool) (string, error) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	if len(raw) >= 2 {
		raw = raw[2:] // strip BOM
	}
	if len(raw)%2 != 0 {
		raw = raw[:len(raw)-1]
	}
	u16 := make([]uint16, len(raw)/2)
	for i := range u16 {
		if bigEndian {
			u16[i] = binary.BigEndian.Uint16(raw[2*i:])
		} else {
			u16[i] = binary.LittleEndian.Uint16(raw[2*i:])
		}
	}
	runes := utf16.Decode(u16)
	out, err := os.CreateTemp("", "wisp-utf8-*.sql")
	if err != nil {
		return "", err
	}
	tmpPath := out.Name()
	bw := bufio.NewWriter(out)
	for _, r := range runes {
		if _, err := bw.WriteRune(r); err != nil {
			out.Close()
			os.Remove(tmpPath)
			return "", err
		}
	}
	if err := bw.Flush(); err != nil {
		out.Close()
		os.Remove(tmpPath)
		return "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmpPath)
		return "", err
	}
	return tmpPath, nil
}

var (
	reTocDBVer    = regexp.MustCompile(`(?i)Dumped from database version:\s*([0-9]+(?:\.[0-9]+)*)`)
	reTocExt      = regexp.MustCompile(`(?i)^\d+;\s+\d+\s+\d+\s+EXTENSION\s+-\s+([^\s]+)`)
	rePlainDBVer  = regexp.MustCompile(`(?i)^--\s*Dumped from database version\s+([0-9]+(?:\.[0-9]+)*)`)
	rePlainCreate = regexp.MustCompile(`(?i)\bCREATE\s+EXTENSION\s+(?:IF\s+NOT\s+EXISTS\s+)?"?([a-zA-Z0-9_-]+)"?`)
)

// ParseRestoreList parses the stdout of `pg_restore --list` into source
// version, object count, and extension names.
func ParseRestoreList(stdout string) (sourceVer string, sourceMajor int, objCount int, exts []string) {
	seen := map[string]bool{}
	for _, raw := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, ";") {
			if m := reTocDBVer.FindStringSubmatch(line); len(m) == 2 && sourceVer == "" {
				sourceVer = m[1]
				if maj, _, _ := strings.Cut(sourceVer, "."); maj != "" {
					sourceMajor, _ = strconv.Atoi(maj)
				}
			}
			continue
		}
		objCount++
		if m := reTocExt.FindStringSubmatch(line); len(m) == 2 {
			ext := strings.ToLower(strings.Trim(m[1], `"`))
			if ext != "" && ext != "plpgsql" && !seen[ext] {
				seen[ext] = true
				exts = append(exts, ext)
			}
		}
	}
	return sourceVer, sourceMajor, objCount, exts
}

// ParsePlainSQLHeader scans a plain .sql dump for source version and
// CREATE EXTENSION statements.
func ParsePlainSQLHeader(r io.Reader) (sourceVer string, sourceMajor int, exts []string) {
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if sourceVer == "" && strings.HasPrefix(line, "--") {
			if m := rePlainDBVer.FindStringSubmatch(line); len(m) == 2 {
				sourceVer = m[1]
				if maj, _, _ := strings.Cut(sourceVer, "."); maj != "" {
					sourceMajor, _ = strconv.Atoi(maj)
				}
			}
		}
		if m := rePlainCreate.FindStringSubmatch(line); len(m) == 2 {
			ext := strings.ToLower(m[1])
			if ext != "" && ext != "plpgsql" && !seen[ext] {
				seen[ext] = true
				exts = append(exts, ext)
			}
		}
	}
	return sourceVer, sourceMajor, exts
}

// InspectDumpFile checks a dump file's format, source version, object count,
// and extensions against targetMajor before anything changes.
func (f *Manager) InspectDumpFile(ctx context.Context, path string, targetMajor int) (FileInspect, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return FileInspect{}, fieldError("path", "Choose a dump file.")
	}
	srv, err := f.targetServer(targetMajor)
	if err != nil {
		return FileInspect{}, err
	}
	effPath, format, size, cleanup, err := prepareDumpFile(path)
	if err != nil {
		return FileInspect{}, fieldError("path", err.Error())
	}
	defer cleanup()
	out := FileInspect{
		Path:        path,
		Format:      format,
		SizeBytes:   size,
		TargetMajor: srv.major,
		Extensions:  []ExtensionStatus{},
	}

	var exts []string
	if format == FormatPlain {
		fh, err := os.Open(effPath)
		if err != nil {
			return FileInspect{}, err
		}
		out.SourceVersion, out.SourceMajor, exts = ParsePlainSQLHeader(fh)
		fh.Close()
	} else {
		client, _, err := f.newestClient()
		if err != nil {
			return FileInspect{}, err
		}
		res, err := srv.client.Run(ctx, client.Exe("pg_restore"), []string{"--list", effPath}, srv.env(client.Bin), "")
		if err != nil {
			return FileInspect{}, err
		}
		if res.Code != 0 {
			return FileInspect{}, fmt.Errorf("pg_restore --list failed: %s", firstLine(res.Stderr))
		}
		out.SourceVersion, out.SourceMajor, out.ObjectCount, exts = ParseRestoreList(res.Stdout)
	}

	extVers := map[string]string{}
	for _, e := range exts {
		if strings.EqualFold(e, "timescaledb") {
			if v := f.detectDumpTimescaleVersion(ctx, srv, effPath, format); v != "" {
				extVers["timescaledb"] = v
			}
			break
		}
	}
	out.Extensions, _ = f.checkExtensions(ctx, srv, exts, extVers)
	return out, nil
}

// CopyFromRemote copies a live PostgreSQL database into this server (SPEC section 24).
func (f *Manager) CopyFromRemote(ctx context.Context, req CopyRemoteRequest) (ElsewhereResult, error) {
	var siteID int64
	if req.SiteName != "" {
		site, err := f.site(ctx, req.SiteName)
		if err != nil {
			return ElsewhereResult{}, err
		}
		siteID = site.ID
		if strings.TrimSpace(req.RemoteURL) == "" {
			req.RemoteURL, req.EnvKey = f.resolveSiteRemoteURL(ctx, req.SiteName, req.EnvKey)
		}
	}
	insp, err := f.InspectRemoteDatabase(ctx, req.RemoteURL, "", req.TargetMajor)
	if err != nil {
		return ElsewhereResult{}, err
	}
	if insp.DockerOnly {
		return ElsewhereResult{}, invalidState(insp.Message)
	}
	srv, err := f.targetServer(req.TargetMajor)
	if err != nil {
		return ElsewhereResult{}, err
	}
	if err := f.ensureExtensionsForImport(ctx, srv, insp.Extensions, req.ConfirmRestart); err != nil {
		return ElsewhereResult{}, err
	}

	// Pick a pg_dump at least as new as the source server.
	client, clientMajor, err := f.newestClient()
	if err != nil {
		return ElsewhereResult{}, err
	}
	if insp.ServerMajor > 0 && clientMajor < insp.ServerMajor {
		return ElsewhereResult{}, invalidState(fmt.Sprintf("The source database runs PostgreSQL %d, which is newer than the pg_dump (%d) on this server.", insp.ServerMajor, clientMajor))
	}

	// Dump the remote database to a temp file using PGPASSWORD (never on CLI).
	tmpDir, err := os.MkdirTemp("", "wisp-pgcopy-*")
	if err != nil {
		return ElsewhereResult{}, err
	}
	defer os.RemoveAll(tmpDir)
	dumpFile := filepath.Join(tmpDir, "source.dump")

	host, port, user, password, remoteDB, err := ParsePostgresURL(req.RemoteURL)
	if err != nil {
		return ElsewhereResult{}, err
	}
	args := []string{"-Fc", "-w", "--no-owner", "--no-privileges", "-h", host, "-p", strconv.Itoa(port), "-d", remoteDB, "-f", dumpFile}
	if user != "" {
		args = append(args, "-U", user)
	}
	env := srv.env(client.Bin, "PGPASSWORD="+password, "PGCONNECT_TIMEOUT=15", "PGCLIENTENCODING=UTF8")
	res, err := srv.client.Run(ctx, client.Exe("pg_dump"), args, env, "")
	if err != nil {
		return ElsewhereResult{}, err
	}
	if res.Code != 0 {
		return ElsewhereResult{}, fmt.Errorf("pg_dump from %s:%d failed: %s", host, port, firstLine(res.Stderr))
	}

	// Restore into a new database (or site's database) on srv.
	if siteID != 0 {
		site, err := f.site(ctx, req.SiteName)
		if err != nil {
			return ElsewhereResult{}, err
		}
		if site.ID != siteID {
			return ElsewhereResult{}, invalidState("The site was replaced while its database was being copied.")
		}
	}
	out, err := f.restoreArchiveIntoTarget(ctx, srv, dumpFile, FormatCustom, req.DatabaseName, req.SiteName, req.EnvKey, "new", insp.Extensions)
	if err != nil {
		return ElsewhereResult{}, err
	}

	// If this copy is for a site, save the old address under "Previous address".
	if siteID != 0 {
		envKey := req.EnvKey
		if envKey == "" {
			envKey = DefaultEnvKey
		}
		if err := f.savePreviousAddress(ctx, siteID, envKey, strings.TrimSpace(req.RemoteURL)); err == nil {
			out.PreviousAddress = MaskPostgresURL(req.RemoteURL)
		}
	}
	return out, nil
}

// RestoreFromFile restores a dump file (custom, tar, directory, or plain .sql)
// into a new database (default) or replacing an existing one after taking a
// safety backup (SPEC section 24).
func (f *Manager) RestoreFromFile(ctx context.Context, req RestoreFileRequest) (ElsewhereResult, error) {
	insp, err := f.InspectDumpFile(ctx, req.Path, req.TargetMajor)
	if err != nil {
		return ElsewhereResult{}, err
	}
	srv, err := f.targetServer(req.TargetMajor)
	if err != nil {
		return ElsewhereResult{}, err
	}
	if err := f.ensureExtensionsForImport(ctx, srv, insp.Extensions, req.ConfirmRestart); err != nil {
		return ElsewhereResult{}, err
	}
	effPath, format, _, cleanup, err := prepareDumpFile(strings.TrimSpace(req.Path))
	if err != nil {
		return ElsewhereResult{}, fieldError("path", err.Error())
	}
	defer cleanup()
	mode := req.Mode
	if mode == "" {
		mode = "new"
	}
	return f.restoreArchiveIntoTarget(ctx, srv, effPath, format, req.DatabaseName, req.SiteName, req.EnvKey, mode, insp.Extensions)
}

func (f *Manager) ensureExtensionsForImport(ctx context.Context, srv *server, exts []ExtensionStatus, confirmRestart bool) error {
	var packs []Pack
	for _, ex := range exts {
		if ex.Status == "missing" {
			return &Error{Kind: KindPackMissing, Message: ex.Message}
		}
		if ex.Status == "pack_available" && ex.PackID != "" {
			if p, ok := packByID(f.packs, ex.PackID); ok {
				packs = append(packs, p)
			}
		}
	}
	if len(packs) == 0 {
		return nil
	}
	return f.installPackFiles(ctx, srv, packs, confirmRestart)
}

func (f *Manager) restoreArchiveIntoTarget(
	ctx context.Context,
	srv *server,
	dumpPath string,
	format DumpFormat,
	dbName string,
	siteName string,
	envKey string,
	mode string,
	exts []ExtensionStatus,
) (ElsewhereResult, error) {
	var packs []Pack
	var packIDs []string
	var cleanups []func()
	defer func() {
		for _, fn := range cleanups {
			fn()
		}
	}()
	for _, ex := range exts {
		if ex.PackID != "" {
			if p, ok := packByID(f.packs, ex.PackID); ok {
				if strings.EqualFold(p.Extension, "timescaledb") && ex.SourceVersion != "" && ex.SourceVersion != p.Version {
					c, err := f.stageTimescaleVersion(ctx, srv, ex.SourceVersion)
					if err != nil {
						// Rare fallback: source TimescaleDB is too old for srv.major (e.g. PG 18).
						// 1) Try a single-hop bridge on a PG major that has BOTH sourceVer and p.Version.
						// 2) If no single PG major has both (multi-year gap, e.g. PG 15-only source
						//    into PG 18 where target only has PG 16-18), hop through one intermediate
						//    TimescaleDB stepping-stone release that bridges both majors.
						_, sourceMajors, foundDirect, _ := findTimescaleReleaseAsset(ctx, ex.SourceVersion, srv.major)
						if !foundDirect && len(sourceMajors) > 0 {
							targetMajors, _ := timescaleReleaseMajors(ctx, p.Version)
							if bridgeMajor := pickCommonBridgeMajor(sourceMajors, targetMajors); bridgeMajor > 0 {
								upgraded, cleanupBridge, berr := f.bridgeTimescaleDump(ctx, dumpPath, format, ex.SourceVersion, p, bridgeMajor)
								if berr != nil {
									return ElsewhereResult{}, berr
								}
								cleanups = append(cleanups, cleanupBridge)
								dumpPath = upgraded
								format = FormatCustom
								packs = append(packs, p)
								packIDs = append(packIDs, p.ID)
								continue
							}
							stepVer, hop1Major, reachesTarget, _ := findSteppingStoneTimescale(ctx, sourceMajors, srv.major, targetMajors)
							if stepVer != "" && hop1Major > 0 {
								stepPack := p
								stepPack.Version = stepVer
								hop1Dump, cleanupHop1, berr := f.bridgeTimescaleDump(ctx, dumpPath, format, ex.SourceVersion, stepPack, hop1Major)
								if berr != nil {
									return ElsewhereResult{}, berr
								}
								cleanups = append(cleanups, cleanupHop1)
								dumpPath = hop1Dump
								format = FormatCustom
								if reachesTarget {
									// Now at stepVer, which has a Windows build for srv.major: stage it and upgrade in place to p.Version.
									c2, serr := f.stageTimescaleVersion(ctx, srv, stepVer)
									if serr != nil {
										return ElsewhereResult{}, serr
									}
									cleanups = append(cleanups, c2)
									p = timescaleRestorePack(p, stepVer)
									packs = append(packs, p)
									packIDs = append(packIDs, p.ID)
									continue
								}
								// Hop 2 on a common major between stepVer and p.Version.
								stepMajors, _ := timescaleReleaseMajors(ctx, stepVer)
								if hop2Major := pickCommonBridgeMajor(stepMajors, targetMajors); hop2Major > 0 {
									hop2Dump, cleanupHop2, berr := f.bridgeTimescaleDump(ctx, dumpPath, format, stepVer, p, hop2Major)
									if berr != nil {
										return ElsewhereResult{}, berr
									}
									cleanups = append(cleanups, cleanupHop2)
									dumpPath = hop2Dump
									format = FormatCustom
									packs = append(packs, p)
									packIDs = append(packIDs, p.ID)
									continue
								}
							}
						}
						return ElsewhereResult{}, err
					}
					cleanups = append(cleanups, c)
					p = timescaleRestorePack(p, ex.SourceVersion)
				}
				packs = append(packs, p)
				packIDs = append(packIDs, p.ID)
			}
		}
	}

	var safetyBackup string
	var createdURL string
	var dbView *Database

	if mode == "replace" {
		if dbName == "" {
			return ElsewhereResult{}, fieldError("databaseName", "Choose which database to replace.")
		}
		d, err := f.o.Store.GetDatabase(ctx, dbName)
		if errors.Is(err, store.ErrNotFound) {
			return ElsewhereResult{}, &Error{Kind: KindNotFound, Message: "There's no database named " + dbName + "."}
		}
		if err != nil {
			return ElsewhereResult{}, err
		}
		if targetSrv, ok := f.get(f.majorOf(d)); ok {
			srv = targetSrv
		}
		// Take a safety backup before touching the existing database.
		backupDir := filepath.Join(f.o.Layout.BackupsDir(), "safety")
		_ = os.MkdirAll(backupDir, 0o700)
		safetyBackup = filepath.Join(backupDir, fmt.Sprintf("%s-before-restore-%s.dump", d.Name, time.Now().Format("20060102-150405")))
		if err := f.Dump(ctx, d.Name, safetyBackup); err != nil {
			return ElsewhereResult{}, fmt.Errorf("take safety backup before replace: %w", err)
		}
		dbView = srv.view(d)
	} else {
		// Create a fresh database (for a site, or standalone).
		if siteName != "" {
			// If site already has a database, replace it with a safety backup.
			if existing, err := f.SiteDatabase(ctx, siteName); err == nil && existing != nil {
				return f.restoreArchiveIntoTarget(ctx, srv, dumpPath, format, existing.Name, siteName, envKey, "replace", exts)
			}
			db, err := f.CreateDatabaseOn(ctx, siteName, envKey, true, srv.major)
			if err != nil {
				return ElsewhereResult{}, err
			}
			dbName = db.Name
			dbView = db
		} else {
			if dbName == "" {
				dbName = "imported_" + time.Now().Format("20060102_150405")
			}
			db, u, err := f.CreateStandaloneDatabase(ctx, srv.major, dbName)
			if err != nil {
				return ElsewhereResult{}, err
			}
			dbName = db.Name
			createdURL = u
			dbView = db
		}
	}

	if format == FormatPlain {
		if err := srv.restorePlainSQL(ctx, dbName, dumpPath, packs); err != nil {
			return ElsewhereResult{}, err
		}
	} else {
		client, ok := srv.installed()
		if !ok {
			return ElsewhereResult{}, invalidState("PostgreSQL isn't installed.")
		}
		if err := srv.restoreDatabase(ctx, dbName, dumpPath, restoreOpts{foreign: true, client: client, packs: packs}); err != nil {
			return ElsewhereResult{}, err
		}
	}

	// Record any extension packs on the database record.
	if len(packIDs) > 0 {
		if rec, err := f.o.Store.GetDatabase(ctx, dbName); err == nil {
			merged := mergeUnique(rec.Packs, packIDs)
			_ = f.o.Store.SetDatabasePacks(ctx, dbName, merged)
		}
	}
	srv.refreshStats(ctx)
	if rec, err := f.o.Store.GetDatabase(ctx, dbName); err == nil {
		dbView = srv.view(rec)
	}

	return ElsewhereResult{
		Database:     dbView,
		Server:       srv.major,
		URL:          createdURL,
		SafetyBackup: safetyBackup,
		Site:         siteName,
	}, nil
}

// restorePlainSQL runs a plain .sql dump inside a single transaction via psql.
func (m *server) restorePlainSQL(ctx context.Context, db, file string, packs []Pack) error {
	pg, c, superPW, err := m.running(ctx)
	if err != nil {
		return err
	}
	for _, p := range packs {
		for _, stmt := range p.PreRestore {
			if _, err := m.psql(ctx, pg, c.Port, superPW, db, stmt); err != nil {
				return fmt.Errorf("pre-restore (%s): %w", p.Name, err)
			}
		}
	}
	args := []string{
		"-w", "-h", "localhost", "-p", strconv.Itoa(c.Port),
		"-U", SuperUser, "-d", db,
		"--single-transaction", "-v", "ON_ERROR_STOP=1",
		"-f", file,
	}
	res, err := m.client.Run(ctx, pg.Exe("psql"), args, m.clientEnv(pg, superPW), "")
	if err != nil {
		return err
	}
	if res.Code != 0 {
		return fmt.Errorf("psql restore exited with code %d: %s", res.Code, firstLine(res.Stderr))
	}
	for _, p := range packs {
		for _, stmt := range p.PostRestore {
			if _, err := m.psql(ctx, pg, c.Port, superPW, db, stmt); err != nil {
				return fmt.Errorf("post-restore (%s): %w", p.Name, err)
			}
		}
	}
	return nil
}

// ---- Previous address (per site) -------------------------------------------

func (f *Manager) savePreviousAddress(ctx context.Context, siteID int64, envKey, rawURL string) error {
	payload, err := json.Marshal(storedPreviousDB{EnvKey: envKey, URL: rawURL, SavedAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	sealed, err := f.o.Secrets.Seal(payload, prevDBAAD(siteID))
	if err != nil {
		return err
	}
	return f.o.Store.PutSitePreviousDatabaseAddress(ctx, siteID, sealed)
}

func (f *Manager) loadPreviousAddress(ctx context.Context, siteName string) (int64, store.PreviousDatabaseAddress, error) {
	site, err := f.o.Store.GetSiteByName(ctx, siteName)
	if err != nil {
		return 0, store.PreviousDatabaseAddress{}, err
	}
	addr, err := f.o.Store.GetSitePreviousDatabaseAddress(ctx, site.ID)
	return site.ID, addr, err
}

func (f *Manager) openPreviousAddress(siteID int64, addr store.PreviousDatabaseAddress) (storedPreviousDB, error) {
	aad := prevDBAAD(siteID)
	if addr.LegacySiteName != "" {
		aad = []byte("postgres/prev_db/" + addr.LegacySiteName)
	}
	plain, err := f.o.Secrets.Open(addr.Ciphertext, aad)
	if err != nil {
		return storedPreviousDB{}, err
	}
	var rec storedPreviousDB
	if err := json.Unmarshal(plain, &rec); err != nil {
		return storedPreviousDB{}, err
	}
	return rec, nil
}

// PreviousAddress returns the site's saved previous database address (masked).
func (f *Manager) PreviousAddress(ctx context.Context, siteName string) (PreviousAddress, error) {
	siteID, addr, err := f.loadPreviousAddress(ctx, siteName)
	if errors.Is(err, store.ErrNotFound) {
		return PreviousAddress{}, nil
	}
	if err != nil {
		return PreviousAddress{}, err
	}
	rec, err := f.openPreviousAddress(siteID, addr)
	if err != nil {
		return PreviousAddress{}, nil
	}
	return PreviousAddress{
		HasPrevious: true,
		EnvKey:      rec.EnvKey,
		MaskedURL:   MaskPostgresURL(rec.URL),
		SavedAt:     rec.SavedAt,
	}, nil
}

// SwitchBackPreviousAddress restores the site's env var to the saved previous
// database address.
func (f *Manager) SwitchBackPreviousAddress(ctx context.Context, siteName string) error {
	siteID, addr, err := f.loadPreviousAddress(ctx, siteName)
	if errors.Is(err, store.ErrNotFound) {
		return &Error{Kind: KindNotFound, Message: "There's no saved previous database address for this site."}
	}
	if err != nil {
		return err
	}
	rec, err := f.openPreviousAddress(siteID, addr)
	if err != nil {
		return err
	}
	envKey := rec.EnvKey
	if envKey == "" {
		envKey = DefaultEnvKey
	}
	return f.o.Env.SetVarForSite(ctx, siteName, siteID, envKey, rec.URL)
}

// ForgetPreviousAddress removes the saved previous database address for a site.
func (f *Manager) ForgetPreviousAddress(ctx context.Context, siteName string) error {
	site, err := f.o.Store.GetSiteByName(ctx, siteName)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return f.o.Store.DeleteSitePreviousDatabaseAddress(ctx, site.ID)
}

func mergeUnique(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range a {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range b {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
