package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// HTTPSDomain is a site domain's certificate source (SPEC section 17). A
// domain with no row has no HTTPS ("none").
type HTTPSDomain struct {
	Hostname string
	SiteID   int64
	Source   string // store | file | acme
	// Config is JSON owned by package https.
	Config string
	// File is the uploaded certificate and key, sealed with the secrets box
	// (source file only).
	File      []byte
	UpdatedAt time.Time
}

const httpsDomainCols = `hostname, site_id, source, config, file, updated_at`

func scanHTTPSDomain(row interface{ Scan(...any) error }) (HTTPSDomain, error) {
	var d HTTPSDomain
	var updated sql.NullInt64
	if err := row.Scan(&d.Hostname, &d.SiteID, &d.Source, &d.Config, &d.File, &updated); err != nil {
		return HTTPSDomain{}, err
	}
	d.UpdatedAt = fromMillis(updated)
	return d, nil
}

// PutHTTPSDomain inserts or replaces the row of d.Hostname.
func (s *Store) PutHTTPSDomain(ctx context.Context, d HTTPSDomain) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO https_domains(`+httpsDomainCols+`) VALUES(?, ?, ?, ?, ?, ?)
		 ON CONFLICT(hostname) DO UPDATE SET site_id = excluded.site_id, source = excluded.source,
		   config = excluded.config, file = excluded.file, updated_at = excluded.updated_at`,
		d.Hostname, d.SiteID, d.Source, d.Config, d.File, nowMillis())
	if err != nil {
		return fmt.Errorf("save HTTPS of %s: %w", d.Hostname, classify(err))
	}
	return nil
}

// GetHTTPSDomain returns the row of hostname, or ErrNotFound.
func (s *Store) GetHTTPSDomain(ctx context.Context, hostname string) (HTTPSDomain, error) {
	d, err := scanHTTPSDomain(s.db.QueryRowContext(ctx, `SELECT `+httpsDomainCols+` FROM https_domains WHERE hostname = ?`, hostname))
	if err != nil {
		return HTTPSDomain{}, fmt.Errorf("get HTTPS of %s: %w", hostname, classify(err))
	}
	return d, nil
}

// ListHTTPSDomains returns every row, by hostname.
func (s *Store) ListHTTPSDomains(ctx context.Context) ([]HTTPSDomain, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+httpsDomainCols+` FROM https_domains ORDER BY hostname`)
	if err != nil {
		return nil, fmt.Errorf("list HTTPS domains: %w", err)
	}
	defer rows.Close()
	var out []HTTPSDomain
	for rows.Next() {
		d, err := scanHTTPSDomain(rows)
		if err != nil {
			return nil, fmt.Errorf("list HTTPS domains: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list HTTPS domains: %w", err)
	}
	return out, nil
}

// DeleteHTTPSDomain removes hostname's row (none: not an error).
func (s *Store) DeleteHTTPSDomain(ctx context.Context, hostname string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM https_domains WHERE hostname = ?`, hostname); err != nil {
		return fmt.Errorf("delete HTTPS of %s: %w", hostname, classify(err))
	}
	return nil
}

// HTTPSRedirect reports a site's "Redirect HTTP to HTTPS" switch (on when
// never set).
func (s *Store) HTTPSRedirect(ctx context.Context, siteID int64) (bool, error) {
	var v int
	err := s.db.QueryRowContext(ctx, `SELECT redirect FROM https_sites WHERE site_id = ?`, siteID).Scan(&v)
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("get HTTPS redirect of site %d: %w", siteID, classify(err))
	}
	return v != 0, nil
}

// SetHTTPSRedirect saves a site's "Redirect HTTP to HTTPS" switch.
func (s *Store) SetHTTPSRedirect(ctx context.Context, siteID int64, on bool) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO https_sites(site_id, redirect) VALUES(?, ?) ON CONFLICT(site_id) DO UPDATE SET redirect = excluded.redirect`,
		siteID, boolInt(on))
	if err != nil {
		return fmt.Errorf("save HTTPS redirect of site %d: %w", siteID, classify(err))
	}
	return nil
}

// HTTPSRedirects returns the sites whose switch was set, by site ID.
func (s *Store) HTTPSRedirects(ctx context.Context) (map[int64]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT site_id, redirect FROM https_sites`)
	if err != nil {
		return nil, fmt.Errorf("list HTTPS redirects: %w", err)
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		var v int
		if err := rows.Scan(&id, &v); err != nil {
			return nil, fmt.Errorf("list HTTPS redirects: %w", err)
		}
		out[id] = v != 0
	}
	return out, rows.Err()
}
