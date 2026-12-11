//go:build windows

package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"nextserver/internal/docker"
	"nextserver/internal/dockerimport"
)

// Databases reached by address (SPEC section 20).

// publishDB makes the fixture's database container publish 5432 on every
// address of this PC.
func (w *importWorld) publishDB() {
	w.dk.mu.Lock()
	defer w.dk.mu.Unlock()
	for _, c := range w.dk.ctrs {
		if c.Name == "/s9-db-1" {
			b := []docker.PortBinding{{HostIP: "0.0.0.0", HostPort: "5432"}}
			c.NetworkSettings.Ports["5432/tcp"] = b
			c.HostConfig.PortBindings["5432/tcp"] = b
		}
	}
}

func TestImportDatabaseByAddress(t *testing.T) {
	w, _ := newWorlds(t, fixtureOpts{dbEnv: []string{
		"DATABASE_URL=postgres://app:" + secretDBPassword + "@127.0.0.1:5432/s9app",
		"PGHOST=127.0.0.1:5432", "PGPASSWORD=" + secretDBPassword,
	}}, nil)
	w.publishDB()
	ctx := context.Background()
	p := w.plan()
	if db := p.Plan.Database; db == nil || db.Container != "s9-db-1" || db.PublishedPort != 5432 || db.Verdict != dockerimport.DBOK {
		t.Fatalf("database %+v", p.Plan.Database)
	}
	i := w.start("s9", ImportChoices{})
	w.waitImport(i.ID, ImportImported)
	vars, err := w.e.Variables(ctx, "s9")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"DATABASE_URL": "postgres://s9:generated-db-pw@localhost:5433/s9", "PGHOST": "127.0.0.1:5433", "PGPASSWORD": "generated-db-pw"}
	for k, v := range want {
		if vars[k] != v {
			t.Errorf("%s = %q, want %q", k, vars[k], v)
		}
	}
	if got := w.db.restoredOf("s9"); got != "PGDMP v1" {
		t.Fatalf("restored %q", got)
	}
}

func TestImportDatabaseAddressChoices(t *testing.T) {
	const addr = "DATABASE_URL=postgres://app:" + secretDBPassword + "@127.0.0.1:6543/s9app"
	ctx := context.Background()

	t.Run("keep the address", func(t *testing.T) {
		w, _ := newWorlds(t, fixtureOpts{dbEnv: []string{addr}}, nil)
		p := w.plan()
		a := p.Plan.DatabaseAddress
		if p.Plan.Database != nil || a == nil || a.Setting != "DATABASE_URL" || a.Address != "127.0.0.1:6543" ||
			a.Message != "DATABASE_URL points at 127.0.0.1:6543, which isn't a container on this PC. NextServer can't copy that database." {
			t.Fatalf("database %+v, address %+v", p.Plan.Database, a)
		}
		i := w.start("s9", ImportChoices{})
		i = w.waitImport(i.ID, ImportImported)
		if st := stepStatus(i)["database"]; st != "skipped" {
			t.Fatalf("database step %s", st)
		}
		vars, _ := w.e.Variables(ctx, "s9")
		if !strings.Contains(vars["DATABASE_URL"], "127.0.0.1:6543") {
			t.Fatalf("DATABASE_URL was changed: %q", vars["DATABASE_URL"])
		}
		if has, _ := w.db.HasDatabase(ctx, "s9"); has {
			t.Fatal("a database was made")
		}
	})

	t.Run("set up an empty database", func(t *testing.T) {
		w, _ := newWorlds(t, fixtureOpts{dbEnv: []string{addr}}, nil)
		i := w.start("s9", ImportChoices{EmptyDatabase: true})
		i = w.waitImport(i.ID, ImportImported)
		if st := stepStatus(i)["database"]; st != "done" || !i.Choices.EmptyDatabase {
			t.Fatalf("database step %s, choices %+v", st, i.Choices)
		}
		vars, _ := w.e.Variables(ctx, "s9")
		if vars["DATABASE_URL"] != "postgres://s9:generated-db-pw@localhost:5433/s9" {
			t.Fatalf("DATABASE_URL = %q", vars["DATABASE_URL"])
		}
		if got := w.db.restoredOf("s9"); got != "" {
			t.Fatalf("an empty database was restored into: %q", got)
		}
	})

	t.Run("empty database needs an address", func(t *testing.T) {
		w, _ := newWorlds(t, fixtureOpts{}, nil)
		p := w.plan()
		_, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "s9", EmptyDatabase: true}})
		var ee *Error
		if !errors.As(err, &ee) || ee.Code != CodeInvalidInput || ee.Fields["emptyDatabase"] == "" {
			t.Fatalf("err %v", err)
		}
	})
}

func TestCopyDockerDatabase(t *testing.T) {
	w, _ := newWorlds(t, fixtureOpts{dbEnv: []string{"DATABASE_URL=postgres://app:" + secretDBPassword + "@127.0.0.1:5432/s9app"}}, nil)
	ctx := context.Background()
	// Imported while the database container published nothing: the
	// address is kept, nothing is copied.
	i := w.start("s9", ImportChoices{})
	i = w.waitImport(i.ID, ImportImported)
	if i.Plan.Database != nil || i.Plan.DatabaseAddress == nil {
		t.Fatalf("plan database %+v address %+v", i.Plan.Database, i.Plan.DatabaseAddress)
	}
	if got, err := w.e.DockerDatabase(ctx, "s9"); err != nil || got.Database != nil || got.Address == nil {
		t.Fatalf("offer %+v %v", got, err)
	}
	var ee *Error
	if _, err := w.e.CopyDockerDatabase(ctx, "s9"); !errors.As(err, &ee) || ee.Code != CodeInvalidState || !strings.Contains(ee.Message, "isn't a container on this PC") {
		t.Fatalf("copy without a match: %v", err)
	}

	// Now the container publishes the port: it is offered and copied.
	w.publishDB()
	got, err := w.e.DockerDatabase(ctx, "s9")
	if err != nil || got.Database == nil || got.Database.Container != "s9-db-1" || got.Database.Verdict != dockerimport.DBOK {
		t.Fatalf("offer %+v %v", got, err)
	}
	if _, err := w.e.CopyDockerDatabase(ctx, "s9"); err != nil {
		t.Fatal(err)
	}
	if r := w.db.restoredOf("s9"); r != "PGDMP v1" {
		t.Fatalf("restored %q", r)
	}
	vars, _ := w.e.Variables(ctx, "s9")
	if vars["DATABASE_URL"] != "postgres://s9:generated-db-pw@localhost:5433/s9" {
		t.Fatalf("DATABASE_URL = %q", vars["DATABASE_URL"])
	}
	i, _ = w.e.GetImport(ctx, i.ID)
	if i.Plan.Database == nil || i.Plan.Database.Container != "s9-db-1" || i.Plan.DatabaseAddress != nil || i.State != ImportImported {
		t.Fatalf("record after the copy: state %s database %+v address %+v", i.State, i.Plan.Database, i.Plan.DatabaseAddress)
	}
	row, _ := w.st.GetImport(ctx, mustID(i.ID))
	noSecrets(t, "the stored record", row)
	if !strings.Contains(row.Plan, `"s9-db-1"`) {
		t.Fatal("the stored plan does not hold the database")
	}

	// A second copy restores again (the database exists now).
	if _, err := w.e.CopyDockerDatabase(ctx, "s9"); err != nil {
		t.Fatal(err)
	}

	// Without the import record (Done with Docker), nothing is offered.
	if err := w.st.DeleteImport(ctx, mustID(i.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.e.DockerDatabase(ctx, "s9"); !errors.As(err, &ee) || ee.Code != CodeNotFound {
		t.Fatalf("offer without a record: %v", err)
	}
	if _, err := w.e.CopyDockerDatabase(ctx, "s9"); !errors.As(err, &ee) || ee.Code != CodeNotFound {
		t.Fatalf("copy without a record: %v", err)
	}
}
