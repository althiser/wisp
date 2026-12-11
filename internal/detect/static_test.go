package detect

import (
	"reflect"
	"testing"

	"nextserver/internal/dotenv"
)

// A Create React App project (react-scripts 3, webpack 4) is a static site:
// its start script is the development server, the build folder is the site.
func TestDetectCreateReactAppIsStatic(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json": `{"name":"cra","scripts":{"start":"react-scripts start","build":"react-scripts build","test":"react-scripts test"},
			"dependencies":{"react":"16.13.1","react-dom":"16.13.1","react-scripts":"3.4.1"}}`,
		"package-lock.json": "{}",
	})
	r, err := Detect(dir, "", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Type != TypeStatic || r.OutputDir != "build" || r.BuildCommand != "npm run build" || r.StartCommand != "" || r.InstallCommand != "npm ci" {
		t.Fatalf("%+v", r)
	}
	for _, p := range r.Problems {
		if p.Code == ProblemStartViaPM {
			t.Fatalf("start note for a static site: %+v", p)
		}
	}
}

func TestDevServerScripts(t *testing.T) {
	for script, want := range map[string]bool{
		"react-scripts start":                     true,
		"BROWSER=none react-scripts start":        true,
		"cross-env PORT=4000 react-scripts start": true,
		"craco start":                             true,
		"react-app-rewired start":                 true,
		"vite":                                    true,
		"vite --port 3000":                        true,
		"vite preview":                            true,
		"astro dev":                               true,
		"serve -s build":                          true,
		"npx serve -s build":                      true,
		"eleventy --serve":                        true,
		"node server.js":                          false,
		"react-scripts build":                     false,
		"ts-node src/server.ts":                   false,
		"npm run serve:ssr":                       false,
	} {
		if got := devServerScript(script); got != want {
			t.Errorf("%q: %v, want %v", script, got, want)
		}
	}
}

// A project with its own server keeps running it; a user's start command
// wins too.
func TestDetectStaticToolWithOwnServer(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":      `{"scripts":{"start":"node server.js","build":"react-scripts build"},"dependencies":{"react-scripts":"5.0.1","express":"4"}}`,
		"package-lock.json": "{}",
	})
	r, _ := Detect(dir, "", Overrides{})
	if r.Type != TypeNode || r.StartCommand != "node server.js" {
		t.Fatalf("%+v", r)
	}
	vite := write(t, t.TempDir(), map[string]string{
		"package.json":      `{"scripts":{"start":"vite","build":"vite build"},"devDependencies":{"vite":"6"}}`,
		"package-lock.json": "{}",
	})
	if r, _ := Detect(vite, "", Overrides{}); r.Type != TypeStatic || r.OutputDir != "dist" {
		t.Fatalf("vite: %+v", r)
	}
	if r, _ := Detect(vite, "", Overrides{StartCommand: "npm start"}); r.Type != TypeNode {
		t.Fatalf("vite with a start setting: %+v", r)
	}
}

func TestWorkspaceCreateReactApp(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":          `{"name":"top","workspaces":["apps/*"]}`,
		"package-lock.json":     "{}",
		"apps/web/package.json": `{"name":"web","scripts":{"start":"react-scripts start","build":"react-scripts build"},"dependencies":{"react-scripts":"3.4.1"}}`,
		"apps/api/package.json": `{"name":"api","scripts":{"start":"node index.js"}}`,
	})
	ws, err := FindWorkspace(dir)
	if err != nil || ws == nil {
		t.Fatal(err)
	}
	types := map[string]Type{}
	for _, a := range ws.Apps {
		types[a.Dir] = a.Type
	}
	if types["apps/web"] != TypeStatic || types["apps/api"] != TypeNode {
		t.Fatalf("apps %+v", ws.Apps)
	}
	if c := ws.BackgroundCandidates("apps/web"); len(c) != 1 || c[0].Package.Dir != "apps/api" {
		t.Fatalf("background %+v", c)
	}
}

// Example files of the app and the workspace top are both read; names the
// project's own .env files set, and names NextServer sets, are not needed.
func TestEnvNeeded(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":                    `{"name":"top","workspaces":["apps/*"]}`,
		"package-lock.json":               "{}",
		".env.example":                    "REDIS_URL=redis://localhost\nPORT=3000\n",
		"apps/web/package.json":           `{"name":"web","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"apps/web/.env.local.example":     "BETTER_AUTH_SECRET=\nAPP_ENV=local\nNODE_ENV=development\n",
		"apps/web/.env.template":          "NEXT_PUBLIC_APP_URL=\n",
		"apps/web/.env.production":        "APP_ENV=production\n",
		"apps/web/.env.example.unrelated": "IGNORED=1\n",
	})
	r, err := Detect(dir, "apps/web", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"APP_ENV", "BETTER_AUTH_SECRET", "NEXT_PUBLIC_APP_URL", "NODE_ENV", "PORT", "REDIS_URL"}; !reflect.DeepEqual(r.EnvKeys, want) {
		t.Fatalf("keys %v", r.EnvKeys)
	}
	if want := []string{"NEXT_PUBLIC_APP_URL", "BETTER_AUTH_SECRET", "REDIS_URL"}; !reflect.DeepEqual(r.EnvNeeded, want) {
		t.Fatalf("needed %v", r.EnvNeeded)
	}
	have := map[string]bool{"REDIS_URL": true}
	if got := MissingEnv(r.EnvNeeded, func(k string) bool { return have[k] }); !reflect.DeepEqual(got, []string{"NEXT_PUBLIC_APP_URL", "BETTER_AUTH_SECRET"}) {
		t.Fatalf("missing %v", got)
	}
}

// The production example is the form; other example files add only the
// names it does not list.
func TestEnvExample(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":            `{"scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"package-lock.json":       "{}",
		".env.example":            "# Auth: signs sessions\nAUTH_SECRET=change-me\n",
		".env.sample":             "AUTH_SECRET=other\n# The cache\nREDIS_URL= # optional\n",
		".env.production.example": "# Auth\nAUTH_SECRET=prod-example\n\nPORT=3000\n",
	})
	r, _ := Detect(dir, "", Overrides{})
	l := func(kind, text, name, example, comment string) dotenv.ExampleLine {
		return dotenv.ExampleLine{Kind: kind, Text: text, Name: name, Example: example, Comment: comment}
	}
	want := &EnvExample{File: ".env.production.example", Lines: []dotenv.ExampleLine{
		l(dotenv.LineComment, "Auth", "", "", ""),
		l(dotenv.LineVariable, "", "AUTH_SECRET", "prod-example", ""),
		l(dotenv.LineBlank, "", "", "", ""),
		l(dotenv.LineVariable, "", "PORT", "3000", ""),
	}, Others: []EnvExampleSection{{File: ".env.sample", Lines: []dotenv.ExampleLine{l(dotenv.LineVariable, "", "REDIS_URL", "", "optional")}}}}
	if !reflect.DeepEqual(r.EnvExample, want) {
		t.Fatalf("%+v", r.EnvExample)
	}
	if !reflect.DeepEqual(r.EnvNeeded, []string{"AUTH_SECRET", "REDIS_URL"}) {
		t.Fatalf("needed %v", r.EnvNeeded)
	}
	r, _ = Detect(write(t, t.TempDir(), map[string]string{"package.json": `{"scripts":{"start":"node a.js"}}`, "package-lock.json": "{}"}), "", Overrides{})
	if r.EnvExample != nil || len(r.EnvNeeded) != 0 {
		t.Fatalf("no example: %+v %v", r.EnvExample, r.EnvNeeded)
	}
}

func TestEnvFilesAndPrecedence(t *testing.T) {
	dir := write(t, t.TempDir(), map[string]string{
		"package.json":                   `{"name":"top","workspaces":["apps/*"]}`,
		"package-lock.json":              "{}",
		".env":                           "A=top-plain\nB=top-plain\nPORT=1\n",
		".env.dev":                       "A=dev\nD=dev\n",
		".env.local":                     "B=top-local\nC=top-local\n",
		".env.example":                   "A=\n",
		".env.test":                      "A=test\n",
		"apps/web/package.json":          `{"name":"web","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"apps/web/.env.production":       "C=app-prod\r\nexport E=\"x y\"\r\n",
		"apps/web/.env.production.local": "",
		"node_modules/x/.env":            "Z=1\n",
	})
	files := FindEnvFiles(dir, "apps/web")
	var got []string
	for _, f := range files {
		got = append(got, f.Folder+"/"+f.Name)
	}
	if want := []string{"apps/web/.env.production", "/.env.local", "/.env", "/.env.dev"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("files %v", got)
	}
	vals := ReadEnvFiles(dir, "apps/web")
	check := map[string]string{"A": "top-plain|.env", "B": "top-local|.env.local", "C": "app-prod|.env.production", "D": "dev|.env.dev", "E": "x y|.env.production"}
	if len(vals) != len(check) {
		t.Fatalf("%v", vals)
	}
	for k, want := range check {
		if v := vals[k]; v.Value+"|"+v.File != want {
			t.Errorf("%s: %+v, want %s", k, v, want)
		}
	}
	for name, want := range map[string]bool{".env": true, ".env.staging": true, ".env.local.example": false, ".env.test.local": false, ".env.keys": false, ".envrc": false} {
		if IsEnvValueFile(name) != want {
			t.Errorf("%s", name)
		}
	}
}
