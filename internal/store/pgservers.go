package store

import (
	"context"
	"fmt"
	"time"
)

// PGServer is one installed PostgreSQL major version (SPEC section 22).
// The default server is the one earlier builds ran alone: it keeps the
// WISP-postgres service and the "postgres.superuser" setting.
type PGServer struct {
	Major     int
	Default   bool
	Enabled   bool
	DataDir   string
	Port      int
	Preload   string // shared_preload_libraries, comma-separated
	CreatedAt time.Time
}

const pgServerCols = `major, is_default, enabled, data_dir, port, preload, created_at`

func scanPGServer(row interface{ Scan(...any) error }) (PGServer, error) {
	var s PGServer
	var def, en int
	var created int64
	if err := row.Scan(&s.Major, &def, &en, &s.DataDir, &s.Port, &s.Preload, &created); err != nil {
		return PGServer{}, err
	}
	s.Default, s.Enabled = def != 0, en != 0
	s.CreatedAt = time.UnixMilli(created)
	return s, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// PutPGServer inserts s or replaces the row of its major version.
func (s *Store) PutPGServer(ctx context.Context, p PGServer) error {
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO pg_servers(`+pgServerCols+`) VALUES(?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(major) DO UPDATE SET is_default = excluded.is_default, enabled = excluded.enabled,
		 data_dir = excluded.data_dir, port = excluded.port, preload = excluded.preload`,
		p.Major, b2i(p.Default), b2i(p.Enabled), p.DataDir, p.Port, p.Preload, toMillis(p.CreatedAt))
	if err != nil {
		return fmt.Errorf("save PostgreSQL %d: %w", p.Major, classify(err))
	}
	return nil
}

// GetPGServer returns the server of a major version, or ErrNotFound.
func (s *Store) GetPGServer(ctx context.Context, major int) (PGServer, error) {
	p, err := scanPGServer(s.db.QueryRowContext(ctx, `SELECT `+pgServerCols+` FROM pg_servers WHERE major = ?`, major))
	if err != nil {
		return PGServer{}, fmt.Errorf("get PostgreSQL %d: %w", major, classify(err))
	}
	return p, nil
}

// ListPGServers returns every server, the default first, then newest first.
func (s *Store) ListPGServers(ctx context.Context) ([]PGServer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+pgServerCols+` FROM pg_servers ORDER BY is_default DESC, major DESC`)
	if err != nil {
		return nil, fmt.Errorf("list PostgreSQL servers: %w", err)
	}
	defer rows.Close()
	var out []PGServer
	for rows.Next() {
		p, err := scanPGServer(rows)
		if err != nil {
			return nil, fmt.Errorf("list PostgreSQL servers: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeletePGServer removes a server's row and its pack records.
func (s *Store) DeletePGServer(ctx context.Context, major int) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM pg_server_packs WHERE server = ?`, major); err != nil {
		return fmt.Errorf("delete PostgreSQL %d: %w", major, err)
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM pg_servers WHERE major = ?`, major)
	return rowsAffected(res, err, fmt.Sprintf("delete PostgreSQL %d", major))
}

// AddPGServerPack records that pack's files are in the server's build.
func (s *Store) AddPGServerPack(ctx context.Context, server int, pack string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pg_server_packs(server, pack, installed_at) VALUES(?, ?, ?) ON CONFLICT DO NOTHING`,
		server, pack, nowMillis())
	if err != nil {
		return fmt.Errorf("record pack %s: %w", pack, err)
	}
	return nil
}

// PGServerPacks lists the packs installed in a server's build.
func (s *Store) PGServerPacks(ctx context.Context, server int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT pack FROM pg_server_packs WHERE server = ? ORDER BY pack`, server)
	if err != nil {
		return nil, fmt.Errorf("list packs: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// OldDatabase is a database left on its old server by a move to another
// version, kept until the user deletes it.
type OldDatabase struct {
	Server  int
	Name    string
	MovedTo int
	Site    string
	MovedAt time.Time
}

// PutOldDatabase records an old copy.
func (s *Store) PutOldDatabase(ctx context.Context, o OldDatabase) error {
	return putOldDatabase(ctx, s.db, o)
}

func putOldDatabase(ctx context.Context, db sqlWriter, o OldDatabase) error {
	if o.MovedAt.IsZero() {
		o.MovedAt = time.Now()
	}
	_, err := db.ExecContext(ctx, `INSERT INTO pg_old_databases(server, name, moved_to, site, moved_at) VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(server, name) DO UPDATE SET moved_to = excluded.moved_to, site = excluded.site, moved_at = excluded.moved_at`,
		o.Server, o.Name, o.MovedTo, o.Site, toMillis(o.MovedAt))
	if err != nil {
		return fmt.Errorf("record the old copy of %s: %w", o.Name, err)
	}
	return nil
}

// ListOldDatabases returns every kept old copy.
func (s *Store) ListOldDatabases(ctx context.Context) ([]OldDatabase, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT server, name, moved_to, site, moved_at FROM pg_old_databases ORDER BY name, server`)
	if err != nil {
		return nil, fmt.Errorf("list old databases: %w", err)
	}
	defer rows.Close()
	var out []OldDatabase
	for rows.Next() {
		var o OldDatabase
		var at int64
		if err := rows.Scan(&o.Server, &o.Name, &o.MovedTo, &o.Site, &at); err != nil {
			return nil, err
		}
		o.MovedAt = time.UnixMilli(at)
		out = append(out, o)
	}
	return out, rows.Err()
}

// DeleteOldDatabase forgets an old copy (ErrNotFound if missing).
func (s *Store) DeleteOldDatabase(ctx context.Context, server int, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pg_old_databases WHERE server = ? AND name = ?`, server, name)
	return rowsAffected(res, err, "delete the old copy of "+name)
}
