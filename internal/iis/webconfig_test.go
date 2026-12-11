package iis

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func loadWebConfig(t *testing.T, name string) *WebConfig {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "webconfig", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w, err := ParseWebConfig(f)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestWebConfigUpstream(t *testing.T) {
	for _, c := range []struct {
		file      string
		ok        bool
		host      string
		port      int
		local     bool
		rule      string
		nRules    int
		classic   bool
		iisnode   bool
		core      bool
		php       bool
		configSrc string
	}{
		{file: "arr.config", ok: true, host: "localhost", port: 3000, local: true, rule: "ReverseProxyInboundRule1", nRules: 2},
		{file: "ip.config", ok: true, host: "127.0.0.1", port: 4000, local: true, rule: "api", nRules: 1},
		{file: "remote.config", ok: true, host: "app02.contoso.local", port: 8443, rule: "To app02", nRules: 1},
		{file: "spa.config", nRules: 2},
		{file: "iisnode.config", nRules: 1, iisnode: true},
		{file: "aspnet.config", classic: true},
		{file: "aspnetcore.config", core: true},
		{file: "php.config", php: true},
		{file: "configsource.config", configSrc: "rewrite.config"},
	} {
		w := loadWebConfig(t, c.file)
		u, ok := w.Upstream()
		if ok != c.ok || u.Host != c.host || u.Port != c.port || u.Local != c.local || u.Rule != c.rule {
			t.Errorf("%s: upstream %+v %v", c.file, u, ok)
		}
		if len(w.Rules) != c.nRules {
			t.Errorf("%s: %d rules, want %d: %+v", c.file, len(w.Rules), c.nRules, w.Rules)
		}
		if w.SystemWeb != c.classic {
			t.Errorf("%s: system.web %v", c.file, w.SystemWeb)
		}
		var node, core, php bool
		for _, h := range w.Handlers {
			node, core, php = node || h.IISNode(), core || h.ASPNETCore(), php || h.PHP()
		}
		if node != c.iisnode || core != c.core || php != c.php {
			t.Errorf("%s: handlers iisnode %v core %v php %v: %+v", c.file, node, core, php, w.Handlers)
		}
		if w.RulesConfigSource != c.configSrc {
			t.Errorf("%s: configSource %q", c.file, w.RulesConfigSource)
		}
	}
	// The redirect rule comes first and is not an upstream.
	if w := loadWebConfig(t, "arr.config"); w.Rules[0].ActionType != "Redirect" || !w.Rules[0].StopProcessing {
		t.Errorf("first rule %+v", w.Rules[0])
	}
}

func TestParseUpstream(t *testing.T) {
	for in, want := range map[string]string{
		"http://localhost:3000/{R:1}":   "http localhost 3000 local",
		"HTTP://LocalHost:3000":         "http localhost 3000 local",
		"http://127.0.0.1:8080/{R:0}":   "http 127.0.0.1 8080 local",
		"http://[::1]:5000/{R:1}":       "http ::1 5000 local",
		"http://app.localhost/x":        "http app.localhost 80 local",
		"https://app02/{R:1}":           "https app02 443 remote",
		"http://10.20.0.15:8080/{R:1}":  "http 10.20.0.15 8080 remote",
		"http://{HTTP_HOST}/new/{R:1}":  "",
		"/index.html":                   "",
		"server.js":                     "",
		"http://localhost:99999/":       "",
		"ftp://localhost:21/":           "",
		"http://localhost:3000?x={R:1}": "http localhost 3000 local",
	} {
		u, ok := ParseUpstream(in)
		got := ""
		if ok {
			where := "remote"
			if u.Local {
				where = "local"
			}
			got = strings.Join([]string{u.Scheme, u.Host, strconv.Itoa(u.Port), where}, " ")
		}
		if got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestLoadWebConfigMissing(t *testing.T) {
	w, err := LoadWebConfig(nil, t.TempDir())
	if err != nil || len(w.Rules) != 0 {
		t.Fatalf("missing web.config: %+v %v", w, err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "web.config"), []byte("<configuration><system.webServer><rewrite><rules><rule name=\"p\"><match url=\"(.*)\"/><action type=\"Rewrite\" url=\"http://localhost:3001/{R:1}\"/></rule></rules></rewrite></system.webServer></configuration>"), 0o644)
	w, err = LoadWebConfig(nil, dir)
	if u, ok := w.Upstream(); err != nil || !ok || u.Port != 3001 {
		t.Fatalf("web.config: %+v %v %v", u, ok, err)
	}
}

func TestImportFixture(t *testing.T) {
	c, err := Load(filepath.Join("testdata", "import", "applicationHost.config"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Sites) != 6 {
		t.Fatalf("sites %d", len(c.Sites))
	}
	shop := c.Sites[1]
	if shop.Name != "Shop" || !shop.ServerAutoStart || len(shop.Bindings) != 3 || shop.Bindings[0].CertificateHash != "AABBCCDDEEFF00112233445566778899AABBCCDD" {
		t.Errorf("shop %+v", shop)
	}
	// The default site's *:443 binding takes the shop's 10.0.0.5:443 too.
	var on []string
	for _, sb := range c.BindingsOn("10.0.0.5", 443) {
		on = append(on, sb.Site+" "+sb.Binding.Host)
	}
	if strings.Join(on, ",") != "Default Web Site ,Shop shop.example.com,Shop www.shop.example.com" {
		t.Errorf("bindings on 10.0.0.5:443: %v", on)
	}
	api := c.Sites[2]
	if b := api.Bindings[0]; b.Host != "" || b.Port != 8443 || b.IP != "10.0.0.6" {
		t.Errorf("api binding %+v", b)
	}
	f, _ := os.Open(filepath.Join("testdata", "import", "applicationHost.config"))
	defer f.Close()
	w, err := LocationWebConfig(f, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := w.Upstream(); !ok || u.Local || u.Host != "10.20.0.15" || u.Port != 8080 {
		t.Errorf("legacy location rules: %+v %v", u, ok)
	}
	f.Seek(0, 0)
	if w, _ := LocationWebConfig(f, "Shop"); len(w.Rules) != 0 {
		t.Errorf("shop has no location rules: %+v", w.Rules)
	}
}
