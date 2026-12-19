package store

import (
	"context"
	"fmt"
)

// PreviousDatabaseAddress contains a site's sealed previous PostgreSQL address.
// LegacySiteName holds the name used as associated data for migrated ciphertext.
type PreviousDatabaseAddress struct {
	Ciphertext     []byte
	LegacySiteName string
}

// PutSitePreviousDatabaseAddress saves an address sealed for the site's ID.
func (s *Store) PutSitePreviousDatabaseAddress(ctx context.Context, siteID int64, ciphertext []byte) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO site_previous_database_addresses(site_id, ciphertext) VALUES(?, ?)
		 ON CONFLICT(site_id) DO UPDATE SET ciphertext = excluded.ciphertext, legacy_site_name = ''`,
		siteID, ciphertext)
	if err != nil {
		return fmt.Errorf("save previous database address of site %d: %w", siteID, classify(err))
	}
	return nil
}

// GetSitePreviousDatabaseAddress returns the site's address or ErrNotFound.
func (s *Store) GetSitePreviousDatabaseAddress(ctx context.Context, siteID int64) (PreviousDatabaseAddress, error) {
	var r PreviousDatabaseAddress
	err := s.db.QueryRowContext(ctx,
		`SELECT ciphertext, legacy_site_name FROM site_previous_database_addresses WHERE site_id = ?`, siteID).
		Scan(&r.Ciphertext, &r.LegacySiteName)
	if err != nil {
		return PreviousDatabaseAddress{}, fmt.Errorf("get previous database address of site %d: %w", siteID, classify(err))
	}
	return r, nil
}

// DeleteSitePreviousDatabaseAddress removes the saved address, if present.
func (s *Store) DeleteSitePreviousDatabaseAddress(ctx context.Context, siteID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM site_previous_database_addresses WHERE site_id = ?`, siteID)
	if err != nil {
		return fmt.Errorf("delete previous database address of site %d: %w", siteID, classify(err))
	}
	return nil
}
