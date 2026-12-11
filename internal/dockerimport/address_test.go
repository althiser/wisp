package dockerimport

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"nextserver/internal/docker"
)

// Databases reached by address (SPEC section 20).

// ownIP is this PC's address in these tests.
const ownIP = "100.10.0.248"

// addrEnv is an app project "crm" whose settings are env, and a Postgres
// container of the project "pgsrv" (another project, on no shared
// network) publishing 5432 on every address of this PC.
func addrEnv(t *testing.T, env []string, pgImage string) (*env, docker.ContainerDetails) {
	t.Helper()
	e := newEnv()
	single(e, "crm", "    build: .\n", env)
	e.dk.image("sha256:pgsrv", []string{"PATH=/usr/bin"}, nil, []string{"postgres"})
	pg := e.dk.add(cspec{name: "pgsrv-db-1", project: "pgsrv", service: "db", image: pgImage, imageID: "sha256:pgsrv",
		env:   []string{"POSTGRES_USER=admin", "POSTGRES_PASSWORD=pgsrv-pw-123"},
		ports: map[string]string{"5432/tcp": "5432"}})
	e.dk.pg[pg.ID] = pgOK("16.4", "160004", [][2]string{{"crm", "1000"}, {"postgres", "1000"}})
	return e, pg
}

// addrPlan plans crm with this PC's addresses being ownIP.
func addrPlan(t *testing.T, e *env) Plan {
	t.Helper()
	s, err := New(Options{Docker: e.dk, FS: e.fs, Inspect: e.ins.inspect, ManagedPostgresMajor: 18,
		LocalAddrs: func() ([]net.IP, error) { return []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP(ownIP)}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Plan(context.Background(), "crm")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// bindAt replaces a container's published 5432 with one bound to ip.
func bindAt(e *env, id, ip string) {
	for i := range e.dk.containers {
		c := &e.dk.containers[i]
		if c.ID == id {
			b := []docker.PortBinding{{HostIP: ip, HostPort: "5432"}}
			c.NetworkSettings.Ports["5432/tcp"] = b
			c.HostConfig.PortBindings["5432/tcp"] = b
		}
	}
}

func TestDatabaseByAddressMatches(t *testing.T) {
	cases := []struct {
		name, url, bind, host string
	}{
		{"own address", "postgres://crm:pw@" + ownIP + ":5432/crm", "", ownIP + ":5432"},
		{"localhost", "postgresql://crm:pw@localhost/crm", "", "localhost:5432"},
		{"loopback", "postgres://crm:pw@127.0.0.1:5432/crm", "", "127.0.0.1:5432"},
		{"host.docker.internal", "postgres://crm:pw@host.docker.internal:5432/crm?sslmode=disable", "", "host.docker.internal:5432"},
		{"bound address", "postgres://crm:pw@10.9.8.7:5432/crm", "10.9.8.7", "10.9.8.7:5432"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, pg := addrEnv(t, []string{"DATABASE_URL=" + c.url, "SESSION_SECRET=s"}, "postgres:16")
			if c.bind != "" {
				bindAt(e, pg.ID, c.bind)
			}
			p := addrPlan(t, e)
			db := p.Database
			if db == nil || db.Container != "pgsrv-db-1" || db.Project != "pgsrv" || !db.Shared || db.PublishedPort != 5432 ||
				db.Host != c.host || db.Name != "crm" || db.User != "admin" || db.SettingUser != "crm" || db.Verdict != DBOK {
				t.Fatalf("database %+v", db)
			}
			if p.DatabaseAddress != nil {
				t.Fatalf("databaseAddress %+v with a match", p.DatabaseAddress)
			}
			if s := setting(t, p, "DATABASE_URL"); s.Decision != DecisionReplaced || s.Replace != ReplaceDatabase || s.Form != FormURL {
				t.Fatalf("DATABASE_URL %+v", s)
			}
			for _, st := range p.Stop {
				if st.Role == RoleDatabase {
					t.Fatalf("a shared database is stopped: %+v", p.Stop)
				}
			}
			found := false
			for _, r := range p.Containers {
				found = found || r.ID == pg.ID
			}
			if !found {
				t.Fatalf("the database container is not among the plan's containers %+v", p.Containers)
			}
		})
	}
}

func TestDatabaseByAddressNoMatch(t *testing.T) {
	const msg = "DATABASE_URL points at " + ownIP + ":5433, which isn't a container on this PC. NextServer can't copy that database."
	// The port differs.
	e, _ := addrEnv(t, []string{"DATABASE_URL=postgres://crm:pw@" + ownIP + ":5433/crm"}, "postgres:16")
	p := addrPlan(t, e)
	if p.Database != nil {
		t.Fatalf("database %+v on another port", p.Database)
	}
	a := p.DatabaseAddress
	if a == nil || a.Setting != "DATABASE_URL" || a.Address != ownIP+":5433" || a.Form != FormURL || a.Container != "" || a.Message != msg {
		t.Fatalf("databaseAddress %+v", a)
	}
	if s := setting(t, p, "DATABASE_URL"); s.Decision != DecisionKept {
		t.Fatalf("DATABASE_URL %+v: the address is kept by default", s)
	}

	// Another computer's address, and a port bound to another address.
	e, pg := addrEnv(t, []string{"DATABASE_URL=postgres://crm:pw@10.1.1.1:5432/crm"}, "postgres:16")
	bindAt(e, pg.ID, "10.9.8.7")
	if p := addrPlan(t, e); p.Database != nil || p.DatabaseAddress == nil || p.DatabaseAddress.Address != "10.1.1.1:5432" {
		t.Fatalf("another address: %+v %+v", p.Database, p.DatabaseAddress)
	}

	// A host name somewhere else.
	e, _ = addrEnv(t, []string{"DATABASE_URL=postgres://crm:pw@db.example.com/crm"}, "postgres:16")
	if p := addrPlan(t, e); p.Database != nil || p.DatabaseAddress == nil ||
		p.DatabaseAddress.Message != "DATABASE_URL points at db.example.com:5432, which isn't a container on this PC. NextServer can't copy that database." {
		t.Fatalf("host name: %+v %+v", p.Database, p.DatabaseAddress)
	}

	// A container that publishes the port but isn't PostgreSQL.
	e, _ = addrEnv(t, []string{"DATABASE_URL=postgres://crm:pw@" + ownIP + ":5432/crm"}, "mysql:8")
	p = addrPlan(t, e)
	if p.Database != nil {
		t.Fatalf("database %+v from a MySQL container", p.Database)
	}
	if a := p.DatabaseAddress; a == nil || a.Container != "pgsrv-db-1" || !strings.Contains(a.Message, "isn't PostgreSQL") {
		t.Fatalf("databaseAddress %+v", a)
	}

	// No address at all: nothing to say.
	e, _ = addrEnv(t, []string{"SESSION_SECRET=s"}, "postgres:16")
	if p := addrPlan(t, e); p.Database != nil || p.DatabaseAddress != nil {
		t.Fatalf("no database setting: %+v %+v", p.Database, p.DatabaseAddress)
	}
}

func TestDatabaseByAddressHostSettings(t *testing.T) {
	// DB_HOST names this PC; its port, user, password and name settings
	// are the database's parts.
	e, _ := addrEnv(t, []string{"DB_HOST=" + ownIP, "DB_PORT=5432", "DB_USER=crm", "DB_PASSWORD=pw", "DB_NAME=crm", "APP_ROLE=web"}, "postgres:16")
	p := addrPlan(t, e)
	if db := p.Database; db == nil || db.Container != "pgsrv-db-1" || db.Setting != "DB_HOST" || db.Host != ownIP+":5432" || db.Name != "crm" || db.PublishedPort != 5432 {
		t.Fatalf("database %+v", p.Database)
	}
	want := map[string][2]string{
		"DB_HOST": {ReplaceDatabase, FormHost}, "DB_PORT": {ReplaceDatabasePort, FormValue}, "DB_USER": {ReplaceDatabaseUser, FormValue},
		"DB_PASSWORD": {ReplaceDatabasePassword, FormValue}, "DB_NAME": {ReplaceDatabaseName, FormValue},
	}
	for n, w := range want {
		if s := setting(t, p, n); s.Decision != DecisionReplaced || s.Replace != w[0] || s.Form != w[1] {
			t.Errorf("%s: %+v", n, s)
		}
	}
	if s := setting(t, p, "APP_ROLE"); s.Decision != DecisionKept {
		t.Errorf("APP_ROLE %+v", s)
	}

	// PGHOST as address:port, rewritten in the same form.
	e, _ = addrEnv(t, []string{"PGHOST=127.0.0.1:5432", "PGDATABASE=crm", "PGUSER=crm"}, "postgres:16")
	p = addrPlan(t, e)
	if p.Database == nil || p.Database.Setting != "PGHOST" || p.Database.Host != "127.0.0.1:5432" {
		t.Fatalf("PGHOST database %+v", p.Database)
	}
	if s := setting(t, p, "PGHOST"); s.Decision != DecisionReplaced || s.Replace != ReplaceDatabase || s.Form != FormHostPort {
		t.Fatalf("PGHOST %+v", s)
	}

	// A host setting on another port: kept, with its parts for an empty
	// database.
	e, _ = addrEnv(t, []string{"DB_HOST=" + ownIP, "DB_PORT=6543", "DB_USER=crm", "DB_PASSWORD=pw"}, "postgres:16")
	p = addrPlan(t, e)
	a := p.DatabaseAddress
	if p.Database != nil || a == nil || a.Setting != "DB_HOST" || a.Address != ownIP+":6543" || a.Form != FormHost ||
		a.Parts["DB_PORT"] != ReplaceDatabasePort || a.Parts["DB_USER"] != ReplaceDatabaseUser || a.Parts["DB_PASSWORD"] != ReplaceDatabasePassword {
		t.Fatalf("database %+v, address %+v", p.Database, a)
	}
	b, _ := json.Marshal(p)
	if strings.Contains(string(b), "pgsrv-pw-123") || strings.Contains(string(b), `"pw"`) {
		t.Fatalf("the plan holds a password: %s", b)
	}
}

func TestDatabaseByAddressCopyScan(t *testing.T) {
	e, _ := addrEnv(t, []string{"DATABASE_URL=postgres://crm:pw@localhost:5432/crm"}, "postgres:16")
	s := e.scanner(t)
	got, err := s.Database(context.Background(), "crm")
	if err != nil {
		t.Fatal(err)
	}
	if got.Plan.Database == nil || got.Plan.Database.Verdict != DBOK || got.Plan.Database.ServerMajor != 16 || got.Password != "pgsrv-pw-123" {
		t.Fatalf("copy scan %+v %q", got.Plan.Database, got.Password)
	}
	if got.Plan.Detect != nil {
		t.Fatal("the copy scan inspected the build folder")
	}
}
