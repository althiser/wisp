package iisimport

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"nextserver/internal/detect"
	"nextserver/internal/proc/proctest"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func jsonPath(p string) string { return strings.ReplaceAll(p, `\`, `\\`) }

// scenario lays out the IIS server of ../iis/testdata/import: the sites'
// folders, two PM2 homes (a user's and the machine's) and the apps.
type scenario struct {
	root, sites, users, apps, pm2home string
	opts                              Options
}

func newScenario(t *testing.T) *scenario {
	t.Helper()
	root := t.TempDir()
	sc := &scenario{root: root, sites: filepath.Join(root, "sites"), users: filepath.Join(root, "Users"), apps: filepath.Join(root, "apps"),
		pm2home: filepath.Join(root, "pm2")}
	wc := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "iis", "testdata", "webconfig", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	write(t, filepath.Join(sc.sites, "shop-proxy", "web.config"), wc("arr.config"))
	write(t, filepath.Join(sc.sites, "api-proxy", "web.config"), wc("ip.config"))
	write(t, filepath.Join(sc.sites, "docs", "index.html"), "<h1>Docs</h1>")
	write(t, filepath.Join(sc.sites, "docs", "web.config"), wc("spa.config"))
	write(t, filepath.Join(sc.sites, "intranet", "Default.aspx"), "<%@ Page %>")
	write(t, filepath.Join(sc.sites, "intranet", "web.config"), wc("aspnet.config"))
	write(t, filepath.Join(sc.sites, "legacy", "readme.txt"), "proxied")
	write(t, filepath.Join(sc.sites, "wwwroot", "iisstart.htm"), "<h1>IIS</h1>")

	write(t, filepath.Join(sc.apps, "shop", "package.json"), `{"scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`)
	write(t, filepath.Join(sc.apps, "shop", ".env.production"), "NEXT_PUBLIC_A=1\nNEXT_PUBLIC_B=2\nNODE_ENV=production\n")
	write(t, filepath.Join(sc.apps, "shop", ".git", "config"), "[remote \"origin\"]\n\turl = https://github.com/contoso/shop.git\n")
	write(t, filepath.Join(sc.apps, "shop", ".git", "HEAD"), "ref: refs/heads/main\n")
	write(t, filepath.Join(sc.apps, "shop", ".git", "refs", "heads", "main"), strings.Repeat("ab", 20)+"\n")
	write(t, filepath.Join(sc.apps, "api", "package.json"), `{"scripts":{"start":"next start"},"dependencies":{"next":"16"}}`)

	repl := strings.NewReplacer("{{APPS}}", jsonPath(sc.apps), "{{USERS}}", jsonPath(sc.users), "{{PM2HOME}}", jsonPath(sc.pm2home))
	write(t, filepath.Join(sc.users, "svc-web", ".pm2", "dump.pm2"), repl.Replace(fixture(t, "dump-user.pm2")))
	write(t, filepath.Join(sc.users, "svc-web", "AppData", "Roaming", "npm", "pm2.cmd"), "@node pm2 %*")
	write(t, filepath.Join(sc.users, "Public", "desktop.ini"), "")
	write(t, filepath.Join(sc.pm2home, "dump.pm2"), repl.Replace(fixture(t, "dump-machine.pm2")))
	write(t, filepath.Join(root, "nodejs", "pm2.cmd"), "@node pm2 %*")

	machine := map[string]string{"TZ": "UTC", "COMPUTERNAME": "WEB01", "PM2_HOME": sc.pm2home, "PATH": filepath.Join(root, "nodejs") + `;C:\Windows\System32`}
	sc.opts = Options{
		ConfigPath: filepath.Join("..", "iis", "testdata", "import", "applicationHost.config"),
		Getenv: func(k string) string {
			if k == "SITES" {
				return sc.sites
			}
			return ""
		},
		Roots:      &Roots{UsersDir: sc.users, MachineHome: sc.pm2home},
		MachineEnv: func() map[string]string { return machine },
		Inspect: func(src, root string) (detect.Result, error) {
			switch filepath.Base(src) {
			case "shop", "api":
				r := detect.Result{Type: detect.TypeNext, PackageManager: "npm", InstallCommand: "npm ci", BuildCommand: "npm run build", StartCommand: "npm run start"}
				if filepath.Base(src) == "shop" {
					r.EnvFiles = []detect.EnvFile{{Name: ".env.production", Keys: []string{"NEXT_PUBLIC_A", "NEXT_PUBLIC_B", "NODE_ENV"}}}
				}
				return r, nil
			}
			return detect.Result{Type: detect.TypeStatic}, nil
		},
		Certificate: func(tp string) (Cert, bool, error) {
			switch tp {
			case "AABBCCDDEEFF00112233445566778899AABBCCDD":
				return Cert{Subject: "CN=shop.example.com", Issuer: "CN=Contoso Issuing CA", NotAfter: time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC),
					Names: []string{"shop.example.com", "www.shop.example.com"}, Usable: true}, true, nil
			case "1234567890ABCDEF1234567890ABCDEF12345678":
				return Cert{Subject: "CN=*.contoso.local", Issuer: "CN=Contoso Issuing CA", Names: []string{"*.contoso.local"}, Usable: true}, true, nil
			}
			return Cert{}, false, nil
		},
		SitesPort: 80,
	}
	return sc
}

func (sc *scenario) plans(t *testing.T) map[string]Plan {
	t.Helper()
	st := New(sc.opts).Scan()
	if st.State != StateOK {
		t.Fatalf("scan: %+v", st)
	}
	out := map[string]Plan{}
	for _, p := range st.Sites {
		out[p.Site] = p
	}
	return out
}

func TestParseDump(t *testing.T) {
	apps, err := ParseDump([]byte("\xef\xbb\xbf" + strings.NewReplacer("{{APPS}}", `C:\\apps`, "{{USERS}}", `C:\\Users`).Replace(fixture(t, "dump-user.pm2"))))
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 2 {
		t.Fatalf("apps %+v", apps)
	}
	shop := apps[0]
	if shop.Name != "shop" || shop.Cwd != `C:\apps\shop` || shop.Script != `C:\apps\shop\node_modules\next\dist\bin\next` || shop.Interpreter != "node" ||
		!reflect.DeepEqual(shop.Args, []string{"start"}) || shop.Status != "online" || shop.Env["PORT"] != "3000" || shop.Env["SESSION_SECRET"] != "s3cr3t-session-value" {
		t.Errorf("shop %+v", shop)
	}
	if _, ok := shop.Env["shop"]; ok {
		t.Error("PM2's copy of the app's variables under its name is kept")
	}
	if shop.CommandLine() != `node C:\apps\shop\node_modules\next\dist\bin\next start` {
		t.Errorf("command line %q", shop.CommandLine())
	}
	w := apps[1]
	if !reflect.DeepEqual(w.Args, []string{"--queue", "emails"}) || w.Instances != 2 || w.ExecMode != "cluster_mode" || w.Status != "stopped" {
		t.Errorf("worker %+v", w)
	}
	if _, err := ParseDump([]byte("{not json")); err == nil {
		t.Error("bad dump parsed")
	}
	st, err := ParseJList([]byte("[PM2] Spawning PM2 daemon\n" + `[{"name":"shop","pm2_env":{"status":"online"}},{"name":"api","pm2_env":{"status":"stopped"}}]`))
	if err != nil || st["shop"] != "online" || st["api"] != "stopped" {
		t.Errorf("jlist %v %v", st, err)
	}
}

func TestFindHomesAndResolvePM2(t *testing.T) {
	sc := newScenario(t)
	homes := FindHomes(OSFS{}, Roots{UsersDir: sc.users, MachineHome: sc.pm2home})
	if len(homes) != 2 || homes[0].User != "svc-web" || homes[0].Profile != filepath.Join(sc.users, "svc-web") || homes[1].Path != sc.pm2home || !homes[1].Machine || homes[1].User != "" {
		t.Fatalf("homes %+v", homes)
	}
	// The machine's PM2_HOME may be a user's own .pm2.
	again := FindHomes(OSFS{}, Roots{UsersDir: sc.users, MachineHome: filepath.Join(sc.users, "svc-web", ".pm2")})
	if len(again) != 1 || !again[0].Machine {
		t.Fatalf("machine home in a profile %+v", again)
	}
	c, err := ResolvePM2(OSFS{}, homes[0], "")
	if err != nil || c.Path != filepath.Join(sc.users, "svc-web", "AppData", "Roaming", "npm", "pm2.cmd") || !strings.Contains(c.How, "npm global folder of svc-web") {
		t.Fatalf("user pm2 %+v %v", c, err)
	}
	// .npmrc prefix wins.
	write(t, filepath.Join(sc.users, "svc-web", ".npmrc"), "prefix="+filepath.Join(sc.root, "npm-global")+"\n")
	write(t, filepath.Join(sc.root, "npm-global", "pm2.cmd"), "")
	if c, _ := ResolvePM2(OSFS{}, homes[0], ""); c.Path != filepath.Join(sc.root, "npm-global", "pm2.cmd") || !strings.HasPrefix(c.How, "the npm prefix") {
		t.Fatalf("npmrc prefix %+v", c)
	}
	c, err = ResolvePM2(OSFS{}, homes[1], `C:\nowhere;`+filepath.Join(sc.root, "nodejs"))
	if err != nil || c.Path != filepath.Join(sc.root, "nodejs", "pm2.cmd") || !strings.HasPrefix(c.How, "the machine PATH") {
		t.Fatalf("machine pm2 %+v %v", c, err)
	}
	if _, err := ResolvePM2(OSFS{}, homes[1], `C:\nowhere`); err == nil {
		t.Fatal("pm2 found nowhere")
	}
}

func TestMatchPort(t *testing.T) {
	apps := []App{
		{Name: "a", Env: map[string]string{"PORT": "3000"}, Status: "stopped"},
		{Name: "b", Env: map[string]string{"PORT": "3000"}, Status: "online"},
		{Name: "c", Args: []string{"start", "--port=4000"}},
		{Name: "d", Args: []string{"-p", "4100"}},
		{Name: "e", Script: `C:\apps\reports\server.js`, Cwd: `C:\apps\reports`},
		{Name: "f", Script: `C:\nvm\npm-cli.js`, Cwd: `C:\apps\portal`},
	}
	for _, c := range []struct {
		port      int
		listeners []Listener
		want, by  string
	}{
		{3000, nil, "b", MatchEnv},
		{4000, nil, "c", MatchArgs},
		{4100, nil, "d", MatchArgs},
		{5000, []Listener{{PID: 9, Name: "node.exe", CommandLine: `"C:\Program Files\nodejs\node.exe" C:/apps/reports/server.js`}}, "e", MatchListener},
		{5100, []Listener{{PID: 9, Name: "node.exe", CommandLine: `node C:\apps\portal\node_modules\next\dist\server\lib\start-server.js`}}, "f", MatchListener},
		{6000, []Listener{{PID: 9, Name: "nginx.exe", CommandLine: `nginx.exe`}}, "", ""},
	} {
		a, by, ok := MatchPort(apps, c.port, c.listeners)
		if a.Name != c.want || by != c.by || ok != (c.want != "") {
			t.Errorf("port %d: %q by %q", c.port, a.Name, by)
		}
	}
	for args, want := range map[string]int{"start -p 3000": 3000, "--port 81": 81, "-p3001": 3001, "-p=3002": 3002, "--port=x": 0, "start": 0} {
		if got := ArgPort(strings.Fields(args)); got != want {
			t.Errorf("ArgPort(%q) = %d", args, got)
		}
	}
}

func TestEnvDecision(t *testing.T) {
	machine := map[string]string{"TZ": "UTC", "JAVA_HOME": `C:\jdk`}
	for _, c := range []struct{ name, value, decision, reason string }{
		{"PORT", "3000", DecisionDropped, ReasonPort},
		{"PM2_HOME", "x", DecisionDropped, ReasonPM2},
		{"unique_id", "x", DecisionDropped, ReasonPM2},
		{"npm_config_prefix", "x", DecisionDropped, ReasonPM2},
		{"APPDATA", "x", DecisionDropped, ReasonWindows},
		{"Path", "x", DecisionDropped, ReasonWindows},
		{"NODE_ENV", "production", DecisionDropped, ReasonNextServer},
		{"TZ", "UTC", DecisionDropped, ReasonMachine},
		{"TZ", "Europe/London", DecisionKept, ""},
		{"API_KEY", "k", DecisionKept, ""},
		{"ProgramFiles(x86)", "x", DecisionDropped, ReasonWindows},
		{"bad-name", "x", DecisionDropped, ReasonInvalid},
	} {
		d, r := EnvDecision(c.name, c.value, machine, detect.ProvidedEnv)
		if d != c.decision || r != c.reason {
			t.Errorf("%s=%s: %s %s", c.name, c.value, d, r)
		}
	}
}

func TestPlan(t *testing.T) {
	sc := newScenario(t)
	plans := sc.plans(t)
	if len(plans) != 6 {
		t.Fatalf("plans %d", len(plans))
	}

	shop := plans["Shop"]
	if shop.Name != "shop" || shop.Kind != KindNode || shop.Upstream == nil || shop.Upstream.Port != 3000 || !shop.Upstream.Local ||
		shop.Upstream.Rule != "ReverseProxyInboundRule1" {
		t.Fatalf("shop %+v", shop)
	}
	if !reflect.DeepEqual(shop.Domains, []string{"shop.example.com", "www.shop.example.com"}) || len(shop.AnyName) != 0 {
		t.Errorf("shop domains %v %v", shop.Domains, shop.AnyName)
	}
	if shop.PM2 == nil || shop.PM2.Name != "shop" || shop.PM2.MatchedBy != MatchEnv || shop.PM2.Home.User != "svc-web" || shop.PM2.PM2 == nil ||
		!strings.HasSuffix(shop.PM2.PM2.Path, `svc-web\AppData\Roaming\npm\pm2.cmd`) || shop.PM2.Command != "node "+filepath.Join(sc.apps, "shop", "node_modules", "next", "dist", "bin", "next")+" start" {
		t.Errorf("shop pm2 %+v", shop.PM2)
	}
	if shop.Source == nil || shop.Source.Path != filepath.Join(sc.apps, "shop") || shop.Source.Repo != "contoso/shop" || shop.Source.Branch != "main" {
		t.Errorf("shop source %+v", shop.Source)
	}
	if shop.Detect == nil || shop.Detect.Type != string(detect.TypeNext) || shop.Detect.StartCommand != "npm run start" {
		t.Errorf("shop detect %+v", shop.Detect)
	}
	if !reflect.DeepEqual(shop.EnvFiles, []EnvFile{{File: ".env.production", Names: 2}}) {
		t.Errorf("shop env files %+v", shop.EnvFiles)
	}
	got := map[string]string{}
	for _, s := range shop.Settings {
		got[s.Name] = s.Decision + "/" + s.Reason
		if s.Name == "SESSION_SECRET" && !s.Secret {
			t.Error("SESSION_SECRET not marked secret")
		}
	}
	want := map[string]string{"PORT": "dropped/port", "NODE_ENV": "dropped/nextserver", "DATABASE_URL": "kept/", "SESSION_SECRET": "kept/",
		"NEXT_PUBLIC_SITE_URL": "kept/", "TZ": "dropped/machine", "PM2_HOME": "dropped/pm2", "PM2_USAGE": "dropped/pm2", "APPDATA": "dropped/windows",
		"USERPROFILE": "dropped/windows", "Path": "dropped/windows", "COMPUTERNAME": "dropped/windows", "npm_config_prefix": "dropped/pm2",
		"unique_id": "dropped/pm2", "NODE_APP_INSTANCE": "dropped/pm2"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("shop settings\n got %v\nwant %v", got, want)
	}
	b, _ := json.Marshal(shop)
	for _, secret := range []string{"hunter2-db", "s3cr3t-session-value", "key-from-pm2"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("the plan holds a value (%s): %s", secret, b)
		}
	}
	if shop.HTTPS == nil || shop.HTTPS.Port != 443 || shop.HTTPS.Address != "10.0.0.5" {
		t.Errorf("shop https %+v", shop.HTTPS)
	}
	if len(shop.Certificates) != 2 || !shop.Certificates[0].Found || shop.Certificates[0].Hostname != "shop.example.com" ||
		shop.Certificates[0].Thumbprint != "AABBCCDDEEFF00112233445566778899AABBCCDD" || shop.Certificates[0].Subject != "CN=shop.example.com" {
		t.Errorf("shop certificates %+v", shop.Certificates)
	}
	if !reflect.DeepEqual(shop.Ports, []Port{{Protocol: "https", Port: 443, Address: "10.0.0.5"}, {Protocol: "http", Port: 80}}) {
		t.Errorf("shop ports %+v", shop.Ports)
	}
	// Default Web Site's *:443 takes the shop's address too; every site on
	// port 80 holds NextServer's sites port (all addresses).
	conf := map[string]string{}
	for _, c := range shop.Conflicts {
		conf[c.Site+":"+itoa(c.Port)] = strings.Join(c.Bindings, ",")
	}
	if conf["Default Web Site:443"] != "https *:443:" || conf["Default Web Site:80"] != "http *:80:" || conf["docs:80"] == "" || conf["Intranet:80"] == "" ||
		conf["legacy:80"] == "" || len(conf) != 5 {
		t.Errorf("shop conflicts %v", conf)
	}

	api := plans["api"]
	if api.Kind != KindNode || api.PM2 == nil || api.PM2.Name != "api" || api.PM2.MatchedBy != MatchArgs || !api.PM2.Home.Machine ||
		api.PM2.PM2 == nil || !strings.HasPrefix(api.PM2.PM2.How, "the machine PATH") {
		t.Errorf("api %+v / %+v", api, api.PM2)
	}
	if len(api.Domains) != 0 || len(api.AnyName) != 1 || api.AnyName[0] != "Answers any name on port 8443 at 10.0.0.6." {
		t.Errorf("api names %v %v", api.Domains, api.AnyName)
	}
	if len(api.Certificates) != 1 || api.Certificates[0].Hostname != "" || !api.Certificates[0].Found || api.HTTPS.Port != 8443 {
		t.Errorf("api certificates %+v https %+v", api.Certificates, api.HTTPS)
	}
	if len(api.Conflicts) != 0 {
		t.Errorf("api conflicts %+v", api.Conflicts)
	}
	if api.Source.Repo != "" {
		t.Errorf("api source %+v", api.Source)
	}

	docs := plans["docs"]
	if docs.Kind != KindStatic || docs.Source == nil || docs.Source.Path != filepath.Join(sc.sites, "docs") || docs.ServerAutoStart || docs.PM2 != nil {
		t.Errorf("docs %+v", docs)
	}
	if intranet := plans["Intranet"]; intranet.Kind != KindUnsupported || !strings.Contains(intranet.Reason, "classic ASP.NET") {
		t.Errorf("intranet %+v", intranet)
	}
	if legacy := plans["legacy"]; legacy.Kind != KindUnsupported || !strings.Contains(legacy.Reason, "another server (10.20.0.15:8080)") {
		t.Errorf("legacy %+v", legacy)
	}
	def := plans["Default Web Site"]
	if def.Kind != KindStatic || len(def.AnyName) != 2 || def.Name != "default-web-site" {
		t.Errorf("default site %+v", def)
	}
	if len(def.Certificates) != 1 || def.Certificates[0].Found || def.Certificates[0].Problem == "" {
		t.Errorf("default site's missing certificate %+v", def.Certificates)
	}

	// Values: the kept settings, read again; a change is refused.
	s := New(sc.opts)
	vals, err := s.Values(shop)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(vals, map[string]string{"DATABASE_URL": "postgres://shop:hunter2-db@db01.contoso.local:5432/shop",
		"SESSION_SECRET": "s3cr3t-session-value", "NEXT_PUBLIC_SITE_URL": "https://shop.example.com"}) {
		t.Errorf("values %v", vals)
	}
	dump := filepath.Join(sc.users, "svc-web", ".pm2", "dump.pm2")
	b, _ = os.ReadFile(dump)
	os.WriteFile(dump, []byte(strings.Replace(string(b), `"TZ": "UTC"`, `"NEW_SETTING": "x"`, 1)), 0o644)
	var ce *ChangedError
	if _, err := s.Values(shop); !errors.As(err, &ce) {
		t.Errorf("changed dump: %v", err)
	}
	if _, err := s.Plan("nope"); !errors.Is(err, ErrNoSite) {
		t.Errorf("no site: %v", err)
	}
}

func TestNoIIS(t *testing.T) {
	st := New(Options{ConfigPath: filepath.Join(t.TempDir(), "applicationHost.config"), Roots: &Roots{}}).Scan()
	if st.State != StateNotInstalled || st.Message == "" || st.Sites == nil {
		t.Fatalf("no IIS: %+v", st)
	}
}

func TestPlanUnmatchedPort(t *testing.T) {
	sc := newScenario(t)
	sc.opts.Listeners = func(port int) []Listener {
		return []Listener{{PID: 4242, Name: "java.exe", CommandLine: "java -jar app.jar"}}
	}
	// The api app no longer says its port.
	dump := filepath.Join(sc.pm2home, "dump.pm2")
	b, _ := os.ReadFile(dump)
	os.WriteFile(dump, []byte(strings.Replace(string(b), `"-p", "4000"`, `"-p", "4001"`, 1)), 0o644)
	api := sc.plans(t)["api"]
	if api.Kind != KindUnsupported || api.Reason != "It forwards to port 4000, which java.exe (process 4242) uses, not PM2." {
		t.Fatalf("api %+v", api)
	}
}

func TestCommands(t *testing.T) {
	home := Home{Path: `C:\Users\svc-web\.pm2`, User: "svc-web", Profile: `C:\Users\svc-web`}
	spec, err := PM2Spec(PM2Command{Path: `C:\Users\svc-web\AppData\Roaming\npm\pm2.cmd`}, home, `C:\Windows`, `C:\Program Files\nodejs`, "stop", "shop")
	if err != nil {
		t.Fatal(err)
	}
	if spec.Path != `C:\Windows\System32\cmd.exe` || !reflect.DeepEqual(spec.Args, []string{"/d", "/s", "/c", `"C:\Users\svc-web\AppData\Roaming\npm\pm2.cmd" "stop" "shop"`}) {
		t.Errorf("pm2 spec %+v", spec)
	}
	env := strings.Join(spec.Env, "\n")
	for _, want := range []string{`PM2_HOME=C:\Users\svc-web\.pm2`, `USERPROFILE=C:\Users\svc-web`, `APPDATA=C:\Users\svc-web\AppData\Roaming`,
		`PATH=C:\Users\svc-web\AppData\Roaming\npm;C:\Program Files\nodejs`, `SystemRoot=C:\Windows`} {
		if !strings.Contains(env, want) {
			t.Errorf("pm2 env lacks %s:\n%s", want, env)
		}
	}
	for _, bad := range []string{`a" & calc`, "50%", "a^b", ""} {
		if _, err := PM2Spec(PM2Command{Path: `C:\pm2.cmd`}, home, `C:\Windows`, "", "stop", bad); !errors.Is(err, ErrUnsafeName) {
			t.Errorf("%q passed: %v", bad, err)
		}
	}
	a := AppcmdSpec(`C:\Windows`, "stop", "site", SiteArg("Default Web Site"))
	if a.Path != `C:\Windows\System32\inetsrv\appcmd.exe` || !reflect.DeepEqual(a.Args, []string{"stop", "site", "/site.name:Default Web Site"}) {
		t.Errorf("appcmd %+v", a)
	}
	// Both run through the command seam: the fake records them.
	r := &proctest.Runner{}
	r.Start(t.Context(), spec)
	r.Start(t.Context(), a)
	calls := r.Calls()
	if len(calls) != 2 || !strings.HasSuffix(calls[0], `pm2.cmd" "stop" "shop"`) || calls[1] != "appcmd stop site /site.name:Default Web Site" {
		t.Errorf("calls %q", calls)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
