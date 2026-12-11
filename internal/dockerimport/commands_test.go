package dockerimport

import (
	"reflect"
	"testing"

	"nextserver/internal/detect"
	"nextserver/internal/docker"
)

func TestDockerfileCopies(t *testing.T) {
	df := "FROM node:22 AS deps\nWORKDIR /app\nCOPY package.json pnpm-lock.yaml ./\nCOPY . .\n" +
		"FROM node:22\nWORKDIR /srv\nCOPY --from=deps /app /srv\nCOPY packages/db ./db\nADD [\"a\", \"b\"]\nCOPY src/*.js ./\n"
	got := DockerfileCopies(df)
	want := []copyMapping{{Src: "", Dest: "/app"}, {Src: "packages/db", Dest: "/srv/db"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("copies %+v", got)
	}
	for dir, want := range map[string]string{"/app/packages/db": "packages/db", "/app": "", "/srv/db/scripts": "packages/db/scripts"} {
		if rel, ok := MapWorkingDir(got, dir); !ok || rel != want {
			t.Errorf("MapWorkingDir(%s) = %q %v, want %q", dir, rel, ok, want)
		}
	}
	if _, ok := MapWorkingDir(got, "/opt/x"); ok {
		t.Error("/opt/x is not copied")
	}
}

// demoProject is a pnpm workspace imported as a folder: the web service
// (apps/web) and a migrate service built from the same folder, whose
// command runs the db scripts.
func demoProject(e *env, workDir string, top string) {
	dir := `C:\src\demo`
	e.fs.write(dir+`\compose.yaml`, "services:\n  web:\n    build: .\n  migrate:\n    build: .\n    restart: \"no\"\n    command: sh -c \"pnpm db:migrate && pnpm db:secrets && pnpm db:seed\"\n")
	e.fs.write(dir+`\Dockerfile`, "FROM node:22-alpine\nWORKDIR /app\nCOPY . .\nRUN pnpm install --frozen-lockfile\nCMD [\"pnpm\",\"start\"]\n")
	e.fs.write(dir+`\pnpm-workspace.yaml`, "packages:\n  - apps/*\n  - packages/*\n")
	e.fs.write(dir+`\package.json`, top)
	e.fs.write(dir+`\apps\web\package.json`, `{"name":"@app/web","scripts":{"start":"next start"}}`)
	e.fs.write(dir+`\packages\db\package.json`, `{"name":"@app/db","scripts":{"db:migrate":"node scripts/migrate.ts","db:secrets":"node scripts/secrets.ts","db:seed":"node scripts/seed.ts"}}`)
	e.fs.write(dir+`\packages\other\package.json`, `{"name":"@app/other","scripts":{"db:migrate":"x","db:secrets":"y","db:seed":"z"}}`)
	e.ins.root = "apps/web"
	e.ins.ws = &detect.Workspace{File: "pnpm-workspace.yaml", Packages: []detect.WorkspacePackage{
		{Name: "@app/web", Dir: "apps/web"}, {Name: "@app/db", Dir: "packages/db"}, {Name: "@app/other", Dir: "packages/other"}}}
	e.dk.image("sha256:demo", []string{"PATH=/usr/bin"}, []string{"docker-entrypoint.sh"}, []string{"pnpm", "start"})
	e.dk.add(cspec{name: "demo-web-1", project: "demo", service: "web", image: "demo-web", imageID: "sha256:demo",
		workDir: dir, configFiles: dir + `\compose.yaml`, ports: map[string]string{"3000/tcp": "3000"}})
	e.dk.add(cspec{name: "demo-migrate-1", project: "demo", service: "migrate", image: "demo-migrate", imageID: "sha256:demo",
		workDir: dir, configFiles: dir + `\compose.yaml`, exited: true, restart: "no"})
	if workDir != "" {
		e.dk.containers[len(e.dk.containers)-1].Config.WorkingDir = workDir
	}
}

const delegating = `{"name":"demo","scripts":{"db:migrate":"pnpm --filter @app/db run db:migrate","db:secrets":"pnpm --filter @app/db run db:secrets","db:seed":"pnpm --filter @app/db run db:seed"}}`

func TestReleaseFolderFromWorkingDir(t *testing.T) {
	e := newEnv()
	demoProject(e, "/app/packages/db", delegating)
	p := e.plan(t, "demo")
	r := p.Release
	if r == nil || r.Command != "pnpm db:migrate && pnpm db:secrets && pnpm db:seed" {
		t.Fatalf("release %+v", r)
	}
	if r.Folder != "packages/db" || r.FolderFrom != FolderWorkingDir || r.FolderNote != "Runs in packages/db, where these scripts are defined." {
		t.Fatalf("release folder %+v", r)
	}
	if hasAttention(p, "command_folder", "") {
		t.Errorf("attention %+v", p.Attention)
	}
}

func TestReleaseFolderFromScripts(t *testing.T) {
	// No working folder: the app folder lacks the scripts, the top
	// folder (delegating with --filter) has them.
	e := newEnv()
	demoProject(e, "", delegating)
	r := e.plan(t, "demo").Release
	if r == nil || r.Folder != "" || r.FolderFrom != FolderScripts || r.FolderNote != "Runs in the top folder, where these scripts are defined." {
		t.Fatalf("release %+v", r)
	}
	// A working folder that maps onto a folder without the scripts is not
	// used.
	e = newEnv()
	demoProject(e, "/app/apps/web", delegating)
	if r := e.plan(t, "demo").Release; r == nil || r.Folder != "" || r.FolderFrom != FolderScripts {
		t.Fatalf("release %+v", r)
	}
	// No delegating scripts at the top and two packages defining them:
	// needs attention, and the app folder is kept.
	e = newEnv()
	demoProject(e, "", `{"name":"demo"}`)
	p := e.plan(t, "demo")
	if r := p.Release; r == nil || r.Folder != "apps/web" || r.FolderFrom != FolderApp {
		t.Fatalf("release %+v", p.Release)
	}
	if !hasAttention(p, "command_folder", "several folders define them (packages/db, packages/other)") {
		t.Errorf("attention %+v", p.Attention)
	}
}

// secretsProject is the real case: APP_SECRETS_FILE=/secrets/app-secrets.json
// on the web service, where /secrets is the named volume
// <project>_app-secrets, mounted read-only on web and read-write on the
// migrate service (the release command), which writes it.
func secretsProject(e *env, webMounts bool) {
	demoProject(e, "/app/packages/db", delegating)
	vol := docker.Mount{Type: "volume", Name: "demo_app-secrets", Source: "/var/lib/docker/volumes/rips_app-secrets/_data", Destination: "/secrets"}
	for i := range e.dk.containers {
		c := &e.dk.containers[i]
		switch c.Name {
		case "/demo-web-1":
			c.Config.Env = append(c.Config.Env, "APP_SECRETS_FILE=/secrets/app-secrets.json", "SESSION_SECRET_FILE=/run/secrets/session")
			if webMounts {
				ro := vol
				ro.RW, ro.Mode = false, "ro"
				c.Mounts = append(c.Mounts, ro)
			}
		case "/demo-migrate-1":
			rw := vol
			rw.RW = true
			c.Mounts = append(c.Mounts, rw)
		}
	}
	e.dk.volumes = []docker.VolumeSize{{Name: "demo_app-secrets", Size: 512}}
}

func TestSecretsFileInACopiedVolume(t *testing.T) {
	for _, webMounts := range []bool{true, false} {
		e := newEnv()
		secretsProject(e, webMounts)
		p := e.plan(t, "demo")
		s := setting(t, p, "APP_SECRETS_FILE")
		if s.Decision != DecisionReplaced || s.Replace != ReplaceStoragePath || s.Volume != "demo_app-secrets" || s.SubPath != "app-secrets.json" {
			t.Fatalf("web mounts %v: APP_SECRETS_FILE %+v", webMounts, s)
		}
		if hasAttention(p, "secret_file", "APP_SECRETS_FILE") {
			t.Errorf("web mounts %v: still needs attention: %+v", webMounts, p.Attention)
		}
		if len(p.Volumes) != 1 || p.Volumes[0].Name != "demo_app-secrets" || !p.Volumes[0].Copy ||
			len(p.Volumes[0].Settings) != 1 || p.Volumes[0].Settings[0] != "APP_SECRETS_FILE" {
			t.Fatalf("web mounts %v: volumes %+v", webMounts, p.Volumes)
		}
		// Docker secrets are not in a volume: still needs attention.
		if s := setting(t, p, "SESSION_SECRET_FILE"); s.Decision != DecisionAttention || s.Reason != "secret_file" {
			t.Errorf("SESSION_SECRET_FILE %+v", s)
		}
	}
}

// The worker of the real case: compose runs `node apps/worker/src/main.ts`
// with the working folder /app (the build context, the repo's top), while
// the site's app folder is apps/web. It must run in the top folder.
func TestWorkerFolderFromWorkingDir(t *testing.T) {
	for _, wd := range []string{"/app", ""} {
		e := newEnv()
		demoProject(e, "", delegating)
		dir := `C:\src\demo`
		e.fs.write(dir+`\compose.yaml`, "services:\n  web:\n    build: .\n  worker:\n    build: .\n    command: node apps/worker/src/main.ts\n  migrate:\n    build: .\n    restart: \"no\"\n    command: sh -c \"pnpm db:migrate\"\n")
		e.fs.write(dir+`\apps\worker\src\main.ts`, "// worker")
		e.fs.write(dir+`\apps\worker\package.json`, `{"name":"@app/worker"}`)
		w := e.dk.add(cspec{name: "demo-worker-1", project: "demo", service: "worker", image: "demo-worker", imageID: "sha256:demo",
			workDir: dir, configFiles: dir + `\compose.yaml`, cmd: []string{"node", "apps/worker/src/main.ts"}})
		for i := range e.dk.containers {
			if e.dk.containers[i].ID == w.ID {
				e.dk.containers[i].Config.WorkingDir = wd
			}
		}
		p := e.plan(t, "demo")
		if len(p.Background) != 1 {
			t.Fatalf("background %+v", p.Background)
		}
		bg := p.Background[0]
		want := FolderWorkingDir
		if wd == "" {
			want = FolderFiles
		}
		if bg.Command != "node apps/worker/src/main.ts" || bg.Folder != "" || bg.FolderFrom != want {
			t.Fatalf("working dir %q: worker %+v", wd, bg)
		}
		if wd == "" && bg.FolderNote != "Runs in the top folder, where apps/worker/src/main.ts is." {
			t.Errorf("note %q", bg.FolderNote)
		}
	}
}
