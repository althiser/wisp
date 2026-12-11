package docker

import (
	"errors"
	"fmt"
	"strings"
)

// Command is one of the few commands this package will run inside a
// container. Its fields are unexported: the only way to get one is a
// constructor below, so a caller cannot run an arbitrary argv. The zero
// Command is refused by [Client.Exec].
type Command struct {
	name string
	argv []string
	env  []string // sent only in the exec create body
}

// Name is a short description of the command, safe to show and log (it
// never includes the environment).
func (c Command) Name() string { return c.name }

func (c Command) valid() bool { return c.name != "" && len(c.argv) > 0 }

// Query is one of the fixed read-only SQL texts [PsqlQuery] runs. There is
// no way to send other SQL.
type Query int

// Queries. Output rows are fields separated by [PsqlFieldSep], one row per
// line; [ParseRows] splits them.
const (
	// QueryServerVersion: one row: server_version, server_version_num.
	QueryServerVersion Query = iota + 1
	// QueryDatabases: one row per connectable non-template database: name,
	// size in bytes.
	QueryDatabases
	// QueryExtensions: one row per extension in the connected database:
	// name, version.
	QueryExtensions
)

var querySQL = map[Query]string{
	QueryServerVersion: "select current_setting('server_version'), current_setting('server_version_num')",
	QueryDatabases:     "select datname, pg_database_size(datname) from pg_database where datallowconn and not datistemplate order by 1",
	QueryExtensions:    "select extname, extversion from pg_extension order by 1",
}

func (q Query) String() string {
	switch q {
	case QueryServerVersion:
		return "server version"
	case QueryDatabases:
		return "databases"
	case QueryExtensions:
		return "extensions"
	}
	return fmt.Sprintf("query(%d)", int(q))
}

// PsqlFieldSep separates fields in psql output (the ASCII unit separator, so
// a database name with "|" in it stays one field).
const PsqlFieldSep = "\x1f"

// pgEnv makes every session read-only and bounds the connection attempt.
// The official image trusts its local socket, which these commands use (no
// -h), so a password is usually not needed (S9).
var pgEnv = []string{"PGOPTIONS=-c default_transaction_read_only=on", "PGCONNECT_TIMEOUT=10"}

// PostgresVersion is `postgres --version`.
func PostgresVersion() Command {
	return Command{name: "postgres --version", argv: []string{"postgres", "--version"}}
}

// PsqlQuery runs one fixed query with psql as user in database, in a
// read-only session (default_transaction_read_only=on), never prompting for
// a password.
func PsqlQuery(q Query, user, database string) (Command, error) {
	sql, ok := querySQL[q]
	if !ok {
		return Command{}, fmt.Errorf("docker: unknown query %d", int(q))
	}
	if err := checkPgName("user", user); err != nil {
		return Command{}, err
	}
	if err := checkPgName("database", database); err != nil {
		return Command{}, err
	}
	return Command{
		name: "psql (" + q.String() + ")",
		argv: []string{"psql", "--no-psqlrc", "--quiet", "--no-align", "--tuples-only",
			"--field-separator=" + PsqlFieldSep, "--set=ON_ERROR_STOP=1", "--no-password",
			"--username=" + user, "--dbname=" + database, "--command=" + sql},
		env: clone(pgEnv),
	}, nil
}

// PgDump is `pg_dump --format=custom` of database as user, written to
// stdout, in a read-only session, never prompting for a password.
func PgDump(user, database string) (Command, error) {
	if err := checkPgName("user", user); err != nil {
		return Command{}, err
	}
	if err := checkPgName("database", database); err != nil {
		return Command{}, err
	}
	return Command{
		name: "pg_dump",
		argv: []string{"pg_dump", "--format=custom", "--no-password", "--username=" + user, "--dbname=" + database},
		env:  clone(pgEnv),
	}, nil
}

// WithPassword returns c with PGPASSWORD set in the exec's environment
// (the exec create body), never on its command line. An empty password
// returns c unchanged.
func (c Command) WithPassword(password string) Command {
	if password == "" || !c.valid() {
		return c
	}
	out := Command{name: c.name, argv: clone(c.argv), env: clone(c.env)}
	out.env = append(out.env, "PGPASSWORD="+password)
	return out
}

// checkPgName refuses names psql or pg_dump would read as something else:
// a value with "=" or a URI is taken as a connection string by --dbname,
// which could point the command (and its password) at another host.
func checkPgName(what, s string) error {
	switch {
	case s == "":
		return fmt.Errorf("docker: empty %s name", what)
	case len(s) > 63:
		return fmt.Errorf("docker: %s name longer than 63 bytes", what)
	case strings.Contains(s, "="), strings.Contains(s, "://"):
		return fmt.Errorf("docker: %s name %q looks like a connection string", what, s)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return errors.New("docker: " + what + " name has a control character")
		}
	}
	return nil
}

// ParseRows splits psql output from [PsqlQuery] into rows of fields.
func ParseRows(out []byte) [][]string {
	var rows [][]string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimRight(l, "\r"); l != "" {
			rows = append(rows, strings.Split(l, PsqlFieldSep))
		}
	}
	return rows
}

func clone(s []string) []string { return append([]string(nil), s...) }
