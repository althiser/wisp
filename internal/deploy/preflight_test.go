//go:build windows

package deploy

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nextserver/internal/proc"
	"nextserver/internal/store"
	"nextserver/internal/supervisor"
)

func supRegistration(s store.Site) supervisor.SiteConfig {
	var names []string
	for _, b := range s.Background {
		names = append(names, b.Name)
	}
	return supervisor.SiteConfig{Name: s.Name, PortBase: s.PortBase, PortCount: s.PortCount, Background: names}
}

// demoFiles is the workspace of the real failure: the top package.json
// delegates db:migrate, db:secrets and db:seed to @app/db with pnpm
// --filter, packages/db has the real scripts (node scripts/*.ts), and the
// site is the app apps/web, which has none of them.
func demoFiles(page string) map[string]string {
	return map[string]string{
		"pnpm-workspace.yaml": "packages:\n  - apps/*\n  - packages/*\n",
		"pnpm-lock.yaml":      "lockfileVersion: '9.0'\n",
		"package.json": `{"name":"demo","packageManager":"pnpm@12.18.0","scripts":{"build":"turbo build",
			"db:migrate":"pnpm --filter @app/db run db:migrate","db:secrets":"pnpm --filter @app/db run db:secrets","db:seed":"pnpm --filter @app/db run db:seed"},
			"devDependencies":{"turbo":"2"}}`,
		"apps/web/package.json":    `{"name":"@app/web","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16","@app/db":"workspace:*"}}`,
		"apps/web/page.txt":        page,
		"packages/db/package.json": `{"name":"@app/db","scripts":{"db:migrate":"node scripts/migrate.ts","db:secrets":"node scripts/secrets.ts","db:seed":"node scripts/seed.ts"}}`,
	}
}

const demoRelease = "pnpm db:migrate && pnpm db:secrets && pnpm db:seed"

// demoSite makes the workspace site with the release command taken from
// Docker.
func (w *world) demoSite(name string, mod func(*store.Site)) store.Site {
	w.t.Helper()
	s, _ := w.site(name, store.SiteNext, demoFiles("v1"))
	s.RootDir, s.Workspace = "apps/web", true
	s.Commands.Build = "pnpm turbo run build --filter=@app/web"
	s.Commands.Release = demoRelease
	if mod != nil {
		mod(&s)
	}
	s, err := w.st.UpdateSite(context.Background(), s)
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

// commandsRun lists the commands the fake runner ran, as "dir: args".
func (w *world) releaseRuns() []proc.Spec {
	var out []proc.Spec
	for _, sp := range w.run.Specs() {
		if strings.Contains(strings.Join(sp.Args, " "), "db:migrate") {
			out = append(out, sp)
		}
	}
	return out
}

func (w *world) ranBuild() int {
	n := 0
	for _, sp := range w.run.Specs() {
		a := strings.Join(sp.Args, " ")
		if strings.Contains(a, "install") || strings.Contains(a, "build") {
			n++
		}
	}
	return n
}

func TestReleaseCommandRunsWhereItsScriptsAre(t *testing.T) {
	w := newWorld(t)
	site := w.demoSite("demo", func(s *store.Site) { s.NodeVersion = "24" })
	w.hook = func(spec proc.Spec, stdout, stderr io.Writer) (int, bool) {
		return 0, true
	}
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error != nil {
		t.Fatalf("deploy failed: %+v\n%s", m.Error, stepSummary(m))
	}
	runs := w.releaseRuns()
	if len(runs) != 1 {
		t.Fatalf("release runs: %d", len(runs))
	}
	d, _ = w.st.GetDeploy(context.Background(), d.ID)
	rel, _ := w.st.GetRelease(context.Background(), d.ReleaseID)
	// Automatic: not in the app folder (no such scripts there) but in the
	// top folder, where they are defined.
	if !strings.EqualFold(filepath.Clean(runs[0].Dir), filepath.Clean(rel.Folder)) {
		t.Errorf("release ran in %s, want the top folder %s", runs[0].Dir, rel.Folder)
	}
	if !strings.HasSuffix(strings.ToLower(runs[0].Path), "cmd.exe") || runs[0].Args[3] != demoRelease {
		t.Errorf("release spec %s %q", runs[0].Path, runs[0].Args)
	}
	b, _ := os.ReadFile(d.LogPath)
	if !strings.Contains(string(b), "The release command runs in the top folder, where its scripts are defined.") {
		t.Errorf("log:\n%s", b)
	}
}

func TestReleaseCommandFailsBeforeTheBuild(t *testing.T) {
	cases := []struct {
		name    string
		mod     func(*store.Site)
		files   map[string]string // overrides of demoFiles
		want    string
		fix     *CommandFix
		install bool // the install ran (the TypeScript check is after Node is chosen)
	}{
		{name: "explicit app folder", mod: func(s *store.Site) { s.Commands.ReleaseDir = "apps/web" },
			want: "The release command runs `db:migrate`, `db:secrets` and `db:seed`, which aren't scripts in apps/web's package.json; they're defined in the top folder.",
			fix:  &CommandFix{Command: "release", Folder: ""}},
		{name: "not found", mod: func(s *store.Site) { s.Commands.Release = "pnpm db:wipe" },
			want: "The release command runs `db:wipe`, which isn't a script in apps/web's package.json or in any package of the workspace."},
		{name: "background", mod: func(s *store.Site) {
			s.Commands.Release = ""
			s.Background = []store.BackgroundProcess{{Name: "worker", Dir: "apps/web", Command: "pnpm db:seed"}}
		}, want: "The background process worker runs `db:seed`, which isn't a script in apps/web's package.json; it's defined in the top folder.",
			fix: &CommandFix{Command: "background", Process: "worker", Folder: ""}},
		{name: "old node for TypeScript", mod: func(s *store.Site) {}, install: true,
			want: "The release command runs scripts/migrate.ts in packages/db with node, which needs Node 22.18 or later to run TypeScript files; this site uses Node 22.1.0. Choose Node 22.18 or later (24 is the current LTS) in the site's settings, then deploy again."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			site := w.demoSite("demo", c.mod)
			w.sup.Register(supRegistration(site))
			_, m := w.deploy(site.ID, store.TriggerCreate)
			if m.Error == nil || m.Error.Code != ErrScriptMissing || m.Error.Message != c.want {
				t.Fatalf("error %+v\nwant %q", m.Error, c.want)
			}
			if (c.fix == nil) != (m.Error.CommandFix == nil) || c.fix != nil && *c.fix != *m.Error.CommandFix {
				t.Errorf("fix %+v, want %+v", m.Error.CommandFix, c.fix)
			}
			builds := 0
			for _, sp := range w.run.Specs() {
				a := strings.Join(sp.Args, " ")
				if strings.Contains(a, "run build") {
					builds++
				}
				if !c.install && strings.Contains(a, "install") {
					t.Errorf("the install ran: %v", sp.Args)
				}
			}
			if builds != 0 {
				t.Errorf("the build ran %d times", builds)
			}
			step := StepFetch
			if c.install {
				step = StepInstall
			}
			if m.Error.Step != step {
				t.Errorf("failed at %s, want %s", m.Error.Step, step)
			}
		})
	}
}

// The real worker: `node apps/worker/src/main.ts`, from compose with the
// working folder /app (the top), set to run in the app folder apps/web.
func TestBackgroundNodeFileInAnotherFolder(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	site := w.demoSite("demo", func(s *store.Site) {
		s.NodeVersion = "24"
		s.Background = []store.BackgroundProcess{{Name: "worker", Dir: "apps/web", Command: "node apps/worker/src/main.ts"}}
	})
	src := site.SourceLocation
	os.MkdirAll(filepath.Join(src, "apps", "worker", "src"), 0o755)
	os.WriteFile(filepath.Join(src, "apps", "worker", "src", "main.ts"), []byte("// worker"), 0o644)
	w.sup.Register(supRegistration(site))
	w.hook = func(spec proc.Spec, stdout, stderr io.Writer) (int, bool) { return 0, true }
	_, m := w.deploy(site.ID, store.TriggerCreate)
	want := "The background process worker runs node apps/worker/src/main.ts, but there is no such file in apps/web (NextServer looked for apps/web/apps/worker/src/main.ts); it is in the top folder."
	if m.Error == nil || m.Error.Code != ErrScriptMissing || m.Error.Message != want || m.Error.Step != StepFetch {
		t.Fatalf("error %+v", m.Error)
	}
	if f := m.Error.CommandFix; f == nil || f.Folder != "" || f.Process != "worker" {
		t.Fatalf("fix %+v", f)
	}
	// In the top folder it deploys; moved back to apps/web after the
	// build, starting it says where it looked instead of crash-looping.
	site.Background[0].Dir = ""
	site, _ = w.st.UpdateSite(ctx, site)
	d, m := w.deploy(site.ID, store.TriggerManual)
	if m.Error != nil {
		t.Fatalf("deploy: %+v", m.Error)
	}
	d, _ = w.st.GetDeploy(ctx, d.ID)
	site.Background[0].Dir = "apps/web"
	site, _ = w.st.UpdateSite(ctx, site)
	_, err := w.dep.LaunchBackground(ctx, "demo", "worker", d.ReleaseID)
	if err == nil || err.Error() != want {
		t.Fatalf("launch: %v", err)
	}
}
