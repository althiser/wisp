//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"nextserver/internal/iisimport"
	"nextserver/internal/proc"
	"nextserver/internal/proc/proctest"
)

// ---- a fake HTTPS on this server ----

type httpsFake struct {
	mu      sync.Mutex
	s       HTTPSSettings
	calls   []string
	busy    string // Enable fails with this holder message while set
	tlsPort int    // the port the TLS test server listens on
}

func (h *httpsFake) Settings(ctx context.Context) HTTPSSettings {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.s
}

func (h *httpsFake) Enable(ctx context.Context, port int, address string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, fmt.Sprintf("enable %d %s", port, address))
	if h.busy != "" {
		return &Error{Code: CodeInvalidState, Message: h.busy}
	}
	h.s = HTTPSSettings{Enabled: true, Listening: port == h.tlsPort, Port: port, Address: address}
	return nil
}

func (h *httpsFake) Restore(ctx context.Context, s HTTPSSettings) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, fmt.Sprintf("restore %v %d %s", s.Enabled, s.Port, s.Address))
	h.s = s
	return nil
}

func (h *httpsFake) SetStoreCertificate(ctx context.Context, site, hostname, thumbprint string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, "certificate "+site+" "+hostname+" "+thumbprint)
	return nil
}

func (h *httpsFake) Covers(thumbprint, hostname string) bool {
	return strings.HasSuffix(hostname, ".example.com")
}

func (h *httpsFake) Holder(ctx context.Context, address string, port int) string {
	return fmt.Sprintf("Port %d is used by IIS site Default Web Site.", port)
}

func (h *httpsFake) callsNow() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.calls...)
}

// ---- the IIS server ----

const iisSecret = "pm2-only-session-secret-42"

type iisWorld struct {
	*importWorld
	run      *proctest.Runner
	https    *httpsFake
	appDir   string
	dumpPath string
	appState string // what "appcmd list site" prints
}

// newIISWorld lays out an IIS server with the site "Shop": URL Rewrite to
// localhost:3000, where the PM2 app "shop" of the user svc-web listens, an
// HTTPS binding on 127.0.0.1 at the TLS test server's port and an HTTP
// binding on port 80 (not NextServer's sites port in tests).
func newIISWorld(t *testing.T) *iisWorld {
	t.Helper()
	root := t.TempDir()
	sites, users, apps := filepath.Join(root, "sites"), filepath.Join(root, "Users"), filepath.Join(root, "apps")
	appDir := filepath.Join(apps, "shop")
	writeFiles(t, appDir, map[string]string{
		"package.json":    `{"packageManager":"pnpm@12.18.0","scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`,
		"pnpm-lock.yaml":  "lockfileVersion: '9.0'\n",
		".nvmrc":          "22\n",
		"page.txt":        "imported from IIS",
		".env.production": "FROM_ENV_FILE=yes\n",
	})
	writeFiles(t, filepath.Join(sites, "shop-proxy"), map[string]string{"web.config": `<configuration><system.webServer><rewrite><rules>
<rule name="ReverseProxyInboundRule1" stopProcessing="true"><match url="(.*)" /><action type="Rewrite" url="http://localhost:3000/{R:1}" /></rule>
</rules></rewrite></system.webServer></configuration>`})

	w := &iisWorld{https: &httpsFake{}, appDir: appDir, appState: "Started"}
	// The HTTPS listener is a TLS test server in front of the engine's
	// proxy (set once the engine exists).
	var handler atomicHandler
	ts := httptest.NewTLSServer(&handler)
	t.Cleanup(ts.Close)
	_, portStr, _ := net.SplitHostPort(ts.Listener.Addr().String())
	tlsPort, _ := strconv.Atoi(portStr)
	w.https.tlsPort = tlsPort

	cfg := filepath.Join(root, "applicationHost.config")
	writeFiles(t, root, map[string]string{"applicationHost.config": `<configuration><system.applicationHost><sites>
<site name="Shop" id="2"><application path="/"><virtualDirectory path="/" physicalPath="` + filepath.Join(sites, "shop-proxy") + `" /></application>
<bindings>
<binding protocol="https" bindingInformation="127.0.0.1:` + portStr + `:shop.example.com" certificateHash="AABBCCDDEEFF00112233445566778899AABBCCDD" certificateStoreName="My" sslFlags="1" />
<binding protocol="http" bindingInformation="*:80:shop.example.com" />
</bindings></site>
</sites></system.applicationHost></configuration>`})
	dump := `[{"name":"shop","pm_id":0,"pm_cwd":` + strconv.Quote(appDir) + `,"pm_exec_path":` + strconv.Quote(filepath.Join(appDir, "node_modules", "next", "dist", "bin", "next")) +
		`,"exec_interpreter":"node","args":["start"],"status":"online","env":{"PORT":"3000","SESSION_SECRET":"` + iisSecret + `","TZ":"UTC","PM2_HOME":"x"}}]`
	w.dumpPath = filepath.Join(users, "svc-web", ".pm2", "dump.pm2")
	writeFiles(t, filepath.Dir(w.dumpPath), map[string]string{"dump.pm2": dump})
	writeFiles(t, filepath.Join(users, "svc-web", "AppData", "Roaming", "npm"), map[string]string{"pm2.cmd": "@node pm2 %*"})

	w.run = &proctest.Runner{Handle: func(spec proc.Spec) proctest.Result {
		line := strings.Join(spec.Args, " ")
		switch {
		case strings.Contains(line, "/text:state"):
			return proctest.Result{Stdout: w.appState + "\r\n"}
		case strings.Contains(line, `"jlist"`):
			return proctest.Result{Stdout: `[{"name":"shop","pm2_env":{"status":"online"}}]`}
		}
		return proctest.Result{}
	}}
	opts := iisimport.Options{ConfigPath: cfg, Roots: &iisimport.Roots{UsersDir: users},
		MachineEnv: func() map[string]string { return map[string]string{"TZ": "UTC"} },
		Certificate: func(tp string) (iisimport.Cert, bool, error) {
			return iisimport.Cert{Subject: "CN=shop.example.com", Issuer: "CN=Contoso CA", Names: []string{"shop.example.com"}, Usable: true}, true, nil
		}}
	dk, db, dns := newDK(), &dbFake{running: true, dbs: map[string]bool{}, restored: map[string]string{}}, &dnsFake{records: map[string]string{}}
	w.importWorld = newImportWorld(t, "", dk, db, dns, func(o *Options) {
		o.Imports.IIS = &IISDeps{Options: opts, Runner: w.run, SystemRoot: `C:\Windows`, HTTPS: w.https,
			MachinePath: func() string { return `C:\Windows\System32` }}
	})
	handler.set(w.e.RoutingProxy())
	return w
}

func (w *iisWorld) plan() IISSite {
	w.t.Helper()
	p, err := w.e.PlanIISImport(context.Background(), "Shop")
	if err != nil {
		w.t.Fatal(err)
	}
	return p
}

func (w *iisWorld) start(name string, ch ImportChoices) Import {
	w.t.Helper()
	p := w.plan()
	ch.Name = name
	i, err := w.e.StartIISImport(context.Background(), StartIISImportRequest{Site: "Shop", Fingerprint: p.Plan.Fingerprint, Choices: ch})
	if err != nil {
		w.t.Fatal(err)
	}
	return i
}

// commands are the appcmd and pm2 command lines run since the last call,
// shortened: "appcmd stop site /site.name:Shop", "pm2 stop shop".
func (w *iisWorld) commands() []string {
	var out []string
	for _, c := range w.run.Calls() {
		if strings.HasPrefix(c, "cmd ") {
			// cmd /d /s /c "...\pm2.cmd" "stop" "shop"
			_, rest, _ := strings.Cut(c, `pm2.cmd" `)
			c = "pm2 " + strings.ReplaceAll(rest, `"`, "")
		}
		out = append(out, c)
	}
	w.run.Reset()
	return out
}

type atomicHandler struct {
	mu sync.Mutex
	h  http.Handler
}

func (a *atomicHandler) set(h http.Handler) {
	a.mu.Lock()
	a.h = h
	a.mu.Unlock()
}

func (a *atomicHandler) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	h := a.h
	a.mu.Unlock()
	if h == nil {
		rw.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	h.ServeHTTP(rw, r)
}

func TestImportFromIIS(t *testing.T) {
	w := newIISWorld(t)
	ctx := context.Background()

	st, err := w.e.IISStatus(ctx)
	if err != nil || st.State != "ok" || len(st.Sites) != 1 || len(st.PM2) != 1 || st.PM2[0].Command == nil {
		t.Fatalf("iis status %+v %v", st, err)
	}
	p := w.plan()
	if p.Plan.Kind != iisimport.KindNode || p.Plan.PM2 == nil || p.Plan.PM2.Name != "shop" || p.NameTaken || p.Import != nil ||
		p.Plan.HTTPS == nil || p.Plan.HTTPS.Address != "127.0.0.1" || len(p.Plan.Certificates) != 1 || !p.Plan.Certificates[0].Found {
		b, _ := json.MarshalIndent(p, "", " ")
		t.Fatalf("plan:\n%s", b)
	}
	b, _ := json.Marshal(p)
	if strings.Contains(string(b), iisSecret) {
		t.Fatal("the plan holds a setting value")
	}

	// A wrong fingerprint is "changed since review"; nothing is made.
	if _, err := w.e.StartIISImport(ctx, StartIISImportRequest{Site: "Shop", Fingerprint: "v1:old", Choices: ImportChoices{Name: "shop"}}); code(err) != CodeIISChanged {
		t.Fatalf("old fingerprint: %v", err)
	}
	if _, err := w.e.StartIISImport(ctx, StartIISImportRequest{Site: "Nope", Fingerprint: "x", Choices: ImportChoices{Name: "nope"}}); code(err) != CodeNotFound {
		t.Fatalf("unknown site: %v", err)
	}

	// Import: the site from the PM2 app's folder, with its settings and
	// the .env file's; nothing runs in IIS or PM2.
	imp := w.start("shop", ImportChoices{ImportEnvFiles: true})
	if imp.Kind != ImportKindIIS || imp.IIS == nil || imp.Plan != nil || imp.Project != "Shop" {
		t.Fatalf("import %+v", imp)
	}
	imp = w.waitImport(imp.ID, ImportImported)
	if got := stepStatus(imp); got["check_iis"] != "done" || got["site"] != "done" || got["deploy"] != "done" {
		t.Fatalf("steps %v", got)
	}
	if c := w.commands(); len(c) != 0 {
		t.Fatalf("the import ran commands: %v", c)
	}
	vars, err := w.e.Variables(ctx, "shop")
	if err != nil || vars["SESSION_SECRET"] != iisSecret || vars["FROM_ENV_FILE"] != "yes" || vars["PORT"] != "" || vars["TZ"] != "" || vars["PM2_HOME"] != "" {
		t.Fatalf("variables %v %v", keysOf(vars), err)
	}
	site, _ := w.e.GetSite(ctx, "shop")
	if len(site.Domains) != 0 || site.Import == nil || site.Import.Kind != ImportKindIIS ||
		!slices.Equal(site.Import.Stops, []string{"PM2 app shop (PM2 of svc-web)", "IIS site Shop"}) {
		t.Fatalf("site %+v import %+v", site.Domains, site.Import)
	}
	noValue := func(what string, v any) {
		t.Helper()
		b, _ := json.Marshal(v)
		if strings.Contains(string(b), iisSecret) {
			t.Fatalf("%s holds a setting value: %s", what, b)
		}
	}
	noValue("the import", imp)
	if again, err := w.e.PlanIISImport(ctx, "Shop"); err != nil || again.Import == nil || again.Import.State != ImportImported || !again.NameTaken {
		t.Fatalf("plan after import %+v %v", again, err)
	}

	// Switch over: PM2 stopped and saved, IIS site kept from starting and
	// stopped, HTTPS on at the binding, domain attached with its
	// certificate, and checked over HTTPS at this server's own address.
	if _, err := w.e.SwitchOver(ctx, imp.ID, "wrong"); code(err) != CodeInvalidInput {
		t.Fatalf("confirm: %v", err)
	}
	if _, err := w.e.SwitchOver(ctx, imp.ID, "shop"); err != nil {
		t.Fatal(err)
	}
	imp = w.waitImport(imp.ID, ImportSwitched)
	want := []string{"pm2 jlist", "pm2 stop shop", "pm2 save",
		"appcmd list site /site.name:Shop /text:state", "appcmd set site /site.name:Shop /serverAutoStart:false", "appcmd stop site /site.name:Shop"}
	if got := w.commands(); !slices.Equal(got, want) {
		t.Fatalf("switch over commands\n got %q\nwant %q", got, want)
	}
	port := strconv.Itoa(w.https.tlsPort)
	if got := w.https.callsNow(); !slices.Equal(got, []string{"enable " + port + " 127.0.0.1", "certificate shop shop.example.com AABBCCDDEEFF00112233445566778899AABBCCDD"}) {
		t.Fatalf("https calls %q", got)
	}
	if sw := imp.Switch; sw == nil || sw.IIS == nil || sw.IIS.PM2 == nil || !sw.IIS.PM2.Stopped || !sw.IIS.PM2.WasOnline || sw.IIS.Site == nil ||
		!sw.IIS.Site.Stopped || !sw.IIS.Site.AutoStartChanged || sw.IIS.Site.State != "Started" || sw.IIS.HTTPS == nil || sw.IIS.HTTPS.WasEnabled ||
		!sw.IIS.HTTPS.Changed || len(sw.Checks) != 1 || !sw.Checks[0].OK || sw.Warning {
		b, _ := json.MarshalIndent(imp.Switch, "", " ")
		t.Fatalf("switch:\n%s", b)
	}
	if site, _ := w.e.GetSite(ctx, "shop"); !slices.Equal(site.Domains, []string{"shop.example.com"}) {
		t.Fatalf("domains %v", site.Domains)
	}
	if !slices.Equal(imp.Actions, []string{ActionSwitchBack, ActionDone, ActionCheck}) {
		t.Fatalf("actions %v", imp.Actions)
	}
	// Check again checks over HTTPS once more.
	if imp, err = w.e.CheckImport(ctx, imp.ID); err != nil || len(imp.Switch.Checks) != 1 || !imp.Switch.Checks[0].OK {
		t.Fatalf("check again %+v %v", imp.Switch, err)
	}
	// Remove isn't offered after Switch over.
	if err := w.e.RemoveImport(ctx, imp.ID, "shop"); code(err) != CodeInvalidState {
		t.Fatalf("remove after switch: %v", err)
	}

	// Switch back: domains detached, HTTPS as it was, IIS site started and
	// serverAutoStart restored, PM2 app restarted and saved.
	if _, err := w.e.SwitchBack(ctx, imp.ID); err != nil {
		t.Fatal(err)
	}
	imp = w.waitImport(imp.ID, ImportImported)
	want = []string{"appcmd start site /site.name:Shop", "appcmd set site /site.name:Shop /serverAutoStart:true", "pm2 restart shop", "pm2 save"}
	if got := w.commands(); !slices.Equal(got, want) {
		t.Fatalf("switch back commands\n got %q\nwant %q", got, want)
	}
	if got := w.https.callsNow(); got[len(got)-1] != "restore false 0 " {
		t.Fatalf("https calls %q", got)
	}
	if site, _ := w.e.GetSite(ctx, "shop"); len(site.Domains) != 0 || imp.Switch != nil {
		t.Fatalf("after switch back: domains %v switch %+v", site.Domains, imp.Switch)
	}

	// Switch over again, then Done with IIS forgets the record only.
	w.e.SwitchOver(ctx, imp.ID, "shop")
	imp = w.waitImport(imp.ID, ImportSwitched)
	w.commands()
	if err := w.e.DoneWithImport(ctx, imp.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.e.GetImport(ctx, imp.ID); code(err) != CodeNotFound {
		t.Fatalf("record after done: %v", err)
	}
	if c := w.commands(); len(c) != 0 {
		t.Fatalf("done ran commands: %v", c)
	}
	if site, err := w.e.GetSite(ctx, "shop"); err != nil || site.Import != nil {
		t.Fatalf("site after done %+v %v", site.Import, err)
	}
	for _, ev := range w.drainEvents() {
		noValue("an event", ev)
	}
}

func TestIISImportRemoveAndChanged(t *testing.T) {
	w := newIISWorld(t)
	ctx := context.Background()
	imp := w.start("shop", ImportChoices{})
	imp = w.waitImport(imp.ID, ImportImported)
	if err := w.e.RemoveImport(ctx, imp.ID, "shop"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.e.GetSite(ctx, "shop"); code(err) != CodeNotFound {
		t.Fatalf("site after remove: %v", err)
	}
	if c := w.commands(); len(c) != 0 {
		t.Fatalf("remove ran commands: %v", c)
	}

	// The PM2 app changed between the review and the import's check.
	p := w.plan()
	writeFiles(t, filepath.Dir(w.dumpPath), map[string]string{"dump.pm2": `[{"name":"shop","pm_cwd":` + strconv.Quote(w.appDir) +
		`,"pm_exec_path":"x","args":["start"],"status":"online","env":{"PORT":"3000","NEW":"1"}}]`})
	if _, err := w.e.StartIISImport(ctx, StartIISImportRequest{Site: "Shop", Fingerprint: p.Plan.Fingerprint, Choices: ImportChoices{Name: "shop2"}}); code(err) != CodeIISChanged {
		t.Fatalf("changed: %v", err)
	}
}

func TestIISSwitchOverPortBusy(t *testing.T) {
	w := newIISWorld(t)
	ctx := context.Background()
	imp := w.waitImport(w.start("shop", ImportChoices{}).ID, ImportImported)
	w.https.mu.Lock()
	w.https.busy = "Port 443 is used by IIS site Default Web Site. Remove its HTTPS binding in IIS Manager, or give NextServer its own IP address."
	w.https.mu.Unlock()
	w.e.SwitchOver(ctx, imp.ID, "shop")
	imp = w.waitImport(imp.ID, ImportPortBusy)
	if imp.Error == nil || imp.Error.Code != ImportErrPortBusy || imp.Error.Step != "ports" || !strings.Contains(imp.Error.Message, "Default Web Site") ||
		!slices.Equal(imp.Actions, []string{ActionRetry, ActionSwitchBack}) {
		t.Fatalf("port busy %+v %v", imp.Error, imp.Actions)
	}
	// Try again once the port is free resumes at the ports step.
	w.https.mu.Lock()
	w.https.busy = ""
	w.https.mu.Unlock()
	w.commands()
	if _, err := w.e.RetryImport(ctx, imp.ID); err != nil {
		t.Fatal(err)
	}
	imp = w.waitImport(imp.ID, ImportSwitched)
	if c := w.commands(); len(c) != 0 {
		t.Fatalf("try again ran commands again: %v", c)
	}
}

func TestIISSwitchBackFromPortBusy(t *testing.T) {
	w := newIISWorld(t)
	ctx := context.Background()
	w.appState = "Stopped" // IIS had the site stopped already
	imp := w.waitImport(w.start("shop", ImportChoices{}).ID, ImportImported)
	w.https.mu.Lock()
	w.https.busy = "Port 443 is used by another program."
	w.https.mu.Unlock()
	w.e.SwitchOver(ctx, imp.ID, "shop")
	imp = w.waitImport(imp.ID, ImportPortBusy)
	want := []string{"pm2 jlist", "pm2 stop shop", "pm2 save", "appcmd list site /site.name:Shop /text:state", "appcmd set site /site.name:Shop /serverAutoStart:false"}
	if got := w.commands(); !slices.Equal(got, want) {
		t.Fatalf("switch over commands\n got %q\nwant %q", got, want)
	}
	if _, err := w.e.SwitchBack(ctx, imp.ID); err != nil {
		t.Fatal(err)
	}
	imp = w.waitImport(imp.ID, ImportImported)
	// The site was stopped before: only serverAutoStart is restored. HTTPS
	// was never turned on, so it is left alone.
	want = []string{"appcmd set site /site.name:Shop /serverAutoStart:true", "pm2 restart shop", "pm2 save"}
	if got := w.commands(); !slices.Equal(got, want) {
		t.Fatalf("switch back commands\n got %q\nwant %q", got, want)
	}
	for _, c := range w.https.callsNow() {
		if strings.HasPrefix(c, "restore") {
			t.Fatalf("HTTPS restored though never changed: %q", w.https.callsNow())
		}
	}
}

func TestCheckIdentityOverHTTP(t *testing.T) {
	w := newIISWorld(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(w.e.ProxyPort()))
	if p := w.e.CheckIdentity(context.Background(), "http", addr, "anything.example.com"); p != nil {
		t.Fatalf("identity over the sites port: %+v", p)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	srv := httptest.NewUnstartedServer(nil)
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	if p := w.e.CheckIdentity(context.Background(), "http", ln.Addr().String(), "x.example.com"); p == nil || p.Code != ProblemNotNextServer {
		t.Fatalf("another server: %+v", p)
	}
}
