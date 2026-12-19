package store

import (
	"context"
	"database/sql"
	"fmt"
)

const (
	// AuthPasswordKey is the settings key for the admin password hash.
	AuthPasswordKey = "auth.password"
	// AuthSessionPrefix prefixes the settings keys for persisted sessions.
	AuthSessionPrefix = "auth.session."
)

const (
	insertSetting      = `INSERT INTO settings(key, value, updated_at) VALUES(?, ?, ?)`
	deleteAuthSessions = `DELETE FROM settings WHERE key GLOB ? AND key <> ?`
)

// SetupAuth sets the first password and creates its session atomically.
// It returns ErrConflict if a password already exists.
func (s *Store) SetupAuth(ctx context.Context, password, sessionKey, sessionValue string) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := nowMillis()
		if _, err := tx.ExecContext(ctx, insertSetting, AuthPasswordKey, password, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, deleteAuthSessions, AuthSessionPrefix+"*", ""); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, insertSetting, sessionKey, sessionValue, now)
		return err
	})
	if err != nil {
		return fmt.Errorf("set up authentication: %w", classify(err))
	}
	return nil
}

// CreateAuthSession adds a session and optionally deletes the session it
// replaces. It returns ErrNotFound if password is no longer the stored hash.
func (s *Store) CreateAuthSession(ctx context.Context, password, key, value, replaceKey string) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO settings(key, value, updated_at)
			 SELECT ?, ?, ? WHERE EXISTS (SELECT 1 FROM settings WHERE key = ? AND value = ?)`,
			key, value, nowMillis(), AuthPasswordKey, password)
		if err := rowsAffected(res, err, "create session"); err != nil {
			return err
		}
		if replaceKey != "" {
			_, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, replaceKey)
			return err
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("save login: %w", classify(err))
	}
	return nil
}

// ChangeAuthPassword replaces the expected password hash and revokes all
// sessions except keepKey in one transaction. An empty keepKey revokes them
// all. It returns ErrNotFound if current is no longer the stored hash.
func (s *Store) ChangeAuthPassword(ctx context.Context, current, next, keepKey string) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE settings SET value = ?, updated_at = ? WHERE key = ? AND value = ?`,
			next, nowMillis(), AuthPasswordKey, current)
		if err := rowsAffected(res, err, "replace password"); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, deleteAuthSessions, AuthSessionPrefix+"*", keepKey)
		return err
	})
	if err != nil {
		return fmt.Errorf("change password and revoke sessions: %w", classify(err))
	}
	return nil
}

// DeleteAuthSessions revokes every persisted session.
func (s *Store) DeleteAuthSessions(ctx context.Context) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, deleteAuthSessions, AuthSessionPrefix+"*", "")
		return err
	})
	if err != nil {
		return fmt.Errorf("revoke sessions: %w", classify(err))
	}
	return nil
}
