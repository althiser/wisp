package dockerimport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/detect"
	"nextserver/internal/docker"
)

// ---------- a fake engine ----------

// pgFake is what the Postgres commands answer in one container.
type pgFake struct {
	versionFails bool
	version      string // "16.14 (Debian 16.14-1.pgdg120+1)"
	versionNum   string // "160014"
	dbs          [][2]string
	ext          []string
}

type fakeDocker struct {
	mu         sync.Mutex
	containers []docker.ContainerDetails
	images     map[string]docker.Image
	volumes    []docker.VolumeSize
	volumesErr error
	pg         map[string]*pgFake // by container ID
	execs      []string           // "<container name>: <command name>"
}

func newFake() *fakeDocker {
	return &fakeDocker{images: map[string]docker.Image{}, pg: map[string]*pgFake{}}
}

func (f *fakeDocker) find(id string) (docker.ContainerDetails, bool) {
	for _, c := range f.containers {
		if c.ID == id || strings.TrimPrefix(c.Name, "/") == id {
			return c, true
		}
	}
	return docker.ContainerDetails{}, false
}

func (f *fakeDocker) ListContainers(ctx context.Context, all bool) ([]docker.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []docker.Container
	for _, c := range f.containers {
		lc := docker.Container{ID: c.ID, Names: []string{c.Name}, Image: c.Config.Image, ImageID: c.Image,
			State: c.State.Status, Status: c.State.Status, Labels: c.Config.Labels}
		for p, binds := range c.NetworkSettings.Ports {
			num, proto, _ := strings.Cut(p, "/")
			var priv int
			fmt.Sscan(num, &priv)
			for _, b := range binds {
				var pub int
				fmt.Sscan(b.HostPort, &pub)
				lc.Ports = append(lc.Ports, docker.Port{IP: b.HostIP, PrivatePort: uint16(priv), PublicPort: uint16(pub), Type: proto})
			}
		}
		out = append(out, lc)
	}
	return out, nil
}

func (f *fakeDocker) InspectContainer(ctx context.Context, id string) (docker.ContainerDetails, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.find(id); ok {
		return c, nil
	}
	return docker.ContainerDetails{}, &docker.Error{Kind: docker.KindNotFound, Subject: "container", Status: 404, Message: "No such container: " + id}
}

func (f *fakeDocker) InspectImage(ctx context.Context, ref string) (docker.Image, error) {
	if img, ok := f.images[ref]; ok {
		return img, nil
	}
	return docker.Image{}, &docker.Error{Kind: docker.KindNotFound, Subject: "image", Status: 404, Message: "No such image: " + ref}
}

func (f *fakeDocker) VolumeSizes(ctx context.Context) ([]docker.VolumeSize, error) {
	return f.volumes, f.volumesErr
}

func (f *fakeDocker) Exec(ctx context.Context, id string, cmd docker.Command, stdout io.Writer) (docker.ExecResult, error) {
	f.mu.Lock()
	c, ok := f.find(id)
	pg := f.pg[id]
	f.execs = append(f.execs, strings.TrimPrefix(c.Name, "/")+": "+cmd.Name())
	f.mu.Unlock()
	if !ok {
		return docker.ExecResult{}, &docker.Error{Kind: docker.KindNotFound, Subject: "container"}
	}
	if !c.State.Running {
		return docker.ExecResult{}, &docker.Error{Kind: docker.KindContainerStopped}
	}
	if pg == nil {
		return docker.ExecResult{ExitCode: 127, Stderr: "exec: \"" + strings.Fields(cmd.Name())[0] + "\": executable file not found in $PATH"}, nil
	}
	row := func(fields ...string) { io.WriteString(stdout, strings.Join(fields, docker.PsqlFieldSep)+"\n") }
	switch cmd.Name() {
	case "postgres --version":
		if pg.versionFails {
			return docker.ExecResult{ExitCode: 127, Stderr: "postgres: not found"}, nil
		}
		major, _, _ := strings.Cut(pg.version, " ")
		io.WriteString(stdout, "postgres (PostgreSQL) "+major+"\n")
	case "psql (server version)":
		row(pg.version, pg.versionNum)
	case "psql (databases)":
		for _, d := range pg.dbs {
			row(d[0], d[1])
		}
	case "psql (extensions)":
		for _, e := range pg.ext {
			row(e, "1.0")
		}
	default:
		return docker.ExecResult{ExitCode: 1, Stderr: "unexpected command"}, nil
	}
	return docker.ExecResult{Duration: time.Millisecond}, nil
}

// ---------- building containers ----------

type cspec struct {
	id, name, project, service string
	image, imageID             string
	exited                     bool
	exitCode                   int
	restart                    string
	env                        []string
	labels                     map[string]string
	ports                      map[string]string   // "3000/tcp" -> host port
	nets                       map[string][]string // network -> extra DNS names
	mounts                     []docker.Mount
	cmd, entrypoint            []string
	workDir, configFiles       string
	oneoff                     bool
}

var idCounter int

func fakeID(name string) string {
	idCounter++
	s := fmt.Sprintf("%x", name+"................................")
	return fmt.Sprintf("%04x", idCounter) + s[:60]
}

func (f *fakeDocker) add(s cspec) docker.ContainerDetails {
	if s.id == "" {
		s.id = fakeID(s.name)
	}
	if s.restart == "" {
		s.restart = "unless-stopped"
	}
	labels := map[string]string{}
	for k, v := range s.labels {
		labels[k] = v
	}
	if s.project != "" {
		labels[LabelProject] = s.project
		labels[LabelService] = s.service
		labels[LabelNumber] = "1"
		labels[LabelOneoff] = "False"
		if s.oneoff {
			labels[LabelOneoff] = "True"
		}
		if s.workDir != "" {
			labels[LabelWorkingDir] = s.workDir
		}
		if s.configFiles != "" {
			labels[LabelConfigFiles] = s.configFiles
		}
	}
	d := docker.ContainerDetails{ID: s.id, Name: "/" + s.name, Image: s.imageID}
	d.Config = docker.ContainerConfig{Env: s.env, Image: s.image, Labels: labels, Cmd: s.cmd, Entrypoint: s.entrypoint}
	if s.exited {
		d.State = docker.ContainerState{Status: "exited", ExitCode: s.exitCode}
	} else {
		d.State = docker.ContainerState{Status: "running", Running: true}
	}
	d.HostConfig.RestartPolicy = docker.RestartPolicy{Name: s.restart}
	d.NetworkSettings.Ports = map[string][]docker.PortBinding{}
	d.HostConfig.PortBindings = map[string][]docker.PortBinding{}
	for p, hp := range s.ports {
		d.HostConfig.PortBindings[p] = []docker.PortBinding{{HostPort: hp}}
		if !s.exited {
			d.NetworkSettings.Ports[p] = []docker.PortBinding{{HostIP: "0.0.0.0", HostPort: hp}}
		}
	}
	d.NetworkSettings.Networks = map[string]docker.EndpointSettings{}
	nets := s.nets
	if nets == nil && s.project != "" {
		nets = map[string][]string{s.project + "_default": nil}
	}
	for n, extra := range nets {
		dns := []string{s.name, s.id[:12]}
		aliases := []string{s.name}
		if s.service != "" {
			dns = append(dns, s.service)
			aliases = append(aliases, s.service)
		}
		d.NetworkSettings.Networks[n] = docker.EndpointSettings{Aliases: append(aliases, extra...), DNSNames: append(dns, extra...)}
	}
	d.Mounts = s.mounts
	f.containers = append(f.containers, d)
	return d
}

func (f *fakeDocker) image(id string, env []string, entrypoint, cmd []string) {
	f.images[id] = docker.Image{ID: id, Config: docker.ImageConfig{Env: env, Entrypoint: entrypoint, Cmd: cmd}}
}

// loadRecorded reads a testdata file of recorded engine answers.
func loadRecorded(t *testing.T, f *fakeDocker, name string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Containers []docker.ContainerDetails
		Images     map[string]docker.Image
		Volumes    []docker.VolumeSize
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	f.containers = append(f.containers, rec.Containers...)
	for k, v := range rec.Images {
		f.images[k] = v
	}
	f.volumes = append(f.volumes, rec.Volumes...)
}

// ---------- a fake file system ----------

type fakeFS struct {
	files map[string]string
	dirs  map[string]bool
}

func newFS() *fakeFS { return &fakeFS{files: map[string]string{}, dirs: map[string]bool{}} }

func fsKey(p string) string { return strings.ToLower(filepath.Clean(p)) }

func (f *fakeFS) write(p, body string) { f.files[fsKey(p)] = body }
func (f *fakeFS) mkdir(p string)       { f.dirs[fsKey(p)] = true }

// clone makes dir a Git clone with an origin remote and HEAD (a branch name,
// or a commit for a detached HEAD).
func (f *fakeFS) clone(dir, origin, head string) {
	f.write(filepath.Join(dir, ".git", "config"), "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = "+origin+"\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n")
	if len(head) == 40 {
		f.write(filepath.Join(dir, ".git", "HEAD"), head+"\n")
		return
	}
	f.write(filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/"+head+"\n")
	f.write(filepath.Join(dir, ".git", "refs", "heads", head), "0123456789abcdef0123456789abcdef01234567\n")
}

func (f *fakeFS) ReadFile(name string) ([]byte, error) {
	if b, ok := f.files[fsKey(name)]; ok {
		return []byte(b), nil
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func (f *fakeFS) Stat(name string) (fs.FileInfo, error) {
	k := fsKey(name)
	if _, ok := f.files[k]; ok {
		return fileInfo{name: filepath.Base(name)}, nil
	}
	if f.dirs[k] {
		return fileInfo{name: filepath.Base(name), dir: true}, nil
	}
	for p := range f.files {
		if strings.HasPrefix(p, k+`\`) {
			return fileInfo{name: filepath.Base(name), dir: true}, nil
		}
	}
	return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
}

type fileInfo struct {
	name string
	dir  bool
}

func (i fileInfo) Name() string { return i.name }
func (i fileInfo) Size() int64  { return 0 }
func (i fileInfo) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (i fileInfo) ModTime() time.Time { return time.Time{} }
func (i fileInfo) IsDir() bool        { return i.dir }
func (i fileInfo) Sys() any           { return nil }

// ---------- a fake inspector ----------

type fakeInspector struct {
	calls []string
	// node, when set, is the project's own Node version and where it came
	// from ("-" for none: the project pins nothing).
	node, nodeFrom string
	// root and ws, when set, are the app folder and workspace detection
	// finds.
	root string
	ws   *detect.Workspace
}

func (fi *fakeInspector) inspect(srcDir, rootDir string) (detect.Result, error) {
	fi.calls = append(fi.calls, srcDir+"|"+rootDir)
	node, from := "22", ""
	switch fi.node {
	case "":
	case "-":
		node, from = "", detect.NodeFromDefault
	default:
		node, from = fi.node, fi.nodeFrom
	}
	if fi.root != "" {
		rootDir = fi.root
	}
	return detect.Result{Type: detect.TypeNext, RootDir: rootDir, Workspace: fi.ws, InWorkspace: fi.ws != nil, PackageManager: "pnpm", NodeVersion: node, NodeVersionFrom: from,
		InstallCommand: "pnpm install --frozen-lockfile", BuildCommand: "pnpm run build", StartCommand: "next start", HealthPath: "/",
		Problems: []detect.Problem{{Code: detect.ProblemNoLockfile, Message: "There is no lockfile."}}}, nil
}

// ---------- helpers ----------

type env struct {
	dk  *fakeDocker
	fs  *fakeFS
	ins *fakeInspector
}

func newEnv() *env { return &env{dk: newFake(), fs: newFS(), ins: &fakeInspector{}} }

func (e *env) scanner(t *testing.T) *Scanner {
	t.Helper()
	s, err := New(Options{Docker: e.dk, FS: e.fs, Inspect: e.ins.inspect, ManagedPostgresMajor: 18,
		ManagedExtensions: []string{"pgcrypto", "uuid-ossp", "citext", "pg_trgm", "hstore"}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *env) plan(t *testing.T, project string) Plan {
	t.Helper()
	p, err := e.scanner(t).Plan(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func setting(t *testing.T, p Plan, name string) Setting {
	t.Helper()
	for _, s := range p.Settings {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no setting %s in %+v", name, p.Settings)
	return Setting{}
}

func hasAttention(p Plan, kind, needle string) bool {
	for _, a := range p.Attention {
		if a.Kind == kind && strings.Contains(a.Message+" "+a.Setting+" "+a.Service, needle) {
			return true
		}
	}
	return false
}

func stopNames(p Plan) []string {
	var out []string
	for _, s := range p.Stop {
		out = append(out, s.Container+"/"+s.Role+"/"+s.RestartPolicy)
	}
	sort.Strings(out)
	return out
}

func pgOK(version, num string, dbs [][2]string, ext ...string) *pgFake {
	return &pgFake{version: version, versionNum: num, dbs: dbs, ext: ext}
}
