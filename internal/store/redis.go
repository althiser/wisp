package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// SiteRedis is a site's Redis server (SPEC section 9a). Port is unique
// across sites; Password is sealed with the secrets box; MaxMemory is
// maxmemory in bytes. Enabled is false while Redis is turned off with its
// data kept.
type SiteRedis struct {
	SiteID    int64
	Port      int
	Password  []byte // sealed
	MaxMemory int64
	Enabled   bool
	CreatedAt time.Time
}

const redisCols = `site_id, port, password, max_memory, enabled, created_at`

func scanRedis(row interface{ Scan(...any) error }) (SiteRedis, error) {
	var r SiteRedis
	var enabled int
	var created sql.NullInt64
	if err := row.Scan(&r.SiteID, &r.Port, &r.Password, &r.MaxMemory, &enabled, &created); err != nil {
		return SiteRedis{}, err
	}
	r.Enabled = enabled != 0
	r.CreatedAt = fromMillis(created)
	return r, nil
}

// PutSiteRedis inserts r, or replaces the site's row (CreatedAt is kept).
// A port another site holds is ErrConflict.
func (s *Store) PutSiteRedis(ctx context.Context, r SiteRedis) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO site_redis(site_id, port, password, max_memory, enabled, created_at) VALUES(?, ?, ?, ?, ?, ?)
		 ON CONFLICT(site_id) DO UPDATE SET port = excluded.port, password = excluded.password,
		   max_memory = excluded.max_memory, enabled = excluded.enabled`,
		r.SiteID, r.Port, r.Password, r.MaxMemory, boolInt(r.Enabled), toMillis(r.CreatedAt))
	if err != nil {
		return fmt.Errorf("save Redis of site %d: %w", r.SiteID, classify(err))
	}
	return nil
}

// GetSiteRedis returns the site's Redis row, or ErrNotFound.
func (s *Store) GetSiteRedis(ctx context.Context, siteID int64) (SiteRedis, error) {
	r, err := scanRedis(s.db.QueryRowContext(ctx, `SELECT `+redisCols+` FROM site_redis WHERE site_id = ?`, siteID))
	if err != nil {
		return SiteRedis{}, fmt.Errorf("get Redis of site %d: %w", siteID, classify(err))
	}
	return r, nil
}

// ListSiteRedis returns every site's Redis row, by site ID.
func (s *Store) ListSiteRedis(ctx context.Context) ([]SiteRedis, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+redisCols+` FROM site_redis ORDER BY site_id`)
	if err != nil {
		return nil, fmt.Errorf("list Redis servers: %w", err)
	}
	defer rows.Close()
	var out []SiteRedis
	for rows.Next() {
		r, err := scanRedis(rows)
		if err != nil {
			return nil, fmt.Errorf("list Redis servers: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list Redis servers: %w", err)
	}
	return out, nil
}

// DeleteSiteRedis removes the site's row (ErrNotFound if missing).
func (s *Store) DeleteSiteRedis(ctx context.Context, siteID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM site_redis WHERE site_id = ?`, siteID)
	return rowsAffected(res, err, fmt.Sprintf("delete Redis of site %d", siteID))
}
