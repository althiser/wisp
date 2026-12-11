package detect

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestResolveWorkspaceGlobs(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":                            `{}`,
		"apps/web/package.json":                   `{}`,
		"apps/admin/package.json":                 `{}`,
		"apps/legacy/package.json":                `{}`,
		"apps/notes/README.md":                    "no package.json",
		"packages/ui/package.json":                `{}`,
		"packages/group/inner/package.json":       `{}`,
		"packages/group/test/x/package.json":      `{}`,
		"packages/ui/node_modules/a/package.json": `{}`,
		"packages/.hidden/package.json":           `{}`,
		"tools/cli/package.json":                  `{}`,
		"tools/eslint/package.json":               `{}`,
		"docs/package.json":                       `{}`,
	})
	cases := []struct {
		patterns []string
		want     []string
	}{
		{[]string{"apps/*"}, []string{"apps/admin", "apps/legacy", "apps/web"}},
		{[]string{"apps/*", "!apps/legacy"}, []string{"apps/admin", "apps/web"}},
		{[]string{"!apps/legacy", "./apps/*/"}, []string{"apps/admin", "apps/web"}}, // negation order does not matter
		{[]string{"packages/**"}, []string{"packages/group/inner", "packages/group/test/x", "packages/ui"}},
		{[]string{"packages/**", "!**/test/**"}, []string{"packages/group/inner", "packages/ui"}},
		{[]string{"tools/cli", "docs"}, []string{"docs", "tools/cli"}},
		{[]string{"tools/{cli,eslint}"}, []string{"tools/cli", "tools/eslint"}},
		{[]string{"*"}, []string{"docs"}},
		{[]string{"../outside/*", "/abs", "C:/x/*", "."}, nil},
	}
	for _, c := range cases {
		got, err := resolveWorkspaceGlobs(OS, dir, c.patterns)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: got %q, want %q", c.patterns, got, c.want)
		}
	}
}

func TestPnpmWorkspacePatterns(t *testing.T) {
	block := "# workspace\npackages:\n  - 'apps/*'\n  - \"packages/*\" # shared code\n  - '!**/test/**'\n\ncatalog:\n  react: ^19\nonlyBuiltDependencies:\n  - esbuild\n"
	if got := pnpmWorkspacePatterns(block); !reflect.DeepEqual(got, []string{"apps/*", "packages/*", "!**/test/**"}) {
		t.Fatalf("block: %q", got)
	}
	if got := pnpmWorkspacePatterns("packages: ['apps/*', \"libs/*\"]\n"); !reflect.DeepEqual(got, []string{"apps/*", "libs/*"}) {
		t.Fatalf("flow: %q", got)
	}
	if got := pnpmWorkspacePatterns("onlyBuiltDependencies:\n  - esbuild\n"); got != nil {
		t.Fatalf("settings only: %q", got)
	}
}

// monorepo is the brief's layout: a pnpm + Turborepo workspace whose top
// builds everything, a Next.js app, a worker, shared packages and tools.
func monorepo() map[string]string {
	return map[string]string{
		"package.json":        `{"name":"mono","private":true,"packageManager":"pnpm@11.10.0","scripts":{"build":"turbo run build"},"devDependencies":{"turbo":"^2.5.0"},"engines":{"node":">=20"}}`,
		"pnpm-workspace.yaml": "packages:\n  - apps/*\n  - packages/*\n  - tools/*\n",
		"pnpm-lock.yaml":      "lockfileVersion: '9.0'\n",
		"turbo.json":          "{\n  // comment\n  \"tasks\": { \"build\": { \"dependsOn\": [\"^build\"], }, },\n}\n",
		"apps/web/package.json": `{"name":"@app/web","scripts":{"build":"next build","start":"next start"},
			"dependencies":{"next":"16.4.6","@app/ui":"workspace:*"},"engines":{"node":"^22 || ^24"}}`,
		"apps/worker/package.json":     `{"name":"@app/worker","scripts":{"build":"tsc","start":"node dist/index.js"},"dependencies":{"@app/db":"workspace:*"}}`,
		"packages/ui/package.json":     `{"name":"@app/ui","scripts":{"build":"tsc -p tsconfig.json"},"dependencies":{"@app/tokens":"workspace:*"}}`,
		"packages/tokens/package.json": `{"name":"@app/tokens"}`,
		"packages/db/package.json":     `{"name":"@app/db","scripts":{"build":"tsc"}}`,
		"tools/lint/package.json":      `{"name":"@app/lint","scripts":{"lint":"eslint ."}}`,
	}
}

func TestFindWorkspaceCandidates(t *testing.T) {
	dir := write(t, t.TempDir(), monorepo())
	ws, err := FindWorkspace(dir)
	if err != nil || ws == nil {
		t.Fatalf("%v %v", ws, err)
	}
	if ws.File != "pnpm-workspace.yaml" || !ws.Turbo || len(ws.Packages) != 6 {
		t.Fatalf("%+v", ws)
	}
	var apps []string
	for _, a := range ws.Apps {
		apps = append(apps, a.Dir+"="+string(a.Type))
	}
	// Next.js first; packages without a framework or start script are left out.
	if !reflect.DeepEqual(apps, []string{"apps/web=nextjs", "apps/worker=node"}) {
		t.Fatalf("apps %q", apps)
	}
	var closure []string
	for _, p := range ws.Closure(ws.Apps[0]) {
		closure = append(closure, p.Name)
	}
	if !reflect.DeepEqual(closure, []string{"@app/tokens", "@app/ui", "@app/web"}) {
		t.Fatalf("closure %q", closure)
	}
}

func TestAppRanking(t *testing.T) {
	pkgs := []WorkspacePackage{
		{Dir: "packages/api", Type: TypeNode},
		{Dir: "apps/docs", Type: TypeStatic},
		{Dir: "apps/admin", Type: TypeNext},
		{Dir: "apps/web", Type: TypeNext},
		{Dir: "examples/web", Type: TypeNext},
		{Dir: "apps/api", Type: TypeNode},
	}
	ranked := append([]WorkspacePackage(nil), pkgs...)
	sortApps(ranked)
	var got []string
	for _, p := range ranked {
		got = append(got, p.Dir)
	}
	want := []string{"apps/web", "apps/admin", "examples/web", "apps/api", "packages/api", "apps/docs"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWorkspaceBuildCommand(t *testing.T) {
	dir := write(t, t.TempDir(), monorepo())
	ws, _ := FindWorkspace(dir)
	web := *ws.Package("apps/web")
	if got := WorkspaceBuildCommand("pnpm", ws, web); got != "pnpm exec turbo run build --filter=@app/web... --env-mode=loose" {
		t.Errorf("pnpm turbo: %q", got)
	}
	if got := WorkspaceBuildCommand("npm", ws, web); got != "npx turbo run build --filter=@app/web... --env-mode=loose" {
		t.Errorf("npm turbo: %q", got)
	}
	ws.Turbo = false
	if got := WorkspaceBuildCommand("pnpm", ws, web); got != `pnpm --filter "@app/web..." run build` {
		t.Errorf("pnpm: %q", got)
	}
	// npm: only packages with a build script, dependencies first; tokens
	// has none.
	if got := WorkspaceBuildCommand("npm", ws, web); got != "npm run build --workspace=@app/ui && npm run build --workspace=@app/web" {
		t.Errorf("npm: %q", got)
	}
	unnamed := WorkspacePackage{Dir: "apps/site", HasBuild: true}
	if got := WorkspaceBuildCommand("pnpm", ws, unnamed); got != `pnpm --filter "./apps/site..." run build` {
		t.Errorf("unnamed: %q", got)
	}
	if got := WorkspaceBuildCommand("pnpm", ws, *ws.Package("packages/tokens")); got != "" {
		t.Errorf("nothing to build: %q", got)
	}
}

func TestDetectWorkspacePnpmTurbo(t *testing.T) {
	dir := write(t, t.TempDir(), monorepo())
	// Without a root folder, the inspection picks the best app.
	r, err := Detect(dir, "", Overrides{PickApp: true})
	if err != nil {
		t.Fatal(err)
	}
	if r.RootDir != "apps/web" || !r.InWorkspace || r.Type != TypeNext || r.Workspace == nil {
		t.Fatalf("%+v", r)
	}
	if r.PackageManager != "pnpm" || r.PackageManagerVersion != "11.10.0" || r.PackageManagerFrom != "packageManager" || !r.HasLockfile {
		t.Fatalf("package manager %+v", r)
	}
	if r.InstallCommand != "pnpm install --frozen-lockfile" || r.BuildCommand != "pnpm exec turbo run build --filter=@app/web... --env-mode=loose" || r.StartCommand != "next start" {
		t.Fatalf("commands %q %q %q", r.InstallCommand, r.BuildCommand, r.StartCommand)
	}
	// The app's range uses ||, so it wins over the top's >=20.
	if r.NodeVersion != "^22 || ^24" || r.NodeVersionFrom != NodeFromEngines {
		t.Fatalf("node %q %q", r.NodeVersion, r.NodeVersionFrom)
	}
	// The worker, chosen explicitly.
	r, _ = Detect(dir, "apps/worker", Overrides{PickApp: true})
	if r.RootDir != "apps/worker" || r.Type != TypeNode || r.StartCommand != "node dist/index.js" ||
		r.BuildCommand != "pnpm exec turbo run build --filter=@app/worker... --env-mode=loose" || r.NodeVersion != ">=20" {
		t.Fatalf("worker %+v", r)
	}
	// An override is kept as it is.
	r, _ = Detect(dir, "apps/web", Overrides{BuildCommand: "pnpm turbo build"})
	if r.BuildCommand != "pnpm turbo build" {
		t.Fatalf("override %q", r.BuildCommand)
	}
}

func TestDetectWorkspaceNpm(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":                 `{"name":"top","private":true,"workspaces":["apps/*","packages/*"],"engines":{"node":">=20"}}`,
		"package-lock.json":            `{}`,
		".nvmrc":                       "22\n",
		"apps/site/package.json":       `{"name":"site","scripts":{"build":"vite build"},"devDependencies":{"vite":"6","shared":"*"}}`,
		"packages/shared/package.json": `{"name":"shared","scripts":{"build":"tsc"}}`,
	})
	r, _ := Detect(dir, "", Overrides{PickApp: true})
	if r.RootDir != "apps/site" || !r.InWorkspace || r.Type != TypeStatic || r.OutputDir != "dist" {
		t.Fatalf("%+v", r)
	}
	if r.PackageManager != "npm" || r.InstallCommand != "npm ci" || r.BuildCommand != "npm run build --workspace=shared && npm run build --workspace=site" {
		t.Fatalf("commands %q %q %q", r.PackageManager, r.InstallCommand, r.BuildCommand)
	}
	if r.NodeVersion != "22" || r.NodeVersionFrom != NodeFromNvmrc { // .nvmrc at the top
		t.Fatalf("node %q %q", r.NodeVersion, r.NodeVersionFrom)
	}
	// Yarn workspaces are found, but Yarn itself is still not supported.
	yarn := write(t, t.TempDir(), map[string]string{
		"package.json":          `{"workspaces":{"packages":["apps/*"]}}`,
		"yarn.lock":             "",
		"apps/web/package.json": `{"dependencies":{"next":"16"}}`,
	})
	r, _ = Detect(yarn, "", Overrides{PickApp: true})
	if r.Workspace == nil || r.RootDir != "apps/web" || r.Blocking() == nil || r.Blocking().Code != ProblemYarn {
		t.Fatalf("yarn %+v", r)
	}
}

func TestDetectWorkspaceEngines(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":          `{"workspaces":["apps/*"],"engines":{"node":">=20"}}`,
		"package-lock.json":     `{}`,
		"apps/api/package.json": `{"scripts":{"start":"node server.js"},"engines":{"node":"<23"}}`,
	})
	r, _ := Detect(dir, "", Overrides{PickApp: true})
	if r.NodeVersion != ">=20 <23" || r.NodeVersionFrom != NodeFromEngines || r.BuildCommand != "" {
		t.Fatalf("%q %q build %q", r.NodeVersion, r.NodeVersionFrom, r.BuildCommand)
	}
}

// A project that is not a workspace, or a workspace with nothing to run,
// is detected exactly as before.
func TestDetectNonWorkspaceUnchanged(t *testing.T) {
	plain := map[string]string{
		"package.json":   `{"packageManager":"pnpm@12.18.0","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16.4.6"}}`,
		"pnpm-lock.yaml": pnpmLock12180,
	}
	noApps := map[string]string{
		"package.json":              `{"scripts":{"build":"tsc -b"},"workspaces":["packages/*"]}`,
		"package-lock.json":         `{}`,
		"packages/lib/package.json": `{"name":"lib","scripts":{"build":"tsc"}}`,
	}
	for name, files := range map[string]map[string]string{"plain": plain, "no apps": noApps} {
		dir := write(t, t.TempDir(), files)
		before, err := Detect(dir, "", Overrides{NoWorkspace: true})
		if err != nil {
			t.Fatal(err)
		}
		after, err := Detect(dir, "", Overrides{PickApp: true})
		if err != nil {
			t.Fatal(err)
		}
		if name == "no apps" && after.Workspace == nil {
			t.Errorf("no apps: workspace not found")
		}
		after.Workspace = nil
		if !reflect.DeepEqual(before, after) || after.InWorkspace {
			t.Errorf("%s: changed\nbefore %+v\nafter  %+v", name, before, after)
		}
	}
	// Old behaviour of a root folder inside a workspace (sites created
	// before workspaces): the app's own build script, run in its folder.
	r, _ := Detect(write(t, t.TempDir(), monorepo()), "apps/web", Overrides{NoWorkspace: true})
	if r.InWorkspace || r.Workspace != nil || r.BuildCommand != "pnpm run build" {
		t.Fatalf("old root dir: %+v", r)
	}
}

func TestGlobMatch(t *testing.T) {
	for _, c := range []struct {
		g, p string
		ok   bool
	}{
		{"apps/*", "apps/web", true},
		{"apps/*", "apps/web/x", false},
		{"**/test/**", "packages/a/test/b", true},
		{"**/test/**", "test", true},
		{"packages/**", "packages", true},
		{"a/{b,c}-*", "a/c-1", true},
		{"a/?", "a/bc", false},
	} {
		if got := globMatch(c.g, filepath.ToSlash(c.p)); got != c.ok {
			t.Errorf("%q %q: %v", c.g, c.p, got)
		}
	}
}
