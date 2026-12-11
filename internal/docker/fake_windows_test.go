//go:build windows

package docker

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
)

// A fake Docker engine on a message-mode named pipe (Docker's own listener is
// winio with MessageMode: true), serving only the endpoints this package may
// use. Anything else is recorded as unexpected and fails the test, so a
// delete, create, kill or network call cannot slip in unnoticed.

var (
	webID     = strings.Repeat("3f9a1c2b", 8)
	dbID      = strings.Repeat("7d4e0b91", 8)
	migrateID = strings.Repeat("c0ffee12", 8)
	// A container whose *name* looks like another container's ID prefix.
	trickID = strings.Repeat("0badf00d", 8)
)

var pipeSeq atomic.Int64

func testPipeName(kind string) string {
	return fmt.Sprintf(`\\.\pipe\nextserver-docker-test-%s-%d-%d`, kind, os.Getpid(), pipeSeq.Add(1))
}

type fakeContainer struct {
	tmpl    string
	running bool
	policy  RestartPolicy
}

type fakeExec struct {
	body      map[string]any
	container string
	exit      int
	polls     int
}

type request struct {
	Method, Path, Query, Version string
	Body                         string
}

type fakeEngine struct {
	t          *testing.T
	pipe       string
	apiVersion string
	minAPI     string

	mu         sync.Mutex
	containers map[string]*fakeContainer
	reqs       []request
	unexpected []string
	override   map[string]http.HandlerFunc
	execs      map[string]*fakeExec
	// execHook writes an exec's output; it returns the exit code.
	execHook func(argv []string, fw *frameWriter) int

	payload  []byte // pg_dump's stdout
	bigFile  []byte // a file in the archived volume
	done     chan struct{}
	mux      *http.ServeMux
	srv      *http.Server
	listener interface{ Close() error }
}

func newFake(t *testing.T) *fakeEngine {
	t.Helper()
	f := &fakeEngine{
		t: t, pipe: testPipeName("engine"), apiVersion: "1.54", minAPI: "1.24",
		containers: map[string]*fakeContainer{
			webID:     {tmpl: webInspect, running: true, policy: RestartPolicy{Name: "unless-stopped"}},
			dbID:      {tmpl: dbInspect, running: true, policy: RestartPolicy{Name: "unless-stopped"}},
			migrateID: {tmpl: migrateInspect, running: false, policy: RestartPolicy{Name: "no"}},
			trickID:   {tmpl: trickInspect, running: true, policy: RestartPolicy{Name: "no"}},
		},
		override: map[string]http.HandlerFunc{},
		execs:    map[string]*fakeExec{},
		done:     make(chan struct{}),
	}
	f.payload = make([]byte, 5<<20+12345)
	rand.Read(f.payload)
	copy(f.payload, "PGDMP")
	f.bigFile = make([]byte, 2<<20+77)
	rand.Read(f.bigFile)

	l, err := winio.ListenPipe(f.pipe, &winio.PipeConfig{MessageMode: true, InputBufferSize: 65536, OutputBufferSize: 65536})
	if err != nil {
		t.Fatal(err)
	}
	f.listener = l
	f.routes()
	f.srv = &http.Server{Handler: f}
	go f.srv.Serve(l)
	t.Cleanup(func() {
		f.close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, u := range f.unexpected {
			t.Errorf("fake engine got an unexpected request: %s", u)
		}
	})
	return f
}

// close stops the fake (the pipe disappears, as when Docker quits).
func (f *fakeEngine) close() {
	select {
	case <-f.done:
	default:
		close(f.done)
	}
	f.srv.Close()
	f.listener.Close()
}

var versionPrefix = regexp.MustCompile(`^/v(\d+\.\d+)(/|$)`)

func (f *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, ver := r.URL.Path, ""
	if m := versionPrefix.FindStringSubmatch(p); m != nil {
		ver = m[1]
		p = "/" + strings.TrimPrefix(p[len(m[0]):], "/")
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	f.mu.Lock()
	f.reqs = append(f.reqs, request{Method: r.Method, Path: p, Query: r.URL.RawQuery, Version: ver, Body: string(body)})
	ov := f.override[r.Method+" "+p]
	f.mu.Unlock()
	if ov != nil {
		ov(w, r)
		return
	}
	r.URL.Path, r.URL.RawPath = p, ""
	f.mux.ServeHTTP(w, r)
}

// state is a copy of a container's state.
func (f *fakeEngine) state(id string) fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.containers[id]
}

func (f *fakeEngine) requests() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]request(nil), f.reqs...)
}

func (f *fakeEngine) count(method, prefix string) int {
	n := 0
	for _, r := range f.requests() {
		if r.Method == method && strings.HasPrefix(r.Path, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeEngine) posts() []request {
	var out []request
	for _, r := range f.requests() {
		if r.Method != http.MethodGet {
			out = append(out, r)
		}
	}
	return out
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, "{\"message\":%q}\n", msg)
}

// resolve finds a container as Docker does: full ID, then name, then a
// unique ID prefix.
func (f *fakeEngine) resolve(ref string) (string, *fakeContainer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.containers[ref]; ok {
		return ref, c
	}
	for id, c := range f.containers {
		var v struct{ Name string }
		json.Unmarshal([]byte(c.tmpl), &v)
		if strings.TrimPrefix(v.Name, "/") == ref {
			return id, c
		}
	}
	for id, c := range f.containers {
		if len(ref) >= 12 && strings.HasPrefix(id, ref) {
			return id, c
		}
	}
	return "", nil
}

func (f *fakeEngine) render(c *fakeContainer) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var m map[string]any
	if err := json.Unmarshal([]byte(c.tmpl), &m); err != nil {
		panic(err)
	}
	st := map[string]any{"Status": "exited", "Running": false, "Paused": false, "Restarting": false, "Dead": false,
		"ExitCode": 0, "Error": "", "StartedAt": "2026-11-10T09:12:45.5Z", "FinishedAt": "2026-11-15T08:00:01.2Z"}
	if c.running {
		st["Status"], st["Running"], st["FinishedAt"] = "running", true, "0001-01-01T00:00:00Z"
	}
	m["State"] = st
	m["HostConfig"].(map[string]any)["RestartPolicy"] = map[string]any{"Name": c.policy.Name, "MaximumRetryCount": c.policy.MaximumRetryCount}
	return m
}

func (f *fakeEngine) routes() {
	mux := http.NewServeMux()
	f.mux = mux
	mux.HandleFunc("GET /_ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", f.apiVersion)
		io.WriteString(w, "OK")
	})
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"Platform":{"Name":"Docker Desktop 4.75.0 (211234)"},"Version":"29.5.2","ApiVersion":%q,"MinAPIVersion":%q,"GitCommit":"1a2b3c4","GoVersion":"go1.25.4","Os":"linux","Arch":"amd64","KernelVersion":"6.6.87.2-microsoft-standard-WSL2"}`, f.apiVersion, f.minAPI)
	})
	mux.HandleFunc("GET /info", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"ID":"b1c2","Containers":4,"ContainersRunning":3,"ContainersPaused":0,"ContainersStopped":1,"Images":9,"Name":"docker-desktop","ServerVersion":"29.5.2","OperatingSystem":"Docker Desktop","OSType":"linux","Architecture":"x86_64","NCPU":8,"MemTotal":16624480256,"DockerRootDir":"/var/lib/docker"}`)
	})
	mux.HandleFunc("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		var list []json.RawMessage
		json.Unmarshal([]byte(containerList), &list)
		all := r.URL.Query().Get("all") == "1"
		var out []json.RawMessage
		for _, raw := range list {
			var c struct{ State string }
			json.Unmarshal(raw, &c)
			if all || c.State == "running" {
				out = append(out, raw)
			}
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /containers/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		id, c := f.resolve(r.PathValue("id"))
		if c == nil {
			jsonError(w, 404, "No such container: "+r.PathValue("id"))
			return
		}
		m := f.render(c)
		m["Id"] = id
		json.NewEncoder(w).Encode(m)
	})
	mux.HandleFunc("GET /images/{ref...}", func(w http.ResponseWriter, r *http.Request) {
		ref, ok := strings.CutSuffix(r.PathValue("ref"), "/json")
		if !ok {
			f.unexpectedReq(w, r)
			return
		}
		switch ref {
		case "postgres:16", "sha256:" + strings.Repeat("ab", 32):
			io.WriteString(w, pgImage)
		default:
			jsonError(w, 404, "No such image: "+ref)
		}
	})
	mux.HandleFunc("GET /system/df", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("type") != "volume" {
			f.unexpectedReq(w, r)
			return
		}
		io.WriteString(w, dfVolumes)
	})
	mux.HandleFunc("POST /containers/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		id, c := f.resolve(r.PathValue("id"))
		if c == nil {
			jsonError(w, 404, "No such container: "+r.PathValue("id"))
			return
		}
		if !c.running {
			jsonError(w, 409, "container "+id+" is not running")
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonError(w, 400, err.Error())
			return
		}
		f.mu.Lock()
		eid := fmt.Sprintf("%064x", len(f.execs)+1)
		f.execs[eid] = &fakeExec{body: body, container: id}
		f.mu.Unlock()
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"Id":%q}`, eid)
	})
	mux.HandleFunc("POST /exec/{id}/start", f.execStart)
	mux.HandleFunc("GET /exec/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		e := f.execs[r.PathValue("id")]
		if e == nil {
			f.mu.Unlock()
			jsonError(w, 404, "No such exec instance: "+r.PathValue("id"))
			return
		}
		e.polls++
		running := e.polls == 1 // the engine can lag behind the end of the stream
		exit := e.exit
		f.mu.Unlock()
		fmt.Fprintf(w, `{"ID":%q,"Running":%v,"ExitCode":%d,"ProcessConfig":{"tty":false}}`, r.PathValue("id"), running, exit)
	})
	mutate := func(fn func(w http.ResponseWriter, r *http.Request, c *fakeContainer)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			c := f.containers[r.PathValue("id")] // mutations must name the full ID
			f.mu.Unlock()
			if c == nil {
				jsonError(w, 404, "No such container: "+r.PathValue("id"))
				return
			}
			fn(w, r, c)
		}
	}
	mux.HandleFunc("POST /containers/{id}/stop", mutate(func(w http.ResponseWriter, r *http.Request, c *fakeContainer) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !c.running {
			w.WriteHeader(304)
			return
		}
		c.running = false
		w.WriteHeader(204)
	}))
	mux.HandleFunc("POST /containers/{id}/start", mutate(func(w http.ResponseWriter, r *http.Request, c *fakeContainer) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if c.running {
			w.WriteHeader(304)
			return
		}
		c.running = true
		w.WriteHeader(204)
	}))
	mux.HandleFunc("POST /containers/{id}/update", mutate(func(w http.ResponseWriter, r *http.Request, c *fakeContainer) {
		var body map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&body)
		var p RestartPolicy
		if len(body) != 1 || json.Unmarshal(body["RestartPolicy"], &p) != nil {
			jsonError(w, 400, "unexpected update body")
			return
		}
		f.mu.Lock()
		c.policy = p
		f.mu.Unlock()
		io.WriteString(w, `{"Warnings":null}`)
	}))
	mux.HandleFunc("GET /containers/{id}/archive", f.archive)
	mux.HandleFunc("/", f.unexpectedReq)
}

func (f *fakeEngine) unexpectedReq(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.unexpected = append(f.unexpected, r.Method+" "+r.URL.String())
	f.mu.Unlock()
	jsonError(w, 404, "page not found")
}

// frameWriter writes Docker's multiplexed frames.
type frameWriter struct {
	w    io.Writer
	done <-chan struct{}
}

func (fw *frameWriter) frame(stream byte, p []byte) {
	var h [8]byte
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(p)))
	fw.w.Write(h[:])
	fw.w.Write(p)
}

func (fw *frameWriter) stdout(p []byte) {
	for off := 0; off < len(p); off += 32 << 10 {
		fw.frame(1, p[off:min(off+32<<10, len(p))])
	}
}

// hang blocks until the fake is closed or 10 s pass.
func (fw *frameWriter) hang() {
	select {
	case <-fw.done:
	case <-time.After(10 * time.Second):
	}
}

func (f *fakeEngine) execStart(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	e := f.execs[r.PathValue("id")]
	hook := f.execHook
	f.mu.Unlock()
	if e == nil {
		jsonError(w, 404, "No such exec instance: "+r.PathValue("id"))
		return
	}
	if r.Header.Get("Upgrade") != "tcp" || !strings.EqualFold(r.Header.Get("Connection"), "Upgrade") {
		jsonError(w, 400, "exec start without Upgrade: tcp")
		return
	}
	conn, brw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	fmt.Fprint(brw, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	brw.Flush()
	var argv []string
	for _, a := range e.body["Cmd"].([]any) {
		argv = append(argv, a.(string))
	}
	fw := &frameWriter{w: conn, done: f.done}
	exit := 0
	if hook != nil {
		exit = hook(argv, fw)
	} else {
		switch argv[0] {
		case "pg_dump":
			fw.frame(2, []byte("pg_dump: note\n"))
			fw.stdout(f.payload)
		case "psql":
			fw.stdout([]byte("16.4" + PsqlFieldSep + "160004\n"))
		case "postgres":
			fw.stdout([]byte("postgres (PostgreSQL) 16.4 (Debian 16.4-1.pgdg120+2)\n"))
		default:
			fw.frame(2, []byte("exec: "+argv[0]+": not found\n"))
			exit = 127
		}
	}
	f.mu.Lock()
	e.exit = exit
	f.mu.Unlock()
}

func (f *fakeEngine) archive(w http.ResponseWriter, r *http.Request) {
	_, c := f.resolve(r.PathValue("id"))
	if c == nil {
		jsonError(w, 404, "No such container: "+r.PathValue("id"))
		return
	}
	path := r.URL.Query().Get("path")
	if path != "/app/uploads" && path != "/stall" {
		jsonError(w, 404, "Could not find the file "+path+" in container shop-web-1")
		return
	}
	stat := fmt.Sprintf(`{"name":"uploads","size":4096,"mode":%d,"mtime":"2026-11-10T09:12:44.25Z","linkTarget":""}`, uint32(os.ModeDir|0o755))
	w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString([]byte(stat)))
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(200)
	fl := w.(http.Flusher)
	if path == "/stall" {
		w.Write(make([]byte, 1024))
		fl.Flush()
		select {
		case <-f.done:
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
		return
	}
	tw := tar.NewWriter(w)
	mt := time.Date(2026, 11, 10, 9, 12, 44, 0, time.UTC)
	tw.WriteHeader(&tar.Header{Name: "uploads/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: mt})
	small := []byte("hello from the volume\n")
	tw.WriteHeader(&tar.Header{Name: "uploads/a.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(small)), ModTime: mt})
	tw.Write(small)
	tw.WriteHeader(&tar.Header{Name: "uploads/img/big.bin", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(f.bigFile)), ModTime: mt})
	for off := 0; off < len(f.bigFile); off += 64 << 10 {
		tw.Write(f.bigFile[off:min(off+64<<10, len(f.bigFile))])
		fl.Flush()
	}
	tw.Close()
}

// ---------- realistic payloads (shapes as S9 saw them on Docker Desktop 4.75) ----------

var composeLabels = func(service, number string) string {
	return fmt.Sprintf(`{"com.docker.compose.config-hash":"5e1f0c","com.docker.compose.container-number":%q,"com.docker.compose.depends_on":"","com.docker.compose.image":"sha256:%s","com.docker.compose.oneoff":"False","com.docker.compose.project":"shop","com.docker.compose.project.config_files":"C:\\Users\\dev\\shop\\compose.yaml","com.docker.compose.project.working_dir":"C:\\Users\\dev\\shop","com.docker.compose.service":%q,"com.docker.compose.version":"2.40.3"}`,
		number, strings.Repeat("ab", 32), service)
}

var webInspect = `{
 "Id": "` + webID + `",
 "Created": "2026-11-10T09:12:44.123456789Z",
 "Path": "docker-entrypoint.sh",
 "Args": ["node", "server.js"],
 "Image": "sha256:` + strings.Repeat("cd", 32) + `",
 "Name": "/shop-web-1",
 "RestartCount": 0,
 "HostConfig": {
  "Binds": ["C:\\Users\\dev\\shop\\config:/app/config:ro"],
  "NetworkMode": "shop_default",
  "PortBindings": {"3000/tcp": [{"HostIp": "", "HostPort": "8080"}]},
  "RestartPolicy": {"Name": "unless-stopped", "MaximumRetryCount": 0},
  "AutoRemove": false
 },
 "Mounts": [
  {"Type": "volume", "Name": "shop_uploads", "Source": "/var/lib/docker/volumes/shop_uploads/_data", "Destination": "/app/uploads", "Driver": "local", "Mode": "z", "RW": true, "Propagation": ""},
  {"Type": "bind", "Source": "C:\\Users\\dev\\shop\\config", "Destination": "/app/config", "Mode": "ro", "RW": false, "Propagation": "rprivate"}
 ],
 "Config": {
  "Hostname": "3f9a1c2b3f9a", "User": "node", "AttachStdin": false, "Tty": false,
  "ExposedPorts": {"3000/tcp": {}},
  "Env": ["DATABASE_URL=postgres://shop:s3cret@db:5432/shop", "REDIS_URL=redis://redis:6379", "GREETING=hi", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "NODE_VERSION=22.11.0", "NODE_ENV=production"],
  "Cmd": ["node", "server.js"],
  "Image": "shop-web",
  "WorkingDir": "/app",
  "Entrypoint": ["docker-entrypoint.sh"],
  "Labels": ` + composeLabels("web", "1") + `
 },
 "NetworkSettings": {
  "Ports": {"3000/tcp": [{"HostIp": "0.0.0.0", "HostPort": "8080"}, {"HostIp": "::", "HostPort": "8080"}]},
  "Networks": {"shop_default": {"Aliases": ["shop-web-1", "web"], "NetworkID": "9b1f22", "EndpointID": "e1", "Gateway": "172.18.0.1", "IPAddress": "172.18.0.3", "DNSNames": ["shop-web-1", "web", "3f9a1c2b3f9a"]}}
 }
}`

var dbInspect = `{
 "Id": "` + dbID + `",
 "Created": "2026-11-10T09:12:40Z",
 "Path": "docker-entrypoint.sh",
 "Args": ["postgres"],
 "Image": "sha256:` + strings.Repeat("ab", 32) + `",
 "Name": "/shop-db-1",
 "HostConfig": {"Binds": null, "NetworkMode": "shop_default", "PortBindings": {}, "RestartPolicy": {"Name": "unless-stopped", "MaximumRetryCount": 0}},
 "Mounts": [{"Type": "volume", "Name": "shop_pgdata", "Source": "/var/lib/docker/volumes/shop_pgdata/_data", "Destination": "/var/lib/postgresql/data", "Driver": "local", "Mode": "z", "RW": true, "Propagation": ""}],
 "Config": {
  "Hostname": "7d4e0b917d4e", "User": "",
  "ExposedPorts": {"5432/tcp": {}},
  "Env": ["POSTGRES_USER=shop", "POSTGRES_PASSWORD=s3cret", "POSTGRES_DB=shop", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/usr/lib/postgresql/16/bin", "PG_MAJOR=16", "PG_VERSION=16.4-1.pgdg120+2", "PGDATA=/var/lib/postgresql/data"],
  "Cmd": ["postgres"], "Image": "postgres:16", "WorkingDir": "", "Entrypoint": ["docker-entrypoint.sh"],
  "Labels": ` + composeLabels("db", "1") + `
 },
 "NetworkSettings": {"Ports": {"5432/tcp": null}, "Networks": {"shop_default": {"Aliases": ["shop-db-1", "db"], "NetworkID": "9b1f22", "IPAddress": "172.18.0.2", "DNSNames": ["shop-db-1", "db", "7d4e0b917d4e"]}}}
}`

var migrateInspect = `{
 "Id": "` + migrateID + `",
 "Created": "2026-11-10T09:12:41Z",
 "Path": "docker-entrypoint.sh", "Args": ["npm", "run", "migrate"],
 "Image": "sha256:` + strings.Repeat("cd", 32) + `",
 "Name": "/shop-migrate-1",
 "HostConfig": {"NetworkMode": "shop_default", "PortBindings": {}, "RestartPolicy": {"Name": "no", "MaximumRetryCount": 0}},
 "Mounts": [{"Type": "volume", "Name": "shop_uploads", "Source": "/var/lib/docker/volumes/shop_uploads/_data", "Destination": "/app/uploads", "Driver": "local", "Mode": "z", "RW": true}],
 "Config": {"Env": ["DATABASE_URL=postgres://shop:s3cret@db:5432/shop"], "Cmd": ["npm", "run", "migrate"], "Image": "shop-web", "WorkingDir": "/app", "Entrypoint": ["docker-entrypoint.sh"], "Labels": ` + composeLabels("migrate", "1") + `},
 "NetworkSettings": {"Ports": {}, "Networks": {"shop_default": {"Aliases": ["shop-migrate-1", "migrate"], "IPAddress": ""}}}
}`

// trickInspect is a container whose name is the 12-character prefix of
// webID: Docker resolves names before ID prefixes.
var trickInspect = `{
 "Id": "` + trickID + `",
 "Name": "/` + webID[:12] + `",
 "HostConfig": {"NetworkMode": "bridge", "RestartPolicy": {"Name": "no", "MaximumRetryCount": 0}},
 "Config": {"Image": "busybox", "Labels": {}},
 "NetworkSettings": {}
}`

var containerList = `[
 {"Id": "` + webID + `", "Names": ["/shop-web-1"], "Image": "shop-web", "ImageID": "sha256:` + strings.Repeat("cd", 32) + `", "Command": "docker-entrypoint.sh node server.js", "Created": 1762765964,
  "Ports": [{"IP": "0.0.0.0", "PrivatePort": 3000, "PublicPort": 8080, "Type": "tcp"}, {"IP": "::", "PrivatePort": 3000, "PublicPort": 8080, "Type": "tcp"}],
  "Labels": ` + composeLabels("web", "1") + `, "State": "running", "Status": "Up 3 hours",
  "HostConfig": {"NetworkMode": "shop_default"},
  "Mounts": [{"Type": "volume", "Name": "shop_uploads", "Source": "", "Destination": "/app/uploads", "Driver": "local", "Mode": "z", "RW": true, "Propagation": ""}, {"Type": "bind", "Source": "C:\\Users\\dev\\shop\\config", "Destination": "/app/config", "Mode": "ro", "RW": false, "Propagation": "rprivate"}]},
 {"Id": "` + dbID + `", "Names": ["/shop-db-1"], "Image": "postgres:16", "ImageID": "sha256:` + strings.Repeat("ab", 32) + `", "Command": "docker-entrypoint.sh postgres", "Created": 1762765960,
  "Ports": [{"PrivatePort": 5432, "Type": "tcp"}],
  "Labels": ` + composeLabels("db", "1") + `, "State": "running", "Status": "Up 3 hours",
  "Mounts": [{"Type": "volume", "Name": "shop_pgdata", "Destination": "/var/lib/postgresql/data", "Driver": "local", "RW": true}]},
 {"Id": "` + migrateID + `", "Names": ["/shop-migrate-1"], "Image": "shop-web", "ImageID": "sha256:` + strings.Repeat("cd", 32) + `", "Command": "docker-entrypoint.sh npm run migrate", "Created": 1762765961,
  "Ports": [], "Labels": ` + composeLabels("migrate", "1") + `, "State": "exited", "Status": "Exited (0) 3 hours ago", "Mounts": []}
]`

var pgImage = `{
 "Id": "sha256:` + strings.Repeat("ab", 32) + `",
 "RepoTags": ["postgres:16"],
 "RepoDigests": ["postgres@sha256:` + strings.Repeat("ef", 32) + `"],
 "Created": "2026-10-01T00:00:00Z",
 "Size": 453000000,
 "Config": {"User": "", "Env": ["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/usr/lib/postgresql/16/bin", "PG_MAJOR=16", "PG_VERSION=16.4-1.pgdg120+2", "PGDATA=/var/lib/postgresql/data"],
  "Cmd": ["postgres"], "Entrypoint": ["docker-entrypoint.sh"], "WorkingDir": "", "ExposedPorts": {"5432/tcp": {}}, "Labels": null}
}`

var dfVolumes = `{"LayersSize": 0, "Images": null, "Containers": null, "BuildCache": null, "Volumes": [
 {"Name": "shop_pgdata", "Driver": "local", "Mountpoint": "/var/lib/docker/volumes/shop_pgdata/_data", "Scope": "local", "Labels": {"com.docker.compose.project": "shop", "com.docker.compose.volume": "pgdata"}, "UsageData": {"Size": 52428800, "RefCount": 1}},
 {"Name": "shop_uploads", "Driver": "local", "Mountpoint": "/var/lib/docker/volumes/shop_uploads/_data", "Scope": "local", "Labels": {"com.docker.compose.project": "shop"}, "UsageData": {"Size": -1, "RefCount": -1}},
 {"Name": "orphan", "Driver": "local", "Mountpoint": "/var/lib/docker/volumes/orphan/_data", "Scope": "local", "UsageData": null}
]}`
