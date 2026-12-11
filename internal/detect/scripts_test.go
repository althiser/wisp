package detect

import (
	"os"
	"reflect"
	"testing"
)

// demoLayout is the layout of the real failure (SPEC section 7, "Release
// command"): the top package.json delegates the db scripts to @app/db with
// pnpm --filter, packages/db defines the real ones (node scripts/*.ts), and
// the site is the workspace app apps/web, which defines none of them.
func demoLayout(t *testing.T) string {
	return write(t, t.TempDir(), map[string]string{
		"pnpm-workspace.yaml": "packages:\n  - apps/*\n  - packages/*\n",
		"package.json": `{"name":"demo","scripts":{"build":"turbo build",
			"db:migrate":"pnpm --filter @app/db run db:migrate",
			"db:secrets":"pnpm --filter @app/db run db:secrets",
			"db:seed":"pnpm --filter @app/db run db:seed"}}`,
		"apps/web/package.json":    `{"name":"@app/web","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"packages/db/package.json": `{"name":"@app/db","scripts":{"db:migrate":"node scripts/migrate.ts","db:secrets":"node scripts/secrets.ts","db:seed":"node scripts/seed.ts"}}`,
		"packages/ui/package.json": `{"name":"@app/ui","scripts":{"build":"tsc"}}`,
	})
}

const demoRelease = "pnpm db:migrate && pnpm db:secrets && pnpm db:seed"

func TestCommandScripts(t *testing.T) {
	cases := []struct {
		line string
		want []ScriptRef
		ok   bool
	}{
		{demoRelease, []ScriptRef{{"pnpm", "db:migrate", false}, {"pnpm", "db:secrets", false}, {"pnpm", "db:seed", false}}, true},
		{"npm run migrate -- --force; yarn seed || bun run x", []ScriptRef{{"npm", "migrate", true}, {"yarn", "seed", false}, {"bun", "x", false}}, true},
		{"pnpm run db:migrate & pnpm db:migrate", []ScriptRef{{"pnpm", "db:migrate", true}}, true},
		{"pnpm install && pnpm exec prisma migrate deploy && npm start", nil, true},
		{"node scripts/migrate.js", nil, true},
		{"cd packages/db && pnpm db:migrate", nil, false},
		{"pnpm --filter @app/db run db:migrate", nil, false},
		{"pnpm -C packages/db db:migrate", nil, false},
		{"npm run migrate --workspace=packages/db", nil, false},
		{"yarn workspace @app/db migrate", nil, false},
		{`echo "a && b"`, nil, true},
	}
	for _, c := range cases {
		got, ok := CommandScripts(c.line)
		if ok != c.ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("CommandScripts(%q) = %v, %v; want %v, %v", c.line, got, ok, c.want, c.ok)
		}
	}
}

func TestPlaceScriptsRealLayout(t *testing.T) {
	top := demoLayout(t)
	ws, err := FindWorkspace(top)
	if err != nil || ws == nil {
		t.Fatalf("workspace: %v %v", ws, err)
	}
	look := ScriptsIn(os.ReadFile, top)
	// Automatic: the app folder first, then the top folder.
	p := PlaceScripts(look, ws, []string{"apps/web", ""}, demoRelease)
	if p.Status != PlaceFound || p.Dir != "" || !p.Checked || len(p.Missing) != 3 {
		t.Fatalf("auto: %+v", p)
	}
	if got := p.Note(); got != "Runs in the top folder, where these scripts are defined." {
		t.Errorf("note: %q", got)
	}
	// Set to run in the app folder: the problem names the top folder,
	// tried next.
	p = PlaceScripts(look, ws, []string{"apps/web", ""}, "pnpm db:migrate")
	want := "The release command runs `db:migrate`, which isn't a script in apps/web's package.json; it's defined in the top folder."
	if p.Status != PlaceFound || p.Problem("The release command") != want {
		t.Errorf("explicit app folder: %+v %q", p, p.Problem("The release command"))
	}
	// Without the top folder in the list, the one package defining it.
	p = PlaceScripts(look, ws, []string{"apps/web"}, "pnpm db:migrate")
	if p.Status != PlaceFound || p.Dir != "packages/db" {
		t.Errorf("packages only: %+v", p)
	}
	// A top folder without the delegating scripts: the one package.
	top2 := write(t, t.TempDir(), map[string]string{
		"pnpm-workspace.yaml":      "packages:\n  - apps/*\n  - packages/*\n",
		"package.json":             `{"name":"demo","scripts":{"build":"turbo build"}}`,
		"apps/web/package.json":    `{"name":"@app/web","scripts":{"start":"next start"}}`,
		"packages/db/package.json": `{"name":"@app/db","scripts":{"db:migrate":"node scripts/migrate.ts","db:secrets":"x","db:seed":"y"}}`,
	})
	ws2, _ := FindWorkspace(top2)
	p = PlaceScripts(ScriptsIn(os.ReadFile, top2), ws2, []string{"", "apps/web"}, demoRelease)
	want = "The release command runs `db:migrate`, `db:secrets` and `db:seed`, which aren't scripts in the top folder's package.json; they're defined in packages/db."
	if p.Status != PlaceFound || p.Dir != "packages/db" || p.Problem("The release command") != want {
		t.Errorf("package: %+v\n%q", p, p.Problem("The release command"))
	}
	if p.Note() != "Runs in packages/db, where these scripts are defined." {
		t.Errorf("note: %q", p.Note())
	}
}

func TestPlaceScriptsAmbiguousAndNotFound(t *testing.T) {
	top := write(t, t.TempDir(), map[string]string{
		"package.json":             `{"workspaces":["packages/*"]}`,
		"packages/a/package.json":  `{"name":"a","scripts":{"db:migrate":"x"}}`,
		"packages/b/package.json":  `{"name":"b","scripts":{"db:migrate":"y"}}`,
		"packages/c/package.json":  `{"name":"c","scripts":{"start":"node ."}}`,
		"packages/c/server.js":     ``,
		"packages/c/README.md":     ``,
		"packages/d/package.json":  `{"name":"d","scripts":{"prisma":"no"}}`,
		"packages/d/x/placeholder": ``,
	})
	ws, _ := FindWorkspace(top)
	look := ScriptsIn(os.ReadFile, top)
	p := PlaceScripts(look, ws, []string{""}, "pnpm db:migrate")
	if p.Status != PlaceAmbiguous || !reflect.DeepEqual(p.Candidates, []string{"packages/a", "packages/b"}) {
		t.Fatalf("ambiguous: %+v", p)
	}
	if got := p.Problem("The release command"); got != "The release command runs `db:migrate`, which isn't a script in the top folder's package.json; several folders define it (packages/a, packages/b), so choose the folder it runs in." {
		t.Errorf("ambiguous sentence: %q", got)
	}
	p = PlaceScripts(look, ws, []string{""}, "npm run db:wipe")
	if p.Status != PlaceNotFound || p.Problem("The background process worker") != "The background process worker runs `db:wipe`, which isn't a script in the top folder's package.json or in any package of the workspace." {
		t.Errorf("not found: %+v %q", p, p.Problem("The background process worker"))
	}
	// A shorthand nobody defines is a program: left alone.
	p = PlaceScripts(look, ws, []string{""}, "pnpm tsc --noEmit")
	if p.Status != PlaceOK || p.Checked {
		t.Errorf("program: %+v", p)
	}
	// Defined where it runs.
	p = PlaceScripts(look, ws, []string{"packages/c"}, "pnpm start")
	if p.Status != PlaceOK {
		t.Errorf("start is a builtin, not checked: %+v", p)
	}
}

func TestTypeScriptEntry(t *testing.T) {
	top := demoLayout(t)
	ws, _ := FindWorkspace(top)
	look := ScriptsIn(os.ReadFile, top)
	// From the top folder, through pnpm --filter @app/db run db:migrate.
	file, in := TypeScriptEntry(look, ws, "", demoRelease)
	if file != "scripts/migrate.ts" || in != "packages/db" {
		t.Errorf("entry = %q in %q", file, in)
	}
	if f, _ := TypeScriptEntry(look, ws, "apps/web", "pnpm start"); f != "" {
		t.Errorf("next start: %q", f)
	}
	if f, _ := TypeScriptEntry(look, ws, "", "node --import tsx scripts/x.ts"); f != "" {
		t.Errorf("with a loader: %q", f)
	}
	for v, want := range map[string]bool{"v20.11.1": false, "22.17.0": false, "22.18.0": true, "23.5.0": false, "23.6.0": true, "24.1.0": true, "26.0.0": true, "18.20.8": false} {
		if NodeRunsTypeScript(v) != want {
			t.Errorf("NodeRunsTypeScript(%s) != %v", v, want)
		}
	}
	if got := TypeScriptProblem("The release command", "scripts/migrate.ts", "packages/db", "v20.11.1"); got != "The release command runs scripts/migrate.ts in packages/db with node, which needs Node 22.18 or later to run TypeScript files; this site uses Node 20.11.1. Choose Node 22.18 or later (24 is the current LTS) in the site's settings, then deploy again." {
		t.Errorf("sentence: %q", got)
	}
}
