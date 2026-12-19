//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"wisp/internal/logs"
	"wisp/internal/paths"
	"wisp/internal/proc"
	"wisp/internal/secrets"
	"wisp/internal/store"
	"wisp/internal/supervisor"
	"wisp/internal/supervisor/fakerunner"
	"wisp/internal/tools"
)

type fakeTools struct{ dir string }

func (f fakeTools) ResolveNodeVersion(ctx context.Context, dir, override string) (tools.NodeResolution, error) {
	if override == "99" {
		return tools.NodeResolution{}, errors.New("no such version")
	}
	return tools.NodeResolution{Version: "v26.13.1", Source: "newest LTS"}, nil
}
func (f fakeTools) EnsureNode(ctx context.Context, v string, p tools.ProgressFunc) (tools.Node, error) {
	d := filepath.Join(f.dir, "node", v)
	return tools.Node{Version: v, Dir: d, Exe: filepath.Join(d, "node.exe"), NpmCLI: filepath.Join(d, "npm-cli.js")}, nil
}
func (f fakeTools) EnsurePnpm(ctx context.Context, v string, p tools.ProgressFunc) (tools.Pnpm, error) {
	d := filepath.Join(f.dir, "pnpm", v)
	return tools.Pnpm{Version: v, Dir: d, Exe: filepath.Join(d, "pnpm.exe")}, nil
}
func (f fakeTools) RemovePnpm(v string) error { return nil }

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

type env struct {
	t    *testing.T
	e    *Engine
	st   *store.Store
	run  *fakerunner.Runner
	l    paths.Layout
	sub  *Subscription
	port int
	opts Options
}

func behave(spec proc.Spec) fakerunner.Behavior {
	args := strings.Join(spec.Args, " ")
	if fakerunner.Env(spec, "PORT") != "" {
		if _, err := os.Stat(filepath.Join(spec.Dir, "unreach.txt")); err == nil {
			return fakerunner.Behavior{Run: func(ctx context.Context, spec proc.Spec, stdout, stderr io.Writer) int {
				fmt.Fprintln(stderr, "Error: getaddrinfo ENOTFOUND db")
				fmt.Fprintln(stderr, "  errno: -3008, code: 'ENOTFOUND', syscall: 'getaddrinfo', hostname: 'db'")
				return 1
			}}
		}
		page, _ := os.ReadFile(filepath.Join(spec.Dir, "page.txt"))
		pub := fakerunner.Env(spec, "NEXT_PUBLIC_X")
		return fakerunner.Behavior{Serve: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "%s|%s|%s", strings.TrimSpace(string(page)), pub, r.Host)
		})}
	}
	return fakerunner.Behavior{Run: func(ctx context.Context, spec proc.Spec, stdout, stderr io.Writer) int {
		if args == "--version" { // pnpm's check after install: the folder name is the version
			fmt.Fprintln(stdout, filepath.Base(filepath.Dir(spec.Path)))
			return 0
		}
		if g := buildGate.Load(); g != nil && strings.Contains(args, "build") {
			select {
			case <-*g:
			case <-ctx.Done():
				return 1
			}
		}
		if strings.Contains(args, "build") {
			if _, err := os.Stat(filepath.Join(spec.Dir, "broken.txt")); err == nil {
				fmt.Fprintln(stderr, "Type error: broken build")
				return 1
			}
			os.MkdirAll(filepath.Join(spec.Dir, "dist"), 0o755)
			os.WriteFile(filepath.Join(spec.Dir, "dist", "index.html"), []byte("<static "+fakerunner.Env(spec, "SITE_TITLE")+">"), 0o644)
		}
		fmt.Fprintln(stdout, "ok:", args)
		return 0
	}}
}

var buildGate atomic.Pointer[chan struct{}]

func newEnv(t *testing.T, root string) *env {
	t.Helper()
	return newEnvWith(t, root, nil)
}

func newEnvWith(t *testing.T, root string, mod func(*Options)) *env {
	t.Helper()
	if root == "" {
		root = t.TempDir()
	}
	l, _ := paths.New(root)
	l.EnsureBase()
	st, err := store.Open(context.Background(), l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	box, _ := secrets.NewBox(make([]byte, 32))
	en := &env{t: t, st: st, l: l, run: fakerunner.New(behave), port: freePort(t)}
	en.opts = Options{Layout: l, Store: st, Secrets: box, Runner: en.run, Tools: fakeTools{dir: filepath.Join(root, "tools")},
		ProxyHost: "127.0.0.1", ProxyPort: en.port, PortRange: store.PortRange{Min: 47100, Max: 47999, Block: 4},
		HealthTimeout: 3 * time.Second,
		Supervisor:    supervisor.Options{StopTimeout: time.Second, DrainTimeout: 2 * time.Second, HealthTimeout: 3 * time.Second, BackoffBase: 20 * time.Millisecond, StatsInterval: 100 * time.Millisecond}}
	if mod != nil {
		mod(&en.opts)
	}
	en.e, err = New(en.opts)
	if err != nil {
		t.Fatal(err)
	}
	en.sub = en.e.Subscribe(10000)
	if err := en.e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(en.close)
	return en
}

func (en *env) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	en.e.Close(ctx)
	en.st.Close()
}

func (en *env) get(host, path string) (int, string) {
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", en.port, path), nil)
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		en.t.Fatalf("GET %s%s: %v", host, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (en *env) waitDeploy(name, id string) Deploy {
	en.t.Helper()
	deployID, ok := parseID(id)
	if !ok {
		en.t.Fatalf("invalid deploy ID %q for %s", id, name)
	}
	// The terminal status is recorded before the deployer releases the site.
	if done := en.e.dep.Done(deployID); done != nil {
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			en.t.Fatalf("deploy %s of %s did not finish", id, name)
		}
	}
	d, err := en.e.GetDeploy(context.Background(), name, id)
	if err != nil {
		en.t.Fatal(err)
	}
	if !d.Finished() {
		en.t.Fatalf("deploy %s of %s did not finish: %+v", id, name, d)
	}
	return d
}

func (en *env) waitState(name, state string) Site {
	en.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, err := en.e.GetSite(context.Background(), name)
		if err != nil {
			en.t.Fatal(err)
		}
		if s.State == state {
			return s
		}
		if time.Now().After(deadline) {
			en.t.Fatalf("site %s: state %s, want %s", name, s.State, state)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	for f, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(f))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func nextApp(t *testing.T, page string) string {
	dir := filepath.Join(t.TempDir(), "app")
	writeFiles(t, dir, map[string]string{
		"package.json":   `{"packageManager":"pnpm@12.18.0","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
		".nvmrc":         "22\n",
		".env.example":   "NEXT_PUBLIC_X=\nSECRET=\n",
		"page.txt":       page,
	})
	return dir
}

func code(err error) string {
	if err == nil {
		return ""
	}
	return AsError(err).Code
}

func TestEngineSiteLifecycle(t *testing.T) {
	en := newEnv(t, "")
	ctx := context.Background()
	src := nextApp(t, "v1")

	in, err := en.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(in)
	want := `"type":"nextjs","packageManager":"pnpm","packageManagerVersion":"12.18.0","nodeVersion":"22","nodeVersionFrom":"nvmrc","rootDir":null,"installCommand":"pnpm install --frozen-lockfile","buildCommand":"pnpm run build","startCommand":"next start","outputDir":null,"healthPath":"/","envKeys":["NEXT_PUBLIC_X","SECRET"],"envHints":[{"name":"NEXT_PUBLIC_X","description":"","example":""},{"name":"SECRET","description":"","example":""}],"envFiles":[],"problems":[]`
	if !strings.Contains(string(b), want) || !strings.Contains(string(b), `"source":{"commit":null,"kind":"folder","path":`) {
		t.Fatalf("inspection JSON:\n%s", b)
	}
	if _, err := en.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: "relative"}}); code(err) != CodeInvalidInput || AsError(err).Fields["source.path"] == "" {
		t.Fatalf("relative path: %v", err)
	}
	missing, _ := en.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: filepath.Join(src, "nope")}})
	if len(missing.Problems) != 1 || missing.Problems[0].Code != "not_found" || !missing.Problems[0].Blocking || missing.Type != nil {
		t.Fatalf("missing folder: %+v", missing)
	}

	// Validation.
	bad := []struct {
		req  CreateSiteRequest
		code string
	}{
		{CreateSiteRequest{Name: "1abc", Source: SourceInput{Kind: "folder", Path: src}}, CodeInvalidInput},
		{CreateSiteRequest{Name: "con", Source: SourceInput{Kind: "folder", Path: src}}, CodeInvalidInput},
		{CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "folder", Path: src}, Domains: []string{"x.localhost"}}, CodeInvalidInput},
		{CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "folder", Path: src}, Env: map[string]string{"PORT": "1"}}, CodeInvalidInput},
		{CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "folder", Path: filepath.Join(src, "nope")}}, CodeSourceProblem},
		{CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "folder", Path: src}, Config: ConfigInput{InstallCommand: ptr("")}}, CodeInvalidInput},
	}
	for i, c := range bad {
		if _, _, err := en.e.CreateSite(ctx, c.req); code(err) != c.code {
			t.Fatalf("case %d: %v", i, err)
		}
	}

	// The first deploy waits at its build until the checks below that need
	// it in progress are done (on a fast machine it could finish first).
	gate := make(chan struct{})
	buildGate.Store(&gate)
	defer buildGate.Store(nil)
	site, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "folder", Path: src},
		Domains: []string{"Shop.Example.com"}, Env: map[string]string{"NEXT_PUBLIC_X": "one", "SECRET": "s3"}})
	if err != nil {
		t.Fatal(err)
	}
	if site.State != StateDeploying || site.Serving || dep.Trigger != "create" || dep.Number != 1 || len(dep.Steps) != 7 || site.LocalURL != fmt.Sprintf("http://shop.localhost:%d", en.port) {
		t.Fatalf("created %+v / %+v", site, dep)
	}
	if _, _, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "folder", Path: src}}); code(err) != CodeNameTaken {
		t.Fatalf("dup name: %v", err)
	}
	if _, _, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "other", Source: SourceInput{Kind: "folder", Path: src}, Domains: []string{"shop.example.com"}}); code(err) != CodeDomainTaken {
		t.Fatalf("dup domain: %v", err)
	}
	if _, _, err := en.e.DeploySite(ctx, "shop"); code(err) != CodeDeployInProgress {
		t.Fatalf("deploy while deploying: %v", err)
	}
	buildGate.Store(nil)
	close(gate)
	d := en.waitDeploy("shop", dep.ID)
	if d.Status != "succeeded" || d.Error != nil || d.DurationMs == nil {
		t.Fatalf("deploy %+v", d)
	}
	site = en.waitState("shop", StateRunning)
	if !site.Serving || site.Release == nil || site.Release.Number != 1 || site.Process == nil || site.LastDeploy == nil || site.LastDeploy.Status != "succeeded" || site.ActiveDeploy != nil {
		t.Fatalf("running site %+v", site)
	}
	if c, body := en.get("shop.localhost", "/"); c != 200 || body != "v1|one|shop.localhost" {
		t.Fatalf("serve %d %q", c, body)
	}
	if c, body := en.get("shop.example.com", "/"); c != 200 || !strings.HasPrefix(body, "v1|one|shop.example.com") {
		t.Fatalf("custom domain %d %q", c, body)
	}

	// Env: masked list, reveal, pending semantics.
	list, err := en.e.ListEnv(ctx, "shop")
	if err != nil || len(list.Vars) != 2 || !list.Vars[0].BuildTime || list.Vars[1].BuildTime || list.Pending != nil {
		t.Fatalf("env list %+v %v", list, err)
	}
	if v, err := en.e.RevealEnv(ctx, "shop", "SECRET"); err != nil || v != "s3" {
		t.Fatalf("reveal %q %v", v, err)
	}
	if _, err := en.e.RevealEnv(ctx, "shop", "NOPE"); code(err) != CodeNotFound {
		t.Fatalf("reveal missing: %v", err)
	}
	list, rk, err := en.e.PatchEnv(ctx, "shop", EnvPatch{Set: map[string]string{"SECRET": "s4", "NEXT_PUBLIC_X": "one"}})
	if err != nil || len(rk) != 0 || list.Pending == nil || list.Pending.Action != "restart" {
		t.Fatalf("patch runtime var: %+v %v %v", list.Pending, rk, err)
	}
	list, rk, err = en.e.PatchEnv(ctx, "shop", EnvPatch{Set: map[string]string{"NEXT_PUBLIC_X": "two"}})
	if err != nil || len(rk) != 1 || list.Pending.Action != "rebuild" || strings.Join(list.Pending.Reasons, ",") != "env" {
		t.Fatalf("patch build var: %+v %v %v", list.Pending, rk, err)
	}
	if _, _, err := en.e.PatchEnv(ctx, "shop", EnvPatch{Set: map[string]string{"A": "1"}, Delete: []string{"A"}}); code(err) != CodeInvalidInput {
		t.Fatalf("set+delete: %v", err)
	}
	// Restart does not clear a rebuild.
	if _, err := en.e.RestartSite(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	site = en.waitState("shop", StateRunning)
	if site.Pending == nil || site.Pending.Action != "rebuild" {
		t.Fatalf("pending after restart %+v", site.Pending)
	}
	// Redeploy applies NEXT_PUBLIC_X and clears pending.
	_, rd, err := en.e.RedeploySite(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if d := en.waitDeploy("shop", rd.ID); d.Status != "succeeded" || d.Trigger != "redeploy" {
		t.Fatalf("redeploy %+v", d)
	}
	// The deploy's end is recorded first; its effect on the site (pending
	// cleared) follows on the engine's notifier, so wait for it.
	for deadline := time.Now().Add(5 * time.Second); ; {
		site = en.waitState("shop", StateRunning)
		if site.Pending == nil && site.Release != nil && site.Release.Number == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if site.Pending != nil || site.Release.Number != 2 {
		t.Fatalf("after redeploy pending %+v release %+v", site.Pending, site.Release)
	}
	if _, body := en.get("shop.localhost", "/"); body != "v1|two|shop.localhost" {
		t.Fatalf("after redeploy %q", body)
	}

	// Releases and rollback.
	rels, err := en.e.ListReleases(ctx, "shop")
	if err != nil || len(rels) != 2 || !rels[0].Current || rels[1].Current {
		t.Fatalf("releases %+v %v", rels, err)
	}
	if _, _, err := en.e.RollbackSite(ctx, "shop", rels[0].ID); code(err) != CodeInvalidInput {
		t.Fatalf("rollback to current: %v", err)
	}
	if _, _, err := en.e.RollbackSite(ctx, "shop", "999"); code(err) != CodeNotFound {
		t.Fatalf("rollback to unknown: %v", err)
	}
	_, rb, err := en.e.RollbackSite(ctx, "shop", rels[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if d := en.waitDeploy("shop", rb.ID); d.Status != "succeeded" || d.RollbackOf == nil || d.RollbackOf.Number != 1 || len(d.Steps) != 4 {
		t.Fatalf("rollback %+v", d)
	}
	if _, body := en.get("shop.localhost", "/"); !strings.HasPrefix(body, "v1|") {
		t.Fatalf("after rollback %q", body)
	}
	deps, more, err := en.e.ListDeploys(ctx, "shop", 2, 0)
	if err != nil || len(deps) != 2 || !more || deps[0].Number != 3 {
		t.Fatalf("list deploys %d %v %v", len(deps), more, err)
	}
	if older, more, _ := en.e.ListDeploys(ctx, "shop", 20, 3); len(older) != 2 || more || older[0].Number != 2 {
		t.Fatalf("paging %+v %v", older, more)
	}
	lg, err := en.e.DeployLog(ctx, "shop", dep.ID)
	if err != nil || lg.Live != nil || len(lg.Lines) == 0 || lg.FileName != "shop-deploy-1.log" {
		t.Fatalf("deploy log %+v %v", lg, err)
	}

	// Crash and automatic restart; stop; start.
	site, _ = en.e.GetSite(ctx, "shop")
	en.run.Kill(site.Process.PID, 1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		s, _ := en.e.GetSite(ctx, "shop")
		if s.State == StateRunning && s.Process != nil && s.Process.PID != site.Process.PID {
			if s.Process.Restarts != 1 {
				t.Fatalf("restarts %d", s.Process.Restarts)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no restart: %+v", s)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := en.e.StopSite(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	en.waitState("shop", StateStopped)
	if c, _ := en.get("shop.localhost", "/"); c != 503 {
		t.Fatalf("stopped site %d", c)
	}
	if _, err := en.e.StopSite(ctx, "shop"); code(err) != CodeInvalidState {
		t.Fatalf("stop twice: %v", err)
	}
	if _, err := en.e.StartSite(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	en.waitState("shop", StateRunning)

	// Update: startCommand → restart pending; domains apply at once.
	s2, err := en.e.UpdateSite(ctx, "shop", UpdateSiteRequest{Domains: &[]string{"new.example.com"}, Config: ConfigInput{StartCommand: ptr("next start --keepAliveTimeout 70000"), HealthPath: ptr("")}})
	if err != nil || s2.Pending == nil || s2.Pending.Action != "restart" || s2.Domains[0] != "new.example.com" || s2.Config.HealthPath != "/" {
		t.Fatalf("update %+v %v", s2, err)
	}
	if c, _ := en.get("shop.example.com", "/"); c != 404 {
		t.Fatalf("removed domain still routes: %d", c)
	}
	if _, err := en.e.UpdateSite(ctx, "shop", UpdateSiteRequest{Config: ConfigInput{NodeVersion: ptr("")}}); code(err) != CodeInvalidInput {
		t.Fatalf("clear nodeVersion: %v", err)
	}

	// Events were delivered.
	kinds := map[EventKind]int{}
	drain := time.After(300 * time.Millisecond)
loop:
	for {
		select {
		case ev, ok := <-en.sub.C():
			if !ok {
				break loop
			}
			kinds[ev.Kind]++
			if _, err := json.Marshal(ev.Data()); err != nil {
				t.Fatalf("event %s does not encode: %v", ev.Kind, err)
			}
		case <-drain:
			break loop
		}
	}
	if kinds[EventSite] == 0 || kinds[EventDeploy] == 0 || kinds[EventStats] == 0 {
		t.Fatalf("events %v", kinds)
	}

	// Delete.
	if err := en.e.DeleteSite(ctx, "shop", "nope"); code(err) != CodeInvalidInput {
		t.Fatalf("delete without confirm: %v", err)
	}
	if err := en.e.DeleteSite(ctx, "shop", "shop"); err != nil {
		t.Fatal(err)
	}
	if _, err := en.e.GetSite(ctx, "shop"); code(err) != CodeNotFound {
		t.Fatalf("after delete: %v", err)
	}
	if c, _ := en.get("shop.localhost", "/"); c != 404 {
		t.Fatalf("deleted site still routes: %d", c)
	}
	if n := len(en.run.Running()); n != 0 {
		t.Fatalf("%d processes left after delete", n)
	}
}

func ptr(s string) *string { return &s }

func TestEngineStaticSiteAndRestartRecovery(t *testing.T) {
	root := t.TempDir()
	en := newEnv(t, root)
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "docs")
	writeFiles(t, src, map[string]string{"package.json": `{"scripts":{"build":"vite build"},"devDependencies":{"vite":"6"}}`, "package-lock.json": "{}"})
	site, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "docs", Source: SourceInput{Kind: "folder", Path: src}, Env: map[string]string{"SITE_TITLE": "Hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if site.Type != "static" || site.Config.OutputDir == nil || *site.Config.OutputDir != "dist" || site.Config.StartCommand != nil {
		t.Fatalf("%+v", site.Config)
	}
	if d := en.waitDeploy("docs", dep.ID); d.Status != "succeeded" || len(d.Steps) != 5 {
		t.Fatalf("%+v", d)
	}
	if c, body := en.get("docs.localhost", "/guide/intro"); c != 200 || body != "<static Hi>" {
		t.Fatalf("%d %q", c, body)
	}
	list, rk, _ := en.e.PatchEnv(ctx, "docs", EnvPatch{Set: map[string]string{"SITE_TITLE": "Hello"}})
	if len(rk) != 1 || list.Pending == nil || list.Pending.Action != "rebuild" {
		t.Fatalf("static env change: %+v %v", list.Pending, rk)
	}

	// A second site that the user stops stays stopped across a restart.
	src2 := nextApp(t, "b")
	_, dep2, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "blog", Source: SourceInput{Kind: "folder", Path: src2}})
	if err != nil {
		t.Fatal(err)
	}
	en.waitDeploy("blog", dep2.ID)
	en.waitState("blog", StateRunning)
	if _, err := en.e.StopSite(ctx, "blog"); err != nil {
		t.Fatal(err)
	}
	en.waitState("blog", StateStopped)
	// Simulate a deploy cut short by a crash of WISP.
	s, _ := en.st.GetSiteByName(ctx, "docs")
	en.st.CreateDeploy(ctx, store.Deploy{SiteID: s.ID, Status: store.DeployRunning, Meta: `{"steps":[{"name":"fetch","status":"running"}],"source":{"kind":"folder"},"finished":false}`})
	en.close()

	en2 := newEnv(t, root)
	if c, body := en2.get("docs.localhost", "/"); c != 200 || body != "<static Hi>" {
		t.Fatalf("static site after restart %d %q", c, body)
	}
	if s := en2.waitState("blog", StateStopped); s.Serving {
		t.Fatal("user-stopped site started at boot")
	}
	deps, _, _ := en2.e.ListDeploys(ctx, "docs", 1, 0)
	if deps[0].Status != "failed" || deps[0].Error == nil || deps[0].Error.Code != "interrupted" {
		t.Fatalf("interrupted deploy %+v", deps[0])
	}
	sys := en2.e.System(ctx)
	if sys.ProxyPort != en2.port || sys.Tools == nil || sys.Downloads == nil {
		t.Fatalf("system %+v", sys)
	}
	newPort := freePort(t)
	if err := en2.e.SetProxyPort(ctx, newPort); err != nil {
		t.Fatal(err)
	}
	en2.port = newPort
	if c, _ := en2.get("docs.localhost", "/"); c != 200 {
		t.Fatalf("after port change %d", c)
	}
	if s, _ := en2.e.GetSite(ctx, "docs"); !strings.HasSuffix(s.LocalURL, fmt.Sprintf(":%d", newPort)) {
		t.Fatalf("localUrl %s", s.LocalURL)
	}
	blocker, _ := net.Listen("tcp", "127.0.0.1:0")
	defer blocker.Close()
	if err := en2.e.SetProxyPort(ctx, blocker.Addr().(*net.TCPAddr).Port); code(err) != CodePortInUse {
		t.Fatalf("taken port: %v", err)
	}
}

// TestTakenProxyPort: a taken sites port does not stop the engine; the
// state says so, a second taken port changes nothing, a free one is bound
// live.
func TestTakenProxyPort(t *testing.T) {
	ctx := context.Background()
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	taken := blocker.Addr().(*net.TCPAddr).Port
	en := newEnvWith(t, "", func(o *Options) { o.ProxyPort = taken })
	defer en.close()
	st := en.e.Proxy()
	if st.Port != taken || st.Listening || st.Reason != "in_use" {
		t.Fatalf("state %+v", st)
	}
	if sys := en.e.System(ctx); sys.ProxyPort != taken || sys.Proxy.Listening {
		t.Fatalf("system %+v", sys)
	}
	// Sites still deploy and run.
	_, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "folder", Path: nextApp(t, "a")}})
	if err != nil {
		t.Fatal(err)
	}
	en.waitDeploy("shop", dep.ID)
	if s := en.waitState("shop", StateRunning); !strings.HasSuffix(s.LocalURL, fmt.Sprintf(":%d", taken)) {
		t.Fatalf("localUrl %s", s.LocalURL)
	}
	// The same taken port again: still refused, nothing changes.
	if err := en.e.SetProxyPort(ctx, taken); code(err) != CodePortInUse {
		t.Fatalf("retry taken port: %v", err)
	}
	other, _ := net.Listen("tcp", "127.0.0.1:0")
	defer other.Close()
	if err := en.e.SetProxyPort(ctx, other.Addr().(*net.TCPAddr).Port); code(err) != CodePortInUse {
		t.Fatalf("second taken port: %v", err)
	}
	if st := en.e.Proxy(); st.Port != taken || st.Listening {
		t.Fatalf("state changed after a failed change: %+v", st)
	}
	// A free port is bound without a restart.
	en.port = freePort(t)
	if err := en.e.SetProxyPort(ctx, en.port); err != nil {
		t.Fatal(err)
	}
	if st := en.e.Proxy(); st.Port != en.port || !st.Listening || st.Reason != "" || st.SuggestedPort != 0 {
		t.Fatalf("after change %+v", st)
	}
	if c, body := en.get("shop.localhost", "/"); c != 200 || !strings.HasPrefix(body, "a|") {
		t.Fatalf("after change %d %q", c, body)
	}
	if v, _ := en.st.GetSetting(ctx, SettingProxyPort); v != fmt.Sprint(en.port) {
		t.Fatalf("setting %q", v)
	}
}

func TestSlowSubscriberDropped(t *testing.T) {
	b := newBus()
	slow := b.subscribe(16)
	fast := b.subscribe(1000)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range fast.C() {
		}
	}()
	for i := 0; i < 100; i++ {
		b.publish(Event{Kind: EventStats})
	}
	if !slow.Dropped() {
		t.Fatal("slow subscriber not dropped")
	}
	n := 0
	for range slow.C() {
		n++
	}
	if n != 16 {
		t.Fatalf("slow subscriber got %d buffered events", n)
	}
	b.close()
	wg.Wait()
	if fast.Dropped() {
		t.Fatal("fast subscriber dropped")
	}
}

func TestParseEnvAndTimeJSON(t *testing.T) {
	p := ParseEnv("A=1\nnope\n")
	if len(p.Vars) != 1 || len(p.Invalid) != 1 || p.Invalid[0].Line != 2 {
		t.Fatalf("%+v", p)
	}
	b, _ := json.Marshal(struct {
		A Time `json:"a"`
		B Time `json:"b"`
	}{T(time.Date(2026, 11, 14, 9, 30, 12, 512_000_000, time.UTC)), Time{}})
	if string(b) != `{"a":"2026-11-14T09:30:12.512Z","b":null}` {
		t.Fatal(string(b))
	}
}

func TestFollowDeploy(t *testing.T) {
	gate := make(chan struct{})
	buildGate.Store(&gate)
	defer buildGate.Store(nil)
	en := newEnv(t, "")
	ctx := context.Background()
	_, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "follow", Source: SourceInput{Kind: "folder", Path: nextApp(t, "f")}})
	if err != nil {
		t.Fatal(err)
	}
	d, lines, ch, stop, err := en.e.FollowDeploy(ctx, "follow", dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if ch == nil || d.Finished() {
		t.Fatalf("deploy finished before the build gate opened: %+v", d)
	}
	site, err := en.st.GetSiteByName(ctx, "follow")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, l := range lines {
		seen[l.Text] = true
	}
	close(gate)
	var final *Deploy
	ended := false
	timeout := time.After(10 * time.Second)
	for !ended {
		select {
		case u, ok := <-ch:
			if !ok {
				t.Fatal("stream closed without End")
			}
			for _, l := range u.Lines {
				if seen[l.Text] && strings.HasPrefix(l.Text, "Step ") {
					t.Fatalf("line repeated: %q", l.Text)
				}
				seen[l.Text] = true
			}
			if u.Deploy != nil {
				final = u.Deploy
			}
			ended = u.End
		case <-timeout:
			t.Fatal("no End")
		}
	}
	if final == nil || final.Status != "succeeded" || !seen["Deploy succeeded."] {
		t.Fatalf("final %+v, saw end line %v", final, seen["Deploy succeeded."])
	}
	// End is a synchronization point for callers that immediately follow
	// again or enqueue a new deploy. The old job must already be retired.
	if _, _, active := en.e.dep.Active(site.ID); active {
		t.Fatal("deploy still active after End")
	}
	// A finished deploy has no stream.
	if _, lines, ch, _, err := en.e.FollowDeploy(ctx, "follow", dep.ID); err != nil || ch != nil || len(lines) == 0 {
		t.Fatalf("finished follow: %v %v %d", err, ch, len(lines))
	}
	n := 0
	if err := en.e.ExportAppLog(ctx, "follow", func(l logs.Line) error { n++; return nil }); err != nil || n == 0 {
		t.Fatalf("export %d %v", n, err)
	}
}

// fakeIsolation records the engine's calls to its SiteIsolation.
type fakeIsolation struct {
	mu       sync.Mutex
	accounts []string
	removed  []string
	// running reports whether the site's process still ran at removal.
	running  func() int
	atRemove []int
	dirAt    []bool
	l        paths.Layout
	err      error
	onRemove func() // if set, called first in RemoveSite
}

func (f *fakeIsolation) Account(site string) (*windows.SID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts = append(f.accounts, site)
	return windows.StringToSid("S-1-5-80-1-2-3-4-5")
}

func (f *fakeIsolation) RemoveSite(_ context.Context, site string) error {
	if f.onRemove != nil {
		f.onRemove()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, site)
	if f.running != nil {
		f.atRemove = append(f.atRemove, f.running())
	}
	_, err := os.Stat(f.l.SiteDir(site))
	f.dirAt = append(f.dirAt, err == nil)
	return f.err
}

func TestDeleteSiteRemovesIsolation(t *testing.T) {
	iso := &fakeIsolation{err: errors.New("service is marked for deletion")}
	var en *env
	en = newEnvWith(t, "", func(o *Options) {
		o.Isolation = iso
		iso.l = o.Layout
		iso.running = func() int { return len(en.run.Running()) }
	})
	ctx := context.Background()
	_, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "shop", Source: SourceInput{Kind: "folder", Path: nextApp(t, "a")}})
	if err != nil {
		t.Fatal(err)
	}
	en.waitDeploy("shop", dep.ID)
	en.waitState("shop", StateRunning)
	iso.mu.Lock()
	accounts := append([]string(nil), iso.accounts...)
	iso.mu.Unlock()
	if len(accounts) == 0 || accounts[0] != "shop" {
		t.Fatalf("the shutdown pipe did not ask for the site account: %v", accounts)
	}
	// A failing cleanup does not fail the delete; it is recorded.
	if err := en.e.DeleteSite(ctx, "shop", "shop"); err != nil {
		t.Fatal(err)
	}
	iso.mu.Lock()
	defer iso.mu.Unlock()
	if len(iso.removed) != 1 || iso.removed[0] != "shop" {
		t.Fatalf("RemoveSite calls: %v", iso.removed)
	}
	if iso.atRemove[0] != 0 {
		t.Errorf("RemoveSite ran while %d processes still ran", iso.atRemove[0])
	}
	if !iso.dirAt[0] {
		t.Error("the site folder was removed before RemoveSite (the worker may still hold files in it)")
	}
	evs, err := en.st.ListEvents(ctx, store.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs {
		found = found || (ev.Kind == "site.cleanup_failed" && strings.Contains(ev.Message, "marked for deletion"))
	}
	if !found {
		t.Errorf("no site.cleanup_failed event in %+v", evs)
	}
}

func TestRecreateSiteDuringDeletion(t *testing.T) {
	removing, resume := make(chan struct{}), make(chan struct{})
	iso := &fakeIsolation{onRemove: func() {
		close(removing)
		<-resume
	}}
	en := newEnvWith(t, "", func(o *Options) {
		o.Isolation, iso.l = iso, o.Layout
	})
	ctx := context.Background()
	config := RestoredSite{Type: string(store.SiteNode), SourceKind: string(store.SourceLocal), SourceLocation: t.TempDir()}
	if _, err := en.e.CreateRestoredSite(ctx, "shop", config); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(en.l.SiteStorage("shop"), "old.txt")
	if err := os.WriteFile(old, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- en.e.DeleteSite(ctx, "shop", "shop") }()
	select {
	case <-removing:
	case err := <-deleted:
		t.Fatalf("delete ended before isolation cleanup: %v", err)
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("delete did not reach isolation cleanup")
	}
	created := make(chan error, 1)
	go func() {
		_, err := en.e.CreateRestoredSite(ctx, "shop", config)
		created <- err
	}()
	select {
	case err := <-created:
		close(resume)
		<-deleted
		t.Fatalf("replacement finished during isolation cleanup: %v", err)
	case <-time.After(100 * time.Millisecond):
		close(resume)
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if err := <-created; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("replacement inherited the previous storage folder: %v", err)
	}
	for _, dir := range []string{en.l.SiteStorage("shop"), en.l.SiteLogsDir("shop")} {
		if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// The storage folder is made with the site, reports what is in it, and
// goes with the site.
func TestSiteStorage(t *testing.T) {
	en := newEnv(t, "")
	ctx := context.Background()
	_, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "keep", Source: SourceInput{Kind: "folder", Path: nextApp(t, "v1")}})
	if err != nil {
		t.Fatal(err)
	}
	en.waitDeploy("keep", dep.ID)
	dir := en.l.SiteStorage("keep")
	st, err := en.e.SiteStorage(ctx, "keep")
	if err != nil || st.Path != dir || st.Bytes != 0 || st.Files != 0 || !st.Complete {
		t.Fatalf("%+v %v", st, err)
	}
	os.MkdirAll(filepath.Join(dir, "assets"), 0o755)
	os.WriteFile(filepath.Join(dir, "assets", "a.png"), make([]byte, 1000), 0o644)
	os.WriteFile(filepath.Join(dir, "secrets.json"), []byte("{}"), 0o644)
	if st, _ = en.e.SiteStorage(ctx, "keep"); st.Bytes != 1002 || st.Files != 2 {
		t.Fatalf("%+v", st)
	}
	if _, err := en.e.SiteStorage(ctx, "nope"); code(err) != CodeNotFound {
		t.Fatalf("unknown site: %v", err)
	}
	if err := en.e.DeleteSite(ctx, "keep", "keep"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, err := os.Stat(dir); !os.IsNotExist(err); _, err = os.Stat(dir) {
		if time.Now().After(deadline) {
			t.Fatal("storage folder kept after delete")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A new version that can't find its database host: the deploy's error has
// the cause with the setting's name and no value, and the example-file
// names the output does not mention are not flagged.
func TestEngineUnreachableCause(t *testing.T) {
	en := newEnv(t, "")
	ctx := context.Background()
	src := nextApp(t, "v1")
	writeFiles(t, src, map[string]string{"unreach.txt": "x"})
	_, dep, err := en.e.CreateSite(ctx, CreateSiteRequest{Name: "rotdex", Source: SourceInput{Kind: "folder", Path: src},
		Env: map[string]string{"DATABASE_URL": "postgres://app:hunter2@db:5432/app"}})
	if err != nil {
		t.Fatal(err)
	}
	d := en.waitDeploy("rotdex", dep.ID)
	if d.Status != "failed" || d.Error == nil {
		t.Fatalf("%+v", d)
	}
	u := d.Error.Unreachable
	if u == nil || u.Kind != "database" || u.Host != "db" || u.Port != 5432 || u.Setting != "DATABASE_URL" || !u.DockerOnly || u.ThisPC {
		t.Fatalf("cause %+v", u)
	}
	if !strings.Contains(d.Error.Message, "The app could not reach its database at db:5432, the address in this site's DATABASE_URL setting. The name db only works inside the project's own Docker setup") ||
		strings.Contains(d.Error.Message, "no value") {
		t.Fatalf("message %q", d.Error.Message)
	}
	b, _ := json.Marshal(d)
	if strings.Contains(string(b), "hunter2") || strings.Contains(string(b), "postgres://") || !strings.Contains(string(b), `"unreachable":{"kind":"database","product":"postgres","host":"db","port":5432,"setting":"DATABASE_URL"`) {
		t.Fatalf("deploy JSON: %s", b)
	}
	site, _ := en.e.GetSite(ctx, "rotdex")
	if site.ProjectEnv != nil {
		for _, l := range site.ProjectEnv.Lines {
			if l.Asked {
				t.Fatalf("%s flagged as asked", l.Name)
			}
		}
	}
}
