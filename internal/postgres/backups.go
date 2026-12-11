//go:build windows

package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"nextserver/internal/tools"
)

// Backups (SPEC section 9, "Backups"; section 22). pg_dump and pg_restore
// are client programs, so like psql they run as this process through the
// Client, with the superuser password in their environment only. Package
// backup decides when and where; these methods only talk to the servers.
// The newest installed pg_dump dumps every server (an older pg_dump refuses
// a newer server, spike S11 c); a restore uses the target server's own
// pg_restore unless the archive is newer than it can read.

// clientEnv is the environment of pg_dump and pg_restore: the server
// processes' environment plus the superuser password.
func (m *server) clientEnv(pg tools.Postgres, password string) []string {
	return m.env(pg.Bin, "PGPASSWORD="+password, "PGCONNECT_TIMEOUT=10", "PGCLIENTENCODING=UTF8")
}

// dump writes database db to file in pg_dump's custom format with the
// pg_dump of client, as the superuser (so every object is readable).
func (m *server) dump(ctx context.Context, client tools.Postgres, db, file string) error {
	return m.dumpFormat(ctx, client, db, "custom", file)
}

// dumpFormat writes database db to file in custom ("-Fc") or plain SQL ("-Fp") format.
func (m *server) dumpFormat(ctx context.Context, client tools.Postgres, db, format, file string) error {
	if _, err := quoteIdent(db); err != nil {
		return err
	}
	_, c, pw, err := m.running(ctx)
	if err != nil {
		return err
	}
	fmtFlag := "-Fc"
	if format == "sql" {
		fmtFlag = "-Fp"
	}
	args := []string{fmtFlag, "-w", "-h", "localhost", "-p", fmt.Sprint(c.Port), "-U", SuperUser, "-d", db, "-f", file}
	res, err := m.client.Run(ctx, client.Exe("pg_dump"), args, m.clientEnv(client, pw), "")
	if err != nil {
		return err
	}
	if res.Code != 0 {
		return fmt.Errorf("pg_dump exited with code %d: %s", res.Code, firstLine(res.Stderr))
	}
	return nil
}

// checkArchive reads file's table of contents with client's pg_restore
// --list and returns how many entries it has. It does not need a server.
func checkArchive(ctx context.Context, cl Client, env []string, client tools.Postgres, file string) (int, error) {
	res, err := cl.Run(ctx, client.Exe("pg_restore"), []string{"--list", file}, env, "")
	if err != nil {
		return 0, err
	}
	if res.Code != 0 {
		return 0, fmt.Errorf("pg_restore --list exited with code %d: %s", res.Code, firstLine(res.Stderr))
	}
	n := 0
	for _, line := range strings.Split(res.Stdout, "\n") {
		if l := strings.TrimSpace(line); l != "" && !strings.HasPrefix(l, ";") {
			n++
		}
	}
	if n == 0 {
		return 0, errors.New("the archive lists no objects")
	}
	return n, nil
}

// Restore outcomes in RestoreError.State: what the database is like after a
// failed restore.
const (
	// RestoreUnchanged: nothing was changed; the database is as before.
	RestoreUnchanged = "unchanged"
	// RestoreMissing: the old database was removed and the restored copy
	// could not take its place.
	RestoreMissing = "missing"
)

// RestoreError is a failed restore and the state it left the database in.
type RestoreError struct {
	State string // RestoreUnchanged or RestoreMissing
	Err   error
}

func (e *RestoreError) Error() string { return "restore (" + e.State + "): " + e.Err.Error() }
func (e *RestoreError) Unwrap() error { return e.Err }

// RestoreState is State (package backup reads it through an interface).
func (e *RestoreError) RestoreState() string { return e.State }

// restoreOpts are how one restore runs.
type restoreOpts struct {
	foreign bool          // owners and grants left out, objects made as the site's role
	client  tools.Postgres // whose pg_restore
	packs   []Pack        // the database's packs (pre- and post-restore steps)
}

// restoreDatabase replaces database db with the contents of the archive
// file. The archive is restored into a new database first (owned by the
// site's role, with the same connect rights as CreateDatabase gives);
// only when that worked is the old database dropped and the new one renamed
// to db. The role and its password are never touched, so the site's
// connection string stays valid. A failure is a *RestoreError saying
// whether the database is unchanged or missing. The caller stops the
// site first; open connections are closed by the drop.
func (m *server) restoreDatabase(ctx context.Context, db, file string, o restoreOpts) error {
	unchanged := func(err error) error { return &RestoreError{State: RestoreUnchanged, Err: err} }
	if err := m.notMoving(); err != nil {
		return unchanged(err)
	}
	m.opMu.Lock() // no stop, restart or move in the middle
	defer m.opMu.Unlock()
	id, err := quoteIdent(db)
	if err != nil {
		return unchanged(err)
	}
	_, c, pw, err := m.running(ctx)
	if err != nil {
		return unchanged(err)
	}
	pg := o.client
	var rnd [6]byte
	rand.Read(rnd[:])
	tmp := "ns__restore_" + hex.EncodeToString(rnd[:])
	tmpID, err := quoteIdent(tmp)
	if err != nil {
		return unchanged(err)
	}
	dropTmp := func() {
		if _, err := m.psql(context.WithoutCancel(ctx), pg, c.Port, pw, "postgres", "DROP DATABASE IF EXISTS "+tmpID+" WITH (FORCE);\n"); err != nil {
			m.log.Warn("remove the restore's work database", "database", tmp, "err", err)
		}
	}
	create := fmt.Sprintf("CREATE DATABASE %s OWNER %s ENCODING 'UTF8' TEMPLATE template0;\nREVOKE ALL ON DATABASE %s FROM PUBLIC;\nGRANT CONNECT, TEMPORARY ON DATABASE %s TO %s;\n",
		tmpID, id, tmpID, tmpID, id)
	if _, err := m.psql(ctx, pg, c.Port, pw, "postgres", create); err != nil {
		dropTmp()
		return unchanged(fmt.Errorf("make the work database: %w", err))
	}
	if err := m.pgRestore(ctx, pg, c.Port, pw, tmp, db, file, o); err != nil {
		dropTmp()
		return unchanged(err)
	}
	// The swap: two statements, each its own transaction (DROP DATABASE
	// cannot run inside one).
	_, swapErr := m.psql(context.WithoutCancel(ctx), pg, c.Port, pw, "postgres",
		fmt.Sprintf("DROP DATABASE %s WITH (FORCE);\nALTER DATABASE %s RENAME TO %s;\n", id, tmpID, id))
	if swapErr == nil {
		m.log.Info("restored database", "database", db)
		go m.refreshStats(context.Background())
		return nil
	}
	// Find out where it stopped.
	lit, _ := quoteLiteral(db)
	tmpLit, _ := quoteLiteral(tmp)
	out, err := m.psql(context.WithoutCancel(ctx), pg, c.Port, pw, "postgres",
		fmt.Sprintf("SELECT datname FROM pg_database WHERE datname IN (%s, %s);", lit, tmpLit))
	if err != nil {
		return &RestoreError{State: RestoreMissing, Err: fmt.Errorf("swap: %v; check: %w", swapErr, err)}
	}
	names := strings.Fields(out.Stdout)
	has := func(n string) bool {
		for _, x := range names {
			if x == n {
				return true
			}
		}
		return false
	}
	switch {
	case has(db):
		dropTmp()
		return unchanged(fmt.Errorf("swap: %w", swapErr))
	case has(tmp):
		// The old one is gone; try the rename once more.
		if _, err := m.psql(context.WithoutCancel(ctx), pg, c.Port, pw, "postgres", fmt.Sprintf("ALTER DATABASE %s RENAME TO %s;\n", tmpID, id)); err == nil {
			go m.refreshStats(context.Background())
			return nil
		}
	}
	return &RestoreError{State: RestoreMissing, Err: fmt.Errorf("swap: %w", swapErr)}
}

// pgRestore restores file into the existing database into (role is the
// site's role for a foreign archive) with the packs' pre- and
// post-restore steps around it (TimescaleDB: CREATE EXTENSION and
// timescaledb_pre_restore() first, timescaledb_post_restore() after).
func (m *server) pgRestore(ctx context.Context, pg tools.Postgres, port int, pw, into, role, file string, o restoreOpts) error {
	var pre, post []string
	for _, p := range o.packs {
		pre = append(pre, p.PreRestore...)
		post = append(post, p.PostRestore...)
	}
	if len(pre) > 0 {
		if _, err := m.psql(ctx, pg, port, pw, into, strings.Join(pre, "\n")+"\n"); err != nil {
			return fmt.Errorf("prepare the database for the restore: %w", err)
		}
	}
	args := []string{"-w", "-h", "localhost", "-p", fmt.Sprint(port), "-U", SuperUser, "-d", into, "--exit-on-error"}
	// Packs with PreRestore (such as TimescaleDB) write to internal superuser
	// schemas (_timescaledb_internal, _timescaledb_catalog), so pg_restore must
	// run as the superuser without --role=<site>, then transfer user object
	// ownership to the site's role afterwards.
	superuserForeign := o.foreign && len(pre) > 0
	// TimescaleDB's _timescaledb_config.bgw_job validates that its owner role
	// exists in pg_roles during COPY even with --no-owner. Temporarily create
	// any missing foreign roles (NOLOGIN), reassign bgw_job rows to the target
	// role right after pg_restore, and drop the temporary roles.
	var tempRoles []string
	if superuserForeign {
		for _, foreignOwner := range m.detectDumpTimescaleJobOwners(ctx, pg, file) {
			if foreignOwner == role {
				continue
			}
			lit, err1 := quoteLiteral(foreignOwner)
			id, err2 := quoteForeignIdent(foreignOwner)
			if err1 != nil || err2 != nil {
				continue
			}
			checkRes, err := m.psql(ctx, pg, port, pw, "postgres", fmt.Sprintf("SELECT 1 FROM pg_roles WHERE rolname = %s;\n", lit))
			if err == nil && strings.TrimSpace(checkRes.Stdout) == "" {
				if _, err := m.psql(ctx, pg, port, pw, "postgres", fmt.Sprintf("CREATE ROLE %s NOLOGIN;\n", id)); err == nil {
					tempRoles = append(tempRoles, foreignOwner)
				}
			}
		}
		if len(tempRoles) > 0 {
			defer func() {
				for _, tr := range tempRoles {
					if id, err := quoteForeignIdent(tr); err == nil {
						_, _ = m.psql(context.WithoutCancel(ctx), pg, port, pw, "postgres", fmt.Sprintf("DROP ROLE IF EXISTS %s;\n", id))
					}
				}
			}()
		}
	}
	if o.foreign {
		args = append(args, "--no-owner", "--no-acl")
		if !superuserForeign {
			args = append(args, "--role="+role)
		}
	}
	args = append(args, file)
	res, err := m.client.Run(ctx, pg.Exe("pg_restore"), args, m.clientEnv(pg, pw), "")
	if err == nil && res.Code != 0 {
		err = &RestoreToolError{Code: res.Code, Stderr: strings.TrimSpace(res.Stderr)}
	}
	if err != nil {
		return err
	}
	if len(tempRoles) > 0 {
		newOwner := role
		if newOwner == "" {
			newOwner = SuperUser
		}
		if newLit, err := quoteLiteral(newOwner); err == nil {
			for _, tr := range tempRoles {
				oldLit, err1 := quoteLiteral(tr)
				oldQuoted, err2 := quoteForeignIdent(tr)
				oldQuotedLit, err3 := quoteLiteral(oldQuoted)
				if err1 == nil && err2 == nil && err3 == nil {
					_, _ = m.psql(ctx, pg, port, pw, into, fmt.Sprintf(`DO $$
BEGIN
  IF to_regclass('_timescaledb_catalog.bgw_job') IS NOT NULL THEN
    EXECUTE format('UPDATE _timescaledb_catalog.bgw_job SET owner = %%L WHERE owner::text IN (%%L, %%L)', %s, %s, %s);
  ELSIF to_regclass('_timescaledb_config.bgw_job') IS NOT NULL THEN
    EXECUTE format('UPDATE _timescaledb_config.bgw_job SET owner = %%L WHERE owner::text IN (%%L, %%L)', %s, %s, %s);
  END IF;
END $$;
`, newLit, oldLit, oldQuotedLit, newLit, oldLit, oldQuotedLit))
				}
			}
		}
	}
	// Run each post-restore statement in its own fresh psql session:
	// TimescaleDB requires ALTER EXTENSION timescaledb UPDATE to be the very
	// first statement in a new session (not even preceded by SET ...).
	for _, stmt := range post {
		var err error
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(stmt)), "ALTER EXTENSION ") {
			_, err = m.psqlFirst(ctx, pg, port, pw, into, stmt)
		} else {
			_, err = m.psql(ctx, pg, port, pw, into, stmt+"\n")
		}
		if err != nil {
			return fmt.Errorf("finish the restore: %w", err)
		}
	}
	if superuserForeign && role != "" {
		if sql, err := transferOwnershipSQL(role); err == nil {
			if _, err := m.psql(ctx, pg, port, pw, into, sql); err != nil {
				return fmt.Errorf("grant database ownership to %s: %w", role, err)
			}
		}
	}
	return nil
}

// quoteForeignIdent safely double-quotes a role name read from a foreign
// dump (which may contain uppercase letters or hyphens, unlike NextServer's
// own lowercase identRE names).
func quoteForeignIdent(name string) (string, error) {
	if name == "" || len(name) > 63 || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("invalid role name %q", name)
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`, nil
}

func transferOwnershipSQL(role string) (string, error) {
	roleLit, err := quoteLiteral(role)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`DO $$
DECLARE r record;
BEGIN
  FOR r IN SELECT nspname FROM pg_namespace
           WHERE nspname NOT LIKE 'pg\_%%' AND nspname <> 'information_schema'
             AND nspname NOT LIKE '\_timescaledb\_%%' AND nspname NOT LIKE 'timescaledb\_%%'
  LOOP
    EXECUTE format('GRANT ALL ON SCHEMA %%I TO %%I', r.nspname, %s);
    EXECUTE format('GRANT ALL ON ALL TABLES IN SCHEMA %%I TO %%I', r.nspname, %s);
    EXECUTE format('GRANT ALL ON ALL SEQUENCES IN SCHEMA %%I TO %%I', r.nspname, %s);
    EXECUTE format('GRANT ALL ON ALL FUNCTIONS IN SCHEMA %%I TO %%I', r.nspname, %s);
  END LOOP;
  FOR r IN SELECT n.nspname, c.relname, c.relkind
           FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
           WHERE c.relkind IN ('r','p','v','m','S')
             AND n.nspname NOT LIKE 'pg\_%%' AND n.nspname <> 'information_schema'
             AND n.nspname NOT LIKE '\_timescaledb\_%%' AND n.nspname NOT LIKE 'timescaledb\_%%'
  LOOP
    IF r.relkind = 'S' THEN
      EXECUTE format('ALTER SEQUENCE %%I.%%I OWNER TO %%I', r.nspname, r.relname, %s);
    ELSIF r.relkind = 'v' THEN
      EXECUTE format('ALTER VIEW %%I.%%I OWNER TO %%I', r.nspname, r.relname, %s);
    ELSIF r.relkind = 'm' THEN
      EXECUTE format('ALTER MATERIALIZED VIEW %%I.%%I OWNER TO %%I', r.nspname, r.relname, %s);
    ELSE
      EXECUTE format('ALTER TABLE %%I.%%I OWNER TO %%I', r.nspname, r.relname, %s);
    END IF;
  END LOOP;
END $$;
`, roleLit, roleLit, roleLit, roleLit, roleLit, roleLit, roleLit, roleLit), nil
}

// RestoreToolError is pg_restore failing; Stderr is its output (for
// example a statement the target version does not understand).
type RestoreToolError struct {
	Code   int
	Stderr string
}

func (e *RestoreToolError) Error() string {
	return fmt.Sprintf("pg_restore exited with code %d: %s", e.Code, firstLine(e.Stderr))
}

// Reason returns pg_restore's first ERROR line, or its first line.
func (e *RestoreToolError) Reason() string {
	for _, l := range strings.Split(strings.ReplaceAll(e.Stderr, "\r\n", "\n"), "\n") {
		if i := strings.Index(l, "ERROR:"); i >= 0 {
			return strings.TrimSpace(l[i+len("ERROR:"):])
		}
	}
	return firstLine(e.Stderr)
}
