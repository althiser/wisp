package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Backup run statuses.
const (
	BackupRunning   = "running"
	BackupSucceeded = "succeeded"
	BackupFailed    = "failed"
)

// BackupRun is one backup or restore of a site (package backup owns the
// kinds and Meta). Database is the site's database name at the time ("" if
// it had none); runs from before whole-site backups have it set too.
type BackupRun struct {
	ID          int64
	Site        string
	Database    string
	Kind        string
	Status      string
	File        string // file name at the destination
	Destination string // the folder it went to (or came from, for a restore)
	SizeBytes   int64
	SHA256      string
	ErrorCode   string
	Error       string
	Meta        string // JSON owned by package backup
	StartedAt   time.Time
	FinishedAt  time.Time
}

const backupRunCols = `id, site, database, kind, status, file, destination, size_bytes, sha256, error_code, error, meta, started_at, finished_at`

func scanBackupRun(row interface{ Scan(...any) error }) (BackupRun, error) {
	var r BackupRun
	var started, finished sql.NullInt64
	if err := row.Scan(&r.ID, &r.Site, &r.Database, &r.Kind, &r.Status, &r.File, &r.Destination, &r.SizeBytes, &r.SHA256,
		&r.ErrorCode, &r.Error, &r.Meta, &started, &finished); err != nil {
		return BackupRun{}, err
	}
	r.StartedAt, r.FinishedAt = fromMillis(started), fromMillis(finished)
	return r, nil
}

// AddBackupRun inserts r (StartedAt defaults to now) and returns it with
// its ID.
func (s *Store) AddBackupRun(ctx context.Context, r BackupRun) (BackupRun, error) {
	if r.StartedAt.IsZero() {
		r.StartedAt = time.Now()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO backup_runs(site, database, kind, status, file, destination, size_bytes, sha256, error_code, error, meta, started_at, finished_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Site, r.Database, r.Kind, r.Status, r.File, r.Destination, r.SizeBytes, r.SHA256, r.ErrorCode, r.Error, r.Meta,
		toMillis(r.StartedAt), toMillis(r.FinishedAt))
	if err != nil {
		return BackupRun{}, fmt.Errorf("add backup run of %s: %w", r.Site, classify(err))
	}
	r.ID, _ = res.LastInsertId()
	return r, nil
}

// UpdateBackupRun saves every field of r but ID, Site, Kind and StartedAt.
func (s *Store) UpdateBackupRun(ctx context.Context, r BackupRun) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE backup_runs SET database = ?, status = ?, file = ?, destination = ?, size_bytes = ?, sha256 = ?, error_code = ?, error = ?, meta = ?, finished_at = ?
		 WHERE id = ?`,
		r.Database, r.Status, r.File, r.Destination, r.SizeBytes, r.SHA256, r.ErrorCode, r.Error, r.Meta, toMillis(r.FinishedAt), r.ID)
	return rowsAffected(res, err, fmt.Sprintf("update backup run %d", r.ID))
}

// ListBackupRuns returns the newest limit runs of a site, newest first.
func (s *Store) ListBackupRuns(ctx context.Context, site string, limit int) ([]BackupRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+backupRunCols+` FROM backup_runs WHERE site = ? ORDER BY id DESC LIMIT ?`, site, limit)
	if err != nil {
		return nil, fmt.Errorf("list backup runs of %s: %w", site, err)
	}
	defer rows.Close()
	var out []BackupRun
	for rows.Next() {
		r, err := scanBackupRun(rows)
		if err != nil {
			return nil, fmt.Errorf("list backup runs of %s: %w", site, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LastBackupRun returns the newest run of a site whose kind is one of kinds
// (any kind if none are given), or ErrNotFound.
func (s *Store) LastBackupRun(ctx context.Context, site string, kinds ...string) (BackupRun, error) {
	q := `SELECT ` + backupRunCols + ` FROM backup_runs WHERE site = ?`
	args := []any{site}
	if len(kinds) > 0 {
		q += ` AND kind IN (?` + repeat(",?", len(kinds)-1) + `)`
		for _, k := range kinds {
			args = append(args, k)
		}
	}
	r, err := scanBackupRun(s.db.QueryRowContext(ctx, q+` ORDER BY id DESC LIMIT 1`, args...))
	if err != nil {
		return BackupRun{}, fmt.Errorf("last backup run of %s: %w", site, classify(err))
	}
	return r, nil
}

func repeat(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
}

// FailUnfinishedBackupRuns marks every run still "running" as failed with
// code and message (NextServer stopped during it) and returns how many.
func (s *Store) FailUnfinishedBackupRuns(ctx context.Context, code, message string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE backup_runs SET status = ?, error_code = ?, error = ?, finished_at = ? WHERE status = ?`,
		BackupFailed, code, message, nowMillis(), BackupRunning)
	if err != nil {
		return 0, fmt.Errorf("close unfinished backup runs: %w", err)
	}
	return res.RowsAffected()
}

// PruneBackupRuns keeps the newest keep runs of a site.
func (s *Store) PruneBackupRuns(ctx context.Context, site string, keep int) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM backup_runs WHERE site = ? AND id NOT IN (SELECT id FROM backup_runs WHERE site = ? ORDER BY id DESC LIMIT ?)`,
		site, site, keep)
	if err != nil {
		return fmt.Errorf("prune backup runs of %s: %w", site, err)
	}
	return nil
}

// GetSiteBackup returns the site's own backup settings ("" = the global
// defaults). ErrNotFound if there is no such site.
func (s *Store) GetSiteBackup(ctx context.Context, siteID int64) (string, error) {
	var v string
	if err := s.db.QueryRowContext(ctx, `SELECT backup FROM sites WHERE id = ?`, siteID).Scan(&v); err != nil {
		return "", fmt.Errorf("get backup settings of site %d: %w", siteID, classify(err))
	}
	return v, nil
}

// SetSiteBackup stores the site's own backup settings ("" clears them).
func (s *Store) SetSiteBackup(ctx context.Context, siteID int64, backup string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sites SET backup = ? WHERE id = ?`, backup, siteID)
	return rowsAffected(res, err, fmt.Sprintf("save backup settings of site %d", siteID))
}
