package requirements

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nextserver/internal/proc"
	"nextserver/internal/proc/proctest"
)

type osFS struct{}

func (osFS) ReadFile(n string) ([]byte, error)       { return os.ReadFile(n) }
func (osFS) ReadDir(n string) ([]fs.DirEntry, error) { return os.ReadDir(n) }

func collect(t *testing.T, dir string, mod func(*Source)) map[string]Requirement {
	t.Helper()
	src := Source{FS: osFS{}, Top: filepath.Join("testdata", dir)}
	if mod != nil {
		mod(&src)
	}
	out := map[string]Requirement{}
	for _, r := range Collect(src, nil) {
		if _, dup := out[r.ID]; dup {
			t.Fatalf("%s listed twice", r.ID)
		}
		out[r.ID] = r
	}
	return out
}

func ids(m map[string]Requirement) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestCatalogLoads(t *testing.T) {
	c := DefaultCatalog()
	if c.Version != 1 || len(c.Programs) < 10 {
		t.Fatalf("catalog %+v", c)
	}
	if p := c.Program("python3"); p == nil || p.Name != "python" || p.Winget != "Python.Python.3.12" {
		t.Fatalf("python3 -> %+v", p)
	}
	if p := c.Program("ffmpeg"); p == nil || p.Winget != "Gyan.FFmpeg" {
		t.Fatalf("ffmpeg -> %+v", p)
	}
	if r := c.Package("fonts-liberation"); r == nil || r.None == "" {
		t.Fatalf("fonts-liberation -> %+v", r)
	}
	if r := c.Package("inotify-tools"); r == nil || r.LinuxOnly == "" {
		t.Fatalf("inotify-tools -> %+v", r)
	}
	if r := c.Package("openjdk-21-jre-headless"); r == nil || r.Program != "java" {
		t.Fatalf("openjdk -> %+v", r)
	}
	if s := c.ServiceForImage("timescale/timescaledb:latest-pg16"); s == nil || s.Name != "postgres" {
		t.Fatalf("timescale image -> %+v", s)
	}
	if s := c.ServiceForImage("docker.io/library/redis:7-alpine"); s == nil || s.Name != "redis" {
		t.Fatalf("redis image -> %+v", s)
	}
	if !c.IgnoredImage("nginx:1.27") || c.IgnoredImage("mongo:7") {
		t.Fatal("ignored images")
	}
	if e := c.Extension("timescaledb"); e == nil || e.Pack != "timescaledb" {
		t.Fatalf("timescaledb -> %+v", e)
	}
	for _, bad := range []string{`{"programs":[{"name":"x"}]}`, `{"programs":[{"name":"x","exe":["x"],"winget":"a b"}]}`,
		`{"packages":[{"match":["a"],"program":"nope"}]}`, `{"packages":[{"match":["a"],"none":"x","linuxOnly":"y"}]}`, `{`} {
		if _, err := ParseCatalog([]byte(bad)); err == nil {
			t.Errorf("ParseCatalog(%s) accepted", bad)
		}
	}
}

// metrics-app: TimescaleDB in a drizzle migration, Postgres and Redis
// settings, ffmpeg from a child_process call, lockfile platforms.
func TestCollectMigrationsSettingsLockfileSources(t *testing.T) {
	got := collect(t, "timescale", func(s *Source) { s.NodeVersion = "22" })
	ts, ok := got["extension:timescaledb"]
	if !ok || ts.Title != "TimescaleDB" || ts.Evidence[0].File != "drizzle/0009_prices_hypertable.sql" || ts.Evidence[0].Line != 1 {
		t.Fatalf("timescaledb: %+v (have %v)", ts, ids(got))
	}
	if _, ok := got["extension:pg_trgm"]; !ok {
		t.Error("quoted pg_trgm not found")
	}
	if _, ok := got["extension:commented_out"]; ok {
		t.Error("commented-out CREATE EXTENSION was read")
	}
	pg := got["service:postgres"]
	if pg.Setting != "DATABASE_URL" || pg.Address != "localhost:5432" || strings.Contains(pg.Evidence[0].Text, "secret") {
		t.Errorf("postgres: %+v", pg)
	}
	if r := got["service:redis"]; r.Address != "localhost:6379" {
		t.Errorf("redis: %+v", r)
	}
	ff := got["program:ffmpeg"]
	if ff.Title != "FFmpeg" || ff.Evidence[0].File != "src/lib/thumbnail.ts" || ff.Evidence[0].Line != 5 {
		t.Errorf("ffmpeg: %+v", ff)
	}
	if _, ok := got["program:not"]; ok {
		t.Error("RegExp exec read as a program")
	}
	if n := got["native:packages"]; !reflect.DeepEqual(n.Packages, []string{"better-sqlite3"}) {
		t.Errorf("native: %+v", n)
	}
	if p, ok := got["platform:inotify-native"]; !ok || !strings.Contains(p.Detail, "linux") {
		t.Errorf("platform: %+v", p)
	}
	if _, ok := got["platform:@esbuild/linux-x64"]; ok {
		t.Error("an optional platform package is a requirement")
	}
	node := got["node:node"]
	if node.Version != "22" || len(node.Evidence) != 2 {
		t.Errorf("node: %+v", node)
	}
	// A GitHub commit read file by file: no lockfile, no source scan.
	light := collect(t, "timescale", func(s *Source) { s.Light = true })
	if _, ok := light["extension:timescaledb"]; !ok {
		t.Error("light read missed the migration")
	}
	if _, ok := light["program:ffmpeg"]; ok {
		t.Error("light read scanned sources")
	}
	if _, ok := light["native:packages"]; ok {
		t.Error("light read the lockfile")
	}
	// The site's own settings count too.
	withSettings := collect(t, "timescale", func(s *Source) { s.Settings = map[string]string{"MONGO_URL": "mongodb://db.example.com/x"} })
	if m := withSettings["service:mongodb"]; m.Address != "db.example.com:27017" || m.Evidence[0].Text != "The site's setting MONGO_URL" {
		t.Errorf("mongodb from settings: %+v", m)
	}
}

// monorepo: the Dockerfile's recipe (install and build at /app, the start
// command), Node from the base image.
func TestCollectDockerfileRecipe(t *testing.T) {
	got := collect(t, "monorepo", func(s *Source) { s.App = "apps/server"; s.Packages = []string{"packages/db", "packages/shared"} })
	if c := got["command:install"]; c.Command != "pnpm install --frozen-lockfile" || c.Evidence[0].Line != 8 {
		t.Errorf("install: %+v", c)
	}
	if c := got["command:build"]; c.Command != "pnpm build" || c.Evidence[0].File != "Dockerfile" {
		t.Errorf("build: %+v", c)
	}
	if c := got["command:start"]; c.Command != "node apps/server/dist/index.js" {
		t.Errorf("start: %+v", c)
	}
	if n := got["node:node"]; n.Version != "24" || n.Evidence[0].Text != "FROM node:24.20.0" {
		t.Errorf("node: %+v", n)
	}
	for id := range got {
		if strings.HasPrefix(id, "service:") || strings.HasPrefix(id, "package:") {
			t.Errorf("unexpected %s", id)
		}
	}

	df := ParseDockerfile(mustRead(t, "testdata/monorepo/Dockerfile"))
	install, build := df.Recipe()
	if len(install) != 1 || install[0].Workdir != "/app" || len(build) != 1 || build[0].Workdir != "/app" {
		t.Errorf("recipe %+v %+v", install, build)
	}
	if got := df.Chain(); !reflect.DeepEqual(got, []int{0, 1}) {
		t.Errorf("chain %v", got)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDockerfileSteps(t *testing.T) {
	df := ParseDockerfile(`FROM node:22-alpine AS deps
WORKDIR /repo
COPY package.json pnpm-lock.yaml ./
RUN --mount=type=cache,target=/root/.pnpm pnpm i --frozen-lockfile
FROM deps AS build
COPY . .
RUN cd apps/web && pnpm run build && npm prune --omit=dev
FROM node:22-alpine
RUN npm install -g pm2
COPY --from=build /repo/apps/web /app
ENTRYPOINT ["pm2-runtime"]
CMD ["server.js"]
`)
	install, build := df.Recipe()
	if len(install) != 1 || install[0].Command != "pnpm i --frozen-lockfile" || install[0].Workdir != "/repo" {
		t.Fatalf("install %+v", install)
	}
	if len(build) != 1 || build[0].Command != "pnpm run build" || build[0].Workdir != "/repo/apps/web" {
		t.Fatalf("build %+v", build)
	}
	if df.Start() != "pm2-runtime server.js" {
		t.Errorf("start %q", df.Start())
	}
	for cmd, want := range map[string]string{"npm ci": StepInstall, "yarn": StepInstall, "pnpm --filter web build": StepBuild,
		"npx prisma generate": StepBuild, "apt-get install -y git": StepOther, "corepack enable": StepOther,
		"NODE_ENV=production pnpm build": StepBuild, "pnpm deploy --prod /out": StepOther, "npm i -g pnpm": StepOther} {
		if got := classifyStep(cmd); got != want {
			t.Errorf("classify(%q) = %s, want %s", cmd, got, want)
		}
	}
}

// apt packages, a compose file with x-nextserver, a platform package in
// package-lock.json, programs from scripts and sources, a browser.
func TestCollectAptComposeNeedsIgnore(t *testing.T) {
	got := collect(t, "aptapp", nil)
	want := []string{"command:install", "command:start", "platform:arm-only", "service:mongodb", "service:meilisearch",
		"program:ffmpeg", "program:python", "program:imagemagick", "package:inotify-tools", "package:libfancy-codec",
		"browser:playwright", "node:node", "native:packages"}
	for _, id := range want {
		if _, ok := got[id]; !ok {
			t.Errorf("missing %s (have %v)", id, ids(got))
		}
	}
	for _, id := range []string{"service:smtp", "package:curl", "package:fonts-liberation", "service:nginx", "package:python3",
		"program:express", "program:./bin/helper", "platform:@img/sharp-linux-x64"} {
		if _, ok := got[id]; ok {
			t.Errorf("%s should not be listed", id)
		}
	}
	if p := got["package:inotify-tools"]; p.Detail == "" {
		t.Errorf("inotify-tools has no reason: %+v", p)
	}
	im := got["program:imagemagick"]
	if len(im.Evidence) != 2 {
		t.Errorf("imagemagick evidence %+v", im.Evidence)
	}
	if m := got["service:mongodb"]; m.Setting != "MONGODB_URI" || m.Address != "mongo:27017" {
		t.Errorf("mongodb %+v", m)
	}
	if n := got["node:node"]; n.Version != "20" {
		t.Errorf("node %+v", n)
	}
	if py := got["program:python"]; len(py.Evidence) != 2 {
		t.Errorf("python evidence (apt and postinstall) %+v", py.Evidence)
	}
}

// ---- Check ----

type fakeExt struct {
	major int
	names []string
	ok    bool
}

func (f fakeExt) Extensions() (int, []string, bool) { return f.major, f.names, f.ok }

type fakePacks map[string]string

func (f fakePacks) Find(ext string, major int) (bool, string) {
	n, ok := f[ext]
	return ok, n
}

type fakePrograms map[string]string // exe -> file

func (f fakePrograms) Find(names, paths []string) (string, string, bool) {
	for _, n := range names {
		if p, ok := f[n]; ok {
			return p, filepath.Dir(p), true
		}
	}
	return "", "", false
}

type fakeNode map[string][2]string // spec -> version, "installed"

func (f fakeNode) Node(spec string) (string, bool, bool) {
	v, ok := f[spec]
	return v[0], v[1] == "installed", ok
}

type fakeServices struct {
	provided map[string]string
	offers   map[string]*Action
	answers  map[string]bool
}

func (f fakeServices) Provided(s string) (string, bool) { by, ok := f.provided[s]; return by, ok }
func (f fakeServices) Offer(s string) *Action           { return f.offers[s] }
func (f fakeServices) Answers(a string) bool            { return f.answers[a] }
func (f fakeServices) Managed(s, a string) bool         { return a == "localhost:5432" }

func lineByID(lines []Line) map[string]Line {
	out := map[string]Line{}
	for _, l := range lines {
		out[l.ID] = l
	}
	return out
}

func TestCheckStates(t *testing.T) {
	reqs := []Requirement{
		{ID: "extension:timescaledb", Kind: KindExtension, Name: "timescaledb"},
		{ID: "extension:pg_trgm", Kind: KindExtension, Name: "pg_trgm"},
		{ID: "extension:vector", Kind: KindExtension, Name: "vector"},
		{ID: "service:redis", Kind: KindService, Name: "redis", Setting: "REDIS_URL", Address: "localhost:6379"},
		{ID: "service:mongodb", Kind: KindService, Name: "mongodb", Setting: "MONGODB_URI", Address: "mongo:27017"},
		{ID: "service:smtp", Kind: KindService, Name: "smtp", Setting: "SMTP_HOST", Address: "mail:25"},
		{ID: "program:ffmpeg", Kind: KindProgram, Name: "ffmpeg"},
		{ID: "program:git", Kind: KindProgram, Name: "git"},
		{ID: "program:ghostscript", Kind: KindProgram, Name: "ghostscript"},
		{ID: "program:weirdtool", Kind: KindProgram, Name: "weirdtool"},
		{ID: "platform:x", Kind: KindPlatform, Name: "x", Detail: "It runs only on linux (its os field)."},
		{ID: "package:inotify-tools", Kind: KindPackage, Name: "inotify-tools", Detail: "It uses inotify."},
		{ID: "package:cron", Kind: KindPackage, Name: "cron", Detail: "Linux scheduler."},
		{ID: "node:node", Kind: KindNode, Name: "node", Version: "22"},
		{ID: "command:build", Kind: KindCommand, Name: "build", Command: "pnpm build"},
		{ID: "command:install", Kind: KindCommand, Name: "install", Command: "pnpm install --frozen-lockfile"},
		{ID: "browser:puppeteer-core", Kind: KindBrowser, Name: "puppeteer-core"},
	}
	env := Env{
		Extensions: fakeExt{18, []string{"pg_trgm", "plpgsql"}, true},
		Packs:      fakePacks{"vector": "pgvector"},
		Programs:   fakePrograms{"git": `C:\Program Files\Git\cmd\git.exe`},
		Node:       fakeNode{"22": {"22.12.0", ""}},
		Services: fakeServices{offers: map[string]*Action{"redis": {Kind: ActionRedis, Label: "Turn on Redis"}},
			answers: map[string]bool{"db.example.com:27017": true}},
		Settings:  map[string]string{"MONGODB_URI": "mongodb://db.example.com/media"},
		Commands:  map[string]string{"build": `pnpm --filter "@demo/server..." run build`, "install": "pnpm install --frozen-lockfile"},
		NotNeeded: map[string]bool{"package:cron": true},
	}
	got := lineByID(Check(reqs, env))
	expect := func(id string, st State, action string) Line {
		t.Helper()
		l := got[id]
		if l.State != st {
			t.Errorf("%s: state %s, want %s (%s)", id, l.State, st, l.Message)
		}
		a := ""
		if l.Action != nil {
			a = l.Action.Kind
		}
		if a != action {
			t.Errorf("%s: action %q, want %q", id, a, action)
		}
		if l.Message == "" {
			t.Errorf("%s: no message", id)
		}
		return l
	}
	l := expect("extension:timescaledb", StateAnotherServer, ActionUseServer)
	if l.Message != "Needs the Postgres extension timescaledb. No Windows build is available for Postgres 18 yet." || !l.UseServer {
		t.Errorf("timescaledb message %q", l.Message)
	}
	if l := expect("extension:pg_trgm", StateReady, ""); l.Found != "NextServer's Postgres 18" {
		t.Errorf("pg_trgm found %q", l.Found)
	}
	if l := expect("extension:vector", StateProvide, ActionPack); l.Action.Pack != "pgvector" {
		t.Errorf("vector %+v", l.Action)
	}
	expect("service:redis", StateProvide, ActionRedis)
	if l := expect("service:mongodb", StateReady, ""); l.Found != "db.example.com:27017 answers from this server" {
		t.Errorf("mongodb found %q", l.Found)
	}
	if l := expect("service:smtp", StateAnotherServer, ActionUseServer); l.Action.Setting != "SMTP_HOST" {
		t.Errorf("smtp setting %+v", l.Action)
	}
	l = expect("program:ffmpeg", StateInstall, ActionWinget)
	if l.Action.Command != "winget install --id Gyan.FFmpeg --exact --silent --accept-package-agreements --accept-source-agreements --scope machine" {
		t.Errorf("winget command %q", l.Action.Command)
	}
	if l.Message != "Needs ffmpeg. It isn't on this server." {
		t.Errorf("ffmpeg message %q", l.Message)
	}
	if l := expect("program:git", StateReady, ""); l.Path != `C:\Program Files\Git\cmd` {
		t.Errorf("git path %q", l.Path)
	}
	expect("program:ghostscript", StateInstall, ActionDownload)
	expect("program:weirdtool", StateInstall, ActionCheck)
	if l := expect("platform:x", StateCantRun, ""); !l.Blocking {
		t.Error("platform not blocking")
	}
	expect("package:inotify-tools", StateCantRun, "")
	if l := expect("package:cron", StateNotNeeded, ""); l.Blocking {
		t.Error("acknowledged line still blocks")
	}
	expect("node:node", StateProvide, "")
	expect("command:build", StateProvide, ActionCommand)
	expect("command:install", StateReady, "")
	expect("browser:puppeteer-core", StateInstall, ActionWinget)

	lines := Check(reqs, env)
	if n := len(Blocking(lines)); n != 2 {
		t.Errorf("blocking %d", n)
	}
	if m := BlockingMessage(lines); !strings.Contains(m, "and 1 more that") {
		t.Errorf("blocking message %q", m)
	}

	// Nil checkers: nothing is found, nothing panics.
	for _, l := range Check(reqs, Env{}) {
		if l.State == "" || l.Message == "" {
			t.Errorf("%s with no checkers: %+v", l.ID, l)
		}
	}
	// A database on another server answers for its extensions.
	env.Settings = map[string]string{"DATABASE_URL": "postgres://u:p@pg.corp.example:5432/app"}
	if l := lineByID(Check(reqs[:1], env))["extension:timescaledb"]; l.State != StateReady {
		t.Errorf("timescaledb with another server: %+v", l)
	}
}

func TestPathFinder(t *testing.T) {
	dir := t.TempDir()
	site, machine, links := filepath.Join(dir, "site"), filepath.Join(dir, "machine"), filepath.Join(dir, "links")
	for _, d := range []string{site, machine, links} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(filepath.Join(machine, "ffmpeg.exe"), nil, 0o644)
	os.WriteFile(filepath.Join(links, "yt-dlp.exe"), nil, 0o644)
	os.WriteFile(filepath.Join(site, "tool.cmd"), nil, 0o644)
	os.MkdirAll(filepath.Join(site, "git.exe"), 0o755) // a folder is not a program
	f := PathFinder{SitePath: site, MachinePath: machine + ";" + `"` + filepath.Join(dir, "missing") + `"`, Extra: []string{links},
		Getenv: func(k string) string { return map[string]string{"ProgramFiles": dir}[k] }}
	if file, d, ok := f.Find([]string{"ffmpeg"}, nil); !ok || d != machine || !strings.HasSuffix(file, "ffmpeg.exe") {
		t.Errorf("ffmpeg %q %q %v", file, d, ok)
	}
	if _, d, ok := f.Find([]string{"yt-dlp"}, nil); !ok || d != links {
		t.Errorf("yt-dlp %q", d)
	}
	if _, _, ok := f.Find([]string{"tool"}, nil); !ok {
		t.Error("tool.cmd not found through PATHEXT")
	}
	if _, _, ok := f.Find([]string{"git"}, nil); ok {
		t.Error("a folder named git.exe was found")
	}
	os.MkdirAll(filepath.Join(dir, "Seven"), 0o755)
	os.WriteFile(filepath.Join(dir, "Seven", "7z.exe"), nil, 0o644)
	if _, d, ok := f.Find([]string{"7z"}, []string{`%ProgramFiles%\Seven`}); !ok || d != filepath.Join(dir, "Seven") {
		t.Errorf("7z in a catalog folder %q %v", d, ok)
	}
	if _, ok := LookPath(`..\evil`, []string{site}, ".EXE", os.Stat); ok {
		t.Error("a path was looked up")
	}
}

func TestWingetRunsThroughTheCommandSeam(t *testing.T) {
	r := &proctest.Runner{Handle: func(spec proc.Spec) proctest.Result {
		return proctest.Result{Stdout: "Found FFmpeg [Gyan.FFmpeg]\nSuccessfully installed\n"}
	}}
	var out bytes.Buffer
	code, err := Winget(context.Background(), r, `C:\Program Files\WindowsApps\winget.exe`, "Gyan.FFmpeg", []string{`SystemRoot=C:\Windows`}, &out)
	if err != nil || code != 0 {
		t.Fatalf("winget %d %v", code, err)
	}
	calls := r.Calls()
	want := "winget install --id Gyan.FFmpeg --exact --silent --accept-package-agreements --accept-source-agreements --scope machine"
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("calls %q", calls)
	}
	if !strings.Contains(out.String(), "Successfully installed") {
		t.Errorf("output %q", out.String())
	}
}

func TestPlatformProblem(t *testing.T) {
	for _, c := range []struct {
		os, cpu []string
		bad     bool
	}{
		{nil, nil, false}, {[]string{"win32", "linux"}, nil, false}, {[]string{"!win32"}, nil, true}, {[]string{"!darwin"}, nil, false},
		{[]string{"linux"}, nil, true}, {nil, []string{"arm64"}, true}, {nil, []string{"x64", "arm64"}, false}, {[]string{"any"}, nil, false},
	} {
		if got := platformProblem(c.os, c.cpu) != ""; got != c.bad {
			t.Errorf("platformProblem(%v, %v) = %v", c.os, c.cpu, got)
		}
	}
	if n := pnpmName("/@scope/pkg@1.2.3(react@18.0.0)"); n != "@scope/pkg" {
		t.Errorf("pnpmName %q", n)
	}
}
