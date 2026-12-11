//go:build windows

package deploy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/proxy"
	"nextserver/internal/source"
	"nextserver/internal/store"
	"nextserver/internal/supervisor"
	"nextserver/internal/supervisor/fakerunner"
	"nextserver/internal/tools"
)

type fakeTools struct {
	dir     string
	removed *atomic.Int32 // RemovePnpm calls
}

func (f fakeTools) ResolveNodeVersion(ctx context.Context, dir, override string) (tools.NodeResolution, error) {
	if override == "24" { // a site that pins Node 24
		return tools.NodeResolution{Version: "v24.1.0", Source: "site setting"}, nil
	}
	return tools.NodeResolution{Version: "v22.1.0", Source: "newest LTS"}, nil
}
func (f fakeTools) EnsureNode(ctx context.Context, v string, p tools.ProgressFunc) (tools.Node, error) {
	if p != nil {
		p(tools.Progress{Tool: "node", Version: v, Phase: tools.PhaseDownload, Done: 1 << 20, Total: 30 << 20})
	}
	d := filepath.Join(f.dir, "node", v)
	return tools.Node{Version: v, Dir: d, Exe: filepath.Join(d, "node.exe"), NpmCLI: filepath.Join(d, "npm-cli.js")}, nil
}
func (f fakeTools) EnsurePnpm(ctx context.Context, v string, p tools.ProgressFunc) (tools.Pnpm, error) {
	d := filepath.Join(f.dir, "pnpm", v)
	return tools.Pnpm{Version: v, Dir: d, Exe: filepath.Join(d, "pnpm.exe")}, nil
}
func (f fakeTools) RemovePnpm(v string) error {
	f.removed.Add(1)
	return nil
}

type fakeEnv struct {
	mu     sync.Mutex
	vars   map[string]string
	hidden []string
	starts int
}

func (f *fakeEnv) HiddenEnv(ctx context.Context, s store.Site) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.hidden...)
}

func (f *fakeEnv) SiteVars(ctx context.Context, s store.Site) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.vars {
		out[k] = v
	}
	return out, nil
}
func (f *fakeEnv) ActionsKey(ctx context.Context, s store.Site) (string, error) {
	return "key-" + s.Name, nil
}

// SuppliedEnv supplies SUPPLIED_<SITE> to every site and REDIS_URL to the
// site "cache", and counts the starts.
func (f *fakeEnv) SuppliedEnv(ctx context.Context, s store.Site, start bool) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if start {
		f.starts++
	}
	out := map[string]string{"SUPPLIED_" + strings.ToUpper(s.Name): "1"}
	if s.Name == "cache" {
		out["REDIS_URL"] = "redis://default:pw@127.0.0.1:6380/0"
	}
	return out, nil
}

type world struct {
	t            *testing.T
	st           *store.Store
	px           *proxy.Proxy
	sup          *supervisor.Supervisor
	dep          *Deployer
	run          *fakerunner.Runner
	layout       paths.Layout
	env          *fakeEnv
	buildGate    chan struct{} // if set, builds wait for it
	failBuild    atomic.Bool
	lockMismatch atomic.Bool
	unhealthy    atomic.Bool
	brokenPnpm   atomic.Int32 // this many pnpm --version runs fail
	// hook, if set, runs every command that is not an install, a build or
	// pnpm --version (release commands); ok false falls through.
	hook        func(spec proc.Spec, stdout, stderr io.Writer) (code int, ok bool)
	pnpmRemoved atomic.Int32
	mu          sync.Mutex
	events      []string
	details     []string // health step details, in order
}

func newWorld(t *testing.T) *world {
	t.Helper()
	root := t.TempDir()
	l, _ := paths.New(root)
	l.EnsureBase()
	st, err := store.Open(context.Background(), l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	w := &world{t: t, st: st, px: proxy.New(proxy.Options{}), layout: l, env: &fakeEnv{vars: map[string]string{"API_URL": "https://api", "PORT": "1"}}}
	w.run = fakerunner.New(w.behave)
	w.dep = New(Options{Layout: l, Store: st, Runner: w.run, Tools: fakeTools{dir: filepath.Join(root, "tools"), removed: &w.pnpmRemoved}, Sources: source.NewSources(),
		Env: w.env, HealthTimeout: 3 * time.Second,
		OnDeploy: func(d store.Deploy, m Meta) {
			w.mu.Lock()
			w.events = append(w.events, fmt.Sprintf("%d:%s:%s", d.ID, d.Status, m.Running()))
			if s := m.Step(StepHealth); s != nil && s.Detail != "" {
				w.details = append(w.details, s.Detail)
			}
			w.mu.Unlock()
		}})
	w.sup = supervisor.New(supervisor.Options{Layout: l, Runner: w.run, Proxy: w.px, Resolver: w.dep, StopTimeout: time.Second,
		DrainTimeout: 2 * time.Second, HealthTimeout: 3 * time.Second, BackoffBase: 20 * time.Millisecond})
	w.dep.o.Supervisor = w.sup
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		w.dep.Close(ctx)
		w.sup.Close(ctx)
	})
	return w
}

// behave fakes node/pnpm: installs create node_modules, builds create
// output, processes with PORT serve HTTP.
func (w *world) behave(spec proc.Spec) fakerunner.Behavior {
	args := strings.Join(spec.Args, " ")
	if fakerunner.Env(spec, "PORT") != "" {
		if _, err := os.Stat(filepath.Join(spec.Dir, "unreach.txt")); err == nil {
			// An app whose database is out of reach: it prints the error and
			// keeps retrying, never answering.
			return fakerunner.Behavior{Run: func(ctx context.Context, spec proc.Spec, stdout, stderr io.Writer) int {
				fmt.Fprintln(stdout, "▲ Next.js 16.4.6")
				for _, l := range sampleOutput {
					fmt.Fprintln(stderr, l)
				}
				<-ctx.Done()
				return 1
			}}
		}
		if _, err := os.Stat(filepath.Join(spec.Dir, "spinner.txt")); err == nil {
			// A migration tool hiding behind a spinner (stall_test.go).
			return fakerunner.Behavior{Run: func(ctx context.Context, spec proc.Spec, stdout, stderr io.Writer) int {
				fmt.Fprintln(stdout, "[migrate] drizzle-kit migrate")
				for i := 0; ; i++ {
					fmt.Fprintf(stdout, "\r%c Applying migrations... (%ds)", []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")[i%10], i/10)
					select {
					case <-ctx.Done():
						return 1
					case <-time.After(50 * time.Millisecond):
					}
				}
			}}
		}
		if _, err := os.Stat(filepath.Join(spec.Dir, "notbuilt.txt")); err == nil {
			// The start runs a file the build didn't make.
			return fakerunner.Behavior{Run: func(ctx context.Context, spec proc.Spec, stdout, stderr io.Writer) int {
				fmt.Fprintf(stderr, "Error: Cannot find module '%s'\n", filepath.Join(spec.Dir, "apps", "server", "dist", "index.js"))
				fmt.Fprintln(stderr, "  code: 'MODULE_NOT_FOUND',")
				return 1
			}}
		}
		if _, err := os.Stat(filepath.Join(spec.Dir, "crash.txt")); err == nil {
			return fakerunner.Behavior{Run: func(ctx context.Context, spec proc.Spec, stdout, stderr io.Writer) int {
				fmt.Fprintln(stdout, "\x1b[32m▲ Next.js 16.4.6\x1b[39m")
				fmt.Fprintln(stdout, "")
				fmt.Fprintln(stderr, "Invalid environment. APP_ENV: Invalid option; REDIS_URL: missing")
				return 1
			}}
		}
		project := spec.Dir
		standalone := filepath.Base(spec.Dir) == "standalone"
		if standalone {
			project = filepath.Dir(filepath.Dir(spec.Dir)) // <app>/.next/standalone
		}
		marker := func(name string) bool {
			_, err := os.Stat(filepath.Join(project, name))
			return err == nil
		}
		if !standalone && marker("nextstart-exit.txt") {
			// next start that cannot run this app: Next's warning, then a crash.
			return fakerunner.Behavior{Run: func(ctx context.Context, spec proc.Spec, stdout, stderr io.Writer) int {
				fmt.Fprintln(stderr, ` ⚠ "next start" does not work with "output: standalone" configuration. Use "node .next/standalone/server.js" instead.`)
				fmt.Fprintln(stderr, "Error: Cannot find module 'missing-thing'")
				return 1
			}}
		}
		if (!standalone && marker("nextstart-500.txt")) || (standalone && marker("standalone-500.txt")) {
			return fakerunner.Behavior{Serve: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { rw.WriteHeader(500) })}
		}
		if w.unhealthy.Load() {
			return fakerunner.Behavior{Serve: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { rw.WriteHeader(500) })}
		}
		page, _ := os.ReadFile(filepath.Join(spec.Dir, "page.txt"))
		rel := fakerunner.Env(spec, EnvReleaseID)
		return fakerunner.Behavior{Serve: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				time.Sleep(300 * time.Millisecond)
			}
			fmt.Fprintf(rw, "%s|%s", strings.TrimSpace(string(page)), rel)
		})}
	}
	return fakerunner.Behavior{Run: func(ctx context.Context, spec proc.Spec, stdout, stderr io.Writer) int {
		switch {
		case args == "--version": // pnpm's check: the folder name is the version
			if w.brokenPnpm.Add(-1) >= 0 {
				fmt.Fprintf(stderr, "Error: Cannot find module '%s'\n", filepath.Join(filepath.Dir(spec.Path), "dist", "pnpm.mjs"))
				return 1
			}
			fmt.Fprintln(stdout, filepath.Base(filepath.Dir(spec.Path)))
			return 0
		case strings.Contains(args, "install"):
			if _, err := os.Stat(filepath.Join(spec.Dir, "deprecated.txt")); err == nil {
				fmt.Fprintln(stderr, "npm warn deprecated")
				fmt.Fprintln(stderr, "npm warn old lockfile")
				fmt.Fprintln(stderr, "npm warn old lockfile The package-lock.json file was created with an old version of npm,")
				for i := 0; i < 97; i++ {
					fmt.Fprintf(stderr, "npm warn deprecated pkg%d@1.0.0: no longer supported\n", i)
				}
				fmt.Fprint(stdout, "added 1500 packages")
			}
			if _, err := os.Stat(filepath.Join(spec.Dir, "native.txt")); err == nil {
				// npm ci compiling gl and canvas with node-gyp on a PC
				// without Python (a real log, testdata).
				b, _ := os.ReadFile(filepath.Join("testdata", "native-gyp-npm.log"))
				stderr.Write(b)
				return 1
			}
			if w.lockMismatch.Load() {
				fmt.Fprintln(stderr, " ERR_PNPM_FROZEN_LOCKFILE_WITH_OUTDATED_LOCKFILE  Cannot install with frozen-lockfile")
				return 1
			}
			os.MkdirAll(filepath.Join(spec.Dir, "node_modules", "next"), 0o755)
			fmt.Fprintln(stdout, "Packages: +3")
			return 0
		case strings.Contains(args, "build"):
			if w.buildGate != nil {
				select {
				case <-w.buildGate:
				case <-ctx.Done():
					return 1
				}
			}
			if w.failBuild.Load() {
				fmt.Fprintln(stderr, "Type error: nope")
				return 1
			}
			if code := w.assetBuild(spec, stderr); code != 0 {
				return code
			}
			if _, err := os.Stat(filepath.Join(spec.Dir, "openssl.txt")); err == nil && !strings.Contains(fakerunner.Env(spec, "NODE_OPTIONS"), "--openssl-legacy-provider") {
				fmt.Fprintln(stderr, "Error: error:0308010C:digital envelope routines::unsupported")
				fmt.Fprintln(stderr, "  code: 'ERR_OSSL_EVP_UNSUPPORTED'")
				return 1
			}
			if _, err := os.Stat(filepath.Join(spec.Dir, "nopath.txt")); err == nil {
				// A Docker project's build: it writes into ASSET_DIR, /data/assets
				// unless set, which doesn't exist here.
				dir := fakerunner.Env(spec, "ASSET_DIR")
				if dir == "" {
					dir = "/data/assets"
				}
				if fi, err := os.Stat(dir); strings.HasPrefix(dir, "/") || err != nil || !fi.IsDir() {
					fmt.Fprintf(stderr, "Error: ENOENT: no such file or directory, mkdir '%s'\n", dir)
					fmt.Fprintln(stderr, "    at Object.mkdirSync (node:fs:1372:26)")
					return 1
				}
			}
			if _, err := os.Stat(filepath.Join(spec.Dir, "standalone.txt")); err == nil {
				sa := filepath.Join(spec.Dir, ".next", "standalone")
				os.MkdirAll(filepath.Join(sa, ".next", "server"), 0o755)
				os.WriteFile(filepath.Join(sa, "server.js"), []byte("//"), 0o644)
				os.MkdirAll(filepath.Join(spec.Dir, ".next", "static", "chunks"), 0o755)
				os.WriteFile(filepath.Join(spec.Dir, ".next", "static", "chunks", "a.js"), []byte("js"), 0o644)
			}
			if fakerunner.Env(spec, "API_URL") != "https://api" || fakerunner.Env(spec, EnvActionsKey) == "" || fakerunner.Env(spec, EnvReleaseID) == "" {
				fmt.Fprintln(stderr, "missing env")
				return 2
			}
			os.MkdirAll(filepath.Join(spec.Dir, "dist"), 0o755)
			os.WriteFile(filepath.Join(spec.Dir, "dist", "index.html"), []byte("<static>"), 0o644)
			os.MkdirAll(filepath.Join(spec.Dir, ".next"), 0o755)
			return 0
		}
		if w.hook != nil {
			if code, ok := w.hook(spec, stdout, stderr); ok {
				return code
			}
		}
		return 0
	}}
}

func (w *world) site(name string, typ store.SiteType, files map[string]string) (store.Site, string) {
	w.t.Helper()
	src := filepath.Join(w.t.TempDir(), name)
	for f, body := range files {
		p := filepath.Join(src, filepath.FromSlash(f))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	s := store.Site{Name: name, Type: typ, SourceKind: store.SourceLocal, SourceLocation: src, Enabled: true, HealthPath: "/",
		Commands: store.Commands{Install: "pnpm install --frozen-lockfile", Build: "pnpm run build", Start: "next start"}}
	if typ == store.SiteStatic {
		s.Commands.Start, s.OutputDir = "", "dist"
	}
	s, err := w.st.CreateSite(context.Background(), s, store.PortRange{Min: 46100, Max: 46999, Block: 4})
	if err != nil {
		w.t.Fatal(err)
	}
	w.sup.Register(supervisor.SiteConfig{Name: name, Static: typ == store.SiteStatic, PortBase: s.PortBase, PortCount: s.PortCount})
	w.px.SetSite(name, nil)
	return s, src
}

func nextFiles(page string) map[string]string {
	return map[string]string{
		"package.json":   `{"packageManager":"pnpm@12.18.0","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
		"page.txt":       page,
	}
}

func (w *world) deploy(siteID int64, trig store.DeployTrigger, opts ...func(*Request)) (store.Deploy, Meta) {
	w.t.Helper()
	req := Request{SiteID: siteID, Trigger: trig}
	for _, o := range opts {
		o(&req)
	}
	d, _, err := w.dep.Enqueue(context.Background(), req)
	if err != nil {
		w.t.Fatal(err)
	}
	return d, w.wait(d.ID)
}

func (w *world) wait(id int64) Meta {
	w.t.Helper()
	if ch := w.dep.Done(id); ch != nil {
		select {
		case <-ch:
		case <-time.After(20 * time.Second):
			w.t.Fatalf("deploy %d did not finish", id)
		}
	}
	d, err := w.st.GetDeploy(context.Background(), id)
	if err != nil {
		w.t.Fatal(err)
	}
	return ParseMeta(d.Meta)
}

func (w *world) get(host, path string) (int, string) {
	req := httptest.NewRequest("GET", "http://"+host+path, nil)
	rec := httptest.NewRecorder()
	w.px.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func stepSummary(m Meta) string {
	var parts []string
	for _, s := range m.Steps {
		parts = append(parts, s.Name+"="+string(s.Status))
	}
	return strings.Join(parts, " ")
}

func TestNextDeployRedeployRollbackPrune(t *testing.T) {
	w := newWorld(t)
	site, src := w.site("shop", store.SiteNext, nextFiles("v1"))
	ctx := context.Background()

	d1, m1 := w.deploy(site.ID, store.TriggerCreate)
	if got := stepSummary(m1); got != "fetch=succeeded install=succeeded build=succeeded start=succeeded health=succeeded swap=succeeded prune=succeeded" {
		t.Fatalf("first deploy steps: %s (error %+v)", got, m1.Error)
	}
	d1, _ = w.st.GetDeploy(ctx, d1.ID)
	if d1.Status != store.DeploySucceeded || d1.Number != 1 || d1.ReleaseID == 0 || !m1.Finished {
		t.Fatalf("%+v", d1)
	}
	if code, body := w.get("shop.localhost", "/"); code != 200 || body != fmt.Sprintf("v1|%d", d1.ReleaseID) {
		t.Fatalf("serving %d %q", code, body)
	}
	site, _ = w.st.GetSite(ctx, site.ID)
	if site.CurrentReleaseID != d1.ReleaseID || site.DesiredState != store.DesiredRunning {
		t.Fatalf("site after deploy %+v", site)
	}
	rel1, _ := w.st.GetRelease(ctx, d1.ReleaseID)
	if rel1.Status != store.ReleaseActive || rel1.NodeVersion != "v22.1.0" || rel1.PackageManager != "pnpm@12.18.0" || !strings.HasPrefix(rel1.Ref, "f") {
		t.Fatalf("release %+v", rel1)
	}
	// Build env and start env.
	var sawBuild, sawStart bool
	for _, sp := range w.run.Specs() {
		args := strings.Join(sp.Args, " ")
		if strings.Contains(args, "run build") {
			sawBuild = true
			if fakerunner.Env(sp, "PORT") != "" {
				t.Error("build got PORT")
			}
			if fakerunner.Env(sp, "SUPPLIED_SHOP") != "1" {
				t.Error("build lacks the supplied variables")
			}
		}
		if fakerunner.Env(sp, "PORT") != "" {
			sawStart = true
			if !strings.HasSuffix(sp.Path, "node.exe") || !strings.Contains(args, filepath.Join("node_modules", "next", "dist", "bin", "next")+" start -p ") ||
				fakerunner.Env(sp, "NODE_ENV") != "production" || fakerunner.Env(sp, EnvActionsKey) != "key-shop" || fakerunner.Env(sp, "PORT") == "1" ||
				fakerunner.Env(sp, "SUPPLIED_SHOP") != "1" {
				t.Errorf("start spec %s %v", sp.Path, sp.Args)
			}
		}
	}
	if w.env.starts == 0 {
		t.Error("the supplied variables were never asked for with start")
	}
	if !sawBuild || !sawStart {
		t.Fatal("build or start not run")
	}
	b, _ := os.ReadFile(d1.LogPath)
	if !strings.Contains(string(b), "Packages: +3") || !strings.Contains(string(b), "Ignored the variable PORT") {
		t.Fatalf("deploy log:\n%s", b)
	}

	// Change the folder and deploy while a client loops requests.
	os.WriteFile(filepath.Join(src, "page.txt"), []byte("v2"), 0o644)
	var fails, ok atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				path := "/"
				if i == 0 {
					path = "/slow"
				}
				if code, _ := w.get("shop.localhost", path); code != 200 {
					fails.Add(1)
				} else {
					ok.Add(1)
				}
			}
		}(i)
	}
	d2, m2 := w.deploy(site.ID, store.TriggerManual)
	close(stop)
	wg.Wait()
	if fails.Load() != 0 || ok.Load() == 0 {
		t.Fatalf("requests during swap: %d failed, %d ok", fails.Load(), ok.Load())
	}
	if !strings.Contains(stepSummary(m2), "drain=succeeded") {
		t.Fatalf("second deploy: %s", stepSummary(m2))
	}
	d2, _ = w.st.GetDeploy(ctx, d2.ID)
	if _, body := w.get("shop.localhost", "/"); body != fmt.Sprintf("v2|%d", d2.ReleaseID) {
		t.Fatalf("after redeploy %q", body)
	}
	if r, _ := w.st.GetRelease(ctx, d1.ReleaseID); r.Status != store.ReleaseRetired {
		t.Fatalf("old release status %s", r.Status)
	}

	// Rollback to release 1.
	d3, m3 := w.deploy(site.ID, store.TriggerRollback, func(r *Request) { r.RollbackTo = d1.ReleaseID })
	if got := stepSummary(m3); got != "start=succeeded health=succeeded swap=succeeded drain=succeeded" || m3.RollbackOf == nil || m3.RollbackOf.Number != 1 {
		t.Fatalf("rollback: %s %+v", got, m3.RollbackOf)
	}
	if _, body := w.get("shop.localhost", "/"); body != fmt.Sprintf("v1|%d", d1.ReleaseID) {
		t.Fatalf("after rollback %q", body)
	}
	_ = d3

	// Redeploy rebuilds the current release's snapshot (v1), even though
	// the folder now says v3.
	os.WriteFile(filepath.Join(src, "page.txt"), []byte("v3"), 0o644)
	d4, m4 := w.deploy(site.ID, store.TriggerRedeploy, func(r *Request) { r.FromRelease = d1.ReleaseID })
	if m4.Error != nil {
		t.Fatalf("redeploy: %+v", m4.Error)
	}
	d4, _ = w.st.GetDeploy(ctx, d4.ID)
	if _, body := w.get("shop.localhost", "/"); body != fmt.Sprintf("v1|%d", d4.ReleaseID) {
		t.Fatalf("after redeploy %q", body)
	}

	// More deploys: prune keeps the current one plus three.
	for i := 0; i < 3; i++ {
		os.WriteFile(filepath.Join(src, "page.txt"), []byte(fmt.Sprintf("p%d", i)), 0o644)
		if _, m := w.deploy(site.ID, store.TriggerManual); m.Error != nil {
			t.Fatalf("deploy %d: %+v", i, m.Error)
		}
	}
	rels, _ := w.st.ListReleases(ctx, site.ID)
	kept := 0
	for _, r := range rels {
		_, err := os.Stat(r.Folder)
		if r.Status == store.ReleasePruned {
			if err == nil {
				t.Errorf("pruned release %d still on disk", r.ID)
			}
			continue
		}
		kept++
		if err != nil {
			t.Errorf("kept release %d missing on disk", r.ID)
		}
	}
	if kept != 4 {
		t.Fatalf("kept %d releases, want 4 (current + 3)", kept)
	}
	if n := len(w.run.Running()); n != 1 {
		t.Fatalf("%d processes running, want 1", n)
	}
}

func TestFailuresKeepPreviousRelease(t *testing.T) {
	w := newWorld(t)
	site, src := w.site("blog", store.SiteNext, nextFiles("good"))
	d1, m1 := w.deploy(site.ID, store.TriggerCreate)
	if m1.Error != nil {
		t.Fatal(m1.Error)
	}
	d1, _ = w.st.GetDeploy(context.Background(), d1.ID)
	want := fmt.Sprintf("good|%d", d1.ReleaseID)

	cases := []struct {
		name, code, step string
		set              func(bool)
	}{
		{"build", ErrBuildFailed, StepBuild, w.failBuild.Store},
		{"lockfile", ErrLockfileMismatch, StepInstall, w.lockMismatch.Store},
		{"health", ErrHealthFailed, StepHealth, w.unhealthy.Store},
	}
	for _, c := range cases {
		os.WriteFile(filepath.Join(src, "page.txt"), []byte("bad-"+c.name), 0o644)
		c.set(true)
		d, m := w.deploy(site.ID, store.TriggerManual)
		c.set(false)
		d, _ = w.st.GetDeploy(context.Background(), d.ID)
		if d.Status != store.DeployFailed || m.Error == nil || m.Error.Code != c.code || m.Error.Step != c.step ||
			!strings.HasSuffix(m.Error.Message, "The previous version is still running.") {
			t.Fatalf("%s: %s %+v (%s)", c.name, d.Status, m.Error, stepSummary(m))
		}
		if s := m.Step(c.step); s.Status != StepFailed {
			t.Fatalf("%s: step %+v", c.name, s)
		}
		if code, body := w.get("blog.localhost", "/"); code != 200 || body != want {
			t.Fatalf("%s: previous release not serving: %d %q", c.name, code, body)
		}
		// A release that failed after its build is kept for "Try again".
		wantStatus := store.ReleaseFailed
		if afterBuild(c.step) {
			wantStatus = store.ReleaseResumable
		}
		if r, _ := w.st.GetRelease(context.Background(), d.ReleaseID); r.Status != wantStatus {
			t.Fatalf("%s: failed release status %s, want %s", c.name, r.Status, wantStatus)
		}
	}
	// Blocking source problem: package.json removed.
	os.Remove(filepath.Join(src, "package.json"))
	_, m := w.deploy(site.ID, store.TriggerManual)
	if m.Error == nil || m.Error.Code != ErrSourceProblem || m.Error.Step != StepFetch {
		t.Fatalf("source problem: %+v", m.Error)
	}
	if n := len(w.run.Running()); n != 1 {
		t.Fatalf("%d processes running after failures, want 1", n)
	}
}

// A failed first deploy followed by a successful deploy of the same source
// (same release folder name) must not have its folder pruned away.
func TestRetryAfterFailedDeployKeepsFolder(t *testing.T) {
	w := newWorld(t)
	site, _ := w.site("again", store.SiteNext, nextFiles("same"))
	w.failBuild.Store(true)
	_, m1 := w.deploy(site.ID, store.TriggerCreate)
	w.failBuild.Store(false)
	if m1.Error == nil || m1.Error.Code != ErrBuildFailed {
		t.Fatalf("first deploy: %+v", m1.Error)
	}
	d2, m2 := w.deploy(site.ID, store.TriggerManual)
	if m2.Error != nil {
		t.Fatalf("second deploy: %+v (%s)", m2.Error, stepSummary(m2))
	}
	d2, _ = w.st.GetDeploy(context.Background(), d2.ID)
	rel, _ := w.st.GetRelease(context.Background(), d2.ReleaseID)
	if _, err := os.Stat(rel.Folder); err != nil {
		t.Fatalf("current release folder was removed: %v", err)
	}
	if code, body := w.get("again.localhost", "/"); code != 200 || body != fmt.Sprintf("same|%d", d2.ReleaseID) {
		t.Fatalf("not serving: %d %q", code, body)
	}
}

func TestQueueCancelAndStatic(t *testing.T) {
	w := newWorld(t)
	w.buildGate = make(chan struct{})
	a, _ := w.site("aaa", store.SiteNext, nextFiles("a"))
	b, _ := w.site("bbb", store.SiteStatic, map[string]string{"package.json": `{"scripts":{"build":"vite build"}}`, "page.txt": "b"})
	c, _ := w.site("ccc", store.SiteNext, nextFiles("c"))
	ctx := context.Background()

	da, _, err := w.dep.Enqueue(ctx, Request{SiteID: a.ID, Trigger: store.TriggerCreate})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.dep.Enqueue(ctx, Request{SiteID: a.ID, Trigger: store.TriggerManual}); err != ErrInProgress {
		t.Fatalf("second deploy of a site: %v", err)
	}
	db, _, _ := w.dep.Enqueue(ctx, Request{SiteID: b.ID, Trigger: store.TriggerCreate})
	dc, _, _ := w.dep.Enqueue(ctx, Request{SiteID: c.ID, Trigger: store.TriggerCreate})
	// a holds the build slot (waiting in build); b and c are queued.
	deadline := time.Now().Add(5 * time.Second)
	for {
		dep, m, _ := w.dep.Live(da.ID)
		if dep.Status == store.DeployRunning && m.Running() == StepBuild {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a not building: %s %s", dep.Status, stepSummary(m))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p := w.dep.QueuePosition(db.ID); p != 1 {
		t.Fatalf("b position %d", p)
	}
	if p := w.dep.QueuePosition(dc.ID); p != 2 {
		t.Fatalf("c position %d", p)
	}
	// Cancel queued b: c moves up.
	if err := w.dep.Cancel(ctx, db.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := w.st.GetDeploy(ctx, db.ID); got.Status != store.DeployCanceled {
		t.Fatalf("b status %s", got.Status)
	}
	if p := w.dep.QueuePosition(dc.ID); p != 1 {
		t.Fatalf("c position after cancel %d", p)
	}
	// Cancel running a (in build): cancelled, build step cancelled.
	if err := w.dep.Cancel(ctx, da.ID); err != nil {
		t.Fatal(err)
	}
	ga, _ := w.st.GetDeploy(ctx, da.ID)
	ma := ParseMeta(ga.Meta)
	if ga.Status != store.DeployCanceled || ma.Step(StepBuild).Status != StepCancelled || ma.Step(StepStart).Status != StepPending {
		t.Fatalf("a after cancel: %s %s", ga.Status, stepSummary(ma))
	}
	if code, _ := w.get("aaa.localhost", "/"); code != 503 {
		t.Fatalf("cancelled first deploy serves: %d", code)
	}
	// c gets the slot.
	close(w.buildGate)
	mc := w.wait(dc.ID)
	if mc.Error != nil {
		t.Fatalf("c: %+v", mc.Error)
	}
	// Static site deploy.
	_, mb := w.deploy(b.ID, store.TriggerManual)
	if got := stepSummary(mb); got != "fetch=succeeded install=succeeded build=succeeded swap=succeeded prune=succeeded" {
		t.Fatalf("static: %s %+v", got, mb.Error)
	}
	if code, body := w.get("bbb.localhost", "/some/route"); code != 200 || body != "<static>" {
		t.Fatalf("static serving %d %q", code, body)
	}
	if st, _ := w.sup.Snapshot("bbb"); st.Status != supervisor.StatusRunning {
		t.Fatalf("static status %s", st.Status)
	}
}

func TestRecover(t *testing.T) {
	w := newWorld(t)
	site, _ := w.site("rec", store.SiteNext, nextFiles("x"))
	ctx := context.Background()
	m := Meta{Steps: []Step{{Name: StepFetch, Status: StepSucceeded}, {Name: StepInstall, Status: StepRunning}}}
	d, _ := w.st.CreateDeploy(ctx, store.Deploy{SiteID: site.ID, Status: store.DeployRunning, Meta: m.encode()})
	rel, _ := w.st.CreateRelease(ctx, store.Release{SiteID: site.ID, Ref: "half", Folder: filepath.Join(w.layout.ReleasesDir("rec"), "half")})
	os.MkdirAll(rel.Folder, 0o755)
	os.MkdirAll(filepath.Join(w.layout.ReleasesDir("rec"), ".tmp-99"), 0o755)
	n, err := w.dep.Recover(ctx)
	if err != nil || n != 1 {
		t.Fatalf("recovered %d %v", n, err)
	}
	got, _ := w.st.GetDeploy(ctx, d.ID)
	gm := ParseMeta(got.Meta)
	if got.Status != store.DeployFailed || gm.Error == nil || gm.Error.Code != ErrInterrupted || gm.Error.Step != StepInstall || gm.Step(StepInstall).Status != StepFailed || !gm.Finished {
		t.Fatalf("%+v %+v", got, gm)
	}
	if r, _ := w.st.GetRelease(ctx, rel.ID); r.Status != store.ReleaseFailed {
		t.Fatalf("release %s", r.Status)
	}
	for _, p := range []string{rel.Folder, filepath.Join(w.layout.ReleasesDir("rec"), ".tmp-99")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s not removed", p)
		}
	}
}

func TestStepsFor(t *testing.T) {
	s := store.Site{Type: store.SiteNode, Commands: store.Commands{Release: "pnpm db:migrate"}}
	if got := strings.Join(StepsFor(s, store.TriggerManual, false), ","); got != "fetch,install,release,start,health,swap,prune" {
		t.Fatal(got)
	}
	s.Type, s.Commands = store.SiteStatic, store.Commands{Build: "npm run build"}
	if got := strings.Join(StepsFor(s, store.TriggerManual, true), ","); got != "fetch,install,build,swap,prune" {
		t.Fatal(got)
	}
	if got := strings.Join(StepsFor(s, store.TriggerRollback, true), ","); got != "swap" {
		t.Fatal(got)
	}
}

// A prebuilt static site from a folder: dist is gitignored but is the site,
// tool folders are left out, and the log names the step "copy files".
func TestFolderCopyPrebuiltStatic(t *testing.T) {
	w := newWorld(t)
	site, _ := w.site("pre", store.SiteStatic, map[string]string{
		".gitignore":          "dist\n.env\n",
		".env":                "A=1",
		"package.json":        `{"name":"pre"}`,
		"dist/index.html":     "<prebuilt>",
		".claude/big.bin":     "x",
		".tmp/cache/one.bin":  "x",
		"node_modules/x/a.js": "x",
	})
	site.Commands.Install, site.Commands.Build = "", ""
	ctx := context.Background()
	site, err := w.st.UpdateSite(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	var from int64
	for _, trig := range []store.DeployTrigger{store.TriggerCreate, store.TriggerRedeploy} {
		d, m := w.deploy(site.ID, trig, func(r *Request) { r.FromRelease = from })
		if m.Error != nil {
			t.Fatalf("%s: %+v (%s)", trig, m.Error, stepSummary(m))
		}
		if code, body := w.get("pre.localhost", "/"); code != 200 || body != "<prebuilt>" {
			t.Fatalf("%s: serving %d %q", trig, code, body)
		}
		d, _ = w.st.GetDeploy(ctx, d.ID)
		b, _ := os.ReadFile(d.LogPath)
		log := string(b)
		if !strings.Contains(log, "Step copy files started.") || !strings.Contains(log, "Step copy files finished") {
			t.Fatalf("%s: step not named copy files:\n%s", trig, log)
		}
		if trig == store.TriggerCreate && !strings.Contains(log, "Copied 4 files (") {
			t.Fatalf("summary missing:\n%s", log)
		}
		if trig == store.TriggerCreate && !strings.Contains(log, "Left out 3 folders not needed to run the site.") {
			t.Fatalf("left-out count missing:\n%s", log)
		}
		rel, _ := w.st.GetRelease(ctx, d.ReleaseID)
		if _, err := os.Stat(filepath.Join(rel.Folder, ".env")); err != nil {
			t.Fatalf("%s: .env not copied", trig)
		}
		from = d.ReleaseID
	}
}

func TestCopySummary(t *testing.T) {
	for _, c := range []struct {
		res  source.Result
		want string
	}{
		{source.Result{Files: 1932, Bytes: 48 << 20, LeftOutDirs: 6}, "Copied 1,932 files (48.0 MB). Left out 6 folders not needed to run the site."},
		{source.Result{Files: 3, Bytes: 10, LeftOutDirs: 1, LeftOutFiles: 2}, "Copied 3 files (10 bytes). Left out 1 folder and 2 files not needed to run the site."},
		{source.Result{Files: 1234567, Bytes: 3 << 30}, "Copied 1,234,567 files (3.0 GB)."},
		{source.Result{Files: 17383, Bytes: 3<<30 + 10<<20, Linked: 16971, LinkedBytes: 3 << 30, LeftOutDirs: 42},
			"Copied 412 files (10.0 MB). Reused 16,971 unchanged files (3.0 GB) from the last deploy. Left out 42 folders not needed to run the site."},
	} {
		if got := copySummary(c.res); got != c.want {
			t.Errorf("got %q want %q", got, c.want)
		}
	}
}

// Failed and pruned releases take their file list with them; a deploy
// that cannot read the list copies everything.
func TestReleaseFileLists(t *testing.T) {
	w := newWorld(t)
	files := nextFiles("v1")
	files["public/a.png"] = "png"
	site, src := w.site("lists", store.SiteNext, files)
	ctx := context.Background()
	d1, _ := w.deploy(site.ID, store.TriggerCreate)
	d1, _ = w.st.GetDeploy(ctx, d1.ID)
	r1, _ := w.st.GetRelease(ctx, d1.ReleaseID)
	if _, err := os.Stat(source.ManifestPath(r1.Folder)); err != nil {
		t.Fatal(err)
	}
	w.failBuild.Store(true)
	os.WriteFile(filepath.Join(src, "page.txt"), []byte("v2"), 0o644)
	d2, _ := w.deploy(site.ID, store.TriggerManual)
	d2, _ = w.st.GetDeploy(ctx, d2.ID)
	r2, _ := w.st.GetRelease(ctx, d2.ReleaseID)
	w.failBuild.Store(false)
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, errDir := os.Stat(r2.Folder)
		_, errList := os.Stat(source.ManifestPath(r2.Folder))
		if errDir != nil && errList != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("failed release or its file list left behind")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A damaged list: everything is copied, the deploy still works.
	os.WriteFile(source.ManifestPath(r1.Folder), []byte("junk"), 0o644)
	d3, m3 := w.deploy(site.ID, store.TriggerManual)
	if m3.Error != nil {
		t.Fatal(m3.Error)
	}
	d3, _ = w.st.GetDeploy(ctx, d3.ID)
	if b, _ := os.ReadFile(d3.LogPath); strings.Contains(string(b), "Reused") {
		t.Fatalf("reused files without a list:\n%s", b)
	}
	if b, _ := os.ReadFile(d3.LogPath); !strings.Contains(string(b), "Copied 4 files") {
		t.Fatalf("log:\n%s", b)
	}
}

// A pnpm that does not print its version (like a pnpm 11 folder without
// dist\pnpm.mjs) is removed and installed again; if it still fails, the step
// fails with a plain message and the folder is removed again.
func TestBrokenPnpmReinstalled(t *testing.T) {
	w := newWorld(t)
	site, _ := w.site("pm", store.SiteNext, nextFiles("ok"))
	w.brokenPnpm.Store(1)
	d, m := w.deploy(site.ID, store.TriggerCreate)
	if m.Error != nil {
		t.Fatalf("%+v (%s)", m.Error, stepSummary(m))
	}
	if n := w.pnpmRemoved.Load(); n != 1 {
		t.Fatalf("RemovePnpm called %d times, want 1", n)
	}
	d, _ = w.st.GetDeploy(context.Background(), d.ID)
	b, _ := os.ReadFile(d.LogPath)
	if !strings.Contains(string(b), "pnpm 12.18.0 in ") || !strings.Contains(string(b), "does not run") || !strings.Contains(string(b), "Installing it again.") {
		t.Fatalf("no reinstall note:\n%s", b)
	}

	// A passing check is remembered: no further --version runs fail it.
	w.brokenPnpm.Store(5)
	_, m = w.deploy(site.ID, store.TriggerManual)
	if m.Error != nil || w.pnpmRemoved.Load() != 1 {
		t.Fatalf("checked again: %+v, removed %d", m.Error, w.pnpmRemoved.Load())
	}

	w.dep.pnpmOK.Clear()
	w.brokenPnpm.Store(2)
	_, m = w.deploy(site.ID, store.TriggerManual)
	if m.Error == nil || m.Error.Code != ErrToolDownloadFailed || m.Error.Step != StepInstall ||
		!strings.Contains(m.Error.Message, "pnpm 12.18.0 was installed but does not run, so NextServer removed it again.") {
		t.Fatalf("%+v", m.Error)
	}
	if n := w.pnpmRemoved.Load(); n != 3 {
		t.Fatalf("RemovePnpm called %d times, want 3", n)
	}
	w.brokenPnpm.Store(0)
}

// A 170 s copy reporting every second logs progress at 5 s and then every
// 30 s; the step detail still gets every report.
func TestCopyLogSchedule(t *testing.T) {
	start := time.Now()
	s := copyLogSchedule{start: start}
	var at []int
	for sec := 1; sec <= 170; sec++ {
		if s.due(start.Add(time.Duration(sec) * time.Second)) {
			at = append(at, sec)
		}
	}
	if got := fmt.Sprint(at); got != "[5 35 65 95 125 155]" {
		t.Fatalf("logged at %s", got)
	}
	// A late report (slow file) logs once, then the schedule continues.
	s = copyLogSchedule{start: start}
	if !s.due(start.Add(70*time.Second)) || s.due(start.Add(80*time.Second)) || !s.due(start.Add(95*time.Second)) {
		t.Fatal("late report")
	}
}
