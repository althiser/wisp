package dockerimport

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"nextserver/internal/docker"
)

// outputLimit bounds what a check command's output may use in memory.
const outputLimit = 1 << 20

type limitBuffer struct {
	bytes.Buffer
	left int
}

func (l *limitBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if l.left <= 0 {
		return n, nil
	}
	if len(p) > l.left {
		p = p[:l.left]
	}
	l.left -= len(p)
	l.Buffer.Write(p)
	return n, nil
}

// run runs one check command and returns its stdout. A non-zero exit is an
// error naming the command and the first line of its stderr (psql's error
// messages name users and databases, never passwords).
func (s *Scanner) run(ctx context.Context, c *ctr, cmd docker.Command) ([]byte, error) {
	out := &limitBuffer{left: outputLimit}
	res, err := s.dk.Exec(ctx, c.d.ID, cmd, out)
	if err != nil {
		return nil, fmt.Errorf("%s: %s", cmd.Name(), docker.Explain(err))
	}
	if res.ExitCode != 0 {
		line := strings.TrimSpace(res.Stderr)
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
		}
		if len(line) > 200 {
			line = line[:200]
		}
		if line == "" {
			return nil, fmt.Errorf("%s exited with code %d", cmd.Name(), res.ExitCode)
		}
		return nil, fmt.Errorf("%s exited with code %d: %s", cmd.Name(), res.ExitCode, line)
	}
	return out.Bytes(), nil
}

// checkPostgres reads the database's server version, size and extensions
// from inside its container and compares them with the managed build. The
// commands are package docker's fixed read-only ones; the password from the
// container's POSTGRES_PASSWORD travels only in the exec's environment.
func (s *Scanner) checkPostgres(ctx context.Context, db *Database, c *ctr) {
	fail := func(format string, a ...any) {
		db.Verdict, db.Reason = DBCheckFailed, fmt.Sprintf(format, a...)
	}
	db.ManagedMajor = s.pgMajor
	if _, ok := c.env["POSTGRES_PASSWORD_FILE"]; ok {
		fail("The database container %s reads its password from a file (POSTGRES_PASSWORD_FILE), which NextServer can't use to check or copy the database.", c.name)
		return
	}
	if !c.running() {
		fail("The database container %s is not running (%s); start it in Docker Desktop so NextServer can check and copy it.", c.name, c.d.State.Status)
		return
	}
	password := c.env["POSTGRES_PASSWORD"]
	connectDB := c.env["POSTGRES_DB"]
	if connectDB == "" {
		connectDB = db.User
	}
	if _, err := s.run(ctx, c, docker.PostgresVersion()); err != nil {
		fail("NextServer couldn't run Postgres's own tools in %s (%v); only the official Postgres image is supported.", c.name, err)
		return
	}
	query := func(q docker.Query, database string) ([][]string, error) {
		cmd, err := docker.PsqlQuery(q, db.User, database)
		if err != nil {
			return nil, err
		}
		out, err := s.run(ctx, c, cmd.WithPassword(password))
		if err != nil {
			return nil, err
		}
		return docker.ParseRows(out), nil
	}
	rows, err := query(docker.QueryServerVersion, connectDB)
	if err != nil || len(rows) == 0 || len(rows[0]) < 2 {
		if err == nil {
			err = fmt.Errorf("no answer")
		}
		fail("NextServer couldn't read the server version from %s: %v", c.name, err)
		return
	}
	db.ServerVersion = strings.TrimSpace(rows[0][0])
	if num, err := strconv.Atoi(strings.TrimSpace(rows[0][1])); err == nil {
		db.ServerMajor = num / 10000
	}
	rows, err = query(docker.QueryDatabases, connectDB)
	if err != nil {
		fail("NextServer couldn't list the databases in %s: %v", c.name, err)
		return
	}
	found := false
	for _, r := range rows {
		if len(r) > 0 && r[0] == db.Name {
			found = true
			if len(r) > 1 {
				if n, err := strconv.ParseInt(strings.TrimSpace(r[1]), 10, 64); err == nil {
					db.SizeBytes = n
				}
			}
		}
	}
	if !found {
		fail("The database %s named in %s does not exist in %s.", db.Name, db.Setting, c.name)
		return
	}
	rows, err = query(docker.QueryExtensions, db.Name)
	if err != nil {
		fail("NextServer couldn't list the extensions of %s in %s: %v", db.Name, c.name, err)
		return
	}
	for _, r := range rows {
		if len(r) > 0 && r[0] != "" {
			db.Extensions = append(db.Extensions, r[0])
			if s.pgExt != nil && !s.pgExt[strings.ToLower(r[0])] {
				db.MissingInBuild = append(db.MissingInBuild, r[0])
			}
		}
	}
	sort.Strings(db.Extensions)
	sort.Strings(db.MissingInBuild)

	var why []string
	if s.pgMajor > 0 && db.ServerMajor > s.pgMajor {
		why = append(why, fmt.Sprintf("The database runs PostgreSQL %d (%s), newer than NextServer's PostgreSQL %d, which can't restore it.", db.ServerMajor, db.ServerVersion, s.pgMajor))
	}
	if len(db.MissingInBuild) > 0 {
		noun := "extension"
		if len(db.MissingInBuild) > 1 {
			noun = "extensions"
		}
		why = append(why, fmt.Sprintf("The database uses the %s %s, which NextServer's PostgreSQL does not include.", noun, strings.Join(db.MissingInBuild, ", ")))
	}
	if len(why) > 0 {
		db.Verdict, db.Reason = DBCannotImport, strings.Join(why, " ")
		return
	}
	db.Verdict = DBOK
}
