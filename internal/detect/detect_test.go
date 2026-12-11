package detect

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func write(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "/") {
			continue
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const pnpmLock12180 = "---\nlockfileVersion: '9.0'\n\nimporters:\n\n  .:\n    configDependencies: {}\n    packageManagerDependencies:\n      pnpm:\n        specifier: 12.18.0\n        version: 12.18.0\n\npackages:\n\n  'x@1': {}\n"

func codes(ps []Problem) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Code)
	}
	return out
}

func TestDetectNextPnpm(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":   `{"packageManager":"pnpm@12.18.0","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16.4.6"}}`,
		"pnpm-lock.yaml": pnpmLock12180,
		".nvmrc":         "v22\n",
		".env.example":   "DATABASE_URL=\n# comment\nNEXT_PUBLIC_SITE_URL=https://x\n",
	})
	r, err := Detect(dir, "", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Type != TypeNext || r.PackageManager != "pnpm" || r.PackageManagerVersion != "12.18.0" || r.LockfilePnpmVersion != "12.18.0" {
		t.Fatalf("%+v", r)
	}
	if r.InstallCommand != "pnpm install --frozen-lockfile" || r.BuildCommand != "pnpm run build" || r.StartCommand != "next start" {
		t.Fatalf("commands %+v", r)
	}
	if r.NodeVersion != "22" || r.NodeVersionFrom != NodeFromNvmrc || r.HealthPath != "/" {
		t.Fatalf("node %q %q", r.NodeVersion, r.NodeVersionFrom)
	}
	if !reflect.DeepEqual(r.EnvKeys, []string{"DATABASE_URL", "NEXT_PUBLIC_SITE_URL"}) {
		t.Fatalf("env keys %v", r.EnvKeys)
	}
	if len(r.Problems) != 0 {
		t.Fatalf("problems %+v", r.Problems)
	}
	inv, err := PlanStart(dir, r.StartCommand)
	if err != nil || inv.Program != ProgNode || !inv.NextStart || inv.Degraded {
		t.Fatalf("plan %+v %v", inv, err)
	}
	withPort := inv.WithPort(4012)
	if got := strings.Join(withPort.Args, " "); got != filepath.Join("node_modules", "next", "dist", "bin", "next")+" start -p 4012 -H 127.0.0.1" {
		t.Fatalf("args %q", got)
	}
}

func TestDetectLockfileMismatchAndLockfileVersion(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":   `{"packageManager":"pnpm@12.17.0","scripts":{"start":"node server.js"}}`,
		"pnpm-lock.yaml": pnpmLock12180,
	})
	r, _ := Detect(dir, "", Overrides{})
	if r.Type != TypeNode || !reflect.DeepEqual(codes(r.Problems), []string{ProblemLockfileMismatch}) || r.Problems[0].Blocking {
		t.Fatalf("%+v", r)
	}
	if r.StartCommand != "node server.js" || r.BuildCommand != "" {
		t.Fatalf("commands %+v", r)
	}
	// Without packageManager the lockfile's version is used.
	write(t, dir, map[string]string{"package.json": `{"scripts":{"start":"node server.js"}}`})
	r, _ = Detect(dir, "", Overrides{})
	if r.PackageManagerVersion != "12.18.0" || r.PackageManagerFrom != "pnpm-lock.yaml" || len(r.Problems) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestDetectNodeAppViaPackageManager(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":      `{"scripts":{"start":"cross-env NODE_ENV=production node server.js"}}`,
		"package-lock.json": "{}",
	})
	r, _ := Detect(dir, "", Overrides{})
	if r.Type != TypeNode || r.PackageManager != "npm" || r.InstallCommand != "npm ci" || r.StartCommand != "npm start" {
		t.Fatalf("%+v", r)
	}
	if !reflect.DeepEqual(codes(r.Problems), []string{ProblemStartViaPM}) {
		t.Fatalf("problems %+v", r.Problems)
	}
	inv, _ := PlanStart(dir, r.StartCommand)
	if inv.Program != ProgNpm || !inv.Degraded || strings.Join(inv.Args, " ") != "run start" {
		t.Fatalf("plan %+v", inv)
	}
}

func TestPlanStartResolvesSimpleScripts(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json": `{"scripts":{"start":"npm run serve","serve":"node --enable-source-maps dist/server.js","prod":"next start -p 3000 --hostname 0.0.0.0 --keepAliveTimeout 70000"}}`,
	})
	inv, err := PlanStart(dir, "pnpm start")
	if err != nil || inv.Program != ProgNode || inv.Degraded || strings.Join(inv.Args, " ") != "--enable-source-maps dist/server.js" {
		t.Fatalf("%+v %v", inv, err)
	}
	inv, _ = PlanStart(dir, "pnpm prod")
	if !inv.NextStart || strings.Join(inv.Args[1:], " ") != "start --keepAliveTimeout 70000" {
		t.Fatalf("next flags %+v", inv)
	}
	inv, _ = PlanStart(dir, "node server.js && echo hi")
	if inv.Program != ProgShell || !inv.Degraded {
		t.Fatalf("shell %+v", inv)
	}
	if _, err := PlanStart(dir, "npm run missing"); err == nil {
		t.Fatal("missing script should fail")
	}
}

func TestDetectStatic(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json": `{"scripts":{"build":"vite build"},"devDependencies":{"vite":"6"}}`,
	})
	r, _ := Detect(dir, "", Overrides{})
	if r.Type != TypeStatic || r.OutputDir != "dist" || r.StartCommand != "" || r.BuildCommand != "npm run build" || r.InstallCommand != "npm install" {
		t.Fatalf("%+v", r)
	}
	if !reflect.DeepEqual(codes(r.Problems), []string{ProblemNoLockfile}) {
		t.Fatalf("problems %+v", r.Problems)
	}
	r, _ = Detect(dir, "", Overrides{OutputDir: "public/", NoBuild: true})
	if r.OutputDir != "public" || r.BuildCommand != "" {
		t.Fatalf("overrides %+v", r)
	}
}

func TestDetectBlocking(t *testing.T) {
	cases := []struct {
		files map[string]string
		root  string
		code  string
	}{
		{map[string]string{"README.md": "x"}, "", ProblemNoPackageJSON},
		{map[string]string{"package.json": "{nope"}, "", ProblemNoPackageJSON},
		{map[string]string{"package.json": `{"scripts":{"start":"node a"}}`, "yarn.lock": ""}, "", ProblemYarn},
		{map[string]string{"package.json": `{"packageManager":"bun@1.2.0"}`}, "", ProblemBun},
		{map[string]string{"package.json": `{"scripts":{"test":"x"}}`}, "", ProblemNoStartOrOutput},
		{map[string]string{"package.json": `{}`}, "apps/web", ProblemRootDir},
		{map[string]string{"package.json": `{}`}, "../x", ProblemRootDir},
		{map[string]string{"package.json": `{"packageManager":"pnpm@latest"}`}, "", ProblemPackageManager},
	}
	for i, c := range cases {
		r, err := Detect(write(t, t.TempDir(), c.files), c.root, Overrides{})
		if err != nil {
			t.Fatal(err)
		}
		b := r.Blocking()
		if b == nil || b.Code != c.code || !strings.HasSuffix(b.Message, ".") {
			t.Fatalf("case %d: %+v", i, r.Problems)
		}
	}
}

func TestDetectMonorepoRootDir(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"pnpm-lock.yaml":           pnpmLock12180,
		"package.json":             `{"private":true}`,
		"apps/web/package.json":    `{"scripts":{"build":"next build"},"dependencies":{"next":"16"},"engines":{"node":">=20"}}`,
		"apps/web/.env.example":    "API_URL=x\n",
		"packages/ui/index.js":     "",
		"packages/ui/package.json": `{}`,
	})
	r, _ := Detect(dir, `apps\web\`, Overrides{})
	if r.RootDir != "apps/web" || r.Type != TypeNext || r.PackageManager != "pnpm" || !r.HasLockfile || r.NodeVersion != ">=20" || r.NodeVersionFrom != NodeFromEngines {
		t.Fatalf("%+v", r)
	}
	if !reflect.DeepEqual(r.EnvKeys, []string{"API_URL"}) {
		t.Fatalf("env keys %v", r.EnvKeys)
	}
}

func TestPlanCommand(t *testing.T) {
	cases := map[string]Invocation{
		"pnpm install --frozen-lockfile": {Program: ProgPnpm, Args: []string{"install", "--frozen-lockfile"}},
		"npm ci":                         {Program: ProgNpm, Args: []string{"ci"}},
		`node "scripts/my migrate.js"`:   {Program: ProgNode, Args: []string{"scripts/my migrate.js"}},
		"npx prisma migrate deploy":      {Program: ProgNpx, Args: []string{"prisma", "migrate", "deploy"}},
		"make build":                     {Program: ProgShell, Line: "make build"},
		"pnpm build && pnpm export":      {Program: ProgShell, Line: "pnpm build && pnpm export"},
		"NODE_ENV=production node x.js":  {Program: ProgShell, Line: "NODE_ENV=production node x.js"},
	}
	for line, want := range cases {
		got, err := PlanCommand(line)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %+v %v, want %+v", line, got, err, want)
		}
	}
	if _, err := PlanCommand("  "); err == nil {
		t.Error("empty command should fail")
	}
}

func TestLockfilePnpmVersionAbsent(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{"pnpm-lock.yaml": "lockfileVersion: '9.0'\n\nimporters:\n  .:\n    dependencies: {}\npackages:\n  x: {}\n"})
	if v := LockfilePnpmVersion(filepath.Join(dir, "pnpm-lock.yaml")); v != "" {
		t.Fatalf("got %q", v)
	}
}

func TestValidateRootDir(t *testing.T) {
	for in, want := range map[string]string{"": "", ".": "", "apps/web": "apps/web", `apps\web\`: "apps/web", "/apps/": "apps"} {
		if got, err := ValidateRootDir(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"../x", "a/../b", `C:\x`, `\\srv\share`, "a//b"} {
		if _, err := ValidateRootDir(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestDetectPlainHTMLStatic(t *testing.T) {
	// 1. Folder with index.html only (no package.json)
	dir1 := write(t, t.TempDir(), map[string]string{
		"index.html": "<!DOCTYPE html><html><body>Hello</body></html>",
		"about.html": "About",
	})
	r1, err := Detect(dir1, "", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Type != TypeStatic || r1.OutputDir != "." || r1.Blocking() != nil {
		t.Fatalf("plain html folder: %+v", r1)
	}

	// 2. Folder with dist/index.html
	dir2 := write(t, t.TempDir(), map[string]string{
		"dist/index.html": "<app>",
	})
	r2, err := Detect(dir2, "", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if r2.Type != TypeStatic || r2.OutputDir != "dist" || r2.Blocking() != nil {
		t.Fatalf("dist html folder: %+v", r2)
	}

	// 3. Folder with only _redirects
	dir3 := write(t, t.TempDir(), map[string]string{
		"_redirects": "/* http://127.0.0.1:5173/:splat 200\n",
	})
	r3, err := Detect(dir3, "", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if r3.Type != TypeStatic || r3.OutputDir != "." || r3.Blocking() != nil {
		t.Fatalf("_redirects folder: %+v", r3)
	}
}

