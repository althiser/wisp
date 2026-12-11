//go:build windows

package engine

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/secrets"
	"nextserver/internal/shim"
	"nextserver/internal/store"
	"nextserver/internal/supervisor"
	"nextserver/internal/tools"
)

// liveEngine starts an engine with the real Direct runner in
// <project>/.cache/<dir> (reset first); tools are shared in live-tools.
type liveEngine struct {
	t    *testing.T
	e    *Engine
	l    paths.Layout
	port int
	root string
}

func startLive(t *testing.T, dir string) *liveEngine {
	t.Helper()
	if os.Getenv(EnvLiveTests) != "1" {
		t.Skip("set " + EnvLiveTests + "=1 to install, build and run real fixtures")
	}
	proj := projectRoot(t)
	root := filepath.Join(proj, ".cache", dir)
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("reset %s: %v", root, err)
	}
	l, _ := paths.New(root)
	if err := l.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	toolsLayout, _ := paths.New(filepath.Join(proj, ".cache", "live-tools"))
	toolsLayout.EnsureBase()
	ctx := context.Background()
	st, err := store.Open(ctx, l.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, _ := secrets.NewBox(make([]byte, 32))
	shimPath, err := shim.Install(l.ShimDir())
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	port := freePort(t)
	eng, err := New(Options{
		Layout: l, Store: st, Secrets: box, Runner: proc.NewDirect(logger), ShimPath: shimPath,
		Tools:     tools.New(tools.Options{Layout: toolsLayout, Logger: logger}),
		Logger:    logger,
		ProxyHost: "127.0.0.1", ProxyPort: port,
		PortRange: store.PortRange{Min: 48100, Max: 48999, Block: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		eng.Close(cctx)
	})
	return &liveEngine{t: t, e: eng, l: l, port: port, root: root}
}

func (le *liveEngine) get(site, path string) (int, string) {
	client := &http.Client{Timeout: 30 * time.Second}
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", le.port, path), nil)
	req.Host = site + ".localhost"
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// wait waits for a deploy and returns it with its log text.
func (le *liveEngine) wait(site, id string) (Deploy, string) {
	t := le.t
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(25 * time.Minute)
	for {
		d, err := le.e.GetDeploy(ctx, site, id)
		if err != nil {
			t.Fatal(err)
		}
		if d.Finished() {
			lg, _ := le.e.DeployLog(ctx, site, id)
			var text []string
			for _, ln := range lg.Lines {
				text = append(text, ln.Stream+" | "+ln.Text)
			}
			var steps []string
			for _, s := range d.Steps {
				ms := int64(0)
				if s.DurationMs != nil {
					ms = *s.DurationMs
				}
				steps = append(steps, fmt.Sprintf("%s %s %.1fs", s.Name, s.Status, float64(ms)/1000))
			}
			t.Logf("%s deploy #%d: %s [%s]", site, d.Number, d.Status, strings.Join(steps, ", "))
			return d, strings.Join(text, "\n")
		}
		if time.Now().After(deadline) {
			t.Fatalf("deploy %s did not finish", id)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func logLines(log, substr string) string {
	var out []string
	for _, ln := range strings.Split(log, "\n") {
		if strings.Contains(ln, substr) {
			out = append(out, strings.TrimSpace(ln))
		}
	}
	return strings.Join(out, "\n  ")
}

// TestLiveCreateReactApp deploys testdata/cra-app (Create React App with
// react-scripts 3.4, webpack 4, no lockfile) from a folder: it is a static
// site, its first build fails on Node 17+ with ERR_OSSL_EVP_UNSUPPORTED and
// is run again with --openssl-legacy-provider, the setting is remembered and
// the second deploy builds at the first try. The build folder is served with
// single-page-app fallback.
func TestLiveCreateReactApp(t *testing.T) {
	le := startLive(t, "live-cra")
	ctx := context.Background()
	src := filepath.Join(le.root, "src", "cra")
	copyTree(t, filepath.Join(projectRoot(t), "internal", "engine", "testdata", "cra-app"), src)
	ins, err := le.e.Inspect(ctx, InspectRequest{Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	if ins.Type == nil || *ins.Type != "static" || ins.OutputDir == nil || *ins.OutputDir != "build" {
		t.Fatalf("inspection: type %v output %v start %v", ins.Type, ins.OutputDir, ins.StartCommand)
	}
	t.Logf("inspect: static, build %q, output %q, node %s (%s)", *ins.BuildCommand, *ins.OutputDir, *ins.NodeVersion, *ins.NodeVersionFrom)
	_, dep, err := le.e.CreateSite(ctx, CreateSiteRequest{Name: "cra", Source: SourceInput{Kind: "folder", Path: src},
		Env: map[string]string{"REACT_APP_GREETING": "from NextServer"}})
	if err != nil {
		t.Fatal(err)
	}
	d, log := le.wait("cra", dep.ID)
	t.Logf("node: %s", logLines(log, "Using Node"))
	t.Logf("collapsed: %s", logLines(log, "Hid "))
	t.Logf("openssl: %s", logLines(log, "older build tool"))
	t.Logf("remembered: %s", logLines(log, "Older build tools"))
	if d.Status != "succeeded" {
		t.Fatalf("deploy failed: %+v\n%s", d.Error, log)
	}
	if !strings.Contains(log, "0308010C") || strings.Count(log, "Running: npm run build") != 2 {
		t.Logf("note: the first build did not hit the OpenSSL error\n%s", log)
	}
	if strings.Contains(log, "npm warn deprecated") {
		t.Fatalf("deprecation warnings not collapsed:\n%s", log)
	}
	s, _ := le.e.GetSite(ctx, "cra")
	if s.Type != "static" || !s.Config.LegacyOpenSSL {
		t.Fatalf("site type %s legacy %v", s.Type, s.Config.LegacyOpenSSL)
	}
	code, body := le.get("cra", "/some/client/route")
	if code != 200 || !strings.Contains(body, `<div id="root">`) {
		t.Fatalf("fallback: %d %.300q", code, body)
	}
	js := regexp.MustCompile(`/static/js/main\.[0-9a-f]+\.chunk\.js`).FindString(body)
	if js == "" {
		t.Fatalf("no main bundle in %.500q", body)
	}
	code, bundle := le.get("cra", js)
	if code != 200 || !strings.Contains(bundle, "CRA fixture OK") || !strings.Contains(bundle, "from NextServer") {
		t.Fatalf("bundle %s: %d (variable baked in: %v)", js, code, strings.Contains(bundle, "from NextServer"))
	}
	// Second deploy: the setting is used from the start.
	_, dep2, err := le.e.DeploySite(ctx, "cra")
	if err != nil {
		t.Fatal(err)
	}
	d2, log2 := le.wait("cra", dep2.ID)
	if d2.Status != "succeeded" || strings.Count(log2, "Running: npm run build") != 1 || strings.Contains(log2, "0308010C") {
		t.Fatalf("second deploy %s %+v:\n%s", d2.Status, d2.Error, log2)
	}
}

// standaloneFixture copies the pnpm + Turborepo workspace fixture to
// <root>/src/<name> with output: "standalone" in apps/web, .env and
// .env.production files, a public file, a workspace data folder outside the
// app (shared-data/sets) that the page finds by walking up at most two
// folders from process.cwd() (found under next start, whose working
// directory is apps/web; not from the standalone server's folder, and not
// traced into it), and an instrumentation hook that, with ONLY_STANDALONE=1,
// makes the app refuse to run under next start.
func standaloneFixture(t *testing.T, le *liveEngine, name string) string {
	src := filepath.Join(le.root, "src", name)
	copyTree(t, filepath.Join(projectRoot(t), "internal", "engine", "testdata", "pnpm-workspace"), src)
	writeFiles(t, src, map[string]string{"shared-data/sets/data.txt": "sets from the workspace"})
	web := filepath.Join(src, "apps", "web")
	writeFiles(t, web, map[string]string{
		"next.config.mjs":  "const nextConfig = { output: 'standalone' };\nexport default nextConfig;\n",
		".env":             "FROM_FILE=plain-env\nBOTH=file\n",
		".env.production":  "FROM_PROD=prod-env\n",
		"public/hello.txt": "public ok",
		"instrumentation.js": `export function register() {
  if (process.env.NEXT_RUNTIME === "nodejs" && process.env.ONLY_STANDALONE === "1" && process.argv.includes("start")) {
    console.error("This app only runs from its standalone build (node server.js).");
    process.exit(1);
  }
}
`,
	})
	page := filepath.Join(web, "app", "page.js")
	b, _ := os.ReadFile(page)
	text := strings.Replace(string(b), `<p id="message">{message}</p>`,
		`<p id="message">{message}</p><p id="env">[{process.env.FROM_FILE}|{process.env.FROM_PROD}|{process.env.BOTH}]</p><p id="sets">{findSets()}</p>`, 1)
	text += `
// The data folder lives in the workspace, found by walking up from the
// working directory (as some monorepo apps do).
function findSets() {
  let dir = process.cwd();
  for (let i = 0; i < 3; i++) {
    const p = path.join(dir, "shared-data", "sets");
    if (fs.existsSync(p)) return fs.readFileSync(path.join(p, "data.txt"), "utf8").trim();
    dir = path.dirname(dir);
  }
  if (process.env.SETS_REQUIRED === "1") {
    throw new Error("content: " + path.join("shared-data", "sets") + " not found from " + process.cwd());
  }
  return "sets missing";
}
`
	os.WriteFile(page, []byte(text), 0o644)
	return src
}

func appLogText(le *liveEngine, site string) []string {
	tail, _ := le.e.AppLog(site)
	lines, _ := tail.Tail(300)
	var app []string
	for _, ln := range lines {
		app = append(app, ln.Stream+" | "+ln.Text)
	}
	return app
}

// TestLiveNextStandalone deploys the workspace fixture with output:
// "standalone" (standaloneFixture) as two sites.
//
// "sa": the default. The deploy starts it with next start at the first
// attempt, the workspace data folder is found, nothing is copied into the
// standalone tree, Next's next start warning is replaced in the app log and
// the setting stays off. Then "Start from the standalone build" is turned on:
// that deploy fails (the app answers 500 because the data folder is missing
// from the standalone server's folder; the failure says "answered 500") and
// the first version keeps serving.
//
// "only": an app that refuses next start (ONLY_STANDALONE=1). The deploy
// falls back to the standalone server, succeeds and turns the setting on;
// the .env files still apply, a stored setting wins, static and public
// files are served. The second deploy starts from the standalone build at
// once and reuses the build cache, and a stop is graceful.
func TestLiveNextStandalone(t *testing.T) {
	le := startLive(t, "live-standalone")
	ctx := context.Background()

	// ---- sa: next start by default ----
	src := standaloneFixture(t, le, "sa")
	_, dep, err := le.e.CreateSite(ctx, CreateSiteRequest{Name: "sa", Source: SourceInput{Kind: "folder", Path: src},
		Env: map[string]string{"BOTH": "stored", "SETS_REQUIRED": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	d, log := le.wait("sa", dep.ID)
	t.Logf("sa standalone lines: %s", logLines(log, "standalone"))
	if d.Status != "succeeded" || strings.Contains(log, "did not come up") || !strings.Contains(log, "keeps the standalone server in case next start does not") {
		t.Fatalf("deploy %s %+v:\n%s", d.Status, d.Error, log)
	}
	code, body := le.get("sa", "/")
	flat := strings.ReplaceAll(body, "<!-- -->", "")
	if code != 200 || !strings.Contains(body, "Read from the app folder at run time") || !strings.Contains(flat, "sets from the workspace") ||
		!strings.Contains(flat, "[plain-env|prod-env|stored]") {
		t.Fatalf("GET /: %d %.800q", code, body)
	}
	if code, body := le.get("sa", "/hello.txt"); code != 200 || body != "public ok" {
		t.Fatalf("public: %d %q", code, body)
	}
	asset := regexp.MustCompile(`/_next/static/[^"]+\.(js|css)`).FindString(body)
	if code, _ := le.get("sa", asset); asset == "" || code != 200 {
		t.Fatalf("static asset %q: %d", asset, code)
	}
	s, _ := le.e.GetSite(ctx, "sa")
	if s.Config.Standalone || s.Release == nil || !s.Release.StandaloneBuilt {
		t.Fatalf("setting %v release %+v", s.Config.Standalone, s.Release)
	}
	copied, _ := filepath.Glob(filepath.Join(le.l.ReleasesDir("sa"), "*", "apps", "web", ".next", "standalone", "apps", "web", ".next", "static"))
	if len(copied) != 0 {
		t.Fatalf("static files copied into the standalone tree: %v", copied)
	}
	app := appLogText(le, "sa")
	t.Logf("sa app log:\n  %s", strings.Join(app, "\n  "))
	joined := strings.Join(app, "\n")
	if strings.Contains(joined, `does not work with "output: standalone"`) {
		t.Fatal("Next's next start warning is in the app log")
	}
	t.Logf("note in the app log: %v", strings.Contains(joined, supervisor.NextStandaloneLine))

	// The setting on: the standalone server can't find the data folder.
	on := true
	if _, err := le.e.UpdateSite(ctx, "sa", UpdateSiteRequest{Config: ConfigInput{Standalone: &on}}); err != nil {
		t.Fatal(err)
	}
	_, dep2, err := le.e.DeploySite(ctx, "sa")
	if err != nil {
		t.Fatal(err)
	}
	d2, log2 := le.wait("sa", dep2.ID)
	t.Logf("sa with the setting on: %s %+v", d2.Status, d2.Error)
	if d2.Status != "failed" || d2.Error == nil || !strings.Contains(d2.Error.Message, "answered 500") || strings.Contains(log2, "did not come up") {
		t.Fatalf("deploy %s %+v:\n%s", d2.Status, d2.Error, log2)
	}
	if code, body := le.get("sa", "/"); code != 200 || !strings.Contains(strings.ReplaceAll(body, "<!-- -->", ""), "sets from the workspace") {
		t.Fatalf("first version stopped serving: %d", code)
	}

	// ---- only: an app that refuses next start falls back ----
	src = standaloneFixture(t, le, "only")
	_, dep, err = le.e.CreateSite(ctx, CreateSiteRequest{Name: "only", Source: SourceInput{Kind: "folder", Path: src},
		Env: map[string]string{"BOTH": "stored", "ONLY_STANDALONE": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	d, log = le.wait("only", dep.ID)
	t.Logf("only: %s", logLines(log, "standalone"))
	if d.Status != "succeeded" || !strings.Contains(log, "The app did not come up with next start (") ||
		!strings.Contains(log, `turned on "Start from the standalone build"`) {
		t.Fatalf("deploy %s %+v:\n%s", d.Status, d.Error, log)
	}
	code, body = le.get("only", "/")
	flat = strings.ReplaceAll(body, "<!-- -->", "")
	if code != 200 || !strings.Contains(body, "Read from the app folder at run time") || !strings.Contains(flat, "[plain-env|prod-env|stored]") || !strings.Contains(flat, "sets missing") {
		t.Fatalf("GET /: %d %.800q", code, body)
	}
	if code, body := le.get("only", "/hello.txt"); code != 200 || body != "public ok" {
		t.Fatalf("public: %d %q", code, body)
	}
	asset = regexp.MustCompile(`/_next/static/[^"]+\.(js|css)`).FindString(body)
	if code, _ := le.get("only", asset); asset == "" || code != 200 {
		t.Fatalf("static asset %q: %d", asset, code)
	}
	if s, _ := le.e.GetSite(ctx, "only"); !s.Config.Standalone || s.Process == nil {
		t.Fatalf("setting %v process %v", s.Config.Standalone, s.Process)
	}
	t.Logf("only app log:\n  %s", strings.Join(appLogText(le, "only"), "\n  "))

	// Again: standalone from the start, the build cache is reused.
	_, dep2, err = le.e.DeploySite(ctx, "only")
	if err != nil {
		t.Fatal(err)
	}
	d2, log2 = le.wait("only", dep2.ID)
	t.Logf("cache: %s", logLines(log2, "Reusing work"))
	if d2.Status != "succeeded" || !strings.Contains(log2, "Reusing work from earlier builds") || strings.Contains(log2, "did not come up") ||
		!strings.Contains(log2, "starts the site with node apps/web/.next/standalone/apps/web/server.js") {
		t.Fatalf("second deploy %s:\n%s", d2.Status, log2)
	}
	if code, body := le.get("only", "/"); code != 200 || !strings.Contains(body, "Read from the app folder at run time") {
		t.Fatalf("after redeploy: %d", code)
	}

	// Graceful stop: the shim reaches node server.js directly.
	t0 := time.Now()
	if _, err := le.e.StopSite(ctx, "only"); err != nil {
		t.Fatal(err)
	}
	for {
		s, _ := le.e.GetSite(ctx, "only")
		if s.State == StateStopped {
			break
		}
		if time.Since(t0) > 60*time.Second {
			t.Fatalf("stop: %s", s.State)
		}
		time.Sleep(100 * time.Millisecond)
	}
	tail, _ := le.e.AppLog("only")
	lines, _ := tail.Tail(20)
	var sys []string
	for _, ln := range lines {
		if ln.Stream == "sys" {
			sys = append(sys, ln.Text)
		}
	}
	t.Logf("stop took %.1fs; system lines:\n  %s", time.Since(t0).Seconds(), strings.Join(sys, "\n  "))
	if strings.Contains(strings.Join(sys, "\n"), "ending it") {
		t.Fatal("stop was not graceful")
	}
}

// TestLiveStartFailureOutput deploys a Next.js app that exits at startup
// because settings are missing: the deploy's failure has the app's last lines
// and names the unset settings.
func TestLiveStartFailureOutput(t *testing.T) {
	le := startLive(t, "live-startfail")
	ctx := context.Background()
	src := filepath.Join(le.root, "src", "ws")
	copyTree(t, filepath.Join(projectRoot(t), "internal", "engine", "testdata", "pnpm-workspace"), src)
	web := filepath.Join(src, "apps", "web")
	writeFiles(t, web, map[string]string{
		"instrumentation.js": `export function register() {
  const missing = ["APP_ENV", "REDIS_URL"].filter((k) => !process.env[k]);
  if (process.env.NEXT_RUNTIME === "nodejs" && missing.length) {
    console.error("Invalid environment. " + missing.map((k) => k + ": missing").join("; "));
    process.exit(1);
  }
}
`,
		".env.example": "# Core\nAPP_ENV=local\n\n# Cache: Redis for sessions\nREDIS_URL=redis://localhost:6379\n",
	})
	_, dep, err := le.e.CreateSite(ctx, CreateSiteRequest{Name: "fail", Source: SourceInput{Kind: "folder", Path: src}})
	if err != nil {
		t.Fatal(err)
	}
	d, log := le.wait("fail", dep.ID)
	if d.Status != "failed" || d.Error == nil {
		t.Fatalf("deploy %s:\n%s", d.Status, log)
	}
	t.Logf("message: %s", d.Error.Message)
	t.Logf("output:\n  %s", strings.Join(d.Error.Output, "\n  "))
	if !strings.Contains(strings.Join(d.Error.Output, "\n"), "Invalid environment. APP_ENV: missing; REDIS_URL: missing") ||
		!strings.Contains(d.Error.Message, "(APP_ENV, REDIS_URL)") {
		t.Fatalf("error %+v\n%s", d.Error, log)
	}
	s, _ := le.e.GetSite(ctx, "fail")
	for _, l := range s.ProjectEnv.Lines {
		if l.Kind == EnvLineVariable && (l.Name == "APP_ENV" || l.Name == "REDIS_URL") && (!l.Asked || l.Set) {
			t.Fatalf("project env %+v", s.ProjectEnv)
		}
	}
}
