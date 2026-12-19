//go:build windows

package postgres

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"wisp/internal/dotenv"
	"wisp/internal/proc"
	"wisp/internal/store"
	"wisp/internal/tools"
)

// DefaultEnvKey is the variable a site's connection string goes into.
const DefaultEnvKey = "DATABASE_URL"

func dbAAD(name string) []byte { return []byte("postgres/db/" + name) }

// running returns the build, config and superuser password while the
// server is running, else an invalid_state error.
func (m *server) running(ctx context.Context) (tools.Postgres, config, string, error) {
	if m.Status().State != StateRunning {
		return tools.Postgres{}, config{}, "", invalidState("Turn on the built-in database server first.")
	}
	pg, ok := m.installed()
	if !ok {
		return tools.Postgres{}, config{}, "", invalidState("Turn on the built-in database server first.")
	}
	pw, ok, err := m.superuserPassword(ctx)
	if err != nil {
		return tools.Postgres{}, config{}, "", err
	}
	if !ok {
		return tools.Postgres{}, config{}, "", invalidState("WISP can't sign in to the database server.")
	}
	return pg, m.config(), pw, nil
}

func (f *Manager) site(ctx context.Context, name string) (store.Site, error) {
	s, err := f.o.Store.GetSiteByName(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return store.Site{}, &Error{Kind: KindNotFound, Message: "There's no site with that name."}
	}
	return s, err
}

func (m *server) view(d store.Database) *Database {
	out := &Database{Name: d.Name, Role: d.Name, EnvKey: d.EnvKey, SizeBytes: -1, Connections: -1, CreatedAt: d.CreatedAt,
		Server: m.major, Packs: append([]string(nil), d.Packs...)}
	m.mu.Lock()
	if st, ok := m.measured[d.Name]; ok && m.st.State == StateRunning {
		out.SizeBytes, out.Connections, out.Offline, out.MeasuredAt = st.size, st.conns, st.offline, st.at
	}
	m.mu.Unlock()
	return out
}

// createDatabase makes the site's database and role on this server (or
// reattaches one kept from a deleted site of the same name), stores the
// password sealed and sets envKey on the site to the connection string. A
// site that already has its own envKey is refused (KindVariableExists)
// unless replace (the user agreed; the old value is neither returned nor
// logged). Nothing is overwritten when the database could not be made.
// The caller holds opMu (no stop or move in the middle).
func (m *server) createDatabase(ctx context.Context, siteName, envKey string, replace bool) (*Database, error) {
	if envKey == "" {
		envKey = DefaultEnvKey
	}
	if !dotenv.ValidKey(envKey) || proc.IsReservedEnv(envKey) {
		return nil, fieldError("envKey", "Use letters, digits and _ for the variable name, not starting with a digit.")
	}
	s, err := m.fleet.site(ctx, siteName)
	if err != nil {
		return nil, err
	}
	pg, c, superPW, err := m.running(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := m.o.Store.GetSiteDatabase(ctx, s.ID); err == nil {
		return nil, invalidState("This site already has a database.")
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	_, replacing, err := m.o.Env.GetVar(ctx, siteName, envKey)
	if err != nil {
		return nil, err
	}
	if replacing && !replace {
		msg := "This site already has its own " + envKey + " setting. Replace it with the new database's address, or choose another name."
		return nil, &Error{Kind: KindVariableExists, Field: "envKey", Message: msg, Fields: map[string]string{"envKey": msg}}
	}
	name, err := DatabaseName(siteName)
	if err != nil {
		return nil, err
	}
	kept, kerr := m.o.Store.GetDatabase(ctx, name)
	reattach := kerr == nil
	if kerr != nil && !errors.Is(kerr, store.ErrNotFound) {
		return nil, kerr
	}
	if reattach && kept.SiteID != 0 {
		return nil, invalidState("Another site already uses the database " + name + ".")
	}
	if reattach && m.fleet.majorOf(kept) != m.major {
		return nil, invalidState(fmt.Sprintf("The database %s was kept on PostgreSQL %d. Create it there.", name, m.fleet.majorOf(kept)))
	}
	pw := NewPassword(32)
	verifier, err := newVerifier(pw)
	if err != nil {
		return nil, err
	}
	if res, err := m.makeDatabase(ctx, pg, c.Port, superPW, name, verifier, reattach); err != nil {
		m.log.Warn("create database", "database", name, "err", err)
		if strings.Contains(res.Stderr, "already exists") {
			return nil, invalidState("The database server already has a database or login named " + name + " that WISP did not make.")
		}
		return nil, fmt.Errorf("create database %s: %w", name, err)
	}
	sealed, err := m.o.Secrets.Seal([]byte(pw), dbAAD(name))
	if err != nil {
		if !reattach {
			m.dropQuietly(ctx, pg, c.Port, superPW, name, true)
		}
		return nil, err
	}
	rec := store.Database{Name: name, SiteID: s.ID, EnvKey: envKey, Password: sealed, Server: m.major}
	if reattach {
		rec.CreatedAt, rec.Packs = kept.CreatedAt, kept.Packs
	}
	if err := m.o.Store.PutDatabase(ctx, rec); err != nil {
		if !reattach {
			m.dropQuietly(ctx, pg, c.Port, superPW, name, true)
		}
		return nil, err
	}
	if err := m.o.Env.SetVar(ctx, siteName, envKey, ConnectionURL(name, pw, c.Port, name)); err != nil {
		return nil, fmt.Errorf("set %s on site %s: %w", envKey, siteName, err)
	}
	rec, _ = m.o.Store.GetDatabase(ctx, name)
	m.log.Info("created site database", "site", siteName, "database", name, "reattached", reattach, "replacedOwnValue", replacing)
	go m.refreshStats(context.Background())
	out := m.view(rec)
	m.publish(Event{Kind: EventDatabase, Site: siteName, Database: out})
	return out, nil
}

const (
	createdRoleMarker     = "wisp-role-created"
	createdDatabaseMarker = "wisp-database-created"
)

// createSQL is the script for a new database (or a reattached one): a
// login role with no other rights, its database, and connect rights for
// that role only. Every name is checked and quoted.
func createSQL(name, verifier string, reattach bool) (string, error) {
	id, err := quoteIdent(name)
	if err != nil {
		return "", err
	}
	lit, err := quoteLiteral(name)
	if err != nil {
		return "", err
	}
	ver, err := quoteLiteral(verifier)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if reattach {
		// The role or database may be gone (a cluster made again): make
		// what is missing.
		fmt.Fprintf(&b, "SELECT format('CREATE ROLE %%I', %s) WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = %s) \\gexec\n", lit, lit)
		fmt.Fprintf(&b, "ALTER ROLE %s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %s;\n", id, ver)
		fmt.Fprintf(&b, "SELECT format('CREATE DATABASE %%I OWNER %%I ENCODING ''UTF8'' TEMPLATE template0', %s, %s) WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = %s) \\gexec\n", lit, lit, lit)
	} else {
		fmt.Fprintf(&b, "CREATE ROLE %s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %s;\n", id, ver)
		fmt.Fprintf(&b, "\\echo %s\n", createdRoleMarker)
		fmt.Fprintf(&b, "CREATE DATABASE %s OWNER %s ENCODING 'UTF8' TEMPLATE template0;\n", id, id)
		fmt.Fprintf(&b, "\\echo %s\n", createdDatabaseMarker)
	}
	// By default every role may connect to every database (spike S2).
	fmt.Fprintf(&b, "REVOKE ALL ON DATABASE %s FROM PUBLIC;\n", id)
	fmt.Fprintf(&b, "GRANT CONNECT, TEMPORARY ON DATABASE %s TO %s;\n", id, id)
	b.WriteString("REVOKE CONNECT ON DATABASE postgres FROM PUBLIC;\nREVOKE CONNECT ON DATABASE template1 FROM PUBLIC;\n")
	return b.String(), nil
}

func (m *server) makeDatabase(ctx context.Context, pg tools.Postgres, port int, superPW, name, verifier string, reattach bool) (Result, error) {
	sql, err := createSQL(name, verifier, reattach)
	if err != nil {
		return Result{}, err
	}
	res, err := m.psql(ctx, pg, port, superPW, "postgres", sql)
	if err == nil || reattach {
		return res, err
	}
	// ON_ERROR_STOP prevents psql from reaching a marker when its CREATE fails.
	// In particular, a conflicting database name leaves only our new role.
	var role, database bool
	for _, line := range strings.Split(res.Stdout, "\n") {
		switch strings.TrimSpace(line) {
		case createdRoleMarker:
			role = true
		case createdDatabaseMarker:
			database = true
		}
	}
	if role {
		m.dropQuietly(ctx, pg, port, superPW, name, database)
	}
	return res, err
}

// dropSQL drops the role and optionally closes connections to and drops its database first.
func dropSQL(name string, database bool) (string, error) {
	id, err := quoteIdent(name)
	if err != nil {
		return "", err
	}
	roleSQL := fmt.Sprintf("DROP ROLE IF EXISTS %s;\n", id)
	if !database {
		return roleSQL, nil
	}
	return fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE);\n", id) + roleSQL, nil
}

func (m *server) dropQuietly(ctx context.Context, pg tools.Postgres, port int, superPW, name string, database bool) {
	if sql, err := dropSQL(name, database); err == nil {
		if _, err := m.psql(context.WithoutCancel(ctx), pg, port, superPW, "postgres", sql); err != nil {
			m.log.Warn("undo a half-made database", "database", name, "err", err)
		}
	}
}

// connectionString returns the database's connection string on this
// server.
func (m *server) connectionString(d store.Database) (string, error) {
	pw, err := m.o.Secrets.Open(d.Password, dbAAD(d.Name))
	if err != nil {
		return "", fmt.Errorf("read the password of database %s: %w", d.Name, err)
	}
	port := m.config().Port
	if port == 0 {
		port = DefaultPort
	}
	return ConnectionURL(d.Name, string(pw), port, d.Name), nil
}

func (m *server) drop(ctx context.Context, siteName string, d store.Database) error {
	pg, c, superPW, err := m.running(ctx)
	if err != nil {
		var e *Error
		if errors.As(err, &e) && e.Kind == KindInvalidState {
			return invalidState("Turn on the built-in database server to delete the database.")
		}
		return err
	}
	sql, err := dropSQL(d.Name, true)
	if err != nil {
		return err
	}
	if _, err := m.psql(ctx, pg, c.Port, superPW, "postgres", sql); err != nil {
		return fmt.Errorf("drop database %s: %w", d.Name, err)
	}
	if err := m.o.Store.DeleteDatabase(ctx, d.Name); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	m.mu.Lock()
	delete(m.measured, d.Name)
	m.mu.Unlock()
	if pw, err := m.o.Secrets.Open(d.Password, dbAAD(d.Name)); err == nil {
		url := ConnectionURL(d.Name, string(pw), c.Port, d.Name)
		if v, set, err := m.o.Env.GetVar(ctx, siteName, d.EnvKey); err == nil && set && v == url {
			if err := m.o.Env.DeleteVar(ctx, siteName, d.EnvKey); err != nil {
				m.log.Warn("remove the database variable", "site", siteName, "err", err)
			}
		}
	}
	m.log.Info("dropped site database", "site", siteName, "database", d.Name)
	m.publish(Event{Kind: EventDatabase, Site: siteName, Database: nil})
	return nil
}

// ---- size and connections ---------------------------------------------------

// statsLoop measures every database now and then every StatsEvery while
// the server runs.
func (m *server) statsLoop(ctx context.Context, pg tools.Postgres, c config) {
	for {
		m.measure(ctx, pg, c)
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.o.StatsEvery):
		}
	}
}

func (m *server) refreshStats(ctx context.Context) {
	if m.Status().State != StateRunning {
		return
	}
	pg, ok := m.installed()
	if ok {
		m.measure(ctx, pg, m.config())
	}
}

// measureDisk adds up the data folder's files, at most every five minutes.
func (m *server) measureDisk(dir string) {
	m.mu.Lock()
	due := m.diskUse < 0 || time.Since(m.diskAt) >= 5*time.Minute
	m.mu.Unlock()
	if !due || dir == "" {
		return
	}
	var total int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	m.mu.Lock()
	m.diskUse, m.diskAt = total, time.Now()
	m.mu.Unlock()
}

// statsSQL returns size, connection count and offline status for every
// database in one query (spike S2).
const statsSQL = `SELECT d.datname, pg_database_size(d.datname), (SELECT count(*) FROM pg_stat_activity a WHERE a.datname = d.datname), NOT d.datallowconn FROM pg_database d WHERE NOT d.datistemplate;`

func (m *server) measure(ctx context.Context, pg tools.Postgres, c config) {
	pw, ok, err := m.superuserPassword(ctx)
	if err != nil || !ok {
		return
	}
	res, err := m.psql(ctx, pg, c.Port, pw, "postgres", statsSQL)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Info("measure databases", "err", err)
		}
		return
	}
	now := time.Now()
	got := map[string]dbStat{}
	for _, line := range strings.Split(strings.ReplaceAll(res.Stdout, "\r\n", "\n"), "\n") {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) < 3 {
			continue
		}
		size, err1 := strconv.ParseInt(f[1], 10, 64)
		conns, err2 := strconv.Atoi(f[2])
		offline := len(f) >= 4 && strings.TrimSpace(f[3]) == "t"
		if err1 == nil && err2 == nil {
			got[f[0]] = dbStat{size: size, conns: conns, offline: offline, at: now}
		}
	}
	m.mu.Lock()
	m.measured = got
	m.mu.Unlock()
	m.measureDisk(c.DataDir)
	dbs, err := m.o.Store.ListDatabases(ctx)
	if err != nil {
		return
	}
	for _, d := range dbs {
		if d.SiteID == 0 || m.fleet.majorOf(d) != m.major {
			continue
		}
		s, err := m.o.Store.GetSite(ctx, d.SiteID)
		if err != nil {
			continue
		}
		m.publish(Event{Kind: EventDatabase, Site: s.Name, Database: m.view(d)})
	}
}
