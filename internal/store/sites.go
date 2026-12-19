package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// SiteType is how a site runs (SPEC section 4).
type SiteType string

// Site types.
const (
	SiteNext   SiteType = "nextjs"
	SiteNode   SiteType = "node"
	SiteStatic SiteType = "static"
)

// SourceKind is where a site's code comes from.
type SourceKind string

// Source kinds.
const (
	SourceGitHub SourceKind = "github" // SourceLocation is "owner/repo"
	SourceGit    SourceKind = "git"    // SourceLocation is a public Git URL
	SourceLocal  SourceKind = "local"  // SourceLocation is an absolute folder path
)

// DesiredState is what the supervisor should converge a site to.
type DesiredState string

// Desired states.
const (
	DesiredRunning DesiredState = "running"
	DesiredStopped DesiredState = "stopped"
)

// Commands are per-site overrides; an empty field means "detect".
type Commands struct {
	Install string
	Build   string
	Start   string
	Release string // optional release command, e.g. "pnpm db:migrate"
	// ReleaseDir is the folder the release command runs in: "" =
	// automatic (the app folder, else the top folder, else the one
	// workspace package that defines the scripts it runs; SPEC section 7),
	// "." = the top folder, else a folder relative to the release top
	// (slash form).
	ReleaseDir string
}

// Site is one hosted site.
type Site struct {
	ID             int64
	Name           string
	Type           SiteType
	SourceKind     SourceKind
	SourceLocation string
	SourceBranch   string
	RootDir        string // subfolder of the repo that holds package.json ("" = repo root)
	Commands       Commands
	OutputDir      string // static output folder override ("" = detect dist/ or build/)
	NodeVersion    string // pinned version or spec ("" = resolve from the project)
	HealthPath     string
	// Workspace: RootDir is an app of a pnpm or npm workspace at the repo
	// root, so install and build run at the repo root (SPEC section 4).
	Workspace bool
	// CopyAllFiles: a local-folder deploy copies every file and shares
	// none with the previous release (SPEC section 7).
	CopyAllFiles bool
	// LegacyOpenSSL: builds (and the app) run with Node's legacy OpenSSL
	// provider, for older webpack builds (SPEC section 7).
	LegacyOpenSSL bool
	// Standalone: a Next.js site with the detected start command starts
	// from the standalone build (node server.js) instead of next start
	// (SPEC section 7, "Next.js specifics"). Off by default; turned on by
	// the user, or by a deploy where only the standalone server started.
	Standalone bool
	// LiveFolder: a static site from a local folder with no build command
	// is served straight from that folder (joined with RootDir and
	// OutputDir) instead of a copied release, so files added there are live
	// at once (SPEC section 7, "Live folder"). Its releases are empty
	// placeholder folders; nothing ever deletes or writes the source.
	LiveFolder bool
	// TagPattern, for a GitHub site, makes it follow the newest tag
	// matching this glob (v*, release-*) instead of SourceBranch ("" =
	// follow the branch; SPEC section 7, "Triggers").
	TagPattern string
	// PortBase and PortCount are the site's block of local ports
	// [PortBase, PortBase+PortCount). Releases of the site take ports from
	// this block, so a swap always has a free port for the new release.
	PortBase         int
	PortCount        int
	AutoDeploy       bool
	Enabled          bool
	DesiredState     DesiredState
	CurrentReleaseID int64 // 0 = no release yet
	// Meta is opaque JSON owned by the engine (pending changes, detected
	// values); "" when unset.
	Meta string
	// Background are the site's background processes, in order (SPEC
	// section 5): run from the same release as the website, never routed.
	Background []BackgroundProcess
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// BackgroundProcess is one background process of a site.
type BackgroundProcess struct {
	Name    string `json:"name"`
	Dir     string `json:"dir"`     // folder relative to the release top, slash form; "" = the top
	Command string `json:"command"` // start command, as for the website
}

// ServesLive reports whether the site is served live from its source
// folder: LiveFolder is on and still applies (a static site from a local
// folder with no build command). A site that no longer qualifies deploys
// normally (copies), whatever LiveFolder says.
func (st Site) ServesLive() bool {
	return st.LiveFolder && st.Type == SiteStatic && st.SourceKind == SourceLocal && st.Commands.Build == ""
}

// FindBackground returns the background process called name, or nil.
func (st *Site) FindBackground(name string) *BackgroundProcess {
	for i := range st.Background {
		if st.Background[i].Name == name {
			return &st.Background[i]
		}
	}
	return nil
}

func encodeBackground(b []BackgroundProcess) string {
	if len(b) == 0 {
		return ""
	}
	out, _ := json.Marshal(b)
	return string(out)
}

func decodeBackground(s string) []BackgroundProcess {
	if s == "" {
		return nil
	}
	var b []BackgroundProcess
	if json.Unmarshal([]byte(s), &b) != nil {
		return nil
	}
	return b
}

// PortRange is the global range sites' port blocks are allocated from.
type PortRange struct {
	Min   int // first usable port, inclusive
	Max   int // last usable port, inclusive
	Block int // ports per site
}

// DefaultPortRange is used when the caller has no configured range.
func DefaultPortRange() PortRange { return PortRange{Min: 3100, Max: 3999, Block: 4} }

const siteColumns = `id, name, type, source_kind, source_location, source_branch, root_dir,
	install_cmd, build_cmd, start_cmd, release_cmd, output_dir, node_version, health_path,
	port_base, port_count, auto_deploy, enabled, desired_state, current_release_id, meta, workspace, background, copy_all_files, legacy_openssl, standalone, release_dir, tag_pattern, live_folder, created_at, updated_at`

func scanSite(row interface{ Scan(...any) error }) (Site, error) {
	var st Site
	var autoDeploy, enabled, workspace, copyAll, legacy, standalone, liveFolder int
	var cur sql.NullInt64
	var created, updated sql.NullInt64
	var background string
	err := row.Scan(&st.ID, &st.Name, &st.Type, &st.SourceKind, &st.SourceLocation, &st.SourceBranch, &st.RootDir,
		&st.Commands.Install, &st.Commands.Build, &st.Commands.Start, &st.Commands.Release, &st.OutputDir,
		&st.NodeVersion, &st.HealthPath, &st.PortBase, &st.PortCount, &autoDeploy, &enabled, &st.DesiredState,
		&cur, &st.Meta, &workspace, &background, &copyAll, &legacy, &standalone, &st.Commands.ReleaseDir, &st.TagPattern, &liveFolder, &created, &updated)
	if err != nil {
		return Site{}, err
	}
	st.AutoDeploy = autoDeploy != 0
	st.Enabled = enabled != 0
	st.Workspace = workspace != 0
	st.CopyAllFiles = copyAll != 0
	st.LegacyOpenSSL = legacy != 0
	st.Standalone = standalone != 0
	st.LiveFolder = liveFolder != 0
	st.Background = decodeBackground(background)
	st.CurrentReleaseID = cur.Int64
	st.CreatedAt = fromMillis(created)
	st.UpdatedAt = fromMillis(updated)
	return st, nil
}

func (st *Site) normalise() error {
	if st.Name == "" {
		return fmt.Errorf("site name is empty")
	}
	switch st.Type {
	case SiteNext, SiteNode, SiteStatic:
	default:
		return fmt.Errorf("unknown site type %q", st.Type)
	}
	switch st.SourceKind {
	case SourceGitHub, SourceGit, SourceLocal:
	default:
		return fmt.Errorf("unknown source kind %q", st.SourceKind)
	}
	if st.HealthPath == "" {
		st.HealthPath = "/"
	}
	if st.DesiredState == "" {
		st.DesiredState = DesiredStopped
	}
	if st.DesiredState != DesiredRunning && st.DesiredState != DesiredStopped {
		return fmt.Errorf("unknown desired state %q", st.DesiredState)
	}
	return nil
}

// CreateSite inserts st and returns it with ID and timestamps set. If
// st.PortBase is 0 a free block of ports.Block ports is allocated from ports
// (DefaultPortRange() if ports is the zero value); otherwise the given block
// must not overlap another site's. Name and port blocks are unique
// (ErrConflict).
func (s *Store) CreateSite(ctx context.Context, st Site, ports PortRange) (Site, error) {
	if err := st.normalise(); err != nil {
		return Site{}, fmt.Errorf("create site: %w", err)
	}
	if ports == (PortRange{}) {
		ports = DefaultPortRange()
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if st.PortBase == 0 {
			base, err := allocPorts(ctx, tx, ports)
			if err != nil {
				return err
			}
			st.PortBase, st.PortCount = base, ports.Block
		} else {
			if st.PortCount <= 0 {
				st.PortCount = ports.Block
			}
			if err := checkPortsFree(ctx, tx, st.PortBase, st.PortCount, 0); err != nil {
				return err
			}
		}
		now := nowMillis()
		res, err := tx.ExecContext(ctx, `INSERT INTO sites(name, type, source_kind, source_location, source_branch, root_dir,
			install_cmd, build_cmd, start_cmd, release_cmd, output_dir, node_version, health_path,
			port_base, port_count, auto_deploy, enabled, desired_state, current_release_id, meta, workspace, background, copy_all_files, legacy_openssl, standalone, release_dir, tag_pattern, live_folder, created_at, updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			st.Name, st.Type, st.SourceKind, st.SourceLocation, st.SourceBranch, st.RootDir,
			st.Commands.Install, st.Commands.Build, st.Commands.Start, st.Commands.Release, st.OutputDir,
			st.NodeVersion, st.HealthPath, st.PortBase, st.PortCount, boolInt(st.AutoDeploy), boolInt(st.Enabled),
			st.DesiredState, nullID(st.CurrentReleaseID), st.Meta, boolInt(st.Workspace), encodeBackground(st.Background), boolInt(st.CopyAllFiles), boolInt(st.LegacyOpenSSL), boolInt(st.Standalone), st.Commands.ReleaseDir, st.TagPattern, boolInt(st.LiveFolder), now, now)
		if err != nil {
			return classify(err)
		}
		st.ID, err = res.LastInsertId()
		st.CreatedAt = time.UnixMilli(now).UTC()
		st.UpdatedAt = st.CreatedAt
		return err
	})
	if err != nil {
		return Site{}, fmt.Errorf("create site %q: %w", st.Name, err)
	}
	return st, nil
}

// allocPorts returns the lowest block start in ports that overlaps no site.
func allocPorts(ctx context.Context, tx *sql.Tx, ports PortRange) (int, error) {
	if ports.Block <= 0 || ports.Min <= 0 || ports.Max < ports.Min {
		return 0, fmt.Errorf("invalid port range %+v", ports)
	}
	rows, err := tx.QueryContext(ctx, `SELECT port_base, port_count FROM sites ORDER BY port_base`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type blk struct{ base, count int }
	var used []blk
	for rows.Next() {
		var b blk
		if err := rows.Scan(&b.base, &b.count); err != nil {
			return 0, err
		}
		used = append(used, b)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for base := ports.Min; base+ports.Block-1 <= ports.Max; base += ports.Block {
		free := true
		for _, u := range used {
			if base < u.base+u.count && u.base < base+ports.Block {
				free = false
				break
			}
		}
		if free {
			return base, nil
		}
	}
	return 0, fmt.Errorf("%w: no free block of %d ports in %d-%d", ErrConflict, ports.Block, ports.Min, ports.Max)
}

func checkPortsFree(ctx context.Context, tx *sql.Tx, base, count int, exceptID int64) error {
	if base <= 0 || base+count-1 > 65535 {
		return fmt.Errorf("invalid port block %d+%d", base, count)
	}
	var other string
	err := tx.QueryRowContext(ctx,
		`SELECT name FROM sites WHERE id != ? AND port_base < ? AND ? < port_base + port_count LIMIT 1`,
		exceptID, base+count, base).Scan(&other)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: ports %d-%d overlap site %q", ErrConflict, base, base+count-1, other)
}

// GetSite returns the site with id.
func (s *Store) GetSite(ctx context.Context, id int64) (Site, error) {
	st, err := scanSite(s.db.QueryRowContext(ctx, `SELECT `+siteColumns+` FROM sites WHERE id = ?`, id))
	if err != nil {
		return Site{}, fmt.Errorf("get site %d: %w", id, classify(err))
	}
	return st, nil
}

// GetSiteByName returns the site called name.
func (s *Store) GetSiteByName(ctx context.Context, name string) (Site, error) {
	st, err := scanSite(s.db.QueryRowContext(ctx, `SELECT `+siteColumns+` FROM sites WHERE name = ?`, name))
	if err != nil {
		return Site{}, fmt.Errorf("get site %q: %w", name, classify(err))
	}
	return st, nil
}

// ListSites returns every site ordered by name.
func (s *Store) ListSites(ctx context.Context) ([]Site, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+siteColumns+` FROM sites ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	defer rows.Close()
	var out []Site
	for rows.Next() {
		st, err := scanSite(rows)
		if err != nil {
			return nil, fmt.Errorf("list sites: %w", err)
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	return out, nil
}

// UpdateSite writes every mutable field of st (all but ID and CreatedAt) and
// returns the stored row. The port block may be changed if it stays free.
func (s *Store) UpdateSite(ctx context.Context, st Site) (Site, error) {
	if err := st.normalise(); err != nil {
		return Site{}, fmt.Errorf("update site %d: %w", st.ID, err)
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := checkPortsFree(ctx, tx, st.PortBase, st.PortCount, st.ID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE sites SET name=?, type=?, source_kind=?, source_location=?, source_branch=?,
			root_dir=?, install_cmd=?, build_cmd=?, start_cmd=?, release_cmd=?, output_dir=?, node_version=?, health_path=?,
			port_base=?, port_count=?, auto_deploy=?, enabled=?, desired_state=?, current_release_id=?, meta=?, workspace=?, background=?, copy_all_files=?, legacy_openssl=?, standalone=?, release_dir=?, tag_pattern=?, live_folder=?, updated_at=?
			WHERE id = ?`,
			st.Name, st.Type, st.SourceKind, st.SourceLocation, st.SourceBranch, st.RootDir,
			st.Commands.Install, st.Commands.Build, st.Commands.Start, st.Commands.Release, st.OutputDir,
			st.NodeVersion, st.HealthPath, st.PortBase, st.PortCount, boolInt(st.AutoDeploy), boolInt(st.Enabled),
			st.DesiredState, nullID(st.CurrentReleaseID), st.Meta, boolInt(st.Workspace), encodeBackground(st.Background), boolInt(st.CopyAllFiles), boolInt(st.LegacyOpenSSL), boolInt(st.Standalone), st.Commands.ReleaseDir, st.TagPattern, boolInt(st.LiveFolder), nowMillis(), st.ID)
		return rowsAffected(res, err, "update")
	})
	if err != nil {
		return Site{}, fmt.Errorf("update site %d: %w", st.ID, classify(err))
	}
	return s.GetSite(ctx, st.ID)
}

// SetSiteDesiredState changes only the desired state.
func (s *Store) SetSiteDesiredState(ctx context.Context, id int64, state DesiredState) error {
	if state != DesiredRunning && state != DesiredStopped {
		return fmt.Errorf("set desired state of site %d: unknown state %q", id, state)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE sites SET desired_state = ?, updated_at = ? WHERE id = ?`, state, nowMillis(), id)
	return rowsAffected(res, err, fmt.Sprintf("set desired state of site %d", id))
}

// SetSiteCurrentRelease records which release is serving traffic (0 = none).
func (s *Store) SetSiteCurrentRelease(ctx context.Context, id, releaseID int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sites SET current_release_id = ?, updated_at = ? WHERE id = ?`,
		nullID(releaseID), nowMillis(), id)
	return rowsAffected(res, err, fmt.Sprintf("set current release of site %d", id))
}

// SetSiteMeta replaces only the site's Meta JSON.
func (s *Store) SetSiteMeta(ctx context.Context, id int64, meta string) error {
	return setSiteMeta(ctx, s.db, id, meta)
}

func setSiteMeta(ctx context.Context, db sqlWriter, id int64, meta string) error {
	res, err := db.ExecContext(ctx, `UPDATE sites SET meta = ?, updated_at = ? WHERE id = ?`, meta, nowMillis(), id)
	return rowsAffected(res, err, fmt.Sprintf("set meta of site %d", id))
}

// DeleteSite removes the site and, by cascade, its domains, environment
// variables, previous database address, releases and deploys. Its events
// are kept with no site.
func (s *Store) DeleteSite(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sites WHERE id = ?`, id)
	return rowsAffected(res, err, fmt.Sprintf("delete site %d", id))
}
