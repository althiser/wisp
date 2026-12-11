package dockerimport

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nextserver/internal/docker"
)

// ---------- scenarios ----------

const s9Dir = `C:\Users\Admin\Desktop\kit\fixture`

// s9Fixture is S9's fixture project as recorded (testdata/s9-fixture.json):
// app (a Git clone on GitHub) and db (postgres:16) with an uploads volume.
func s9Fixture(t *testing.T, e *env) {
	loadRecorded(t, e.dk, "s9-fixture.json")
	b, err := os.ReadFile(filepath.Join("testdata", "s9-compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	e.fs.write(s9Dir+`\compose.yaml`, string(b))
	e.fs.write(s9Dir+`\app\package.json`, `{"name":"s9"}`)
	e.fs.clone(s9Dir+`\app`, "https://x-access-token:ghp_FIXTURETOKEN@github.com/acme/s9-fixture.git", "main")
	e.dk.pg["1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f809"] = pgOK("16.14 (Debian 16.14-1.pgdg120+1)", "160014",
		[][2]string{{"postgres", "7500000"}, {"s9app", "48000000"}, {"s9extra", "7400000"}}, "pgcrypto", "plpgsql")
}

const shopCompose = `
name: shop
services:
  web:
    build: ../shop-app
    environment:
      DATABASE_URL: postgres://shop:${DB_PASSWORD}@db:5432/shop
  migrate:
    build: ../shop-app
    command: ["pnpm", "prisma", "migrate", "deploy"]
    restart: "no"
  db:
    image: postgres:17-alpine
  redis:
    image: redis:7
  search:
    image: getmeili/meilisearch:v1.10
`

const shopOverride = `
services:
  worker:
    build:
      context: ../shop-app
      dockerfile: Dockerfile.worker
    command: node dist/worker.js --concurrency=4
  web:
    ports: ["8080:3000"]
`

// shop is web, worker, migrate, db, redis and a search engine, from two
// compose files in two folders; relative build folders resolve against the
// project folder, not the override file's own folder.
func shop(e *env) {
	work := `C:\src\shop`
	files := work + `\compose.yaml,` + work + `\deploy\compose.prod.yml`
	e.fs.write(work+`\compose.yaml`, shopCompose)
	e.fs.write(work+`\deploy\compose.prod.yml`, shopOverride)
	e.fs.write(`C:\src\shop-app\package.json`, `{}`)
	e.fs.clone(`C:\src\shop-app`, "git@github.com:acme/shop.git", "main")
	nodeEnv := []string{"PATH=/usr/local/bin:/usr/bin", "NODE_VERSION=22.11.0"}
	e.dk.image("sha256:shopweb", nodeEnv, []string{"docker-entrypoint.sh"}, []string{"node", "server.js"})
	e.dk.image("sha256:shopworker", nodeEnv, []string{"docker-entrypoint.sh"}, []string{"node", "server.js"})
	e.dk.image("sha256:pg17", []string{"PATH=/usr/bin", "PG_MAJOR=17"}, []string{"docker-entrypoint.sh"}, []string{"postgres"})
	e.dk.image("sha256:redis7", []string{"PATH=/usr/bin"}, nil, []string{"redis-server"})
	e.dk.image("sha256:meili", []string{"PATH=/usr/bin"}, nil, []string{"meilisearch"})
	c := func(s cspec) cspec { s.project, s.workDir, s.configFiles = "shop", work, files; return s }
	appEnv := append(append([]string{}, nodeEnv...),
		"DATABASE_URL=postgres://shop:shop-db-pass-123@db:5432/shop",
		"REDIS_URL=redis://:redis-pass-456@redis:6379/0",
		"UPLOAD_DIR=/app/public/uploads/images",
		"SEARCH_URL=http://search:7700",
		"PAYMENTS_API=http://payments:4000/v1",
		"PORT=3000", "HOST=0.0.0.0",
		"STRIPE_SECRET_KEY=sk_test_shopsecret789",
		"NEXT_PUBLIC_SITE_URL=https://shop.example.com")
	e.dk.add(c(cspec{name: "shop-web-1", service: "web", image: "shop-web", imageID: "sha256:shopweb", env: appEnv,
		ports: map[string]string{"3000/tcp": "8080"}, cmd: []string{"node", "server.js"}, entrypoint: []string{"docker-entrypoint.sh"},
		mounts: []docker.Mount{{Type: "volume", Name: "shop_uploads", Destination: "/app/public/uploads"},
			{Type: "bind", Source: `C:\src\shop\certs`, Destination: "/certs"}}}))
	e.dk.add(c(cspec{name: "shop-worker-1", service: "worker", image: "shop-worker", imageID: "sha256:shopworker",
		env: append(append([]string{}, appEnv...), "QUEUE_CONCURRENCY=4"), cmd: []string{"node", "dist/worker.js", "--concurrency=4"},
		entrypoint: []string{"docker-entrypoint.sh"}, mounts: []docker.Mount{{Type: "volume", Name: "shop_cache", Destination: "/app/.cache"}}}))
	e.dk.add(c(cspec{name: "shop-migrate-1", service: "migrate", image: "shop-web", imageID: "sha256:shopweb", env: appEnv,
		exited: true, restart: "no", cmd: []string{"pnpm", "prisma", "migrate", "deploy"}, entrypoint: []string{"docker-entrypoint.sh"}}))
	db := e.dk.add(c(cspec{name: "shop-db-1", service: "db", image: "postgres:17-alpine", imageID: "sha256:pg17",
		env:    []string{"POSTGRES_USER=shop", "POSTGRES_PASSWORD=shop-db-pass-123", "POSTGRES_DB=shop", "PATH=/usr/bin", "PG_MAJOR=17"},
		mounts: []docker.Mount{{Type: "volume", Name: "shop_pgdata", Destination: "/var/lib/postgresql/data"}}}))
	e.dk.add(c(cspec{name: "shop-redis-1", service: "redis", image: "redis:7", imageID: "sha256:redis7", env: []string{"PATH=/usr/bin"}, restart: "always"}))
	e.dk.add(c(cspec{name: "shop-search-1", service: "search", image: "getmeili/meilisearch:v1.10", imageID: "sha256:meili",
		env: []string{"PATH=/usr/bin", "MEILI_MASTER_KEY=meili-master-key-000"}, ports: map[string]string{"7700/tcp": "7700"}}))
	// A one-off run of the migrate service is ignored.
	e.dk.add(c(cspec{name: "shop-migrate-run-3b1c", service: "migrate", oneoff: true, image: "shop-web", imageID: "sha256:shopweb",
		env: appEnv, exited: true, restart: "no"}))
	e.dk.pg[db.ID] = pgOK("17.6", "170006", [][2]string{{"postgres", "8000000"}, {"shop", "125000000"}}, "plpgsql", "pg_trgm")
	e.dk.volumes = []docker.VolumeSize{{Name: "shop_uploads", Size: 5 << 20}, {Name: "shop_cache", Size: 3 << 30}, {Name: "shop_pgdata", Size: 200 << 20}}
}

// sharedDB is a blog whose DATABASE_URL names a Postgres container of the
// infra project through a shared network, and a notes project whose own db
// is also used by a reports container of another project.
func sharedDB(e *env) {
	e.fs.write(`C:\src\blog\compose.yaml`, "services:\n  web:\n    build: .\n")
	e.fs.write(`C:\src\blog\package.json`, `{}`)
	e.fs.write(`C:\src\infra\compose.yaml`, "services:\n  postgres:\n    image: postgres:16\n")
	e.dk.image("sha256:blog", nil, nil, []string{"node", "server.js"})
	e.dk.image("sha256:pg16", nil, nil, []string{"postgres"})
	e.dk.add(cspec{name: "blog-web-1", project: "blog", service: "web", image: "blog-web", imageID: "sha256:blog",
		workDir: `C:\src\blog`, configFiles: `C:\src\blog\compose.yaml`, ports: map[string]string{"3000/tcp": "3001"},
		env:  []string{"DATABASE_URL=postgresql://blog:blog-pw-shared@shared-pg:5432/blog?sslmode=disable"},
		nets: map[string][]string{"blog_default": nil, "infra_shared": nil}})
	pg := e.dk.add(cspec{name: "infra-postgres-1", project: "infra", service: "postgres", image: "postgres:16", imageID: "sha256:pg16",
		workDir: `C:\src\infra`, configFiles: `C:\src\infra\compose.yaml`, ports: map[string]string{"5432/tcp": "5432"},
		env:  []string{"POSTGRES_PASSWORD=infra-root-pw"},
		nets: map[string][]string{"infra_shared": {"shared-pg"}}})
	e.dk.pg[pg.ID] = pgOK("16.4", "160004", [][2]string{{"blog", "1000"}, {"postgres", "1000"}})

	e.fs.write(`C:\src\notes\compose.yaml`, "services:\n  web:\n    build: .\n  db:\n    image: postgres:16\n")
	e.fs.write(`C:\src\notes\package.json`, `{}`)
	e.dk.image("sha256:notes", nil, nil, []string{"node", "server.js"})
	e.dk.add(cspec{name: "notes-web-1", project: "notes", service: "web", image: "notes-web", imageID: "sha256:notes",
		workDir: `C:\src\notes`, configFiles: `C:\src\notes\compose.yaml`, ports: map[string]string{"3000/tcp": "3002"},
		env: []string{"DATABASE_URL=postgres://postgres:notes-pw@db/notes"}})
	ndb := e.dk.add(cspec{name: "notes-db-1", project: "notes", service: "db", image: "postgres:16", imageID: "sha256:pg16",
		env: []string{"POSTGRES_PASSWORD=notes-pw"}, nets: map[string][]string{"notes_default": {"notes-db"}}})
	e.dk.pg[ndb.ID] = pgOK("16.4", "160004", [][2]string{{"notes", "1000"}, {"postgres", "1000"}})
	e.dk.add(cspec{name: "reports", image: "acme/reports:1", imageID: "sha256:reports",
		env: []string{"NOTES_DB=postgres://postgres:notes-pw@notes-db:5432/notes"}, nets: map[string][]string{"notes_default": nil}})
}

// runner is a project a self-hosted GitHub Actions runner container started:
// Docker recorded paths inside the runner, which Windows can't read.
func runner(e *env) {
	work := "/tmp/github-runner/_work/api/api"
	e.dk.image("sha256:api", []string{"PATH=/usr/bin"}, []string{"docker-entrypoint.sh"}, []string{"node", "dist/main.js"})
	c := func(s cspec) cspec {
		s.project, s.workDir, s.configFiles = "api", work, work+"/docker-compose.yml"
		s.image, s.imageID = "api-api", "sha256:api"
		return s
	}
	e.dk.add(c(cspec{name: "api-api-1", service: "api", ports: map[string]string{"4000/tcp": "4000"},
		cmd: []string{"node", "dist/main.js"}, entrypoint: []string{"docker-entrypoint.sh"}, env: []string{"PATH=/usr/bin", "LOG_LEVEL=info"}}))
	e.dk.add(c(cspec{name: "api-jobs-1", service: "jobs", cmd: []string{"sh", "-c", "node dist/jobs.js --queue=default"},
		entrypoint: []string{"docker-entrypoint.sh"}, env: []string{"PATH=/usr/bin"}}))
}

// single is a one-service project with a build folder, for small cases.
func single(e *env, project string, svcYAML string, env []string) docker.ContainerDetails {
	dir := `C:\src\` + project
	e.fs.write(dir+`\compose.yaml`, "services:\n  web:\n"+svcYAML)
	e.fs.write(dir+`\package.json`, `{}`)
	e.dk.image("sha256:"+project, []string{"PATH=/usr/bin", "NODE_ENV=production"}, []string{"docker-entrypoint.sh"}, []string{"node", "server.js"})
	return e.dk.add(cspec{name: project + "-web-1", project: project, service: "web", image: project + "-web", imageID: "sha256:" + project,
		workDir: dir, configFiles: dir + `\compose.yaml`, ports: map[string]string{"3000/tcp": "3000"}, env: env})
}

// withDB adds a Postgres container db to a project.
func withDB(e *env, project, image string, env []string, pg *pgFake) docker.ContainerDetails {
	e.dk.image("sha256:db-"+project, []string{"PATH=/usr/bin"}, nil, []string{"postgres"})
	d := e.dk.add(cspec{name: project + "-db-1", project: project, service: "db", image: image, imageID: "sha256:db-" + project, env: env})
	if pg != nil {
		e.dk.pg[d.ID] = pg
	}
	return d
}

// ---------- tests ----------

func TestS9FixturePlan(t *testing.T) {
	e := newEnv()
	s9Fixture(t, e)
	p := e.plan(t, "nextserver-s9")
	if p.Verdict != VerdictImportable || p.Name != "nextserver-s9" {
		t.Fatalf("verdict %s %q, name %q", p.Verdict, p.Reason, p.Name)
	}
	if p.Web == nil || p.Web.Service != "app" || p.Web.Command != "node server.js" || p.Web.CommandFrom != "image" || p.Web.RestartPolicy != "unless-stopped" {
		t.Fatalf("web %+v", p.Web)
	}
	if !reflect.DeepEqual(p.Web.Ports, []string{"0.0.0.0:18089->3000/tcp", ":::18089->3000/tcp"}) {
		t.Fatalf("ports %q", p.Web.Ports)
	}
	want := Source{Kind: "github", Repo: "acme/s9-fixture", Branch: "main", Commit: "0123456789abcdef0123456789abcdef01234567",
		Path: s9Dir + `\app`, From: "git_clone", BuildFolder: s9Dir + `\app`}
	if p.Source != want {
		t.Fatalf("source %+v", p.Source)
	}
	if len(e.ins.calls) != 1 || e.ins.calls[0] != s9Dir+`\app|` || p.Detect == nil || p.Detect.Type != "nextjs" || p.Detect.StartCommand != "next start" {
		t.Fatalf("detect %v %+v", e.ins.calls, p.Detect)
	}
	decisions := map[string]string{}
	for _, s := range p.Settings {
		decisions[s.Name] = string(s.Decision) + "/" + s.Reason
	}
	wantD := map[string]string{
		"DATABASE_URL": "replaced/database", "SESSION_SECRET": "kept/", "VIRTUAL_HOST": "dropped/proxy_setting",
		"NODE_ENV": "dropped/image_default", "PORT": "dropped/image_default", "GREETING": "kept/overrides_image",
		"PUBLIC_SITE_NAME": "kept/", "PATH": "dropped/image_default", "NODE_VERSION": "dropped/image_default",
		"YARN_VERSION": "dropped/image_default", "APP_IMAGE_DEFAULT": "dropped/image_default",
	}
	if !reflect.DeepEqual(decisions, wantD) {
		t.Fatalf("settings\n got %v\nwant %v", decisions, wantD)
	}
	if s := setting(t, p, "DATABASE_URL"); s.Replace != ReplaceDatabase || s.Form != FormURL {
		t.Fatalf("DATABASE_URL %+v", s)
	}
	var hosts []string
	for _, d := range p.Domains {
		hosts = append(hosts, d.Host+"<"+d.From)
	}
	if !reflect.DeepEqual(hosts, []string{"s9-caddy.example.test<caddy", "s9.example.test<traefik", "www.s9.example.test<traefik", "s9-nginxproxy.example.test<virtual-host"}) {
		t.Fatalf("domains %v", hosts)
	}
	db := p.Database
	if db == nil || db.Container != "nextserver-s9-db-1" || db.Name != "s9app" || db.User != "app" || db.SettingUser != "app" ||
		db.Host != "db" || db.ServerVersion != "16.14 (Debian 16.14-1.pgdg120+1)" || db.ServerMajor != 16 || db.ManagedMajor != 18 ||
		db.SizeBytes != 48000000 || !reflect.DeepEqual(db.Extensions, []string{"pgcrypto", "plpgsql"}) || len(db.MissingInBuild) != 0 ||
		db.Verdict != DBOK || db.Shared {
		t.Fatalf("database %+v", db)
	}
	if !reflect.DeepEqual(e.dk.execs, []string{"nextserver-s9-db-1: postgres --version", "nextserver-s9-db-1: psql (server version)",
		"nextserver-s9-db-1: psql (databases)", "nextserver-s9-db-1: psql (extensions)"}) {
		t.Fatalf("execs %v", e.dk.execs)
	}
	if len(p.Volumes) != 1 || p.Volumes[0].Name != "nextserver-s9_s9-uploads" || p.Volumes[0].SizeBytes != 24576 || !p.Volumes[0].Copy ||
		p.Volumes[0].Destination != "/app/uploads" || p.Volumes[0].ContainerID != p.Web.ContainerID {
		t.Fatalf("volumes %+v", p.Volumes)
	}
	if got := stopNames(p); !reflect.DeepEqual(got, []string{"nextserver-s9-app-1/web/unless-stopped", "nextserver-s9-db-1/database/unless-stopped"}) {
		t.Fatalf("stop %v", got)
	}
	if p.Redis != nil || len(p.Background) != 0 || p.Release != nil || len(p.Missing) != 0 {
		t.Fatalf("redis %+v background %+v release %+v missing %v", p.Redis, p.Background, p.Release, p.Missing)
	}
	if len(p.Containers) != 2 || !strings.HasPrefix(p.Fingerprint, "v1:") {
		t.Fatalf("containers %+v fingerprint %q", p.Containers, p.Fingerprint)
	}
}

func TestShopTwoComposeFiles(t *testing.T) {
	e := newEnv()
	shop(e)
	p := e.plan(t, "shop")
	if p.Verdict != VerdictImportable || p.Web.Service != "web" || p.Source.Repo != "acme/shop" || p.Source.Branch != "main" {
		t.Fatalf("verdict %s %q web %+v source %+v", p.Verdict, p.Reason, p.Web, p.Source)
	}
	if !reflect.DeepEqual(p.WebAlternatives, []string{"search"}) {
		t.Fatalf("alternatives %v", p.WebAlternatives)
	}
	if p.Source.BuildFolder != `C:\src\shop-app` {
		t.Fatalf("build folder %q (relative paths resolve against the project folder)", p.Source.BuildFolder)
	}
	if len(p.Background) != 1 || p.Background[0].Service != "worker" || p.Background[0].Command != "node dist/worker.js --concurrency=4" || p.Background[0].CommandFrom != "compose" {
		t.Fatalf("background %+v", p.Background)
	}
	if p.Release == nil || p.Release.Service != "migrate" || p.Release.Command != "pnpm prisma migrate deploy" || p.Release.State != "exited" {
		t.Fatalf("release %+v", p.Release)
	}
	cases := []struct{ name, decision, replace, form, reason string }{
		{"DATABASE_URL", "replaced", "database", "url", "database"},
		{"REDIS_URL", "replaced", "redis", "url", "redis"},
		{"UPLOAD_DIR", "replaced", "storage_path", "path", "volume"},
		{"SEARCH_URL", "attention", "", "", "container_host"},
		{"PAYMENTS_API", "attention", "", "", "unknown_host"},
		{"PORT", "dropped", "", "", "set_by_nextserver"},
		{"HOST", "dropped", "", "", "set_by_nextserver"},
		{"STRIPE_SECRET_KEY", "kept", "", "", ""},
		{"NEXT_PUBLIC_SITE_URL", "kept", "", "", ""},
		{"PATH", "dropped", "", "", "image_default"},
	}
	for _, c := range cases {
		s := setting(t, p, c.name)
		if string(s.Decision) != c.decision || s.Replace != c.replace || s.Form != c.form || s.Reason != c.reason {
			t.Errorf("%s: %+v", c.name, s)
		}
	}
	if s := setting(t, p, "UPLOAD_DIR"); s.Volume != "shop_uploads" || s.SubPath != "images" {
		t.Errorf("UPLOAD_DIR %+v", s)
	}
	if p.Redis == nil || p.Redis.Container != "shop-redis-1" || p.Redis.Shared || !reflect.DeepEqual(p.Redis.Settings, []string{"REDIS_URL"}) {
		t.Fatalf("redis %+v", p.Redis)
	}
	if p.Database == nil || p.Database.Name != "shop" || p.Database.Verdict != DBOK || p.Database.ServerMajor != 17 {
		t.Fatalf("database %+v", p.Database)
	}
	vols := map[string]string{}
	for _, v := range p.Volumes {
		vols[v.Name] = v.Service + "/" + map[bool]string{true: "copy", false: "skip"}[v.Copy]
	}
	if !reflect.DeepEqual(vols, map[string]string{"shop_uploads": "web/copy", "shop_cache": "worker/skip"}) {
		t.Fatalf("volumes %v", vols)
	}
	want := []string{"shop-db-1/database/unless-stopped", "shop-redis-1/redis/always", "shop-web-1/web/unless-stopped", "shop-worker-1/background/unless-stopped"}
	if got := stopNames(p); !reflect.DeepEqual(got, want) {
		t.Fatalf("stop %v", got)
	}
	for _, a := range []struct{ kind, needle string }{
		{"image_only", "search"}, {"bind_mount", "/certs"}, {"container_host", "SEARCH_URL"}, {"unknown_host", "payments"},
		{"worker_settings", "QUEUE_CONCURRENCY"},
	} {
		if !hasAttention(p, a.kind, a.needle) {
			t.Errorf("no %s attention mentioning %s in %+v", a.kind, a.needle, p.Attention)
		}
	}
	if hasAttention(p, "extra_release", "migrate") {
		t.Error("the one-off migrate run was treated as a service")
	}
}

func TestSharedDatabase(t *testing.T) {
	e := newEnv()
	sharedDB(e)
	p := e.plan(t, "blog")
	db := p.Database
	if db == nil || db.Container != "infra-postgres-1" || db.Project != "infra" || !db.Shared || db.Name != "blog" || db.User != "postgres" || db.SettingUser != "blog" || db.Verdict != DBOK {
		t.Fatalf("database %+v", db)
	}
	if got := stopNames(p); !reflect.DeepEqual(got, []string{"blog-web-1/web/unless-stopped"}) {
		t.Fatalf("stop %v: a shared database must keep running", got)
	}
	if s := setting(t, p, "DATABASE_URL"); s.Decision != DecisionReplaced {
		t.Fatalf("DATABASE_URL %+v", s)
	}
	n := e.plan(t, "notes")
	if n.Database == nil || n.Database.Container != "notes-db-1" || !n.Database.Shared {
		t.Fatalf("notes database %+v: the reports container uses it", n.Database)
	}
	if got := stopNames(n); !reflect.DeepEqual(got, []string{"notes-web-1/web/unless-stopped"}) {
		t.Fatalf("notes stop %v", got)
	}
	if hasAttention(n, "unused_database", "db") {
		t.Fatal("the planned database was listed as unused")
	}
}

func TestRunnerProjectNeedsRepo(t *testing.T) {
	e := newEnv()
	runner(e)
	p := e.plan(t, "api")
	if p.Verdict != VerdictNeedsRepo || !reflect.DeepEqual(p.Missing, []string{MissingRepo}) || p.Source.Kind != "" {
		t.Fatalf("verdict %s missing %v source %+v", p.Verdict, p.Missing, p.Source)
	}
	if !strings.Contains(p.Reason, "runner") || !hasAttention(p, "compose_unreadable", "/tmp/github-runner") {
		t.Fatalf("reason %q attention %+v", p.Reason, p.Attention)
	}
	if p.Web == nil || p.Web.Service != "api" || p.Web.Command != "node dist/main.js" || p.Web.CommandFrom != "container" {
		t.Fatalf("web %+v", p.Web)
	}
	if len(p.Background) != 1 || p.Background[0].Command != "node dist/jobs.js --queue=default" {
		t.Fatalf("background (same image) %+v", p.Background)
	}
	if p.Detect != nil || len(e.ins.calls) != 0 {
		t.Fatalf("detect ran without a source: %v", e.ins.calls)
	}
}

func TestDetachedHead(t *testing.T) {
	e := newEnv()
	single(e, "docs", "    build: .\n", []string{"PATH=/usr/bin"})
	e.fs.clone(`C:\src\docs`, "https://github.com/acme/docs", "89abcdef0123456789abcdef0123456789abcdef")
	p := e.plan(t, "docs")
	if p.Verdict != VerdictImportable || p.Source.Kind != "github" || p.Source.Repo != "acme/docs" || p.Source.Branch != "" ||
		p.Source.Commit != "89abcdef0123456789abcdef0123456789abcdef" || !reflect.DeepEqual(p.Missing, []string{MissingBranch}) ||
		!strings.Contains(p.Reason, "detached HEAD") {
		t.Fatalf("plan %s %q source %+v missing %v", p.Verdict, p.Reason, p.Source, p.Missing)
	}
}

func TestDatabaseVerdicts(t *testing.T) {
	cases := []struct {
		name, image string
		env         []string
		pg          *pgFake
		verdict     DBVerdict
		planVerdict Verdict
		reason      []string
		execs       int
	}{
		{"timescale", "timescale/timescaledb:latest-pg17", []string{"POSTGRES_PASSWORD=ts-pw-111"},
			pgOK("17.5", "170005", [][2]string{{"app", "1"}}, "plpgsql", "timescaledb"),
			DBCannotImport, VerdictCannotImport, []string{"extension timescaledb"}, 4},
		{"newer", "postgres:19", []string{"POSTGRES_PASSWORD=new-pw-222"},
			pgOK("19.1", "190001", [][2]string{{"app", "1"}}, "plpgsql"),
			DBCannotImport, VerdictCannotImport, []string{"PostgreSQL 19", "PostgreSQL 18"}, 4},
		{"password-file", "postgres:16", []string{"POSTGRES_PASSWORD_FILE=/run/secrets/db_password"},
			pgOK("16.4", "160004", [][2]string{{"app", "1"}}),
			DBCheckFailed, VerdictImportable, []string{"POSTGRES_PASSWORD_FILE"}, 0},
		{"not-official", "bitnami/postgresql:16", nil, &pgFake{versionFails: true},
			DBCheckFailed, VerdictImportable, []string{"official Postgres image"}, 1},
		{"missing-db", "postgres:16", nil, pgOK("16.4", "160004", [][2]string{{"postgres", "1"}}),
			DBCheckFailed, VerdictImportable, []string{"database app named in DATABASE_URL does not exist"}, 3},
		{"ok", "postgres:18", nil, pgOK("18.1", "180001", [][2]string{{"app", "4096"}}, "plpgsql", "uuid-ossp"),
			DBOK, VerdictImportable, nil, 4},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv()
			single(e, "app", "    build: .\n  db:\n    image: "+c.image+"\n", []string{"DATABASE_URL=postgres://app:app-pw@db:5432/app"})
			withDB(e, "app", c.image, c.env, c.pg)
			p := e.plan(t, "app")
			db := p.Database
			if db == nil || db.Verdict != c.verdict || p.Verdict != c.planVerdict {
				t.Fatalf("database %+v plan %s %q", db, p.Verdict, p.Reason)
			}
			for _, r := range c.reason {
				if !strings.Contains(db.Reason, r) {
					t.Errorf("reason %q lacks %q", db.Reason, r)
				}
			}
			if len(e.dk.execs) != c.execs {
				t.Errorf("execs %v", e.dk.execs)
			}
			if c.verdict == DBCheckFailed && !hasAttention(p, "database_check", "without its database") {
				t.Errorf("attention %+v", p.Attention)
			}
			if c.verdict == DBCannotImport && p.Reason != db.Reason {
				t.Errorf("plan reason %q", p.Reason)
			}
		})
	}
}

func TestImageOnlyWeb(t *testing.T) {
	e := newEnv()
	e.fs.write(`C:\srv\site\compose.yaml`, "services:\n  site:\n    image: ghcr.io/acme/site:latest\n    ports: [\"80:3000\"]\n")
	e.dk.image("sha256:site", []string{"PATH=/usr/bin"}, nil, []string{"node", "server.js"})
	e.dk.add(cspec{name: "site-site-1", project: "site", service: "site", image: "ghcr.io/acme/site:latest", imageID: "sha256:site",
		workDir: `C:\srv\site`, configFiles: `C:\srv\site\compose.yaml`, ports: map[string]string{"3000/tcp": "80"}, env: []string{"PATH=/usr/bin"}})
	p := e.plan(t, "site")
	if p.Verdict != VerdictNeedsRepo || p.Web == nil || p.Web.Service != "site" || !reflect.DeepEqual(p.Missing, []string{MissingRepo}) ||
		!hasAttention(p, "image_only", "ghcr.io/acme/site") || !strings.Contains(p.Reason, "Choose the GitHub repo") {
		t.Fatalf("plan %s %q missing %v attention %+v", p.Verdict, p.Reason, p.Missing, p.Attention)
	}
}

func TestGitURLBuildContext(t *testing.T) {
	e := newEnv()
	e.fs.write(`C:\srv\remote\compose.yaml`, "services:\n  web:\n    build: https://github.com/acme/remote-app.git#main:apps/web\n")
	e.dk.image("sha256:remote", nil, nil, []string{"node", "server.js"})
	e.dk.add(cspec{name: "remote-web-1", project: "remote", service: "web", image: "remote-web", imageID: "sha256:remote",
		workDir: `C:\srv\remote`, configFiles: `C:\srv\remote\compose.yaml`, ports: map[string]string{"3000/tcp": "3000"}})
	p := e.plan(t, "remote")
	if p.Verdict != VerdictImportable || p.Source.Kind != "github" || p.Source.Repo != "acme/remote-app" || p.Source.Branch != "main" ||
		p.Source.RootDir != "apps/web" || p.Source.From != "git_url" {
		t.Fatalf("plan %s source %+v", p.Verdict, p.Source)
	}
}

func TestFolderSourceAndWebChoice(t *testing.T) {
	e := newEnv()
	// No .git: the build folder becomes a folder site. Two candidates: the
	// built service wins over the image-only nginx with a lower port.
	single(e, "local", "    build: .\n  proxy:\n    image: nginx:1.27\n", []string{"PATH=/usr/bin"})
	e.dk.image("sha256:nginx", nil, nil, []string{"nginx"})
	e.dk.add(cspec{name: "local-proxy-1", project: "local", service: "proxy", image: "nginx:1.27", imageID: "sha256:nginx",
		ports: map[string]string{"80/tcp": "80"}})
	e.dk.add(cspec{name: "local-traefik-1", project: "local", service: "traefik", image: "traefik:v3", imageID: "sha256:traefik",
		ports: map[string]string{"80/tcp": "81"}})
	p := e.plan(t, "local")
	if p.Web.Service != "web" || !reflect.DeepEqual(p.WebAlternatives, []string{"proxy"}) {
		t.Fatalf("web %s alternatives %v", p.Web.Service, p.WebAlternatives)
	}
	if p.Source.Kind != "folder" || p.Source.Path != `C:\src\local` || p.Verdict != VerdictImportable || e.ins.calls[0] != `C:\src\local|` {
		t.Fatalf("source %+v detect %v", p.Source, e.ins.calls)
	}
	if !hasAttention(p, "not_carried_over", "traefik") {
		t.Fatalf("attention %+v", p.Attention)
	}
}

func TestOverview(t *testing.T) {
	e := newEnv()
	s9Fixture(t, e)
	shop(e)
	sharedDB(e)
	runner(e)
	ov, err := e.scanner(t).Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range ov.Projects {
		got[p.Project] = string(p.Verdict) + "/" + p.Web
	}
	want := map[string]string{"nextserver-s9": "importable/app", "shop": "importable/web", "blog": "importable/web",
		"notes": "importable/web", "infra": "cannot_import/", "api": "needs_repo/api"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	if len(ov.Standalone) != 1 || ov.Standalone[0].Name != "reports" {
		t.Fatalf("standalone %+v", ov.Standalone)
	}
	if len(e.dk.execs) != 0 {
		t.Fatalf("the overview ran commands: %v", e.dk.execs)
	}
	for _, p := range ov.Projects {
		if p.Project == "infra" && !strings.Contains(p.Reason, "only runs databases") {
			t.Errorf("infra reason %q", p.Reason)
		}
		if p.Project == "shop" && (len(p.Containers) != 7 || p.Running != 5) {
			t.Errorf("shop containers %d running %d", len(p.Containers), p.Running)
		}
	}
	if _, err := e.scanner(t).Plan(context.Background(), "nope"); !errors.Is(err, ErrNoProject) {
		t.Fatalf("unknown project: %v", err)
	}
}

func TestValuesAndChangedSinceReview(t *testing.T) {
	e := newEnv()
	s9Fixture(t, e)
	s := e.scanner(t)
	p := e.plan(t, "nextserver-s9")
	v, err := s.Values(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"SESSION_SECRET": "fixture-not-a-real-secret", "GREETING": "from-compose", "PUBLIC_SITE_NAME": "S9 fixture"}
	if !reflect.DeepEqual(v.Settings, want) || v.DatabasePassword != "fixture-db-password" {
		t.Fatalf("values %v password %q", v.Settings, v.DatabasePassword)
	}

	// The plan survives a JSON round trip (it is stored with the import).
	b, _ := json.Marshal(p)
	var stored Plan
	if err := json.Unmarshal(b, &stored); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Values(context.Background(), stored); err != nil {
		t.Fatalf("stored plan: %v", err)
	}

	appID := p.Web.ContainerID
	mutate := func(fn func(d *docker.ContainerDetails)) func() {
		return func() {
			for i := range e.dk.containers {
				if e.dk.containers[i].ID == appID {
					fn(&e.dk.containers[i])
				}
			}
		}
	}
	var saved []docker.ContainerDetails
	cases := []struct {
		name   string
		change func()
		what   string
	}{
		{"setting added", mutate(func(d *docker.ContainerDetails) {
			d.Config.Env = append(append([]string{}, d.Config.Env...), "NEW_FLAG=1")
		}), "settings"},
		{"image rebuilt", mutate(func(d *docker.ContainerDetails) { d.Image = "sha256:rebuilt" }), "image"},
		{"recreated", mutate(func(d *docker.ContainerDetails) { d.ID = "ffff" + d.ID[4:] }), "removed"},
	}
	for _, c := range cases {
		saved = append(saved[:0], e.dk.containers...)
		for i := range saved {
			saved[i].Config.Env = append([]string{}, saved[i].Config.Env...)
		}
		c.change()
		_, err := s.Values(context.Background(), p)
		var ce *ChangedError
		if !errors.Is(err, ErrChanged) || !errors.As(err, &ce) || ce.What != c.what {
			t.Errorf("%s: %v", c.name, err)
		}
		e.dk.containers = append([]docker.ContainerDetails{}, saved...)
	}
	// A changed value with the same names is not a change of the plan.
	mutate(func(d *docker.ContainerDetails) {
		env := append([]string{}, d.Config.Env...)
		for i, kv := range env {
			if strings.HasPrefix(kv, "GREETING=") {
				env[i] = "GREETING=changed"
			}
		}
		d.Config.Env = env
	})()
	if v, err := s.Values(context.Background(), p); err != nil || v.Settings["GREETING"] != "changed" {
		t.Fatalf("value change: %v %v", v.Settings, err)
	}
}

// No env value, password or token from any fixture appears in the JSON of an
// Overview or a Plan.
func TestNoSecretsInJSON(t *testing.T) {
	e := newEnv()
	s9Fixture(t, e)
	shop(e)
	sharedDB(e)
	runner(e)
	splitDB(e, "split", []string{"DB_HOST=db:5432", "DB_USER=shop", "DB_PASSWORD=split-secret-pw", "DB_NAME=shopdb", "DB_PORT=5432", "PGPASSWORD=split-secret-pw"},
		[]string{"POSTGRES_USER=shop", "POSTGRES_PASSWORD=split-secret-pw", "POSTGRES_DB=shopdb"})
	// Values a plan legitimately shows: database and user names, hostnames
	// that became domains, paths that are mount points, and image defaults.
	shown := map[string]bool{"app": true, "s9app": true, "shop": true, "postgres": true, "s9-nginxproxy.example.test": true,
		"/app/public/uploads/images": true, "info": true, "0.0.0.0": true, "3000": true, "16.14-1.pgdg120+1": true, "shopdb": true, "5432": true}
	s := e.scanner(t)
	var out []string
	ov, err := s.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(ov)
	out = append(out, string(b))
	for _, p := range ov.Projects {
		pl, err := s.Plan(context.Background(), p.Project)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(pl)
		out = append(out, string(b))
	}
	all := strings.Join(out, "\n")
	secrets := []string{"fixture-db-password", "fixture-not-a-real-secret", "ghp_FIXTURETOKEN", "x-access-token", "apr1",
		"shop-db-pass-123", "redis-pass-456", "sk_test_shopsecret789", "meili-master-key-000", "blog-pw-shared", "infra-root-pw", "notes-pw", "split-secret-pw"}
	for _, c := range e.dk.containers {
		for _, kv := range c.Config.Env {
			_, v, _ := strings.Cut(kv, "=")
			if len(v) >= 4 && !shown[v] && !strings.HasPrefix(v, "/usr") && !strings.HasPrefix(v, "/var") && v != "production" && v != "22.11.0" && v != "1.22.22" && v != "1.17" {
				secrets = append(secrets, v)
			}
		}
	}
	for _, sec := range secrets {
		if strings.Contains(all, sec) {
			t.Errorf("%q appears in the JSON", sec)
		}
	}
}

// A compose project whose containers recorded two project folders: the app
// services were started from a Git worktree (C:\src\demo-deploy-dev, on a
// detached HEAD), the database and Redis from the main checkout
// (C:\src\demo). Each service is read from its own containers' labels,
// so the website's code is the worktree, never the main checkout.
func TestProjectFoldersDisagree(t *testing.T) {
	const (
		project  = "sellthebrainrot-dev"
		worktree = `C:\src\demo-deploy-dev`
		mainDir  = `C:\src\demo`
		override = `C:\AppHosting\sellthebrainrot-dev\compose.override.yml`
		headSHA  = "4f3e2d1c0b9a87654321fedcba9876543210abcd"
	)
	compose := `
services:
  web:
    build: .
    ports: ["3100:3000"]
  worker:
    build: .
    command: node dist/worker.js
  migrate:
    build: .
    command: ["npx", "prisma", "migrate", "deploy"]
    restart: "no"
  db:
    image: postgres:16
  redis:
    image: redis:7
`
	setup := func(e *env, dbFirst bool) {
		e.fs.write(worktree+`\docker-compose.yml`, compose)
		e.fs.write(mainDir+`\docker-compose.yml`, compose)
		e.fs.write(override, "services:\n  web:\n    environment:\n      NODE_ENV: production\n")
		e.fs.write(worktree+`\package.json`, `{"name":"demo"}`)
		e.fs.write(mainDir+`\package.json`, `{"name":"demo"}`)
		// The main checkout: a .git folder on a branch.
		e.fs.write(mainDir+`\.git\config`, "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = https://github.com/acme/example-app.git\n")
		e.fs.write(mainDir+`\.git\HEAD`, "ref: refs/heads/codex/complete-edition-art\n")
		e.fs.write(mainDir+`\.git\refs\heads\codex\complete-edition-art`, "0123456789abcdef0123456789abcdef01234567\n")
		// The worktree: a .git file pointing into the main repo, with its
		// own detached HEAD and a commondir back to the shared config.
		e.fs.write(worktree+`\.git`, "gitdir: C:/src/demo/.git/worktrees/demo-deploy-dev\n")
		e.fs.write(mainDir+`\.git\worktrees\demo-deploy-dev\HEAD`, headSHA+"\n")
		e.fs.write(mainDir+`\.git\worktrees\demo-deploy-dev\commondir`, "../..\n")
		e.fs.write(mainDir+`\.git\worktrees\demo-deploy-dev\gitdir`, `C:\src\demo-deploy-dev\.git`+"\n")
		nodeEnv := []string{"PATH=/usr/local/bin:/usr/bin", "NODE_VERSION=22.11.0"}
		e.dk.image("sha256:demoweb", nodeEnv, []string{"docker-entrypoint.sh"}, []string{"node", "server.js"})
		e.dk.image("sha256:pg16", []string{"PATH=/usr/bin"}, []string{"docker-entrypoint.sh"}, []string{"postgres"})
		e.dk.image("sha256:redis7", []string{"PATH=/usr/bin"}, nil, []string{"redis-server"})
		app := func(s cspec) cspec {
			s.project, s.workDir, s.configFiles = project, worktree, worktree+`\docker-compose.yml,`+override
			s.image, s.imageID, s.entrypoint = project+"-web", "sha256:demoweb", []string{"docker-entrypoint.sh"}
			s.env = append(append([]string{}, nodeEnv...), "DATABASE_URL=postgres://demo:demo-pw@db:5432/demo", "REDIS_URL=redis://redis:6379")
			return s
		}
		infra := func(s cspec) cspec {
			s.project, s.workDir, s.configFiles = project, mainDir, mainDir+`\docker-compose.yml,`+override
			return s
		}
		addInfra := func() {
			db := e.dk.add(infra(cspec{name: project + "-db-1", service: "db", image: "postgres:16", imageID: "sha256:pg16",
				env: []string{"POSTGRES_USER=demo", "POSTGRES_PASSWORD=demo-pw", "POSTGRES_DB=demo", "PATH=/usr/bin"}}))
			e.dk.pg[db.ID] = pgOK("16.4", "160004", [][2]string{{"postgres", "1000"}, {"demo", "50000"}})
			e.dk.add(infra(cspec{name: project + "-redis-1", service: "redis", image: "redis:7", imageID: "sha256:redis7", env: []string{"PATH=/usr/bin"}}))
		}
		if dbFirst {
			addInfra()
		}
		e.dk.add(app(cspec{name: project + "-web-1", service: "web", ports: map[string]string{"3000/tcp": "3100"}, cmd: []string{"node", "server.js"}}))
		e.dk.add(app(cspec{name: project + "-worker-1", service: "worker", cmd: []string{"node", "dist/worker.js"}}))
		e.dk.add(app(cspec{name: project + "-migrate-1", service: "migrate", exited: true, restart: "no",
			cmd: []string{"npx", "prisma", "migrate", "deploy"}}))
		if !dbFirst {
			addInfra()
		}
	}
	for _, tc := range []struct {
		name    string
		dbFirst bool
	}{
		{"database containers listed first", true},
		{"app containers listed first", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv()
			setup(e, tc.dbFirst)
			p := e.plan(t, project)
			src := p.Source
			if src.Kind != "github" || src.From != "git_clone" || src.Path != worktree || src.BuildFolder != worktree || src.RootDir != "" {
				t.Fatalf("source %+v: want the worktree %s", src, worktree)
			}
			if src.Repo != "acme/example-app" || src.Branch != "" || src.Commit != headSHA || !reflect.DeepEqual(p.Missing, []string{MissingBranch}) {
				t.Fatalf("source %+v missing %v: want the worktree's detached HEAD", src, p.Missing)
			}
			if len(e.ins.calls) != 1 || e.ins.calls[0] != worktree+"|" {
				t.Fatalf("inspected %v, want the worktree", e.ins.calls)
			}
			if len(p.Background) != 1 || p.Background[0].Service != "worker" || p.Release == nil || p.Release.Service != "migrate" {
				t.Fatalf("background %+v release %+v", p.Background, p.Release)
			}
			if p.Database == nil || p.Database.Container != project+"-db-1" || p.Redis == nil {
				t.Fatalf("database %+v redis %+v", p.Database, p.Redis)
			}
			var note string
			for _, a := range p.Attention {
				if a.Kind == "project_folders" {
					note = a.Message
				}
			}
			if !strings.Contains(note, "migrate, web and worker from "+worktree) || !strings.Contains(note, "db and redis from "+mainDir) ||
				!strings.Contains(note, "code comes from "+worktree) {
				t.Fatalf("project folders note %q", note)
			}
		})
	}
}

// The root of a Git worktree is the worktree's own folder, not the repo
// its .git file points into.
func TestGitWorktreeRoot(t *testing.T) {
	f := newFS()
	f.write(`C:\src\demo\.git\config`, "[remote \"origin\"]\n\turl = git@github.com:acme/example-app.git\n")
	f.write(`C:\src\demo\.git\HEAD`, "ref: refs/heads/main\n")
	f.write(`C:\src\demo-deploy-dev\.git`, "gitdir: C:/src/demo/.git/worktrees/demo-deploy-dev\n")
	f.write(`C:\src\demo\.git\worktrees\demo-deploy-dev\HEAD`, "ref: refs/heads/deploy\n")
	f.write(`C:\src\demo\.git\worktrees\demo-deploy-dev\commondir`, "../..\n")
	f.write(`C:\src\demo\.git\refs\heads\deploy`, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n")
	f.mkdir(`C:\src\demo-deploy-dev\app`)
	gi, err := findGit(f, `C:\src\demo-deploy-dev\app`)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Root != `C:\src\demo-deploy-dev` || gi.GitHub != "acme/example-app" || gi.Branch != "deploy" || gi.Commit != strings.Repeat("a", 40) {
		t.Fatalf("%+v", gi)
	}
}

func TestDockerfileNodeMajor(t *testing.T) {
	for _, c := range []struct{ name, file, want string }{
		{"plain", "FROM node:22\nCMD node server.js\n", "22"},
		{"alpine", "FROM node:20-alpine AS base\n", "20"},
		{"full version", "FROM --platform=linux/amd64 node:22.11.0-bookworm-slim\n", "22"},
		{"digest", "FROM node:18@sha256:abcdef\n", "18"},
		{"library", "FROM docker.io/library/node:24-slim\n", "24"},
		{"arg", "ARG NODE_VERSION=22\nFROM node:${NODE_VERSION}-alpine AS deps\n", "22"},
		{"arg default", "FROM node:${NODE:-21}-alpine\n", "21"},
		{"stages", "FROM node:20-alpine AS base\nFROM base AS deps\nRUN npm ci\nFROM deps AS runner\nCMD [\"node\",\"server.js\"]\n", "20"},
		{"last stage wins", "FROM node:18 AS build\nRUN npm run build\nFROM node:22-alpine\nCOPY --from=build /app /app\n", "22"},
		{"non-node runtime", "FROM node:20 AS build\nFROM nginx:1.27\nCOPY --from=build /app/dist /usr/share/nginx/html\n", "20"},
		{"lts tag", "FROM node:lts-alpine\n", ""},
		{"no tag", "FROM node\n", ""},
		{"other image", "FROM python:3.12\n", ""},
		{"comment and continuation", "# FROM node:16\nFROM \\\n  node:22-alpine\n", "22"},
	} {
		if got := DockerfileNodeMajor(c.file); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// When the project pins no Node version, the import takes the major
// version from the web service's Dockerfile (its dockerfile: setting,
// relative to the build folder); a version the project pins wins.
func TestNodeVersionFromDockerfile(t *testing.T) {
	for _, c := range []struct {
		name, build, file, node, nodeFrom string
		want, wantFrom, wantFile          string
	}{
		{name: "Dockerfile in the build folder", build: "    build: .\n", file: `C:\src\nodeapp\Dockerfile`, node: "-",
			want: "22", wantFrom: NodeFromDockerfile, wantFile: `C:\src\nodeapp\Dockerfile`},
		{name: "dockerfile: setting", build: "    build:\n      context: .\n      dockerfile: docker/web.Dockerfile\n", file: `C:\src\nodeapp\docker\web.Dockerfile`, node: "-",
			want: "22", wantFrom: NodeFromDockerfile, wantFile: `C:\src\nodeapp\docker\web.Dockerfile`},
		{name: "the project pins a version", build: "    build: .\n", file: `C:\src\nodeapp\Dockerfile`, node: "20", nodeFrom: "nvmrc",
			want: "20", wantFrom: "nvmrc"},
		{name: "no Dockerfile", build: "    build: .\n", node: "-", want: "", wantFrom: "default"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv()
			e.ins.node, e.ins.nodeFrom = c.node, c.nodeFrom
			single(e, "nodeapp", c.build, []string{"PATH=/usr/bin"})
			if c.file != "" {
				e.fs.write(c.file, "ARG NODE_VERSION=22\nFROM node:${NODE_VERSION}-alpine AS deps\nRUN npm ci\nFROM deps\nCMD [\"node\", \"server.js\"]\n")
			}
			p := e.plan(t, "nodeapp")
			d := p.Detect
			if d == nil || d.NodeVersion != c.want || d.NodeVersionFrom != c.wantFrom || d.Dockerfile != c.wantFile {
				t.Fatalf("detect %+v", d)
			}
		})
	}
}
