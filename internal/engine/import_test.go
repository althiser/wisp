//go:build windows

package engine

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/docker"
	"nextserver/internal/dockerimport"
	"nextserver/internal/store"
)

// ---- a fake Docker engine ----

type tarFile struct {
	name, body, link string
	typ              byte
}

type dkFake struct {
	mu      sync.Mutex
	ctrs    []*docker.ContainerDetails
	images  map[string]docker.Image
	volumes []docker.VolumeSize
	archive map[string][]tarFile // containerID + ":" + path
	dumps   map[string]string    // database container ID -> dump bytes
	pg      map[string]bool      // containers that run Postgres
	ops     []string             // "stop x", "start x", "policy x no", "exec x pg_dump"
	down    bool
	// gate, if set, holds Stop or Start of the named container until it is
	// closed (or the call's context ends).
	gate     map[string]chan struct{}
	gateHit  chan string
	dumpFail string
}

func newDK() *dkFake {
	return &dkFake{images: map[string]docker.Image{}, archive: map[string][]tarFile{}, dumps: map[string]string{}, pg: map[string]bool{},
		gate: map[string]chan struct{}{}, gateHit: make(chan string, 10)}
}

func (f *dkFake) findLocked(id string) *docker.ContainerDetails {
	for _, c := range f.ctrs {
		if c.ID == id || strings.TrimPrefix(c.Name, "/") == id || (len(id) >= 12 && strings.HasPrefix(c.ID, id)) {
			return c
		}
	}
	return nil
}

func (f *dkFake) byName(name string) *docker.ContainerDetails {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.findLocked(name)
}

func (f *dkFake) notRunning() error {
	return &docker.Error{Kind: docker.KindNotRunning, Op: "connect"}
}

func (f *dkFake) Version(ctx context.Context) (docker.Version, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return docker.Version{}, f.notRunning()
	}
	return docker.Version{Version: "29.5.2", APIVersion: "1.54"}, nil
}

func (f *dkFake) ListContainers(ctx context.Context, all bool) ([]docker.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, f.notRunning()
	}
	var out []docker.Container
	for _, c := range f.ctrs {
		lc := docker.Container{ID: c.ID, Names: []string{c.Name}, Image: c.Config.Image, ImageID: c.Image, State: c.State.Status,
			Status: c.State.Status, Labels: c.Config.Labels, Mounts: c.Mounts}
		for p, binds := range c.NetworkSettings.Ports {
			num, proto, _ := strings.Cut(p, "/")
			priv, _ := strconv.Atoi(num)
			for _, b := range binds {
				pub, _ := strconv.Atoi(b.HostPort)
				lc.Ports = append(lc.Ports, docker.Port{IP: b.HostIP, PrivatePort: uint16(priv), PublicPort: uint16(pub), Type: proto})
			}
		}
		out = append(out, lc)
	}
	return out, nil
}

func (f *dkFake) InspectContainer(ctx context.Context, id string) (docker.ContainerDetails, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return docker.ContainerDetails{}, f.notRunning()
	}
	if c := f.findLocked(id); c != nil {
		b, _ := json.Marshal(c)
		var cp docker.ContainerDetails
		json.Unmarshal(b, &cp)
		return cp, nil
	}
	return docker.ContainerDetails{}, &docker.Error{Kind: docker.KindNotFound, Subject: "container", Status: 404, Message: "No such container: " + id}
}

func (f *dkFake) InspectImage(ctx context.Context, ref string) (docker.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if img, ok := f.images[ref]; ok {
		return img, nil
	}
	return docker.Image{}, &docker.Error{Kind: docker.KindNotFound, Subject: "image", Status: 404}
}

func (f *dkFake) VolumeSizes(ctx context.Context) ([]docker.VolumeSize, error) {
	return f.volumes, nil
}

func (f *dkFake) Exec(ctx context.Context, id string, cmd docker.Command, stdout io.Writer) (docker.ExecResult, error) {
	f.mu.Lock()
	c := f.findLocked(id)
	if c == nil {
		f.mu.Unlock()
		return docker.ExecResult{}, &docker.Error{Kind: docker.KindNotFound, Subject: "container"}
	}
	name := strings.TrimPrefix(c.Name, "/")
	running, isPG, dump, dumpFail := c.State.Running, f.pg[c.ID], f.dumps[c.ID], f.dumpFail
	if cmd.Name() == "pg_dump" {
		f.ops = append(f.ops, "exec "+name+" pg_dump")
	}
	f.mu.Unlock()
	if !running {
		return docker.ExecResult{}, &docker.Error{Kind: docker.KindContainerStopped}
	}
	if !isPG {
		return docker.ExecResult{ExitCode: 127, Stderr: "not found"}, nil
	}
	row := func(fields ...string) { io.WriteString(stdout, strings.Join(fields, docker.PsqlFieldSep)+"\n") }
	switch cmd.Name() {
	case "postgres --version":
		io.WriteString(stdout, "postgres (PostgreSQL) 16.4\n")
	case "psql (server version)":
		row("16.4 (Debian 16.4-1.pgdg120+1)", "160004")
	case "psql (databases)":
		row("postgres", "7000000")
		row("s9app", "123456")
	case "psql (extensions)":
		row("plpgsql", "1.0")
	case "pg_dump":
		if dumpFail != "" {
			return docker.ExecResult{ExitCode: 1, Stderr: dumpFail}, nil
		}
		n, _ := io.WriteString(stdout, dump)
		return docker.ExecResult{StdoutBytes: int64(n)}, nil
	default:
		return docker.ExecResult{ExitCode: 1, Stderr: "unexpected"}, nil
	}
	return docker.ExecResult{}, nil
}

func (f *dkFake) Archive(ctx context.Context, containerID, path string) (io.ReadCloser, error) {
	f.mu.Lock()
	files, ok := f.archive[containerID+":"+path]
	f.mu.Unlock()
	if !ok {
		return nil, &docker.Error{Kind: docker.KindNotFound, Subject: "path"}
	}
	return io.NopCloser(bytes.NewReader(makeTar(files))), nil
}

func makeTar(files []tarFile) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Typeflag: f.typ, Mode: 0o644, ModTime: time.Unix(1700000000, 0), Linkname: f.link}
		switch f.typ {
		case tar.TypeReg:
			h.Size = int64(len(f.body))
		case tar.TypeDir:
			h.Mode = 0o755
		}
		tw.WriteHeader(h)
		if f.typ == tar.TypeReg {
			tw.Write([]byte(f.body))
		}
	}
	tw.Close()
	return buf.Bytes()
}

func (f *dkFake) wait(ctx context.Context, op, name string) error {
	f.mu.Lock()
	g := f.gate[op+" "+name]
	f.mu.Unlock()
	if g == nil {
		return nil
	}
	f.gateHit <- op + " " + name
	select {
	case <-g:
		return nil
	case <-ctx.Done():
		return &docker.Error{Kind: docker.KindCanceled, Op: op, Err: ctx.Err()}
	}
}

func (f *dkFake) mutate(ctx context.Context, op, id string, fn func(c *docker.ContainerDetails) string) error {
	f.mu.Lock()
	c := f.findLocked(id)
	if c == nil || c.ID != id {
		f.mu.Unlock()
		return &docker.Error{Kind: docker.KindNotFound, Subject: "container"}
	}
	name := strings.TrimPrefix(c.Name, "/")
	f.mu.Unlock()
	if err := f.wait(ctx, op, name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, op+" "+name+fn(c))
	return nil
}

func (f *dkFake) Stop(ctx context.Context, id string, grace time.Duration) error {
	return f.mutate(ctx, "stop", id, func(c *docker.ContainerDetails) string {
		c.State.Running, c.State.Status = false, "exited"
		return ""
	})
}

func (f *dkFake) Start(ctx context.Context, id string) error {
	return f.mutate(ctx, "start", id, func(c *docker.ContainerDetails) string {
		c.State.Running, c.State.Status = true, "running"
		return ""
	})
}

func (f *dkFake) UpdateRestartPolicy(ctx context.Context, id string, p docker.RestartPolicy) error {
	return f.mutate(ctx, "policy", id, func(c *docker.ContainerDetails) string {
		c.HostConfig.RestartPolicy = p
		return " " + p.Name
	})
}

func (f *dkFake) opsNow() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...)
}

func (f *dkFake) clearOps() {
	f.mu.Lock()
	f.ops = nil
	f.mu.Unlock()
}

func (f *dkFake) policy(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.findLocked(name).HostConfig.RestartPolicy.Name
}

func (f *dkFake) running(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.findLocked(name).State.Running
}

// ---- the S9-like fixture ----

type ctrSpec struct {
	name, project, service, image, imageID string
	env                                    []string
	cmd                                    []string
	restart                                string
	exited                                 bool
	ports                                  map[string]string
	labels                                 map[string]string
	mounts                                 []docker.Mount
	dns                                    []string
}

var idSeq int

func (f *dkFake) add(s ctrSpec, workDir string) *docker.ContainerDetails {
	idSeq++
	id := fmt.Sprintf("%012x", idSeq) + strings.Repeat("ab", 26)
	labels := map[string]string{}
	for k, v := range s.labels {
		labels[k] = v
	}
	if s.project != "" {
		labels[dockerimport.LabelProject] = s.project
		labels[dockerimport.LabelService] = s.service
		labels[dockerimport.LabelNumber] = "1"
		labels[dockerimport.LabelOneoff] = "False"
		labels[dockerimport.LabelWorkingDir] = workDir
		labels[dockerimport.LabelConfigFiles] = filepath.Join(workDir, "compose.yaml")
	}
	if s.restart == "" {
		s.restart = "unless-stopped"
	}
	d := &docker.ContainerDetails{ID: id, Name: "/" + s.name, Image: s.imageID,
		Config: docker.ContainerConfig{Env: s.env, Image: s.image, Labels: labels, Cmd: s.cmd}}
	if s.exited {
		d.State = docker.ContainerState{Status: "exited"}
	} else {
		d.State = docker.ContainerState{Status: "running", Running: true}
	}
	d.HostConfig.RestartPolicy = docker.RestartPolicy{Name: s.restart}
	d.HostConfig.PortBindings = map[string][]docker.PortBinding{}
	d.NetworkSettings.Ports = map[string][]docker.PortBinding{}
	for p, hp := range s.ports {
		d.HostConfig.PortBindings[p] = []docker.PortBinding{{HostIP: "0.0.0.0", HostPort: hp}}
		d.NetworkSettings.Ports[p] = []docker.PortBinding{{HostIP: "0.0.0.0", HostPort: hp}}
	}
	d.NetworkSettings.Networks = map[string]docker.EndpointSettings{"s9_default": {
		Aliases: append([]string{s.name, s.service}, s.dns...), DNSNames: append([]string{s.name, s.service, id[:12]}, s.dns...)}}
	d.Mounts = s.mounts
	f.mu.Lock()
	f.ctrs = append(f.ctrs, d)
	f.mu.Unlock()
	return d
}

const (
	secretDBPassword = "fixture-db-password"
	secretSession    = "fixture-not-a-real-secret"
)

type fixtureOpts struct {
	webPort  string // host port the web container publishes (default 18089)
	sharedDB bool   // a container of another project uses the database
	// dbEnv, if set, replaces the app's DATABASE_URL setting.
	dbEnv []string
	// secrets adds APP_SECRETS_FILE=/secrets/app-secrets.json, where
	// /secrets is the volume s9_app-secrets, mounted read-only on the web
	// service and read-write on migrate (which writes it).
	secrets bool
}

// s9Fixture builds a compose project like S9's: a Next.js app built from a
// folder, a worker and a migrate service built from the same folder, a
// Postgres and a Redis container, and an uploads volume.
func s9Fixture(t *testing.T, dk *dkFake, o fixtureOpts) (workDir, appDir string) {
	t.Helper()
	if o.webPort == "" {
		o.webPort = "18089"
	}
	workDir = filepath.Join(t.TempDir(), "s9")
	appDir = filepath.Join(workDir, "app")
	writeFiles(t, appDir, map[string]string{
		"package.json":   `{"packageManager":"pnpm@12.18.0","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
		".nvmrc":         "22\n",
		"page.txt":       "imported",
		"worker.js":      "// worker\n",
		"migrate.js":     "// migrate\n",
	})
	writeFiles(t, workDir, map[string]string{"compose.yaml": `name: s9
services:
  app:
    build: ./app
    ports:
      - "` + o.webPort + `:3000"
    volumes:
      - uploads:/app/uploads
    restart: unless-stopped
  worker:
    build: ./app
    command: node worker.js
    restart: always
  migrate:
    build: ./app
    command: node migrate.js
    restart: "no"
  db:
    image: postgres:16
    restart: unless-stopped
  cache:
    image: redis:7
    restart: unless-stopped
volumes:
  uploads:
`})
	appImg := "sha256:" + strings.Repeat("a1", 32)
	dk.images[appImg] = docker.Image{ID: appImg, Config: docker.ImageConfig{Env: []string{"NODE_ENV=production", "PORT=3000", "PATH=/usr/bin"},
		Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"node", "server.js"}, WorkingDir: "/app"}}
	pgImg, redisImg := "sha256:"+strings.Repeat("b2", 32), "sha256:"+strings.Repeat("c3", 32)
	dk.images[pgImg] = docker.Image{ID: pgImg, RepoTags: []string{"postgres:16"}, Config: docker.ImageConfig{Env: []string{"PGDATA=/var/lib/postgresql/data"}}}
	dk.images[redisImg] = docker.Image{ID: redisImg, RepoTags: []string{"redis:7"}}
	dbEnv := o.dbEnv
	if dbEnv == nil {
		dbEnv = []string{"DATABASE_URL=postgres://app:" + secretDBPassword + "@db:5432/s9app"}
	}
	env := append([]string{"NODE_ENV=production", "PORT=3000", "GREETING=from-compose", "SESSION_SECRET=" + secretSession,
		"REDIS_URL=redis://cache:6379", "UPLOAD_DIR=/app/uploads/images"}, dbEnv...)
	uploads := []docker.Mount{{Type: "volume", Name: "s9_uploads", Destination: "/app/uploads", RW: true}}
	var migrateMounts []docker.Mount
	if o.secrets {
		env = append(env, "APP_SECRETS_FILE=/secrets/app-secrets.json")
		uploads = append(uploads, docker.Mount{Type: "volume", Name: "s9_app-secrets", Destination: "/secrets", Mode: "ro"})
		migrateMounts = []docker.Mount{{Type: "volume", Name: "s9_app-secrets", Destination: "/secrets", RW: true}}
	}
	web := dk.add(ctrSpec{name: "s9-app-1", project: "s9", service: "app", image: "s9-app", imageID: appImg, env: env,
		cmd: []string{"node", "server.js"}, ports: map[string]string{"3000/tcp": o.webPort}, mounts: uploads,
		labels: map[string]string{"traefik.http.routers.s9.rule": "Host(`s9.example.test`) || Host(`www.s9.example.test`)"}}, workDir)
	dk.add(ctrSpec{name: "s9-worker-1", project: "s9", service: "worker", image: "s9-worker", imageID: appImg, env: env,
		cmd: []string{"node", "worker.js"}, restart: "always"}, workDir)
	migrate := dk.add(ctrSpec{name: "s9-migrate-1", project: "s9", service: "migrate", image: "s9-migrate", imageID: appImg, env: env,
		cmd: []string{"node", "migrate.js"}, restart: "no", exited: true, mounts: migrateMounts}, workDir)
	db := dk.add(ctrSpec{name: "s9-db-1", project: "s9", service: "db", image: "postgres:16", imageID: pgImg,
		env: []string{"POSTGRES_USER=app", "POSTGRES_PASSWORD=" + secretDBPassword, "POSTGRES_DB=s9app", "PGDATA=/var/lib/postgresql/data"}}, workDir)
	dk.add(ctrSpec{name: "s9-cache-1", project: "s9", service: "cache", image: "redis:7", imageID: redisImg}, workDir)
	if o.sharedDB {
		dk.add(ctrSpec{name: "other-api-1", project: "other", service: "api", image: "other-api", imageID: appImg,
			env: []string{"DATABASE_URL=postgres://app:" + secretDBPassword + "@s9-db-1:5432/other"}}, workDir)
	}
	dk.pg[db.ID] = true
	dk.dumps[db.ID] = "PGDMP v1"
	dk.volumes = []docker.VolumeSize{{Name: "s9_uploads", Size: 4096, RefCount: 1}}
	dk.archive[web.ID+":/app/uploads"] = []tarFile{
		{name: "uploads/", typ: tar.TypeDir},
		{name: "uploads/images/", typ: tar.TypeDir},
		{name: "uploads/images/a.png", typ: tar.TypeReg, body: "PNG1"},
		{name: "uploads/latest", typ: tar.TypeSymlink, link: "/etc/passwd"},
	}
	if o.secrets {
		dk.volumes = append(dk.volumes, docker.VolumeSize{Name: "s9_app-secrets", Size: 64, RefCount: 2})
		files := []tarFile{{name: "secrets/", typ: tar.TypeDir}, {name: "secrets/app-secrets.json", typ: tar.TypeReg, body: `{"k":"v"}`}}
		dk.archive[web.ID+":/secrets"] = files
		dk.archive[migrate.ID+":/secrets"] = files
	}
	return workDir, appDir
}

// ---- fake database server and Cloudflare ----

type dbFake struct {
	mu         sync.Mutex
	e          *Engine
	running    bool
	dbs        map[string]bool
	restored   map[string]string
	restoreErr error
	dropped    []string
}

func (d *dbFake) Managed() (int, []string) { return 18, []string{"plpgsql", "pgcrypto"} }
func (d *dbFake) Running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.running
}
func (d *dbFake) HasDatabase(ctx context.Context, site string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dbs[site], nil
}
func (d *dbFake) url(site string) string {
	return "postgres://" + site + ":generated-db-pw@localhost:5433/" + site
}
func (d *dbFake) Create(ctx context.Context, site, envKey string) error {
	d.mu.Lock()
	d.dbs[site] = true
	d.mu.Unlock()
	_, _, err := d.e.PatchEnv(ctx, site, EnvPatch{Set: map[string]string{envKey: d.url(site)}})
	return err
}
func (d *dbFake) URL(ctx context.Context, site string) (string, error) { return d.url(site), nil }
func (d *dbFake) Port() int                                            { return 5433 }
func (d *dbFake) CheckArchive(ctx context.Context, file string) error {
	b, err := os.ReadFile(file)
	if err != nil || !strings.HasPrefix(string(b), "PGDMP") {
		return errors.New("not an archive")
	}
	return nil
}
func (d *dbFake) Restore(ctx context.Context, site, file string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.restoreErr != nil {
		return d.restoreErr
	}
	b, _ := os.ReadFile(file)
	d.restored[site] = string(b)
	return nil
}
func (d *dbFake) Drop(ctx context.Context, site string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dbs[site] {
		delete(d.dbs, site)
		d.dropped = append(d.dropped, site)
	}
	return nil
}
func (d *dbFake) restoredOf(site string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.restored[site]
}

const ourTunnel = "ours-tunnel.cfargotunnel.com"

type dnsFake struct {
	mu      sync.Mutex
	records map[string]string // hostname -> CNAME target ("*.<parent>" for wildcards)
	calls   []string
	// zones are the connected domains (none: Cloudflare not connected).
	zones []string
	// failing maps a hostname to the problem its check reports; checks
	// counts the checks per hostname.
	failing map[string]*NameProblem
	checks  map[string]int
}

func (d *dnsFake) connectedLocked(host string) bool {
	for _, z := range d.zones {
		if host == z || strings.HasSuffix(host, "."+z) {
			return true
		}
	}
	return false
}
func (d *dnsFake) Connected(host string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.connectedLocked(host)
}
func (d *dnsFake) WildcardOnly(ctx context.Context, host string) (string, string, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.connectedLocked(host) {
		return "", "", false, nil
	}
	if _, own := d.records[host]; own {
		return "", "", false, nil
	}
	for p := host; strings.Contains(p, "."); {
		_, p, _ = strings.Cut(p, ".")
		if t, ok := d.records["*."+p]; ok {
			if t == ourTunnel {
				return "", "", false, nil
			}
			return "*." + p, t, true, nil
		}
	}
	return "", "", false, nil
}
func (d *dnsFake) Route(ctx context.Context, site, host string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.records[host]; ok {
		return errors.New("exists")
	}
	d.records[host] = ourTunnel
	d.calls = append(d.calls, "route "+host)
	return nil
}
func (d *dnsFake) Unroute(ctx context.Context, site, host string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.records[host] == ourTunnel {
		delete(d.records, host)
	}
	d.calls = append(d.calls, "unroute "+host)
	return nil
}
func (d *dnsFake) Check(ctx context.Context, host string) *NameProblem {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.checks == nil {
		d.checks = map[string]int{}
	}
	d.checks[host]++
	if p := d.failing[host]; p != nil {
		c := *p
		return &c
	}
	return nil
}
func (d *dnsFake) setFailing(host string, p *NameProblem) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failing == nil {
		d.failing = map[string]*NameProblem{}
	}
	if p == nil {
		delete(d.failing, host)
	} else {
		d.failing[host] = p
	}
}
func (d *dnsFake) checked(host string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.checks[host]
}
func (d *dnsFake) callsNow() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string{}, d.calls...)
}

func (d *dnsFake) ForeignTunnelRecord(ctx context.Context, host string) (string, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.records[host]
	if !ok || !strings.HasSuffix(t, ".cfargotunnel.com") || t == ourTunnel {
		return "", false, nil
	}
	return t, true, nil
}
func (d *dnsFake) Repoint(ctx context.Context, site, host, target string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.records[host] != target {
		return errors.New("changed")
	}
	d.records[host] = ourTunnel
	d.calls = append(d.calls, "repoint "+host)
	return nil
}
func (d *dnsFake) Restore(ctx context.Context, site, host, target string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.records[host] = target
	d.calls = append(d.calls, "restore "+host)
	return nil
}
func (d *dnsFake) SiteChanged(site string, domains []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, "changed "+site+" "+strings.Join(domains, ","))
}
func (d *dnsFake) record(host string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.records[host]
}

// ---- the test world ----

type importWorld struct {
	*env
	dk  *dkFake
	db  *dbFake
	dns *dnsFake
	tr  *bgTracker
	rd  *fakeRedis
}

func newImportWorld(t *testing.T, root string, dk *dkFake, db *dbFake, dns *dnsFake, mod func(*Options)) *importWorld {
	t.Helper()
	tr := &bgTracker{alive: map[string]int{}, crash: map[string]bool{}}
	w := &fakeRedis{taken: map[int]bool{}, used: 1 << 20}
	rt := &fakeRedisTools{dir: filepath.Join(t.TempDir(), "redis")}
	en := newEnvWith(t, root, func(o *Options) {
		o.BackgroundSettle = 300 * time.Millisecond
		o.Supervisor.ShimWait = 10 * time.Millisecond
		o.RedisTools, o.NewRedis = rt, w.newServer
		o.RedisPorts = [2]int{46380, 46479}
		o.RedisCheckPort = func(port int) error { return nil }
		o.Imports = ImportDeps{Docker: func() (ImportDocker, error) { return dk, nil }, Database: db, DNS: dns,
			PortWait: 300 * time.Millisecond, PortPoll: 30 * time.Millisecond, StopGrace: time.Second,
			CheckWait: 200 * time.Millisecond, CheckPoll: 20 * time.Millisecond}
		if mod != nil {
			mod(o)
		}
	})
	en.run.Decide = tr.decide
	db.e = en.e
	return &importWorld{env: en, dk: dk, db: db, dns: dns, tr: tr, rd: w}
}

func newWorlds(t *testing.T, o fixtureOpts, mod func(*Options)) (*importWorld, string) {
	dk := newDK()
	_, appDir := s9Fixture(t, dk, o)
	db := &dbFake{running: true, dbs: map[string]bool{}, restored: map[string]string{}}
	dns := &dnsFake{records: map[string]string{}}
	return newImportWorld(t, "", dk, db, dns, mod), appDir
}

func (w *importWorld) waitImport(id, state string) Import {
	w.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		i, err := w.e.GetImport(context.Background(), id)
		if err != nil {
			w.t.Fatal(err)
		}
		if i.State == state && !w.e.imp.busy(mustID(id)) {
			return i
		}
		if time.Now().After(deadline) {
			b, _ := json.MarshalIndent(i, "", " ")
			w.t.Fatalf("import %s: state %s, want %s:\n%s", id, i.State, state, b)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func mustID(s string) int64 { n, _ := parseID(s); return n }

func (w *importWorld) plan() DockerPlan {
	w.t.Helper()
	p, err := w.e.PlanImport(context.Background(), "s9")
	if err != nil {
		w.t.Fatal(err)
	}
	return p
}

func (w *importWorld) start(name string, ch ImportChoices) Import {
	w.t.Helper()
	p := w.plan()
	ch.Name = name
	i, err := w.e.StartImport(context.Background(), StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ch})
	if err != nil {
		w.t.Fatal(err)
	}
	return i
}

func stepStatus(i Import) map[string]string {
	out := map[string]string{}
	for _, s := range i.Steps {
		out[s.Name] = s.Status
	}
	return out
}

// noSecrets fails when any of the values appears in v's JSON.
func noSecrets(t *testing.T, what string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	for _, s := range []string{secretDBPassword, secretSession, "generated-db-pw", "from-compose"} {
		if strings.Contains(string(b), s) {
			t.Fatalf("%s holds a setting value or password (%s): %s", what, s, b)
		}
	}
}

func (w *importWorld) drainEvents() []Event {
	var out []Event
	for {
		select {
		case ev, ok := <-w.sub.C():
			if !ok {
				return out
			}
			out = append(out, ev)
		default:
			return out
		}
	}
}

// ---- tests ----

func TestImportFromDocker(t *testing.T) {
	w, appDir := newWorlds(t, fixtureOpts{}, nil)
	ctx := context.Background()

	st, err := w.e.DockerStatus(ctx)
	if err != nil || st.State != "running" || st.Overview == nil || len(st.Overview.Projects) != 1 || st.Overview.Projects[0].Project != "s9" ||
		st.Overview.Projects[0].Verdict != dockerimport.VerdictImportable {
		t.Fatalf("docker status %+v %v", st, err)
	}
	p := w.plan()
	if p.NameTaken || p.Import != nil || p.Plan.Web == nil || p.Plan.Web.Service != "app" || p.Plan.Release == nil || len(p.Plan.Background) != 1 ||
		p.Plan.Database == nil || p.Plan.Database.Verdict != dockerimport.DBOK || p.Plan.Redis == nil || len(p.Plan.Volumes) != 1 || !p.Plan.Volumes[0].Copy {
		b, _ := json.MarshalIndent(p.Plan, "", " ")
		t.Fatalf("plan:\n%s", b)
	}
	noSecrets(t, "the plan", p)

	// A wrong fingerprint is "changed since review"; nothing is made.
	if _, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: "v1:old", Choices: ImportChoices{Name: "s9"}}); code(err) != CodeDockerChanged {
		t.Fatalf("old fingerprint: %v", err)
	}
	if l, _ := w.e.ListImports(ctx); len(l) != 0 {
		t.Fatalf("records %+v", l)
	}

	i := w.start("s9", ImportChoices{})
	if i.State != ImportImporting || len(i.Steps) != len(importSteps) {
		t.Fatalf("started %+v", i)
	}
	if _, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "s9b"}}); code(err) != CodeInvalidState {
		t.Fatalf("second import of the project: %v", err)
	}
	i = w.waitImport(i.ID, ImportImported)
	for n, s := range stepStatus(i) {
		if s != "done" {
			t.Fatalf("step %s %s: %+v", n, s, i.Steps)
		}
	}
	if slices.Compare(i.Actions, []string{ActionSwitchOver, ActionRemove}) != 0 || i.Switch != nil {
		t.Fatalf("imported %+v", i)
	}

	// The site: source, commands, background process, release command; no
	// domains yet; running its first deploy (trigger import).
	s := w.waitState("s9", StateRunning)
	if s.Type != "nextjs" || s.Source.Path != appDir || len(s.Domains) != 0 ||
		s.Config.ReleaseCommand == nil || *s.Config.ReleaseCommand != "node migrate.js" || len(s.Config.BackgroundProcesses) != 1 ||
		s.Config.BackgroundProcesses[0].Name != "worker" || s.Config.BackgroundProcesses[0].Command != "node worker.js" ||
		s.LastDeploy == nil || s.LastDeploy.Trigger != "import" || s.LastDeploy.Status != "succeeded" {
		b, _ := json.MarshalIndent(s, "", " ")
		t.Fatalf("site:\n%s", b)
	}
	if s.Import == nil || s.Import.State != ImportImported || len(s.Import.Stops) != 4 {
		t.Fatalf("site import %+v", s.Import)
	}
	if s.Redis.State == RedisOff {
		t.Fatalf("redis %+v", s.Redis)
	}
	// Settings: kept values, NextServer's database, storage paths; dropped
	// and REDIS_URL (supplied by the site's Redis) not stored.
	vars, err := w.e.Variables(ctx, "s9")
	if err != nil {
		t.Fatal(err)
	}
	storage := w.l.SiteStorage("s9")
	want := map[string]string{"GREETING": "from-compose", "SESSION_SECRET": secretSession, "DATABASE_URL": w.db.url("s9"),
		"UPLOAD_DIR": filepath.Join(storage, "uploads", "images")}
	for k, v := range want {
		if vars[k] != v {
			t.Fatalf("%s = %q, want %q (all: %v)", k, vars[k], v, keysOf(vars))
		}
	}
	for _, k := range []string{"PORT", "NODE_ENV", "REDIS_URL"} {
		if _, ok := vars[k]; ok {
			t.Fatalf("%s was stored", k)
		}
	}
	// The database copy and the volume (the link left out and reported).
	if got := w.db.restoredOf("s9"); got != "PGDMP v1" {
		t.Fatalf("restored %q", got)
	}
	if b, err := os.ReadFile(filepath.Join(storage, "uploads", "images", "a.png")); err != nil || string(b) != "PNG1" {
		t.Fatalf("copied file %q %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(storage, "uploads", "latest")); err == nil {
		t.Fatal("a link was copied")
	}
	if len(i.Skipped) != 1 || !strings.Contains(i.Skipped[0], "uploads/latest") {
		t.Fatalf("skipped %v", i.Skipped)
	}
	if ents, _ := os.ReadDir(w.l.BackupStaging()); len(ents) != 0 {
		t.Fatalf("staging not empty: %v", ents)
	}
	// Nothing changed in Docker; the only command run was pg_dump.
	if ops := w.dk.opsNow(); slices.Compare(ops, []string{"exec s9-db-1 pg_dump"}) != 0 {
		t.Fatalf("docker ops %v", ops)
	}

	// No setting value or password in the record, the API objects or any
	// event.
	list, _ := w.e.ListImports(ctx)
	noSecrets(t, "imports", list)
	row, _ := w.st.GetImport(ctx, mustID(i.ID))
	noSecrets(t, "the stored record", row)
	sites, _ := w.e.ListSites(ctx)
	noSecrets(t, "sites", sites)
	for _, ev := range w.drainEvents() {
		noSecrets(t, "event "+string(ev.Kind), ev.Data())
	}

	// The plan now says the project is imported and the name is taken.
	p = w.plan()
	if !p.NameTaken || p.Import == nil || p.Import.ID != i.ID {
		t.Fatalf("plan after import %+v %+v", p.NameTaken, p.Import)
	}
	// Remove from imported: refused without the name; the site and its
	// database go; Docker untouched.
	if err := w.e.RemoveImport(ctx, i.ID, "nope"); code(err) != CodeInvalidInput {
		t.Fatalf("remove without confirm: %v", err)
	}
	w.dk.clearOps()
	if err := w.e.RemoveImport(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.e.GetSite(ctx, "s9"); code(err) != CodeNotFound {
		t.Fatalf("site after remove: %v", err)
	}
	if w.db.dbs["s9"] || len(w.dk.opsNow()) != 0 {
		t.Fatalf("database %v, docker %v", w.db.dbs, w.dk.opsNow())
	}
	if _, err := w.e.GetImport(ctx, i.ID); code(err) != CodeNotFound {
		t.Fatalf("record after remove: %v", err)
	}
}

func keysOf(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestImportChangedSinceReview(t *testing.T) {
	w, _ := newWorlds(t, fixtureOpts{}, nil)
	ctx := context.Background()
	p := w.plan()

	// The web container gets a new setting after the review: the request
	// is refused before anything is recorded.
	web := w.dk.byName("s9-app-1")
	w.dk.mu.Lock()
	web.Config.Env = append(web.Config.Env, "NEW_SETTING=x")
	w.dk.mu.Unlock()
	if _, err := w.e.StartImport(ctx, StartImportRequest{Project: "s9", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "s9"}}); code(err) != CodeDockerChanged {
		t.Fatalf("changed: %v", err)
	}

	// The same change between the review and the job's first step: the
	// job stops at "check" and creates nothing.
	w.dk.mu.Lock()
	web.Config.Env = web.Config.Env[:len(web.Config.Env)-1]
	w.dk.mu.Unlock()
	p = w.plan()
	planJSON, _ := json.Marshal(p.Plan)
	x := &importRec{plan: p.Plan, choices: ImportChoices{Name: "s9", Domains: []string{}}}
	x.row = store.Import{Project: "s9", Site: "s9", Plan: string(planJSON)}
	x.startJob("import", ImportImporting, importSteps, false)
	row, err := w.st.AddImport(ctx, x.encode())
	if err != nil {
		t.Fatal(err)
	}
	w.dk.mu.Lock()
	web.Config.Env = append(web.Config.Env, "NEW_SETTING=x")
	w.dk.mu.Unlock()
	w.e.runImport(ctx, row.ID)
	i, _ := w.e.GetImport(ctx, idStr(row.ID))
	if i.State != ImportFailed || i.Error == nil || i.Error.Code != ImportErrChanged || i.Error.Step != "check" ||
		!strings.Contains(i.Error.Message, "nothing was created") || slices.Compare(i.Actions, []string{ActionRemove}) != 0 {
		t.Fatalf("changed in the job: %+v %+v", i, i.Error)
	}
	if _, err := w.e.GetSite(ctx, "s9"); code(err) != CodeNotFound {
		t.Fatalf("a site was made: %v", err)
	}
	if err := w.e.RemoveImport(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	if len(w.db.dropped) != 0 || len(w.dk.opsNow()) != 0 {
		t.Fatalf("removed more than the record: %v %v", w.db.dropped, w.dk.opsNow())
	}
}

func TestImportFailsThenRetryAndRemove(t *testing.T) {
	w, appDir := newWorlds(t, fixtureOpts{}, nil)
	ctx := context.Background()

	// Fails mid-way: the restore is refused.
	w.db.restoreErr = errors.New("pg_restore exited with code 1")
	i := w.start("s9", ImportChoices{})
	i = w.waitImport(i.ID, ImportFailed)
	st := stepStatus(i)
	if i.Error == nil || i.Error.Step != "database" || st["site"] != "done" || st["database"] != "failed" || st["deploy"] != "pending" ||
		slices.Compare(i.Actions, []string{ActionRetry, ActionRemove}) != 0 {
		t.Fatalf("failed %+v %+v", i.Steps, i.Error)
	}
	if s, err := w.e.GetSite(ctx, "s9"); err != nil || s.Import == nil || s.Import.State != ImportFailed {
		t.Fatalf("half-made site %+v %v", s.Import, err)
	}
	// Try again with the fault still there: same step, same answer.
	if _, err := w.e.RetryImport(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportFailed)
	if i.Error.Step != "database" {
		t.Fatalf("retry %+v", i.Error)
	}
	// Remove this import: the site and its database go, Docker is not
	// touched.
	if err := w.e.RemoveImport(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.e.GetSite(ctx, "s9"); code(err) != CodeNotFound {
		t.Fatalf("site kept: %v", err)
	}
	if slices.Compare(w.db.dropped, []string{"s9"}) != 0 {
		t.Fatalf("dropped %v", w.db.dropped)
	}
	for _, op := range w.dk.opsNow() {
		if !strings.HasPrefix(op, "exec ") {
			t.Fatalf("docker changed: %v", w.dk.opsNow())
		}
	}

	// Again, with a build that fails: the deploy step fails; fixing the
	// code and Try again finishes the import without redoing earlier steps.
	w.db.restoreErr = nil
	broken := filepath.Join(appDir, "broken.txt")
	os.WriteFile(broken, []byte("x"), 0o644)
	w.waitSiteGone(t, "s9")
	i = w.start("s9", ImportChoices{})
	i = w.waitImport(i.ID, ImportFailed)
	if i.Error == nil || i.Error.Step != "deploy" || i.Error.Code != ImportErrDeploy || !strings.Contains(i.Error.Message, "Deploy #1 failed") {
		t.Fatalf("deploy failure %+v", i.Error)
	}
	os.Remove(broken)
	dumps := countOps(w.dk.opsNow(), "pg_dump")
	if _, err := w.e.RetryImport(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportImported)
	if countOps(w.dk.opsNow(), "pg_dump") != dumps {
		t.Fatal("Try again copied the database again")
	}
	w.waitState("s9", StateRunning)

	// Every deploy of the import names it, the failed one included (SPEC
	// 25: the deploy page's import strip); a deploy of the user's own
	// doesn't.
	deps, _, err := w.e.ListDeploys(ctx, "s9", 10, 0)
	if err != nil || len(deps) != 2 {
		t.Fatalf("deploys %d %v", len(deps), err)
	}
	for _, d := range deps {
		if d.Trigger != "import" || d.ImportID == nil || *d.ImportID != i.ID {
			t.Fatalf("deploy #%d %s importId %v, want %s", d.Number, d.Trigger, d.ImportID, i.ID)
		}
	}
	if deps[1].Status != "failed" || deps[1].Error == nil {
		t.Fatalf("first deploy %+v", deps[1])
	}
	_, md, err := w.e.DeploySite(ctx, "s9")
	if err != nil {
		t.Fatal(err)
	}
	if md.ImportID != nil {
		t.Fatalf("manual deploy importId %v", *md.ImportID)
	}
	if id, ok := parseID(md.ID); ok {
		if ch := w.e.dep.Done(id); ch != nil {
			<-ch
		}
	}
}

func (w *importWorld) waitSiteGone(t *testing.T, name string) {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(w.l.SiteDir(name)); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func countOps(ops []string, sub string) int {
	n := 0
	for _, o := range ops {
		if strings.Contains(o, sub) {
			n++
		}
	}
	return n
}

func TestSwitchOverAndBack(t *testing.T) {
	w, _ := newWorlds(t, fixtureOpts{}, nil)
	ctx := context.Background()
	w.dns.records["s9.example.test"] = "1111-old-tunnel.cfargotunnel.com"
	i := w.start("s9", ImportChoices{})
	i = w.waitImport(i.ID, ImportImported)
	w.waitState("s9", StateRunning)
	if slices.Compare(i.Choices.Domains, []string{"s9.example.test", "www.s9.example.test"}) != 0 {
		t.Fatalf("domains %v", i.Choices.Domains)
	}

	// Data written in Docker meanwhile is copied again at the switch.
	w.dk.mu.Lock()
	db := w.dk.findLocked("s9-db-1")
	w.dk.dumps[db.ID] = "PGDMP v2"
	web := w.dk.findLocked("s9-app-1")
	w.dk.archive[web.ID+":/app/uploads"][2].body = "PNG2"
	w.dk.mu.Unlock()
	w.dk.clearOps()

	if _, err := w.e.SwitchOver(ctx, i.ID, "wrong"); code(err) != CodeInvalidInput {
		t.Fatalf("confirm: %v", err)
	}
	if _, err := w.e.SwitchBack(ctx, i.ID); code(err) != CodeInvalidState {
		t.Fatalf("switch back before switching: %v", err)
	}
	if _, err := w.e.SwitchOver(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportSwitched)
	want := []string{"stop s9-app-1", "stop s9-worker-1", "exec s9-db-1 pg_dump", "stop s9-db-1", "stop s9-cache-1",
		"policy s9-app-1 no", "policy s9-worker-1 no", "policy s9-db-1 no", "policy s9-cache-1 no"}
	if ops := w.dk.opsNow(); slices.Compare(ops, want) != 0 {
		t.Fatalf("switch over ops:\n%v\nwant\n%v", ops, want)
	}
	pol := map[string]string{}
	for _, c := range i.Switch.Containers {
		pol[c.Name] = c.RestartPolicy
		if !c.Stopped || !c.PolicyChanged || !c.WasRunning {
			t.Fatalf("container %+v", c)
		}
	}
	if pol["s9-app-1"] != "unless-stopped" || pol["s9-worker-1"] != "always" || pol["s9-db-1"] != "unless-stopped" || len(pol) != 4 {
		t.Fatalf("recorded policies %v", pol)
	}
	if st := stepStatus(i); st["port"] != "skipped" || st["database"] != "done" || st["volumes"] != "done" {
		t.Fatalf("steps %v", st)
	}
	if got := w.db.restoredOf("s9"); got != "PGDMP v2" {
		t.Fatalf("database not copied again: %q", got)
	}
	storage := w.l.SiteStorage("s9")
	if b, _ := os.ReadFile(filepath.Join(storage, "uploads", "images", "a.png")); string(b) != "PNG2" {
		t.Fatalf("files not copied again: %q", b)
	}
	if len(i.Previous) != 1 {
		t.Fatalf("previous %v", i.Previous)
	}
	if b, _ := os.ReadFile(filepath.Join(i.Previous[0], "images", "a.png")); string(b) != "PNG1" {
		t.Fatalf("previous files %q", b)
	}
	// Domains attached; the one on another tunnel moved, the other has a hint.
	s := w.waitState("s9", StateRunning)
	if slices.Compare(s.Domains, []string{"s9.example.test", "www.s9.example.test"}) != 0 {
		t.Fatalf("site domains %v", s.Domains)
	}
	if w.dns.record("s9.example.test") != ourTunnel || len(i.Switch.DNS) != 1 || i.Switch.DNS[0].OriginalTarget != "1111-old-tunnel.cfargotunnel.com" ||
		len(i.Switch.Hints) != 1 || !strings.Contains(i.Switch.Hints[0], "www.s9.example.test") {
		t.Fatalf("dns %+v hints %v", i.Switch.DNS, i.Switch.Hints)
	}
	if slices.Compare(i.Actions, []string{ActionSwitchBack, ActionDone}) != 0 {
		t.Fatalf("actions %v", i.Actions)
	}

	// Switch back: DNS and domains, policies, then the containers (data
	// first). The site and its data stay.
	w.dk.clearOps()
	if _, err := w.e.SwitchBack(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportImported)
	want = []string{"policy s9-app-1 unless-stopped", "policy s9-worker-1 always", "policy s9-db-1 unless-stopped", "policy s9-cache-1 unless-stopped",
		"start s9-db-1", "start s9-cache-1", "start s9-worker-1", "start s9-app-1"}
	if ops := w.dk.opsNow(); slices.Compare(ops, want) != 0 {
		t.Fatalf("switch back ops:\n%v\nwant\n%v", ops, want)
	}
	for _, n := range []string{"s9-app-1", "s9-worker-1", "s9-db-1", "s9-cache-1"} {
		if !w.dk.running(n) {
			t.Fatalf("%s not running", n)
		}
	}
	if w.dk.policy("s9-worker-1") != "always" || w.dns.record("s9.example.test") != "1111-old-tunnel.cfargotunnel.com" || i.Switch != nil {
		t.Fatalf("not restored: %s %s %+v", w.dk.policy("s9-worker-1"), w.dns.record("s9.example.test"), i.Switch)
	}
	s, _ = w.e.GetSite(ctx, "s9")
	if len(s.Domains) != 0 || !w.db.dbs["s9"] || s.State != StateRunning {
		t.Fatalf("site after switch back: %v %v %s", s.Domains, w.db.dbs, s.State)
	}
	if err := w.e.DoneWithDocker(ctx, i.ID); code(err) != CodeInvalidState {
		t.Fatalf("done before switching: %v", err)
	}

	// Switch over again, then Done with Docker forgets the record only.
	if _, err := w.e.SwitchOver(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	w.waitImport(i.ID, ImportSwitched)
	w.dk.clearOps()
	if err := w.e.DoneWithDocker(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.e.GetImport(ctx, i.ID); code(err) != CodeNotFound {
		t.Fatalf("record kept: %v", err)
	}
	s, _ = w.e.GetSite(ctx, "s9")
	if s.Import != nil || len(w.dk.opsNow()) != 0 || w.dk.running("s9-app-1") || w.dk.policy("s9-app-1") != "no" {
		t.Fatalf("done changed something: %+v %v", s.Import, w.dk.opsNow())
	}
	for _, ev := range w.drainEvents() {
		noSecrets(t, "event "+string(ev.Kind), ev.Data())
	}
}

func TestSwitchOverSharedDatabaseAndBusyPort(t *testing.T) {
	// The sites port is held by "Docker" until the test lets it go.
	hold, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	port := hold.Addr().(*net.TCPAddr).Port
	w, _ := newWorlds(t, fixtureOpts{webPort: strconv.Itoa(port), sharedDB: true}, func(o *Options) { o.ProxyPort = port })
	ctx := context.Background()
	if w.e.Proxy().Listening {
		t.Fatal("the proxy got the held port")
	}
	p := w.plan()
	if !p.Plan.Database.Shared || len(p.Plan.Stop) != 3 {
		t.Fatalf("shared database: %+v stop %+v", p.Plan.Database, p.Plan.Stop)
	}
	i := w.start("s9", ImportChoices{Domains: []string{}})
	i = w.waitImport(i.ID, ImportImported)
	w.dk.clearOps()
	if _, err := w.e.SwitchOver(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportPortBusy)
	if i.Error == nil || i.Error.Code != ImportErrPortBusy || i.Error.Step != "port" || !strings.Contains(i.Error.Message, strconv.Itoa(port)) ||
		slices.Compare(i.Actions, []string{ActionRetry, ActionSwitchBack}) != 0 {
		t.Fatalf("port busy %+v %+v", i.Error, i.Actions)
	}
	ops := w.dk.opsNow()
	if countOps(ops, "s9-db-1") != 1 || !w.dk.running("s9-db-1") || w.dk.policy("s9-db-1") != "unless-stopped" {
		t.Fatalf("the shared database was touched: %v", ops)
	}
	// Docker lets go of the port: Try again resumes at the port step.
	hold.Close()
	if _, err := w.e.RetryImport(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportSwitched)
	if after := w.dk.opsNow(); len(after) != len(ops) {
		t.Fatalf("Try again redid steps: %v", after[len(ops):])
	}
	if pr := w.e.Proxy(); !pr.Listening || pr.Port != port {
		t.Fatalf("proxy %+v", pr)
	}
	// Switch back refuses to start a container that needs NextServer's port.
	if _, err := w.e.SwitchBack(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	i = w.waitImport(i.ID, ImportSwitchBackFailed)
	if i.Error == nil || i.Error.Step != "start" || !strings.Contains(i.Error.Message, "s9-app-1 needs port") {
		t.Fatalf("switch back %+v", i.Error)
	}
	if w.dk.policy("s9-app-1") != "unless-stopped" || w.dk.running("s9-app-1") {
		t.Fatal("policies were not restored before the start step, or the app started")
	}
}

func TestSwitchInterruptedThenResumedAndReversed(t *testing.T) {
	dk := newDK()
	s9Fixture(t, dk, fixtureOpts{})
	db := &dbFake{running: true, dbs: map[string]bool{}, restored: map[string]string{}}
	dns := &dnsFake{records: map[string]string{}}
	root := t.TempDir()
	w := newImportWorld(t, root, dk, db, dns, nil)
	ctx := context.Background()
	i := w.start("s9", ImportChoices{})
	w.waitImport(i.ID, ImportImported)

	// The service stops while the worker container is being stopped.
	gate := make(chan struct{})
	dk.mu.Lock()
	dk.gate["stop s9-worker-1"] = gate
	dk.mu.Unlock()
	if _, err := w.e.SwitchOver(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	<-dk.gateHit
	w.close()
	dk.mu.Lock()
	delete(dk.gate, "stop s9-worker-1")
	dk.mu.Unlock()

	// The next start shows it as interrupted at its step; nothing runs.
	w2 := newImportWorld(t, root, dk, db, dns, nil)
	i, _ = w2.e.GetImport(ctx, i.ID)
	if i.State != ImportSwitchFailed || i.Error == nil || i.Error.Code != ImportErrInterrupted || i.Error.Step != "stop_app" ||
		slices.Compare(i.Actions, []string{ActionRetry, ActionSwitchBack}) != 0 {
		t.Fatalf("after restart %+v %+v", i.State, i.Error)
	}
	if ops := dk.opsNow(); slices.Compare(ops[len(ops)-1:], []string{"stop s9-app-1"}) != 0 || !dk.running("s9-worker-1") {
		t.Fatalf("ops %v", ops)
	}
	// Resume.
	if _, err := w2.e.RetryImport(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	i = w2.waitImport(i.ID, ImportSwitched)
	if dk.policy("s9-app-1") != "no" || dk.policy("s9-worker-1") != "no" {
		t.Fatal("policies not set")
	}
	var app ImportContainer
	for _, c := range i.Switch.Containers {
		if c.Name == "s9-app-1" {
			app = c
		}
	}
	if app.RestartPolicy != "unless-stopped" || !app.WasRunning {
		t.Fatalf("the first record was lost: %+v", app)
	}

	// Switch back is interrupted while starting the app; after a restart
	// it is reversed with Switch over.
	gate = make(chan struct{})
	dk.mu.Lock()
	dk.gate["start s9-app-1"] = gate
	dk.mu.Unlock()
	if _, err := w2.e.SwitchBack(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	<-dk.gateHit
	w2.close()
	dk.mu.Lock()
	delete(dk.gate, "start s9-app-1")
	dk.mu.Unlock()
	w3 := newImportWorld(t, root, dk, db, dns, nil)
	i, _ = w3.e.GetImport(ctx, i.ID)
	if i.State != ImportSwitchBackFailed || i.Error == nil || i.Error.Code != ImportErrInterrupted || i.Error.Step != "start" ||
		slices.Compare(i.Actions, []string{ActionRetry, ActionSwitchOver}) != 0 {
		t.Fatalf("after second restart %+v %+v", i.State, i.Error)
	}
	if !dk.running("s9-db-1") || dk.running("s9-app-1") || dk.policy("s9-app-1") != "unless-stopped" {
		t.Fatal("unexpected Docker state after the interrupted switch back")
	}
	if _, err := w3.e.SwitchOver(ctx, i.ID, "s9"); err != nil {
		t.Fatal(err)
	}
	i = w3.waitImport(i.ID, ImportSwitched)
	for _, n := range []string{"s9-app-1", "s9-worker-1", "s9-db-1", "s9-cache-1"} {
		if dk.running(n) || dk.policy(n) != "no" {
			t.Fatalf("%s running=%v policy=%s", n, dk.running(n), dk.policy(n))
		}
	}
	for _, c := range i.Switch.Containers {
		if c.Name == "s9-worker-1" && c.RestartPolicy != "always" {
			t.Fatalf("worker's policy record %+v", c)
		}
	}
	// And all the way back.
	if _, err := w3.e.SwitchBack(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	w3.waitImport(i.ID, ImportImported)
	if dk.policy("s9-worker-1") != "always" || !dk.running("s9-app-1") {
		t.Fatal("not switched back")
	}
}

func TestDockerNotRunning(t *testing.T) {
	w, _ := newWorlds(t, fixtureOpts{}, nil)
	w.dk.down = true
	st, err := w.e.DockerStatus(context.Background())
	if err != nil || st.State != "not_running" || st.Message == nil || !strings.Contains(*st.Message, "Docker isn't running") || st.Overview != nil {
		t.Fatalf("status %+v %v", st, err)
	}
	if _, err := w.e.PlanImport(context.Background(), "s9"); code(err) != CodeDocker {
		t.Fatalf("plan: %v", err)
	}
}

func TestExtractTarSafety(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "dest")
	os.MkdirAll(dest, 0o755)
	files := []tarFile{
		{name: "uploads/", typ: tar.TypeDir},
		{name: "uploads/ok.txt", typ: tar.TypeReg, body: "ok"},
		{name: "uploads/sub/deep.txt", typ: tar.TypeReg, body: "deep"},
		{name: "/etc/passwd", typ: tar.TypeReg, body: "abs"},
		{name: "uploads/../../evil.txt", typ: tar.TypeReg, body: "evil"},
		{name: "../evil2.txt", typ: tar.TypeReg, body: "evil"},
		{name: "C:/evil3.txt", typ: tar.TypeReg, body: "evil"},
		{name: "uploads/link", typ: tar.TypeSymlink, link: "/etc"},
		{name: "uploads/hard", typ: tar.TypeLink, link: "uploads/ok.txt"},
		{name: "uploads/dev", typ: tar.TypeChar},
		{name: "uploads/fifo", typ: tar.TypeFifo},
		{name: "uploads/bad:name.txt", typ: tar.TypeReg, body: "x"},
		{name: "uploads/CON.txt", typ: tar.TypeReg, body: "x"},
	}
	skipped, err := extractTar(bytes.NewReader(makeTar(files)), dest, true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(got)
	if slices.Compare(got, []string{"dest/ok.txt", "dest/sub/deep.txt"}) != 0 {
		t.Fatalf("written %v", got)
	}
	want := []string{"/etc/passwd", "uploads/../../evil.txt", "../evil2.txt", "C:/evil3.txt", "uploads/link", "uploads/hard", "uploads/dev",
		"uploads/fifo", "uploads/bad:name.txt", "uploads/CON.txt"}
	if slices.Compare(skipped, want) != 0 {
		t.Fatalf("skipped %v", skipped)
	}
}

func TestImportSplitDatabaseSettings(t *testing.T) {
	cases := []struct {
		name  string
		dbEnv []string
		want  map[string]string // "" = not stored
	}{
		{"separate settings", []string{"DB_HOST=db", "DB_PORT=5432", "DB_USER=app", "DB_PASSWORD=" + secretDBPassword, "DB_NAME=s9app"},
			map[string]string{"DB_HOST": "127.0.0.1", "DB_PORT": "5433", "DB_USER": "s9", "DB_PASSWORD": "generated-db-pw", "DB_NAME": "s9",
				"DATABASE_URL": "postgres://s9:generated-db-pw@localhost:5433/s9"}},
		{"pg family with host and port", []string{"PGHOST=db:5432", "PGUSER=app", "PGPASSWORD=" + secretDBPassword, "PGDATABASE=s9app"},
			map[string]string{"PGHOST": "127.0.0.1:5433", "PGUSER": "s9", "PGPASSWORD": "generated-db-pw", "PGDATABASE": "s9"}},
		{"url and a separate password", []string{"DATABASE_URL=postgres://app:" + secretDBPassword + "@db:5432/s9app", "DB_PASSWORD=" + secretDBPassword},
			map[string]string{"DATABASE_URL": "postgres://s9:generated-db-pw@localhost:5433/s9", "DB_PASSWORD": "generated-db-pw",
				"NEXTSERVER_DATABASE_URL": ""}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, _ := newWorlds(t, fixtureOpts{dbEnv: c.dbEnv}, nil)
			ctx := context.Background()
			p := w.plan()
			if p.Plan.Database == nil || p.Plan.Database.Verdict != dockerimport.DBOK {
				t.Fatalf("database %+v", p.Plan.Database)
			}
			i := w.start("s9", ImportChoices{})
			i = w.waitImport(i.ID, ImportImported)
			vars, err := w.e.Variables(ctx, "s9")
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range c.want {
				if got, ok := vars[k]; (v == "" && ok) || (v != "" && got != v) {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
			for k, v := range vars {
				if strings.Contains(v, secretDBPassword) {
					t.Errorf("%s still holds the Docker password", k)
				}
			}
			if got := w.db.restoredOf("s9"); got != "PGDMP v1" {
				t.Fatalf("restored %q", got)
			}
			list, _ := w.e.ListImports(ctx)
			noSecrets(t, "imports", list)
			row, _ := w.st.GetImport(ctx, mustID(i.ID))
			noSecrets(t, "the stored record", row)
			sites, _ := w.e.ListSites(ctx)
			noSecrets(t, "sites", sites)
			for _, ev := range w.drainEvents() {
				noSecrets(t, "event "+string(ev.Kind), ev.Data())
			}
		})
	}
}

// A project that pins no Node version is imported on the major version of
// its Dockerfile's node image.
func TestImportNodeVersionFromDockerfile(t *testing.T) {
	w, appDir := newWorlds(t, fixtureOpts{}, nil)
	if err := os.Remove(filepath.Join(appDir, ".nvmrc")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, appDir, map[string]string{"Dockerfile": "FROM node:22-alpine AS deps\nRUN pnpm install\nFROM deps\nCMD [\"pnpm\", \"start\"]\n"})
	p := w.plan()
	if d := p.Plan.Detect; d == nil || d.NodeVersion != "22" || d.NodeVersionFrom != dockerimport.NodeFromDockerfile ||
		d.Dockerfile != filepath.Join(appDir, "Dockerfile") {
		t.Fatalf("detect %+v", p.Plan.Detect)
	}
	i := w.start("s9", ImportChoices{})
	i = w.waitImport(i.ID, ImportImported)
	s, err := w.e.GetSite(context.Background(), "s9")
	if err != nil {
		t.Fatal(err)
	}
	if s.Config.NodeVersion == nil || *s.Config.NodeVersion != "22" {
		t.Fatalf("node version %v", s.Config.NodeVersion)
	}
	// The deploy step names its deploy, so the progress can show it.
	for _, st := range i.Steps {
		if (st.Name == "deploy") != (st.DeployID != nil) {
			t.Fatalf("step %s deployId %v", st.Name, st.DeployID)
		}
		if st.DeployID != nil {
			d, err := w.e.GetDeploy(context.Background(), "s9", *st.DeployID)
			if err != nil || d.Trigger != "import" || d.Status != "succeeded" {
				t.Fatalf("deploy %+v %v", d, err)
			}
		}
	}
}

// TestImportSecretsFileVolume: a secrets file in a named volume (read-only
// on web, read-write on migrate) is copied into the storage folder and the
// setting points at it.
func TestImportSecretsFileVolume(t *testing.T) {
	w, _ := newWorlds(t, fixtureOpts{secrets: true}, nil)
	ctx := context.Background()
	p := w.plan()
	for _, st := range p.Plan.Settings {
		if st.Name == "APP_SECRETS_FILE" && (st.Decision != dockerimport.DecisionReplaced || st.Volume != "s9_app-secrets") {
			t.Fatalf("APP_SECRETS_FILE %+v", st)
		}
	}
	i := w.start("s9", ImportChoices{})
	w.waitImport(i.ID, ImportImported)
	vars, err := w.e.Variables(ctx, "s9")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(w.l.SiteStorage("s9"), "app-secrets", "app-secrets.json")
	if vars["APP_SECRETS_FILE"] != want {
		t.Fatalf("APP_SECRETS_FILE = %q, want %q", vars["APP_SECRETS_FILE"], want)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != `{"k":"v"}` {
		t.Fatalf("secrets file %q %v", b, err)
	}
}
