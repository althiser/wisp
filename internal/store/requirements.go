package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// SiteRequirement is one thing a site's code needs (SPEC section 21). Data
// is package requirements' JSON for it; NotNeeded is the user's
// acknowledgement; Path is the folder a found program is in (given to the
// site's processes on their PATH).
type SiteRequirement struct {
	SiteID    int64
	ID        string
	Data      string
	NotNeeded bool
	Path      string
	FoundAt   time.Time
	SeenAt    time.Time
}

const reqCols = `site_id, id, data, not_needed, path, found_at, seen_at`

func scanRequirement(row interface{ Scan(...any) error }) (SiteRequirement, error) {
	var r SiteRequirement
	var nn int
	var found, seen sql.NullInt64
	if err := row.Scan(&r.SiteID, &r.ID, &r.Data, &nn, &r.Path, &found, &seen); err != nil {
		return SiteRequirement{}, err
	}
	r.NotNeeded = nn != 0
	r.FoundAt, r.SeenAt = fromMillis(found), fromMillis(seen)
	return r, nil
}

// ReplaceSiteRequirements makes rows the site's requirements: new IDs are
// added (and returned), known ones get the new data and keep their
// acknowledgement, path and first-found time, and IDs no longer found are
// removed. NotNeeded and Path of rows are used for new IDs only.
func (s *Store) ReplaceSiteRequirements(ctx context.Context, siteID int64, rows []SiteRequirement) (added []string, err error) {
	now := nowMillis()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		have := map[string]bool{}
		q, err := tx.QueryContext(ctx, `SELECT id FROM site_requirements WHERE site_id = ?`, siteID)
		if err != nil {
			return err
		}
		for q.Next() {
			var id string
			if err := q.Scan(&id); err != nil {
				q.Close()
				return err
			}
			have[id] = true
		}
		q.Close()
		keep := map[string]bool{}
		for _, r := range rows {
			keep[r.ID] = true
			if have[r.ID] {
				if _, err := tx.ExecContext(ctx, `UPDATE site_requirements SET data = ?, seen_at = ? WHERE site_id = ? AND id = ?`,
					r.Data, now, siteID, r.ID); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO site_requirements(`+reqCols+`) VALUES(?, ?, ?, ?, ?, ?, ?)`,
				siteID, r.ID, r.Data, boolInt(r.NotNeeded), r.Path, now, now); err != nil {
				return err
			}
			added = append(added, r.ID)
		}
		for id := range have {
			if !keep[id] {
				if _, err := tx.ExecContext(ctx, `DELETE FROM site_requirements WHERE site_id = ? AND id = ?`, siteID, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("save requirements of site %d: %w", siteID, classify(err))
	}
	return added, nil
}

// ListSiteRequirements returns the site's requirements in the order they
// were first found.
func (s *Store) ListSiteRequirements(ctx context.Context, siteID int64) ([]SiteRequirement, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+reqCols+` FROM site_requirements WHERE site_id = ? ORDER BY found_at, id`, siteID)
	if err != nil {
		return nil, fmt.Errorf("list requirements of site %d: %w", siteID, err)
	}
	defer rows.Close()
	var out []SiteRequirement
	for rows.Next() {
		r, err := scanRequirement(rows)
		if err != nil {
			return nil, fmt.Errorf("list requirements of site %d: %w", siteID, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetRequirementNotNeeded records or withdraws the acknowledgement of one
// requirement; ErrNotFound when the site has no such requirement.
func (s *Store) SetRequirementNotNeeded(ctx context.Context, siteID int64, id string, notNeeded bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE site_requirements SET not_needed = ? WHERE site_id = ? AND id = ?`, boolInt(notNeeded), siteID, id)
	return rowsAffected(res, err, fmt.Sprintf("requirement %s of site %d", id, siteID))
}

// SetRequirementPath records the folder a requirement's program was found
// in ("" none); ErrNotFound when the site has no such requirement.
func (s *Store) SetRequirementPath(ctx context.Context, siteID int64, id, path string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE site_requirements SET path = ? WHERE site_id = ? AND id = ?`, path, siteID, id)
	return rowsAffected(res, err, fmt.Sprintf("requirement %s of site %d", id, siteID))
}
