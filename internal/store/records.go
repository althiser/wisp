package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// ---- domains ----

// Domain is a hostname routed to a site.
type Domain struct {
	ID        int64
	SiteID    int64
	Hostname  string // lower-case, no trailing dot
	CreatedAt time.Time
}

// NormaliseHostname lower-cases host, trims spaces and a trailing dot, and
// rejects values that cannot be a hostname.
func NormaliseHostname(host string) (string, error) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || len(h) > 253 {
		return "", fmt.Errorf("invalid hostname %q", host)
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 {
			return "", fmt.Errorf("invalid hostname %q", host)
		}
		for i, r := range label {
			ok := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' && i > 0 && i < len(label)-1
			if !ok && !(r == '*' && label == "*") {
				return "", fmt.Errorf("invalid hostname %q", host)
			}
		}
	}
	return h, nil
}

// AddDomain routes hostname to siteID. Hostnames are unique (ErrConflict).
func (s *Store) AddDomain(ctx context.Context, siteID int64, hostname string) (Domain, error) {
	h, err := NormaliseHostname(hostname)
	if err != nil {
		return Domain{}, fmt.Errorf("add domain: %w", err)
	}
	now := nowMillis()
	res, err := s.db.ExecContext(ctx, `INSERT INTO domains(site_id, hostname, created_at) VALUES(?,?,?)`, siteID, h, now)
	if err != nil {
		return Domain{}, fmt.Errorf("add domain %q to site %d: %w", h, siteID, classify(err))
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Domain{}, fmt.Errorf("add domain %q: %w", h, err)
	}
	return Domain{ID: id, SiteID: siteID, Hostname: h, CreatedAt: time.UnixMilli(now).UTC()}, nil
}

// RemoveDomain deletes the domain with id.
func (s *Store) RemoveDomain(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM domains WHERE id = ?`, id)
	return rowsAffected(res, err, fmt.Sprintf("remove domain %d", id))
}

func (s *Store) queryDomains(ctx context.Context, what, q string, args ...any) ([]Domain, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer rows.Close()
	var out []Domain
	for rows.Next() {
		var d Domain
		var created sql.NullInt64
		if err := rows.Scan(&d.ID, &d.SiteID, &d.Hostname, &created); err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		d.CreatedAt = fromMillis(created)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return out, nil
}

// ListDomains returns the domains of one site.
func (s *Store) ListDomains(ctx context.Context, siteID int64) ([]Domain, error) {
	return s.queryDomains(ctx, fmt.Sprintf("list domains of site %d", siteID),
		`SELECT id, site_id, hostname, created_at FROM domains WHERE site_id = ? ORDER BY hostname`, siteID)
}

// ListAllDomains returns every domain (for building the proxy routing table).
func (s *Store) ListAllDomains(ctx context.Context) ([]Domain, error) {
	return s.queryDomains(ctx, "list domains",
		`SELECT id, site_id, hostname, created_at FROM domains ORDER BY hostname`)
}

// FindDomain returns the domain record for hostname.
func (s *Store) FindDomain(ctx context.Context, hostname string) (Domain, error) {
	h, err := NormaliseHostname(hostname)
	if err != nil {
		return Domain{}, fmt.Errorf("find domain: %w", err)
	}
	ds, err := s.queryDomains(ctx, "find domain", `SELECT id, site_id, hostname, created_at FROM domains WHERE hostname = ?`, h)
	if err != nil {
		return Domain{}, err
	}
	if len(ds) == 0 {
		return Domain{}, fmt.Errorf("find domain %q: %w", h, ErrNotFound)
	}
	return ds[0], nil
}

// ---- environment variables ----

// EnvVar is one encrypted site variable. Ciphertext is produced by package
// secrets; the store never sees plaintext.
type EnvVar struct {
	SiteID     int64
	Key        string
	Ciphertext []byte
	UpdatedAt  time.Time
}

func validEnvKey(k string) error {
	if k == "" || strings.ContainsAny(k, "=\x00") {
		return fmt.Errorf("invalid environment variable name %q", k)
	}
	return nil
}

type sqlWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// EnvPatch holds the encrypted writes and resulting site metadata for one
// change. A nil Meta leaves metadata alone (a no-op variable change).
type EnvPatch struct {
	SiteID int64
	Set    []EnvVar
	Delete []string
	Meta   *string
}

func (s *Store) ApplyEnvPatch(ctx context.Context, patch EnvPatch) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		return patch.apply(ctx, tx)
	})
}

func (p EnvPatch) apply(ctx context.Context, tx *sql.Tx) error {
	for _, v := range p.Set {
		if err := setEnvVar(ctx, tx, p.SiteID, v.Key, v.Ciphertext); err != nil {
			return err
		}
	}
	for _, key := range p.Delete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM env_vars WHERE site_id = ? AND key = ?`, p.SiteID, key); err != nil {
			return fmt.Errorf("delete env var %q of site %d: %w", key, p.SiteID, classify(err))
		}
	}
	if p.Meta != nil {
		return setSiteMeta(ctx, tx, p.SiteID, *p.Meta)
	}
	return nil
}

// SetEnvVar inserts or replaces one variable.
func (s *Store) SetEnvVar(ctx context.Context, siteID int64, key string, ciphertext []byte) error {
	return setEnvVar(ctx, s.db, siteID, key, ciphertext)
}

func setEnvVar(ctx context.Context, db sqlWriter, siteID int64, key string, ciphertext []byte) error {
	if err := validEnvKey(key); err != nil {
		return fmt.Errorf("set env var: %w", err)
	}
	_, err := db.ExecContext(ctx, `INSERT INTO env_vars(site_id, key, ciphertext, updated_at) VALUES(?,?,?,?)
		ON CONFLICT(site_id, key) DO UPDATE SET ciphertext = excluded.ciphertext, updated_at = excluded.updated_at`,
		siteID, key, ciphertext, nowMillis())
	if err != nil {
		return fmt.Errorf("set env var %q of site %d: %w", key, siteID, classify(err))
	}
	return nil
}

// DeleteEnvVar removes one variable.
func (s *Store) DeleteEnvVar(ctx context.Context, siteID int64, key string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM env_vars WHERE site_id = ? AND key = ?`, siteID, key)
	return rowsAffected(res, err, fmt.Sprintf("delete env var %q of site %d", key, siteID))
}

// ListEnvVars returns the site's variables ordered by key.
func (s *Store) ListEnvVars(ctx context.Context, siteID int64) ([]EnvVar, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT site_id, key, ciphertext, updated_at FROM env_vars WHERE site_id = ? ORDER BY key`, siteID)
	if err != nil {
		return nil, fmt.Errorf("list env vars of site %d: %w", siteID, err)
	}
	defer rows.Close()
	var out []EnvVar
	for rows.Next() {
		var v EnvVar
		var upd sql.NullInt64
		if err := rows.Scan(&v.SiteID, &v.Key, &v.Ciphertext, &upd); err != nil {
			return nil, fmt.Errorf("list env vars of site %d: %w", siteID, err)
		}
		v.UpdatedAt = fromMillis(upd)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list env vars of site %d: %w", siteID, err)
	}
	return out, nil
}

// ReplaceEnvVars atomically replaces all of a site's variables with vars
// (key to ciphertext), as for a pasted .env file.
func (s *Store) ReplaceEnvVars(ctx context.Context, siteID int64, vars map[string][]byte) error {
	for k := range vars {
		if err := validEnvKey(k); err != nil {
			return fmt.Errorf("replace env vars of site %d: %w", siteID, err)
		}
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sites WHERE id = ?`, siteID).Scan(&one); err != nil {
			return classify(err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM env_vars WHERE site_id = ?`, siteID); err != nil {
			return err
		}
		now := nowMillis()
		for k, ct := range vars {
			if _, err := tx.ExecContext(ctx, `INSERT INTO env_vars(site_id, key, ciphertext, updated_at) VALUES(?,?,?,?)`,
				siteID, k, ct, now); err != nil {
				return classify(err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("replace env vars of site %d: %w", siteID, err)
	}
	return nil
}

// ---- releases ----

// ReleaseStatus is the lifecycle state of a release.
type ReleaseStatus string

// Release statuses.
const (
	ReleaseBuilding ReleaseStatus = "building" // fetched, install/build in progress
	ReleaseReady    ReleaseStatus = "ready"    // built, can be started or rolled back to
	ReleaseActive   ReleaseStatus = "active"   // serving traffic
	ReleaseRetired  ReleaseStatus = "retired"  // was active, kept for rollback
	ReleaseFailed   ReleaseStatus = "failed"   // build or health check failed
	// ReleaseResumable: built, but the deploy failed after the build
	// (release command, start, health check or swap). Its folder is kept
	// so "Try again" can resume without building again, until a later
	// deploy supersedes it.
	ReleaseResumable ReleaseStatus = "resumable"
	ReleasePruned    ReleaseStatus = "pruned" // folder deleted, row kept for history
)

// Release is one built copy of a site's code in sites/<site>/releases/<Ref>.
type Release struct {
	ID             int64
	SiteID         int64
	Ref            string // commit SHA, or a generated ID for local-folder sites
	Folder         string // absolute release folder
	NodeVersion    string
	PackageManager string // e.g. "pnpm@12.18.0" or "npm@11.2.0"
	Status         ReleaseStatus
	// Meta is opaque JSON owned by the deployer (deploy number, commit
	// details, how to start the release); "" when unset.
	Meta        string
	CreatedAt   time.Time
	ActivatedAt time.Time
}

const releaseColumns = `id, site_id, ref, folder, node_version, package_manager, status, meta, created_at, activated_at`

func scanRelease(row interface{ Scan(...any) error }) (Release, error) {
	var r Release
	var created, activated sql.NullInt64
	if err := row.Scan(&r.ID, &r.SiteID, &r.Ref, &r.Folder, &r.NodeVersion, &r.PackageManager, &r.Status, &r.Meta, &created, &activated); err != nil {
		return Release{}, err
	}
	r.CreatedAt, r.ActivatedAt = fromMillis(created), fromMillis(activated)
	return r, nil
}

// CreateRelease inserts r and returns it with ID and CreatedAt set.
func (s *Store) CreateRelease(ctx context.Context, r Release) (Release, error) {
	if r.Status == "" {
		r.Status = ReleaseBuilding
	}
	now := nowMillis()
	res, err := s.db.ExecContext(ctx, `INSERT INTO releases(site_id, ref, folder, node_version, package_manager, status, meta, created_at, activated_at)
		VALUES(?,?,?,?,?,?,?,?,?)`, r.SiteID, r.Ref, r.Folder, r.NodeVersion, r.PackageManager, r.Status, r.Meta, now, toMillis(r.ActivatedAt))
	if err != nil {
		return Release{}, fmt.Errorf("create release %q of site %d: %w", r.Ref, r.SiteID, classify(err))
	}
	if r.ID, err = res.LastInsertId(); err != nil {
		return Release{}, fmt.Errorf("create release: %w", err)
	}
	r.CreatedAt = time.UnixMilli(now).UTC()
	return r, nil
}

// GetRelease returns the release with id.
func (s *Store) GetRelease(ctx context.Context, id int64) (Release, error) {
	r, err := scanRelease(s.db.QueryRowContext(ctx, `SELECT `+releaseColumns+` FROM releases WHERE id = ?`, id))
	if err != nil {
		return Release{}, fmt.Errorf("get release %d: %w", id, classify(err))
	}
	return r, nil
}

// ListReleases returns a site's releases, newest first.
func (s *Store) ListReleases(ctx context.Context, siteID int64) ([]Release, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+releaseColumns+` FROM releases WHERE site_id = ? ORDER BY id DESC`, siteID)
	if err != nil {
		return nil, fmt.Errorf("list releases of site %d: %w", siteID, err)
	}
	defer rows.Close()
	var out []Release
	for rows.Next() {
		r, err := scanRelease(rows)
		if err != nil {
			return nil, fmt.Errorf("list releases of site %d: %w", siteID, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list releases of site %d: %w", siteID, err)
	}
	return out, nil
}

// SetReleaseStatus changes a release's status. Moving to ReleaseActive also
// stamps ActivatedAt.
func (s *Store) SetReleaseStatus(ctx context.Context, id int64, status ReleaseStatus) error {
	var res sql.Result
	var err error
	if status == ReleaseActive {
		res, err = s.db.ExecContext(ctx, `UPDATE releases SET status = ?, activated_at = ? WHERE id = ?`, status, nowMillis(), id)
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE releases SET status = ? WHERE id = ?`, status, id)
	}
	return rowsAffected(res, err, fmt.Sprintf("set status of release %d", id))
}

// UpdateRelease writes the mutable fields of r other than status: folder,
// node version, package manager and meta.
func (s *Store) UpdateRelease(ctx context.Context, r Release) error {
	res, err := s.db.ExecContext(ctx, `UPDATE releases SET folder=?, node_version=?, package_manager=?, meta=? WHERE id = ?`,
		r.Folder, r.NodeVersion, r.PackageManager, r.Meta, r.ID)
	return rowsAffected(res, err, fmt.Sprintf("update release %d", r.ID))
}

// DeleteRelease removes the release row (deploys keep a NULL release).
func (s *Store) DeleteRelease(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM releases WHERE id = ?`, id)
	return rowsAffected(res, err, fmt.Sprintf("delete release %d", id))
}

// ---- deploys ----

// DeployTrigger records what started a deploy.
type DeployTrigger string

// Deploy triggers.
const (
	TriggerCreate   DeployTrigger = "create" // first deploy of a new site
	TriggerManual   DeployTrigger = "manual"
	TriggerRedeploy DeployTrigger = "redeploy"
	TriggerAuto     DeployTrigger = "auto"
	TriggerRollback DeployTrigger = "rollback"
	TriggerImport   DeployTrigger = "import"
	// TriggerRetry: "Try again" of a failed deploy (the same source; it
	// resumes after the build when the build inputs are unchanged).
	TriggerRetry DeployTrigger = "retry"
)

// DeployStatus is the state of a deploy.
type DeployStatus string

// Deploy statuses.
const (
	DeployQueued    DeployStatus = "queued"
	DeployRunning   DeployStatus = "running"
	DeploySucceeded DeployStatus = "succeeded"
	DeployFailed    DeployStatus = "failed"
	DeployCanceled  DeployStatus = "canceled"
)

// Deploy is one run of the deploy pipeline.
type Deploy struct {
	ID     int64
	SiteID int64
	// Number is the per-site deploy number (1, 2, ...); CreateDeploy assigns
	// the next one when it is 0.
	Number    int64
	ReleaseID int64 // 0 until a release row exists
	Trigger   DeployTrigger
	Status    DeployStatus
	Step      string // current or failing pipeline step (fetch, install, build, ...)
	CommitSHA string
	Error     string // one-line failure summary for the UI
	LogPath   string
	// Meta is opaque JSON owned by the deployer (steps, error code, commit
	// details); "" when unset.
	Meta       string
	CreatedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time
}

const deployColumns = `id, site_id, number, release_id, trigger, status, step, commit_sha, error, log_path, meta, created_at, started_at, finished_at`

func scanDeploy(row interface{ Scan(...any) error }) (Deploy, error) {
	var d Deploy
	var rel, created, started, finished sql.NullInt64
	if err := row.Scan(&d.ID, &d.SiteID, &d.Number, &rel, &d.Trigger, &d.Status, &d.Step, &d.CommitSHA, &d.Error, &d.LogPath,
		&d.Meta, &created, &started, &finished); err != nil {
		return Deploy{}, err
	}
	d.ReleaseID = rel.Int64
	d.CreatedAt, d.StartedAt, d.FinishedAt = fromMillis(created), fromMillis(started), fromMillis(finished)
	return d, nil
}

// CreateDeploy inserts d (default status queued) and returns it with ID and
// CreatedAt set.
func (s *Store) CreateDeploy(ctx context.Context, d Deploy) (Deploy, error) {
	if d.Status == "" {
		d.Status = DeployQueued
	}
	if d.Trigger == "" {
		d.Trigger = TriggerManual
	}
	now := nowMillis()
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if d.Number == 0 {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(number), 0) + 1 FROM deploys WHERE site_id = ?`, d.SiteID).Scan(&d.Number); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO deploys(site_id, number, release_id, trigger, status, step, commit_sha, error, log_path,
			meta, created_at, started_at, finished_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			d.SiteID, d.Number, nullID(d.ReleaseID), d.Trigger, d.Status, d.Step, d.CommitSHA, d.Error, d.LogPath,
			d.Meta, now, toMillis(d.StartedAt), toMillis(d.FinishedAt))
		if err != nil {
			return classify(err)
		}
		d.ID, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return Deploy{}, fmt.Errorf("create deploy for site %d: %w", d.SiteID, err)
	}
	d.CreatedAt = time.UnixMilli(now).UTC()
	return d, nil
}

// GetDeploy returns the deploy with id.
func (s *Store) GetDeploy(ctx context.Context, id int64) (Deploy, error) {
	d, err := scanDeploy(s.db.QueryRowContext(ctx, `SELECT `+deployColumns+` FROM deploys WHERE id = ?`, id))
	if err != nil {
		return Deploy{}, fmt.Errorf("get deploy %d: %w", id, classify(err))
	}
	return d, nil
}

// ListDeploys returns up to limit of a site's deploys, newest first
// (limit <= 0 means 50).
func (s *Store) ListDeploys(ctx context.Context, siteID int64, limit int) ([]Deploy, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.queryDeploys(ctx, fmt.Sprintf("list deploys of site %d", siteID),
		`SELECT `+deployColumns+` FROM deploys WHERE site_id = ? ORDER BY id DESC LIMIT ?`, siteID, limit)
}

// ListDeploysBefore returns up to limit of a site's deploys whose Number is
// below beforeNumber (<= 0: no bound), newest first (limit <= 0 means 50).
func (s *Store) ListDeploysBefore(ctx context.Context, siteID, beforeNumber int64, limit int) ([]Deploy, error) {
	if beforeNumber <= 0 {
		return s.ListDeploys(ctx, siteID, limit)
	}
	if limit <= 0 {
		limit = 50
	}
	return s.queryDeploys(ctx, fmt.Sprintf("list deploys of site %d", siteID),
		`SELECT `+deployColumns+` FROM deploys WHERE site_id = ? AND number < ? ORDER BY id DESC LIMIT ?`, siteID, beforeNumber, limit)
}

// ListUnfinishedDeploys returns every queued or running deploy of every
// site, oldest first (for recovery at startup).
func (s *Store) ListUnfinishedDeploys(ctx context.Context) ([]Deploy, error) {
	return s.queryDeploys(ctx, "list unfinished deploys",
		`SELECT `+deployColumns+` FROM deploys WHERE status IN (?, ?) ORDER BY id`, DeployQueued, DeployRunning)
}

func (s *Store) queryDeploys(ctx context.Context, what, q string, args ...any) ([]Deploy, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer rows.Close()
	var out []Deploy
	for rows.Next() {
		d, err := scanDeploy(rows)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return out, nil
}

// UpdateDeploy writes the mutable fields of d: release, status, step,
// commit, error, log path, meta and the start and finish times.
func (s *Store) UpdateDeploy(ctx context.Context, d Deploy) error {
	res, err := s.db.ExecContext(ctx, `UPDATE deploys SET release_id=?, status=?, step=?, commit_sha=?, error=?, log_path=?,
		meta=?, started_at=?, finished_at=? WHERE id = ?`,
		nullID(d.ReleaseID), d.Status, d.Step, d.CommitSHA, d.Error, d.LogPath, d.Meta, toMillis(d.StartedAt), toMillis(d.FinishedAt), d.ID)
	return rowsAffected(res, err, fmt.Sprintf("update deploy %d", d.ID))
}

// FailInterruptedDeploys marks every queued or running deploy as failed with
// reason. Call it once at startup, before the deployer runs, so deploys cut
// short by a restart do not stay "running" forever. It returns the count.
func (s *Store) FailInterruptedDeploys(ctx context.Context, reason string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE deploys SET status = ?, error = ?, finished_at = ? WHERE status IN (?, ?)`,
		DeployFailed, reason, nowMillis(), DeployQueued, DeployRunning)
	if err != nil {
		return 0, fmt.Errorf("fail interrupted deploys: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("fail interrupted deploys: %w", err)
	}
	return n, nil
}

// ---- events ----

// Event is an entry in the activity feed (site started, crashed, deploy
// failed, backup failed, ...).
type Event struct {
	ID        int64
	SiteID    int64  // 0 = not tied to a site
	Level     string // "info", "warn" or "error"
	Kind      string // machine-readable kind, e.g. "site.crashed"
	Message   string
	CreatedAt time.Time
}

// EventFilter selects events for ListEvents.
type EventFilter struct {
	SiteID   int64 // 0 = all sites
	BeforeID int64 // 0 = newest; otherwise only events with ID < BeforeID (paging)
	Limit    int   // <= 0 means 100
}

// AddEvent records e and returns it with ID and CreatedAt set (CreatedAt is
// kept if already set).
func (s *Store) AddEvent(ctx context.Context, e Event) (Event, error) {
	if e.Level == "" {
		e.Level = "info"
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.UnixMilli(nowMillis()).UTC()
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO events(site_id, level, kind, message, created_at) VALUES(?,?,?,?,?)`,
		nullID(e.SiteID), e.Level, e.Kind, e.Message, toMillis(e.CreatedAt))
	if err != nil {
		return Event{}, fmt.Errorf("add event %q: %w", e.Kind, classify(err))
	}
	if e.ID, err = res.LastInsertId(); err != nil {
		return Event{}, fmt.Errorf("add event: %w", err)
	}
	return e, nil
}

// ListEvents returns events newest first.
func (s *Store) ListEvents(ctx context.Context, f EventFilter) ([]Event, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	q := `SELECT id, site_id, level, kind, message, created_at FROM events WHERE 1=1`
	var args []any
	if f.SiteID != 0 {
		q += ` AND site_id = ?`
		args = append(args, f.SiteID)
	}
	if f.BeforeID != 0 {
		q += ` AND id < ?`
		args = append(args, f.BeforeID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, f.Limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var site, created sql.NullInt64
		if err := rows.Scan(&e.ID, &site, &e.Level, &e.Kind, &e.Message, &created); err != nil {
			return nil, fmt.Errorf("list events: %w", err)
		}
		e.SiteID, e.CreatedAt = site.Int64, fromMillis(created)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	return out, nil
}

// PruneEvents deletes events created before cutoff and returns the count.
func (s *Store) PruneEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM events WHERE created_at < ?`, cutoff.UTC().UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("prune events: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("prune events: %w", err)
	}
	return n, nil
}
