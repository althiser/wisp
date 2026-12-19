package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Database is a managed PostgreSQL database (and the role of the same
// name). SiteID is 0 for a database kept after its site was deleted.
type Database struct {
	Name      string
	SiteID    int64
	EnvKey    string
	Password  []byte // sealed
	CreatedAt time.Time
	// Backup is the database's own backup settings (JSON owned by package
	// backup); "" means the global defaults. PutDatabase never changes it;
	// SetDatabaseBackup does.
	Backup string
	// Server is the major version of the PostgreSQL server the database
	// lives on (0 = the default server). Packs are the extension packs
	// installed in it (SPEC section 22).
	Server int
	Packs  []string
}

const dbCols = `name, site_id, env_key, password, created_at, backup, server, packs`

func scanDatabase(row interface{ Scan(...any) error }) (Database, error) {
	var d Database
	var site sql.NullInt64
	var created sql.NullInt64
	var packs string
	if err := row.Scan(&d.Name, &site, &d.EnvKey, &d.Password, &created, &d.Backup, &d.Server, &packs); err != nil {
		return Database{}, err
	}
	d.SiteID = site.Int64
	d.CreatedAt = fromMillis(created)
	if packs != "" {
		json.Unmarshal([]byte(packs), &d.Packs)
	}
	return d, nil
}

// PutDatabase inserts d, or replaces the row of the same name.
func (s *Store) PutDatabase(ctx context.Context, d Database) error {
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO databases(name, site_id, env_key, password, created_at, server, packs) VALUES(?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET site_id = excluded.site_id, env_key = excluded.env_key, password = excluded.password,
		 server = excluded.server, packs = excluded.packs`,
		d.Name, nullID(d.SiteID), d.EnvKey, d.Password, toMillis(d.CreatedAt), d.Server, packsJSON(d.Packs))
	if err != nil {
		return fmt.Errorf("save database %s: %w", d.Name, classify(err))
	}
	return nil
}

// GetDatabase returns the database named name, or ErrNotFound.
func (s *Store) GetDatabase(ctx context.Context, name string) (Database, error) {
	d, err := scanDatabase(s.db.QueryRowContext(ctx, `SELECT `+dbCols+` FROM databases WHERE name = ?`, name))
	if err != nil {
		return Database{}, fmt.Errorf("get database %s: %w", name, classify(err))
	}
	return d, nil
}

// GetSiteDatabase returns the site's database, or ErrNotFound.
func (s *Store) GetSiteDatabase(ctx context.Context, siteID int64) (Database, error) {
	d, err := scanDatabase(s.db.QueryRowContext(ctx, `SELECT `+dbCols+` FROM databases WHERE site_id = ?`, siteID))
	if err != nil {
		return Database{}, fmt.Errorf("get database of site %d: %w", siteID, classify(err))
	}
	return d, nil
}

// ListDatabases returns every database, by name.
func (s *Store) ListDatabases(ctx context.Context) ([]Database, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+dbCols+` FROM databases ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	defer rows.Close()
	var out []Database
	for rows.Next() {
		d, err := scanDatabase(rows)
		if err != nil {
			return nil, fmt.Errorf("list databases: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	return out, nil
}

// DeleteDatabase removes the row named name (ErrNotFound if missing).
func (s *Store) DeleteDatabase(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM databases WHERE name = ?`, name)
	return rowsAffected(res, err, "delete database "+name)
}

// SetDatabaseBackup stores the database's own backup settings ("" clears
// them). ErrNotFound if there is no such database.
func (s *Store) SetDatabaseBackup(ctx context.Context, name, backup string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE databases SET backup = ? WHERE name = ?`, backup, name)
	return rowsAffected(res, err, "save backup settings of database "+name)
}

func packsJSON(p []string) string {
	if len(p) == 0 {
		return ""
	}
	b, _ := json.Marshal(p)
	return string(b)
}

// DatabaseMove describes the switch after the destination has been restored.
// From is the resolved major version (Source.Server can be zero for legacy rows).
type DatabaseMove struct {
	Source   Database
	From, To int
	Site     string
	Packs    []string
}

// CommitDatabaseMove switches the active server, records the retained copy,
// and writes the site's connection variable in one local transaction.
func (s *Store) CommitDatabaseMove(ctx context.Context, move DatabaseMove, env EnvPatch) error {
	d := move.Source
	if d.SiteID != env.SiteID {
		return fmt.Errorf("site changed while moving database %s: %w", d.Name, ErrConflict)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE databases SET server = ?, packs = ?
			WHERE name = ? AND server = ? AND site_id IS ? AND env_key = ? AND password = ?`,
			move.To, packsJSON(move.Packs), d.Name, d.Server, nullID(d.SiteID), d.EnvKey, d.Password)
		if err := rowsAffected(res, err, "switch server of database "+d.Name); err != nil {
			return err
		}
		old := OldDatabase{Server: move.From, Name: d.Name, MovedTo: move.To, Site: move.Site}
		if err := putOldDatabase(ctx, tx, old); err != nil {
			return err
		}
		return env.apply(ctx, tx)
	})
}

// SetDatabaseServer records that the database now lives on server (a major
// version) with packs.
func (s *Store) SetDatabaseServer(ctx context.Context, name string, server int, packs []string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE databases SET server = ?, packs = ? WHERE name = ?`, server, packsJSON(packs), name)
	return rowsAffected(res, err, "save the server of database "+name)
}

// SetDatabasePacks records the extension packs installed in the database.
func (s *Store) SetDatabasePacks(ctx context.Context, name string, packs []string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE databases SET packs = ? WHERE name = ?`, packsJSON(packs), name)
	return rowsAffected(res, err, "save the packs of database "+name)
}
