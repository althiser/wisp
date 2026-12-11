//go:build windows

package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"nextserver/internal/store"
)

// ConnInfo holds the parameters needed to open a direct PostgreSQL
// connection (used by the database browser and copy engine).
type ConnInfo struct {
	Host     string
	Port     int
	Database string
	User     string
	Password string
	Major    int
}

// DatabaseConn returns the connection details for dbName on server major
// (major 0 means the database's recorded server, or the default server).
// When asAdmin is false, the database's own login is used; when asAdmin is
// true, the server's superuser ("postgres") is used.
func (f *Manager) DatabaseConn(ctx context.Context, major int, dbName string, asAdmin bool) (ConnInfo, error) {
	if dbName == "" {
		return ConnInfo{}, &Error{Kind: KindNotFound, Message: "There's no database with that name."}
	}
	var srv *server
	var rec store.Database
	hasRec := false
	if d, err := f.o.Store.GetDatabase(ctx, dbName); err == nil {
		rec = d
		hasRec = true
		if major == 0 {
			major = f.majorOf(d)
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return ConnInfo{}, err
	}
	if major == 0 {
		srv = f.def()
	} else {
		var ok bool
		srv, ok = f.get(major)
		if !ok {
			return ConnInfo{}, &Error{Kind: KindNotFound, Message: fmt.Sprintf("PostgreSQL %d isn't installed.", major)}
		}
	}
	_, c, superPW, err := srv.running(ctx)
	if err != nil {
		return ConnInfo{}, err
	}
	if asAdmin {
		return ConnInfo{
			Host:     "127.0.0.1",
			Port:     c.Port,
			Database: dbName,
			User:     "postgres",
			Password: superPW,
			Major:    srv.major,
		}, nil
	}
	if !hasRec || f.majorOf(rec) != srv.major {
		return ConnInfo{}, invalidState("NextServer doesn't have a saved login for this database. Turn on \"Run as administrator\" to open it.")
	}
	pw, err := f.o.Secrets.Open(rec.Password, dbAAD(rec.Name))
	if err != nil {
		return ConnInfo{}, fmt.Errorf("read database password: %w", err)
	}
	return ConnInfo{
		Host:     "127.0.0.1",
		Port:     c.Port,
		Database: rec.Name,
		User:     rec.Name,
		Password: string(pw),
		Major:    srv.major,
	}, nil
}

// CreateStandaloneDatabase creates a database with its own login, owned by
// no site (SPEC section 23). major 0 uses the default server. Returns the
// database view and its one-time connection URL.
func (f *Manager) CreateStandaloneDatabase(ctx context.Context, major int, name string) (*Database, string, error) {
	f.opMu.Lock()
	defer f.opMu.Unlock()

	name = strings.TrimSpace(strings.ToLower(name))
	if !identRE.MatchString(name) || reservedName(name) {
		return nil, "", fieldError("name", "Use lowercase letters, digits and underscores, starting with a letter (not a reserved name).")
	}
	var srv *server
	if major == 0 {
		srv = f.def()
	} else {
		var ok bool
		srv, ok = f.get(major)
		if !ok {
			return nil, "", fieldError("server", fmt.Sprintf("PostgreSQL %d isn't installed.", major))
		}
	}
	pg, c, superPW, err := srv.running(ctx)
	if err != nil {
		return nil, "", err
	}
	if _, err := f.o.Store.GetDatabase(ctx, name); err == nil {
		return nil, "", fieldError("name", "A database named "+name+" already exists.")
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, "", err
	}
	pw := NewPassword(32)
	verifier, err := newVerifier(pw)
	if err != nil {
		return nil, "", err
	}
	sql, err := createSQL(name, verifier, false)
	if err != nil {
		return nil, "", err
	}
	if _, err := srv.psql(ctx, pg, c.Port, superPW, "postgres", sql); err != nil {
		return nil, "", fmt.Errorf("create database %s: %w", name, err)
	}
	sealed, err := f.o.Secrets.Seal([]byte(pw), dbAAD(name))
	if err != nil {
		return nil, "", fmt.Errorf("seal database password: %w", err)
	}
	rec := store.Database{Name: name, SiteID: 0, EnvKey: "", Password: sealed, Server: srv.major}
	if err := f.o.Store.PutDatabase(ctx, rec); err != nil {
		return nil, "", err
	}
	stored, err := f.o.Store.GetDatabase(ctx, name)
	if err != nil {
		stored = rec
	}
	srv.refreshStats(ctx)
	f.log.Info("created standalone database", "database", name, "server", srv.major)
	return srv.view(stored), ConnectionURL(name, pw, c.Port, name), nil
}

// DeleteStandaloneDatabase drops an unowned database after typed
// confirmation (confirm must equal name).
func (f *Manager) DeleteStandaloneDatabase(ctx context.Context, name, confirm string) error {
	f.opMu.Lock()
	defer f.opMu.Unlock()

	d, err := f.o.Store.GetDatabase(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return &Error{Kind: KindNotFound, Message: "There's no database with that name."}
	}
	if err != nil {
		return err
	}
	if d.SiteID != 0 {
		return invalidState("This database belongs to a site. Delete it from the site's Database tab instead.")
	}
	if confirm != d.Name {
		return fieldError("confirm", "Type the database name "+d.Name+" to delete it.")
	}
	srv, ok := f.get(f.majorOf(d))
	if !ok {
		return &Error{Kind: KindNotFound, Message: fmt.Sprintf("PostgreSQL %d isn't installed.", f.majorOf(d))}
	}
	pg, c, superPW, err := srv.running(ctx)
	if err != nil {
		return err
	}
	sql, err := dropSQL(d.Name)
	if err != nil {
		return err
	}
	if _, err := srv.psql(ctx, pg, c.Port, superPW, "postgres", sql); err != nil {
		return fmt.Errorf("drop database %s: %w", d.Name, err)
	}
	if err := f.o.Store.DeleteDatabase(ctx, d.Name); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	srv.mu.Lock()
	delete(srv.measured, d.Name)
	srv.mu.Unlock()
	f.log.Info("dropped standalone database", "database", d.Name, "server", srv.major)
	return nil
}

// SetDatabaseOffline toggles datallowconn on a database. When offline is true,
// active sessions on the database are terminated so no connections remain.
func (f *Manager) SetDatabaseOffline(ctx context.Context, name string, offline bool) (*Database, error) {
	f.opMu.Lock()
	defer f.opMu.Unlock()

	d, srv, err := f.dbByName(ctx, name)
	if err != nil {
		return nil, err
	}
	id, err := quoteIdent(d.Name)
	if err != nil {
		return nil, err
	}
	pg, c, superPW, err := srv.running(ctx)
	if err != nil {
		return nil, err
	}
	var sql string
	if offline {
		lit := "'" + strings.ReplaceAll(d.Name, "'", "''") + "'"
		sql = fmt.Sprintf(
			"ALTER DATABASE %s WITH ALLOW_CONNECTIONS false;\nSELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = %s AND pid <> pg_backend_pid();",
			id, lit,
		)
	} else {
		sql = fmt.Sprintf("ALTER DATABASE %s WITH ALLOW_CONNECTIONS true;", id)
	}
	if _, err := srv.psql(ctx, pg, c.Port, superPW, "postgres", sql); err != nil {
		return nil, fmt.Errorf("update offline state of %s: %w", d.Name, err)
	}
	srv.refreshStats(ctx)
	f.log.Info("updated database offline state", "database", d.Name, "offline", offline, "server", srv.major)
	return srv.view(d), nil
}
