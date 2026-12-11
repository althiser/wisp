package dockerimport

import (
	"encoding/json"
	"strings"
	"testing"
)

// splitDB is a project whose app gives the database in separate settings.
func splitDB(e *env, project string, appEnv, dbEnv []string) {
	single(e, project, "    build: .\n  db:\n    image: postgres:16\n", appEnv)
	withDB(e, project, "postgres:16", dbEnv, pgOK("16.4", "160004", [][2]string{{"shopdb", "4096"}, {"postgres", "1"}}, "plpgsql"))
}

func TestDatabasePartSettings(t *testing.T) {
	type want struct{ decision, replace, form string }
	host := func(form string) want { return want{"replaced", ReplaceDatabase, form} }
	part := func(kind string) want { return want{"replaced", kind, FormValue} }
	kept := want{"kept", "", ""}
	cases := []struct {
		name          string
		appEnv, dbEnv []string
		setting       string // the setting the database is found from
		settings      map[string]want
		attention     []string // settings named under database_setting
	}{
		{"db prefix", []string{"DB_HOST=db", "DB_PORT=5432", "Db_User=shop", "DB_PASSWORD=split-pw-db1", "DB_NAME=shopdb", "DB_POOL=10"},
			[]string{"POSTGRES_USER=shop", "POSTGRES_PASSWORD=split-pw-db1", "POSTGRES_DB=shopdb"}, "DB_HOST",
			map[string]want{"DB_HOST": host(FormHost), "DB_PORT": part(ReplaceDatabasePort), "Db_User": part(ReplaceDatabaseUser),
				"DB_PASSWORD": part(ReplaceDatabasePassword), "DB_NAME": part(ReplaceDatabaseName), "DB_POOL": kept}, nil},
		{"pg family", []string{"PGHOST=db:5432", "PGPORT=5432", "PGUSER=shop", "PGPASSWORD=split-pw-pg2", "PGDATABASE=shopdb", "PGSSLMODE=disable"},
			[]string{"POSTGRES_USER=shop", "POSTGRES_PASSWORD=split-pw-pg2", "POSTGRES_DB=shopdb"}, "PGHOST",
			map[string]want{"PGHOST": host(FormHostPort), "PGPORT": part(ReplaceDatabasePort), "PGUSER": part(ReplaceDatabaseUser),
				"PGPASSWORD": part(ReplaceDatabasePassword), "PGDATABASE": part(ReplaceDatabaseName), "PGSSLMODE": kept}, nil},
		{"postgres on the app", []string{"POSTGRES_HOST=db", "POSTGRES_USER=shop", "POSTGRES_PASSWORD=split-pw-pc3", "POSTGRES_DB=shopdb", "POSTGRES_PORT=5432"},
			[]string{"POSTGRES_USER=shop", "POSTGRES_PASSWORD=split-pw-pc3", "POSTGRES_DB=shopdb"}, "POSTGRES_HOST",
			map[string]want{"POSTGRES_HOST": host(FormHost), "POSTGRES_USER": part(ReplaceDatabaseUser), "POSTGRES_PASSWORD": part(ReplaceDatabasePassword),
				"POSTGRES_DB": part(ReplaceDatabaseName), "POSTGRES_PORT": part(ReplaceDatabasePort)}, nil},
		{"unmatched companions", []string{"DATABASE_HOST=db", "DATABASE_PASS=split-pw-um4", "DATABASE_LOGIN=shop", "DATABASE_PWD_OLD=split-pw-old", "DATABASE_TIMEOUT=5"},
			[]string{"POSTGRES_USER=shop", "POSTGRES_PASSWORD=split-pw-um4", "POSTGRES_DB=shopdb"}, "DATABASE_HOST",
			map[string]want{"DATABASE_HOST": host(FormHost), "DATABASE_PASS": part(ReplaceDatabasePassword), "DATABASE_LOGIN": kept,
				"DATABASE_PWD_OLD": kept, "DATABASE_TIMEOUT": kept}, []string{"DATABASE_LOGIN", "DATABASE_PWD_OLD"}},
		{"url and a separate password", []string{"DATABASE_URL=postgres://shop:split-pw-url5@db:5432/shopdb", "DB_PASSWORD=split-pw-url5"},
			[]string{"POSTGRES_USER=shop", "POSTGRES_PASSWORD=split-pw-url5"}, "DATABASE_URL",
			map[string]want{"DATABASE_URL": host(FormURL), "DB_PASSWORD": part(ReplaceDatabasePassword)}, nil},
		{"url plus host settings", []string{"DATABASE_URL=postgres://shop:split-pw-uh6@db:5432/shopdb", "DB_HOST=db", "DB_PASSWORD=other-pw-uh6", "DB_USER=shop"},
			[]string{"POSTGRES_USER=shop", "POSTGRES_PASSWORD=split-pw-uh6"}, "DATABASE_URL",
			map[string]want{"DATABASE_URL": host(FormURL), "DB_HOST": host(FormHost), "DB_PASSWORD": part(ReplaceDatabasePassword),
				"DB_USER": part(ReplaceDatabaseUser)}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv()
			splitDB(e, "split", c.appEnv, c.dbEnv)
			p := e.plan(t, "split")
			db := p.Database
			if db == nil || db.Setting != c.setting || db.Name != "shopdb" || db.User != "shop" || db.Verdict != DBOK || p.Verdict != VerdictImportable {
				b, _ := json.MarshalIndent(p, "", " ")
				t.Fatalf("database:\n%s", b)
			}
			for name, w := range c.settings {
				s := setting(t, p, name)
				if string(s.Decision) != w.decision || s.Replace != w.replace || s.Form != w.form {
					t.Errorf("%s: %+v, want %+v", name, s, w)
				}
			}
			var named []string
			for _, a := range p.Attention {
				if a.Kind == "database_setting" {
					named = append(named, a.Setting)
				}
			}
			if strings.Join(named, ",") != strings.Join(c.attention, ",") {
				t.Errorf("database_setting attention %v, want %v", named, c.attention)
			}
			b, _ := json.Marshal(p)
			for _, kv := range append(c.appEnv, c.dbEnv...) {
				if _, v, _ := strings.Cut(kv, "="); strings.Contains(v, "-pw-") && strings.Contains(string(b), v) {
					t.Errorf("the plan holds %q", v)
				}
			}
		})
	}
}
