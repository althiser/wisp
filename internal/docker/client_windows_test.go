//go:build windows

package docker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
)

func newClient(t *testing.T, f *fakeEngine, o Options) *Client {
	t.Helper()
	o.Pipe = f.pipe
	if o.Timeout == 0 {
		o.Timeout = 5 * time.Second
	}
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func wantKind(t *testing.T, err error, k Kind) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Kind != k {
		t.Fatalf("want kind %s, got %v", k, err)
	}
	return e
}

// HTTP over the pipe, ping, version, info, and the versioned path prefix.
func TestPingVersionInfo(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{})
	ctx := context.Background()
	if c.Pipe() != "" || c.APIVersion() != "" {
		t.Fatal("client knew its engine before the first call")
	}
	if err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if c.Pipe() != f.pipe || c.APIVersion() != "1.54" {
		t.Fatalf("pipe %q api %q", c.Pipe(), c.APIVersion())
	}
	v, err := c.Version(ctx)
	if err != nil || v.Version != "29.5.2" || v.APIVersion != "1.54" || v.Os != "linux" || !strings.HasPrefix(v.Platform.Name, "Docker Desktop") {
		t.Fatalf("version %+v %v", v, err)
	}
	in, err := c.Info(ctx)
	if err != nil || in.ServerVersion != "29.5.2" || in.OSType != "linux" || in.ContainersRunning != 3 {
		t.Fatalf("info %+v %v", in, err)
	}
	reqs := f.requests()
	// The first /version (discovery) is unversioned; every other call is on /v1.54.
	if reqs[0].Path != "/version" || reqs[0].Version != "" {
		t.Fatalf("discovery request %+v", reqs[0])
	}
	for _, r := range reqs[1:] {
		if r.Version != "1.54" {
			t.Fatalf("unversioned call %+v", r)
		}
	}
	if n := f.count("GET", "/version"); n != 2 {
		t.Fatalf("version asked %d times (discovery must be cached)", n)
	}
}

// API version negotiation: capped at MaxAPIVersion, refused below MinAPIVersion.
func TestNegotiation(t *testing.T) {
	for _, tc := range []struct{ engine, min, want string }{
		{"1.47", "1.24", "1.47"},
		{"1.60", "1.24", "1.54"},
		{"1.70", "1.60", "1.60"},
		{"1.44", "1.24", "1.44"},
		{"1.41", "1.12", ""},
	} {
		f := newFake(t)
		f.apiVersion, f.minAPI = tc.engine, tc.min
		c := newClient(t, f, Options{})
		_, err := c.ListContainers(context.Background(), true)
		if tc.want == "" {
			e := wantKind(t, err, KindTooOld)
			if s := Explain(e); !strings.Contains(s, "too old") || !strings.Contains(s, "1.41") || !strings.Contains(s, MinAPIVersion) {
				t.Fatalf("sentence %q", s)
			}
			if f.count("GET", "/containers") != 0 {
				t.Fatal("called an engine that is too old")
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.engine, err)
		}
		if c.APIVersion() != tc.want {
			t.Fatalf("engine %s: using %s, want %s", tc.engine, c.APIVersion(), tc.want)
		}
		for _, r := range f.requests() {
			if r.Path == "/containers/json" && r.Version != tc.want {
				t.Fatalf("list on /v%s", r.Version)
			}
		}
	}
}

// List and inspect decode the shapes Docker Desktop returns.
func TestListAndInspect(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{})
	ctx := context.Background()
	all, err := c.ListContainers(ctx, true)
	if err != nil || len(all) != 3 {
		t.Fatalf("all: %d %v", len(all), err)
	}
	running, err := c.ListContainers(ctx, false)
	if err != nil || len(running) != 2 {
		t.Fatalf("running: %d %v", len(running), err)
	}
	web := all[0]
	if web.ID != webID || web.Names[0] != "/shop-web-1" || web.State != "running" || web.Labels["com.docker.compose.project"] != "shop" ||
		web.Labels["com.docker.compose.project.working_dir"] != `C:\Users\dev\shop` {
		t.Fatalf("web summary %+v", web)
	}
	if len(web.Ports) != 2 || web.Ports[0].IP != "0.0.0.0" || web.Ports[1].IP != "::" || web.Ports[1].PublicPort != 8080 || web.Ports[1].PrivatePort != 3000 {
		t.Fatalf("ports %+v", web.Ports)
	}
	if len(web.Mounts) != 2 || web.Mounts[0].Type != "volume" || web.Mounts[1].Type != "bind" {
		t.Fatalf("mounts %+v", web.Mounts)
	}
	if all[2].State != "exited" || all[2].Status != "Exited (0) 3 hours ago" {
		t.Fatalf("migrate %+v", all[2])
	}

	d, err := c.InspectContainer(ctx, "shop-web-1") // by name
	if err != nil {
		t.Fatal(err)
	}
	if d.ID != webID || d.Name != "/shop-web-1" || !d.State.Running || d.State.Status != "running" {
		t.Fatalf("inspect %+v", d)
	}
	if d.HostConfig.RestartPolicy.Name != "unless-stopped" || d.HostConfig.Binds[0] != `C:\Users\dev\shop\config:/app/config:ro` {
		t.Fatalf("host config %+v", d.HostConfig)
	}
	pb := d.NetworkSettings.Ports["3000/tcp"]
	if len(pb) != 2 || pb[0] != (PortBinding{"0.0.0.0", "8080"}) || pb[1] != (PortBinding{"::", "8080"}) {
		t.Fatalf("bindings %+v", pb)
	}
	if len(d.Mounts) != 2 || d.Mounts[0] != (Mount{Type: "volume", Name: "shop_uploads", Source: "/var/lib/docker/volumes/shop_uploads/_data", Destination: "/app/uploads", Driver: "local", Mode: "z", RW: true}) ||
		d.Mounts[1].Type != "bind" || d.Mounts[1].Source != `C:\Users\dev\shop\config` || d.Mounts[1].RW {
		t.Fatalf("mounts %+v", d.Mounts)
	}
	n := d.NetworkSettings.Networks["shop_default"]
	if !slices.Contains(n.Aliases, "web") || !slices.Contains(n.DNSNames, "web") || n.IPAddress != "172.18.0.3" {
		t.Fatalf("network %+v", n)
	}
	if !reflect.DeepEqual(d.Config.Entrypoint, []string{"docker-entrypoint.sh"}) || !reflect.DeepEqual(d.Config.Cmd, []string{"node", "server.js"}) ||
		d.Config.WorkingDir != "/app" || d.Config.Image != "shop-web" || !slices.Contains(d.Config.Env, "GREETING=hi") || d.Config.Labels["com.docker.compose.service"] != "web" {
		t.Fatalf("config %+v", d.Config)
	}
	db, err := c.InspectContainer(ctx, dbID)
	if err != nil || db.NetworkSettings.Ports["5432/tcp"] != nil || db.Config.Image != "postgres:16" {
		t.Fatalf("db %+v %v", db.NetworkSettings, err)
	}
	m, err := c.InspectContainer(ctx, migrateID)
	if err != nil || m.State.Running || m.State.Status != "exited" || m.HostConfig.RestartPolicy.Name != "no" {
		t.Fatalf("migrate %+v %v", m.State, err)
	}

	_, err = c.InspectContainer(ctx, "nope")
	if e := wantKind(t, err, KindNotFound); e.Subject != "container" || e.Status != 404 || !strings.Contains(e.Message, "No such container") {
		t.Fatalf("%+v", e)
	}
}

// Image inspect, including a reference with a colon, and a missing image.
func TestInspectImage(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{})
	ctx := context.Background()
	for _, ref := range []string{"postgres:16", "sha256:" + strings.Repeat("ab", 32)} {
		im, err := c.InspectImage(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		if im.RepoTags[0] != "postgres:16" || !slices.Contains(im.Config.Env, "PG_MAJOR=16") || im.Config.Entrypoint[0] != "docker-entrypoint.sh" || im.Config.Cmd[0] != "postgres" {
			t.Fatalf("%+v", im)
		}
	}
	_, err := c.InspectImage(ctx, "ghost/app:1")
	if e := wantKind(t, err, KindNotFound); e.Subject != "image" || Explain(e) != "Docker no longer has that image." {
		t.Fatalf("%+v %q", e, Explain(e))
	}
}

// Volume sizes, with unknown (-1) and missing usage data.
func TestVolumeSizes(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{})
	v, err := c.VolumeSizes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []VolumeSize{
		{Name: "shop_pgdata", Driver: "local", Mountpoint: "/var/lib/docker/volumes/shop_pgdata/_data", Size: 52428800, RefCount: 1},
		{Name: "shop_uploads", Driver: "local", Mountpoint: "/var/lib/docker/volumes/shop_uploads/_data", Size: -1, RefCount: -1},
		{Name: "orphan", Driver: "local", Mountpoint: "/var/lib/docker/volumes/orphan/_data", Size: -1, RefCount: -1},
	}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("got %+v", v)
	}
	r := f.requests()
	if last := r[len(r)-1]; last.Path != "/system/df" || last.Query != "type=volume" {
		t.Fatalf("request %+v", last)
	}
}

// chunkWriter hashes what it receives and records the largest single write,
// so the test shows the dump was streamed, not collected and handed over.
type chunkWriter struct {
	h        hashWriter
	n        int64
	maxWrite int
}

type hashWriter interface {
	io.Writer
	Sum([]byte) []byte
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	w.maxWrite = max(w.maxWrite, len(p))
	w.n += int64(len(p))
	return w.h.Write(p)
}

// The exec hijack: create with env in the body only, start with Upgrade:
// tcp (101), an exact multi-MB multiplexed stream, stderr apart, exit code
// from exec inspect.
func TestExecStreamsDump(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{})
	cmd, err := PgDump("shop", "shop")
	if err != nil {
		t.Fatal(err)
	}
	cmd = cmd.WithPassword("s3cret-pw")
	w := &chunkWriter{h: sha256.New()}
	res, err := c.Exec(context.Background(), "shop-db-1", cmd, w)
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(f.payload)
	if w.n != int64(len(f.payload)) || !bytes.Equal(w.h.Sum(nil), want[:]) || res.StdoutBytes != w.n {
		t.Fatalf("stdout %d bytes (want %d), hash match %v", w.n, len(f.payload), bytes.Equal(w.h.Sum(nil), want[:]))
	}
	if w.maxWrite > 256<<10 {
		t.Fatalf("a single write of %d bytes: output was buffered", w.maxWrite)
	}
	if res.ExitCode != 0 || res.Stderr != "pg_dump: note\n" || res.StderrBytes != 14 || res.StderrTruncated {
		t.Fatalf("result %+v", res)
	}
	if f.count("POST", "/containers/") != 1 || f.count("POST", "/exec/") != 1 || f.count("GET", "/exec/") < 2 {
		t.Fatalf("requests %+v", f.requests())
	}
	f.mu.Lock()
	var body map[string]any
	for _, e := range f.execs {
		body = e.body
		if e.container != dbID {
			t.Errorf("exec created on %s, want the inspected full ID", e.container)
		}
	}
	f.mu.Unlock()
	argv, _ := json.Marshal(body["Cmd"])
	if string(argv) != `["pg_dump","--format=custom","--no-password","--username=shop","--dbname=shop"]` {
		t.Fatalf("argv %s", argv)
	}
	env, _ := json.Marshal(body["Env"])
	if !strings.Contains(string(env), `"PGPASSWORD=s3cret-pw"`) || !strings.Contains(string(env), "default_transaction_read_only=on") {
		t.Fatalf("env %s", env)
	}
	if body["AttachStdin"] != false || body["Tty"] != false || body["AttachStdout"] != true || body["AttachStderr"] != true {
		t.Fatalf("exec create %v", body)
	}
	// The password travels only in the create body.
	for _, r := range f.requests() {
		inBody := strings.Contains(r.Body, "s3cret-pw")
		if strings.Contains(r.Path+r.Query, "s3cret-pw") || (inBody && !(r.Method == "POST" && strings.HasSuffix(r.Path, "/exec"))) {
			t.Fatalf("password in %+v", r)
		}
	}
	if strings.Contains(cmd.Name(), "s3cret") {
		t.Fatal("password in the command's name")
	}
}

// Read-only psql and postgres --version through exec.
func TestExecQueries(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{})
	q, err := PsqlQuery(QueryServerVersion, "shop", "shop")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	res, err := c.Exec(context.Background(), dbID, q, &out)
	if err != nil || res.ExitCode != 0 {
		t.Fatal(res, err)
	}
	if rows := ParseRows(out.Bytes()); !reflect.DeepEqual(rows, [][]string{{"16.4", "160004"}}) {
		t.Fatalf("rows %q", rows)
	}
	out.Reset()
	if _, err := c.Exec(context.Background(), dbID, PostgresVersion(), &out); err != nil || !strings.HasPrefix(out.String(), "postgres (PostgreSQL) 16.4") {
		t.Fatalf("%q %v", out.String(), err)
	}
}

// A non-zero exit is a result, and stderr is kept only up to the limit (its tail).
func TestExecExitCodeAndStderrBound(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{StderrLimit: 1024})
	noise := bytes.Repeat([]byte("warning: something\n"), 6000) // 114 KB
	f.execHook = func(argv []string, fw *frameWriter) int {
		fw.stdout([]byte("partial"))
		for off := 0; off < len(noise); off += 4096 {
			fw.frame(2, noise[off:min(off+4096, len(noise))])
		}
		fw.frame(2, []byte("FATAL: database \"x\" does not exist\n"))
		return 3
	}
	cmd, _ := PgDump("shop", "x")
	var out bytes.Buffer
	res, err := c.Exec(context.Background(), dbID, cmd, &out)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || out.String() != "partial" || len(res.Stderr) != 1024 || !res.StderrTruncated ||
		res.StderrBytes != int64(len(noise))+35 || !strings.HasSuffix(res.Stderr, "FATAL: database \"x\" does not exist\n") {
		t.Fatalf("exit %d stderr %d bytes kept of %d, truncated %v", res.ExitCode, len(res.Stderr), res.StderrBytes, res.StderrTruncated)
	}
}

// A stopped or missing container: refused before any exec is created.
func TestExecStoppedOrGone(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{})
	_, err := c.Exec(context.Background(), migrateID, PostgresVersion(), nil)
	e := wantKind(t, err, KindContainerStopped)
	if !strings.Contains(Explain(e), "stopped") {
		t.Fatal(Explain(e))
	}
	_, err = c.Exec(context.Background(), "ghost", PostgresVersion(), nil)
	wantKind(t, err, KindNotFound)
	if len(f.posts()) != 0 {
		t.Fatalf("exec reached the engine: %+v", f.posts())
	}
}

// A stream that goes quiet ends after the idle timeout, not hanging; a
// systemerr frame is an engine error; the caller's writer error comes back
// as is; cancelling the context ends a stream at once.
func TestExecStreamFailures(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{StreamIdle: 300 * time.Millisecond})
	ctx := context.Background()

	f.execHook = func(argv []string, fw *frameWriter) int { fw.stdout([]byte("PGDMP")); fw.hang(); return 0 }
	t0 := time.Now()
	_, err := c.Exec(ctx, dbID, PostgresVersion(), nil)
	e := wantKind(t, err, KindInterrupted)
	if d := time.Since(t0); d > 3*time.Second {
		t.Fatalf("idle stream took %v", d)
	}
	if !strings.Contains(Explain(e), "stopped sending data") {
		t.Fatal(Explain(e))
	}

	ctx2, cancel := context.WithCancel(ctx)
	c2 := newClient(t, f, Options{StreamIdle: time.Minute})
	time.AfterFunc(200*time.Millisecond, cancel)
	t0 = time.Now()
	_, err = c2.Exec(ctx2, dbID, PostgresVersion(), nil)
	wantKind(t, err, KindCanceled)
	if d := time.Since(t0); d > 3*time.Second {
		t.Fatalf("cancel took %v", d)
	}

	f.execHook = func(argv []string, fw *frameWriter) int {
		fw.frame(3, []byte("OCI runtime exec failed: exec failed: unable to start container process"))
		return 126
	}
	_, err = c.Exec(ctx, dbID, PostgresVersion(), nil)
	if e := wantKind(t, err, KindEngine); !strings.Contains(e.Message, "OCI runtime exec failed") {
		t.Fatalf("%+v", e)
	}

	f.execHook = func(argv []string, fw *frameWriter) int { fw.stdout(bytes.Repeat([]byte("x"), 1<<20)); return 0 }
	diskFull := errors.New("disk full")
	_, err = c.Exec(ctx, dbID, PostgresVersion(), failWriter{diskFull})
	if !errors.Is(err, diskFull) || KindOf(err) != "" {
		t.Fatalf("writer error: %v", err)
	}
}

type failWriter struct{ err error }

func (w failWriter) Write([]byte) (int, error) { return 0, w.err }

// Nothing outside the closed command set can run: the zero Command is
// refused before any request, Command has no exported fields, and every
// command is one of the constructors.
func TestClosedCommandSet(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{})
	if _, err := c.Exec(context.Background(), dbID, Command{}, nil); !errors.Is(err, errNotCommand) {
		t.Fatalf("zero command: %v", err)
	}
	if _, err := c.Exec(context.Background(), dbID, Command{}.WithPassword("x"), nil); !errors.Is(err, errNotCommand) {
		t.Fatalf("zero command with password: %v", err)
	}
	if n := len(f.requests()); n != 0 {
		t.Fatalf("a refused command made %d requests", n)
	}
	ct := reflect.TypeFor[Command]()
	for i := range ct.NumField() {
		if ct.Field(i).IsExported() {
			t.Fatalf("Command.%s is exported", ct.Field(i).Name)
		}
	}
}

// The package source offers no delete, create, kill, network or volume
// mutation, and only the known Command constructors.
func TestPackageSurface(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	var src strings.Builder
	for _, fn := range files {
		if strings.HasSuffix(fn, "_test.go") {
			continue
		}
		b, err := os.ReadFile(fn)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(b)
	}
	s := src.String()
	for _, bad := range []string{"MethodDelete", `"DELETE"`, "MethodPut", "/kill", "/containers/create", "/remove", "/rename", "/pause", "/restart",
		"/networks", "/volumes/", "/prune", "/images/create", "/build", "AttachStdin: true", "OpenStdin"} {
		if strings.Contains(s, bad) {
			t.Errorf("package source contains %q", bad)
		}
	}
	var ctors []string
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		l := sc.Text()
		if strings.HasPrefix(l, "func ") && !strings.HasPrefix(l, "func (") && (strings.Contains(l, ") Command {") || strings.Contains(l, "(Command, error)")) {
			ctors = append(ctors, strings.TrimPrefix(strings.SplitN(l, "(", 2)[0], "func "))
		}
	}
	slices.Sort(ctors)
	if !reflect.DeepEqual(ctors, []string{"PgDump", "PostgresVersion", "PsqlQuery"}) {
		t.Fatalf("Command constructors: %v", ctors)
	}
}

// Archive: a streaming tar with the path-stat header, also from a stopped
// container; a missing path; a relative path; a stalled stream.
func TestArchive(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{StreamIdle: 300 * time.Millisecond})
	ctx := context.Background()
	for _, id := range []string{webID, migrateID} { // running, then stopped
		a, err := c.Archive(ctx, id, "/app/uploads")
		if err != nil {
			t.Fatal(err)
		}
		if a.Stat.Name != "uploads" || !a.Stat.IsDir() || a.Stat.Mode.Perm() != 0o755 || !a.Stat.Mtime.Equal(time.Date(2026, 11, 10, 9, 12, 44, 250e6, time.UTC)) {
			t.Fatalf("stat %+v", a.Stat)
		}
		tr := tar.NewReader(a)
		got := map[string][]byte{}
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			got[h.Name] = b
		}
		a.Close()
		if len(got) != 3 || string(got["uploads/a.txt"]) != "hello from the volume\n" || !bytes.Equal(got["uploads/img/big.bin"], f.bigFile) {
			t.Fatalf("tar entries %d", len(got))
		}
	}
	if f.state(migrateID).running {
		t.Fatal("archive started the stopped container")
	}

	_, err := c.Archive(ctx, webID, "/nope")
	if e := wantKind(t, err, KindNotFound); e.Subject != "path" || !strings.Contains(Explain(e), "does not exist inside the container") {
		t.Fatalf("%+v %q", e, Explain(e))
	}
	n := len(f.requests())
	if _, err := c.Archive(ctx, webID, "app/uploads"); err == nil || len(f.requests()) != n {
		t.Fatal("relative path accepted")
	}

	a, err := c.Archive(ctx, webID, "/stall")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	t0 := time.Now()
	_, err = io.Copy(io.Discard, a)
	wantKind(t, err, KindInterrupted)
	if d := time.Since(t0); d > 3*time.Second {
		t.Fatalf("stalled archive took %v", d)
	}
	for _, r := range f.posts() {
		t.Fatalf("archive sent %+v", r)
	}
}

// Stop, start and restart policy act on the re-inspected full ID; a gone
// container, a name, or an ID that resolves to another container sends no
// mutation.
func TestMutations(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f, Options{})
	ctx := context.Background()

	if err := c.Stop(ctx, webID[:16], 3500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	p := f.posts()
	if len(p) != 1 || p[0].Path != "/containers/"+webID+"/stop" || p[0].Query != "t=4" {
		t.Fatalf("stop %+v", p)
	}
	if f.state(webID).running {
		t.Fatal("not stopped")
	}
	if err := c.Stop(ctx, webID, 0); err != nil { // already stopped: 304
		t.Fatal(err)
	}
	if err := c.Start(ctx, webID); err != nil || !f.state(webID).running {
		t.Fatalf("start %v", err)
	}
	if err := c.Start(ctx, webID); err != nil { // already running: 304
		t.Fatal(err)
	}
	if err := c.UpdateRestartPolicy(ctx, webID, RestartPolicy{Name: "no"}); err != nil || f.state(webID).policy.Name != "no" {
		t.Fatalf("policy %v %+v", err, f.state(webID).policy)
	}
	last := f.posts()[len(f.posts())-1]
	if last.Path != "/containers/"+webID+"/update" || strings.TrimSpace(last.Body) != `{"RestartPolicy":{"Name":"no","MaximumRetryCount":0}}` {
		t.Fatalf("update %+v", last)
	}
	if err := c.UpdateRestartPolicy(ctx, webID, RestartPolicy{Name: "on-failure", MaximumRetryCount: 5}); err != nil || f.state(webID).policy != (RestartPolicy{"on-failure", 5}) {
		t.Fatal(err)
	}
	if err := c.UpdateRestartPolicy(ctx, webID, RestartPolicy{}); err != nil || f.state(webID).policy.Name != "no" { // "" means no
		t.Fatal(err)
	}
	if err := c.UpdateRestartPolicy(ctx, webID, RestartPolicy{Name: "unless-stopped"}); err != nil {
		t.Fatal(err)
	}
	// Each mutation was preceded by an inspect of the same container.
	reqs := f.requests()
	for i, r := range reqs {
		if r.Method == "POST" && (i == 0 || reqs[i-1].Method != "GET" || !strings.HasSuffix(reqs[i-1].Path, "/json")) {
			t.Fatalf("mutation %+v not preceded by an inspect", r)
		}
	}

	before := len(f.posts())
	gone := strings.Repeat("deadbeef", 8)
	for _, err := range []error{
		c.Stop(ctx, gone, time.Second),
		c.Start(ctx, gone),
		c.UpdateRestartPolicy(ctx, gone, RestartPolicy{Name: "no"}),
	} {
		e := wantKind(t, err, KindNotFound)
		if e.Subject != "container" || !strings.Contains(Explain(e), "no longer has that container") {
			t.Fatalf("%+v %q", e, Explain(e))
		}
	}
	// webID[:12] is also the *name* of trickID; Docker resolves the name
	// first, so the re-inspect returns another container: refused.
	err := c.Stop(ctx, webID[:12], time.Second)
	wantKind(t, err, KindNotFound)
	trickRunning := f.state(trickID).running
	if !trickRunning {
		t.Fatal("stopped the wrong container")
	}
	for _, err := range []error{
		c.Stop(ctx, "shop-web-1", time.Second), // a name, not an ID
		c.Start(ctx, "WEB"),
		c.UpdateRestartPolicy(ctx, webID, RestartPolicy{Name: "sometimes"}),
		c.UpdateRestartPolicy(ctx, webID, RestartPolicy{Name: "always", MaximumRetryCount: 2}),
		c.UpdateRestartPolicy(ctx, webID, RestartPolicy{Name: "on-failure", MaximumRetryCount: -1}),
	} {
		if err == nil {
			t.Fatal("invalid mutation accepted")
		}
	}
	if len(f.posts()) != before {
		t.Fatalf("refused mutations reached the engine: %+v", f.posts()[before:])
	}
}

// Each error kind and its sentence.
func TestErrorKinds(t *testing.T) {
	ctx := context.Background()

	// Pipe missing: Docker is not running. Fails at once.
	c, _ := New(Options{Pipe: testPipeName("absent"), Timeout: 5 * time.Second})
	t0 := time.Now()
	err := c.Ping(ctx)
	e := wantKind(t, err, KindNotRunning)
	if time.Since(t0) > time.Second || !strings.Contains(Explain(e), "Docker isn't running") {
		t.Fatalf("%v after %v: %q", err, time.Since(t0), Explain(e))
	}

	// The pipe's ACL refuses this account (only SYSTEM may connect).
	denied := testPipeName("denied")
	l, err := winio.ListenPipe(denied, &winio.PipeConfig{SecurityDescriptor: "D:P(A;;GA;;;SY)", MessageMode: true})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, _ = New(Options{Pipe: denied, Timeout: 2 * time.Second})
	e = wantKind(t, c.Ping(ctx), KindAccessDenied)
	if !strings.Contains(Explain(e), "isn't allowed to use Docker") {
		t.Fatal(Explain(e))
	}

	// A pipe that accepts and never answers: not answering, within the deadline.
	silent := silentPipe(t)
	c, _ = New(Options{Pipe: silent, Timeout: time.Second})
	t0 = time.Now()
	e = wantKind(t, c.Ping(ctx), KindNotAnswering)
	if d := time.Since(t0); d > 3*time.Second || d < 900*time.Millisecond {
		t.Fatalf("silent pipe gave up after %v", d)
	}
	if !strings.Contains(Explain(e), "may still be starting") {
		t.Fatal(Explain(e))
	}

	// Engine errors, with Docker's message and with an empty body.
	f := newFake(t)
	fc := newClient(t, f, Options{})
	f.override["GET /info"] = func(w http.ResponseWriter, r *http.Request) {
		jsonError(w, 500, "Error response from daemon: the backend is restarting")
	}
	_, err = fc.Info(ctx)
	e = wantKind(t, err, KindEngine)
	if e.Status != 500 || Explain(e) != "Docker refused the request: Error response from daemon: the backend is restarting." {
		t.Fatalf("%+v %q", e, Explain(e))
	}
	f.override["GET /info"] = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }
	_, err = fc.Info(ctx)
	e = wantKind(t, err, KindEngine)
	if e.Message != "" || Explain(e) != "Docker answered with an error (HTTP 500) and gave no reason. Restarting Docker Desktop may help." {
		t.Fatalf("%+v %q", e, Explain(e))
	}
	f.override["GET /info"] = func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "{not json") }
	_, err = fc.Info(ctx)
	if e = wantKind(t, err, KindEngine); Explain(e) == "" {
		t.Fatal("no sentence for an unreadable answer")
	}

	// Cancelled by the caller.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	e = wantKind(t, fc.Ping(cctx), KindCanceled)
	if Explain(e) != "The request to Docker was cancelled." {
		t.Fatal(Explain(e))
	}

	if Explain(nil) != "" || !strings.HasPrefix(Explain(errors.New("x")), "Something went wrong") || KindOf(errors.New("x")) != "" {
		t.Fatal("Explain/KindOf on non-package errors")
	}
	for _, k := range []Kind{KindNotRunning, KindNotAnswering, KindAccessDenied, KindEngine, KindNotFound, KindContainerStopped, KindTooOld, KindInterrupted, KindCanceled} {
		s := Explain(&Error{Kind: k})
		if s == "" || strings.HasPrefix(s, "Something went wrong") {
			t.Errorf("kind %s has no sentence of its own", k)
		}
	}
}

func silentPipe(t *testing.T) string {
	t.Helper()
	p := testPipeName("silent")
	l, err := winio.ListenPipe(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				io.Copy(io.Discard, io.LimitReader(conn, 1)) // read the request start, never answer
				<-done
			}()
		}
	}()
	return p
}

// Pipe discovery: a missing pipe and an engine answering 500 are skipped; a
// silent pipe stops the search; a vanished engine is searched for again.
func TestDiscovery(t *testing.T) {
	ctx := context.Background()
	good := newFake(t)
	bad := newFake(t)
	bad.override["GET /version"] = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }

	c, _ := New(Options{Timeout: 2 * time.Second})
	c.candidates = []string{testPipeName("absent"), bad.pipe, good.pipe}
	if err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if c.Pipe() != good.pipe {
		t.Fatalf("using %q", c.Pipe())
	}

	c2, _ := New(Options{Timeout: 2 * time.Second})
	c2.candidates = []string{testPipeName("absent"), testPipeName("absent")}
	wantKind(t, c2.Ping(ctx), KindNotRunning)

	c3, _ := New(Options{Timeout: 2 * time.Second})
	c3.candidates = []string{testPipeName("absent"), bad.pipe}
	if e := wantKind(t, c3.Ping(ctx), KindEngine); e.Status != 500 {
		t.Fatalf("%+v", e)
	}

	other := newFake(t)
	c4, _ := New(Options{Timeout: time.Second})
	c4.candidates = []string{silentPipe(t), other.pipe}
	wantKind(t, c4.Ping(ctx), KindNotAnswering)
	if len(other.requests()) != 0 {
		t.Fatal("search went past a pipe that exists but did not answer")
	}

	// Docker quits: the next call says so and forgets the pipe; when it is
	// back, the client finds it again.
	good.close()
	wantKind(t, c.Ping(ctx), KindNotRunning)
	if c.Pipe() != "" {
		t.Fatal("client kept a vanished pipe")
	}
	c.candidates = []string{other.pipe}
	if err := c.Ping(ctx); err != nil || c.Pipe() != other.pipe {
		t.Fatalf("rediscovery: %v %q", err, c.Pipe())
	}
}

func TestPipeFromHost(t *testing.T) {
	for in, want := range map[string]string{
		"npipe:////./pipe/docker_engine":            `\\.\pipe\docker_engine`,
		"npipe:////./pipe/dockerDesktopLinuxEngine": `\\.\pipe\dockerDesktopLinuxEngine`,
		"npipe://./pipe/custom":                     `\\.\pipe\custom`,
		`npipe://\\.\pipe\x`:                        `\\.\pipe\x`,
	} {
		if got, ok := PipeFromHost(in); !ok || got != want {
			t.Errorf("%s: %q %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "tcp://127.0.0.1:2375", "unix:///var/run/docker.sock", "npipe://", "npipe:////remotepc/pipe/docker_engine", "ssh://me@box"} {
		if got, ok := PipeFromHost(in); ok {
			t.Errorf("%s accepted as %q", in, got)
		}
	}
	if got := pipesFor("tcp://x:2375"); !reflect.DeepEqual(got, []string{PipeEngine, PipeLinuxEngine}) {
		t.Fatal(got)
	}
	if got := pipesFor("npipe:////./pipe/alt"); !reflect.DeepEqual(got, []string{`\\.\pipe\alt`}) {
		t.Fatal(got)
	}
	for _, p := range pipesFor("") {
		if strings.Contains(strings.ToLower(p), "windowsengine") {
			t.Fatal("the Windows-containers pipe is a candidate")
		}
	}
	if _, err := New(Options{Pipe: `\\server\pipe\docker_engine`}); err == nil {
		t.Fatal("remote pipe accepted")
	}
}
