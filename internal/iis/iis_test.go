package iis

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func loadFixture(t *testing.T) *Config {
	t.Helper()
	c, err := Load(filepath.Join("testdata", "applicationHost.config"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestParseApplicationHost(t *testing.T) {
	c := loadFixture(t)
	if len(c.Sites) != 3 {
		t.Fatalf("sites = %d, want 3", len(c.Sites))
	}
	def := c.Sites[0]
	if def.Name != "Default Web Site" || def.ID != 1 || !def.ServerAutoStart {
		t.Errorf("default site = %+v", def)
	}
	if got := def.PhysicalPath(); got != `%SystemDrive%\inetpub\wwwroot` {
		t.Errorf("physical path = %q", got)
	}
	if def.RootAppPool() != "DefaultAppPool" {
		t.Errorf("root pool = %q, want the applicationDefaults pool", def.RootAppPool())
	}
	if len(def.Bindings) != 3 {
		t.Fatalf("bindings = %+v", def.Bindings)
	}
	https := def.Bindings[1]
	want := Binding{Protocol: "https", Information: "*:443:", Port: 443, CertificateHash: "3A5F0C1D2E3F4A5B6C7D8E9F0A1B2C3D4E5F6A7B", CertificateStoreName: "My"}
	if !reflect.DeepEqual(https, want) {
		t.Errorf("https binding = %+v\nwant %+v", https, want)
	}
	if tcp := def.Bindings[2]; tcp.Protocol != "net.tcp" || tcp.Port != 0 || tcp.HTTP() {
		t.Errorf("net.tcp binding = %+v", tcp)
	}

	shop := c.Sites[1]
	if shop.PhysicalPath() != `D:\sites\shop\public` || len(shop.Applications) != 2 || shop.RootAppPool() != "shop" {
		t.Errorf("shop = %+v", shop)
	}
	sb := shop.Bindings[0]
	if sb.IP != "10.0.0.5" || sb.Port != 443 || sb.Host != "shop.example.com" || !sb.SNI() || sb.CentralCertificateStore() || sb.CertificateStoreName != "WebHosting" {
		t.Errorf("shop https binding = %+v", sb)
	}

	docs := c.Sites[2]
	if docs.ServerAutoStart {
		t.Error("docs serverAutoStart should be false")
	}
	db := docs.Bindings[0]
	if db.IP != "::1" || db.Port != 8443 || db.Host != "docs.example.com" || !db.SNI() || !db.CentralCertificateStore() {
		t.Errorf("docs binding = %+v", db)
	}

	if len(c.AppPools) != 3 {
		t.Fatalf("pools = %+v", c.AppPools)
	}
	if p, _ := c.AppPool("defaultapppool"); p.ManagedRuntimeVersion != "v4.0" || !p.AutoStart {
		t.Errorf("DefaultAppPool = %+v", p)
	}
	if p, _ := c.AppPool("shop"); p.ManagedRuntimeVersion != "" {
		t.Errorf("shop pool = %+v (No Managed Code)", p)
	}
	if p, _ := c.AppPool("Classic .NET AppPool"); p.ManagedRuntimeVersion != "v2.0" || p.ManagedPipelineMode != "Classic" || p.AutoStart {
		t.Errorf("classic pool = %+v", p)
	}
}

func TestBindingsOn(t *testing.T) {
	c := loadFixture(t)
	names := func(sbs []SiteBinding) string {
		var out []string
		for _, sb := range sbs {
			out = append(out, sb.Site+"@"+sb.Binding.Information)
		}
		return strings.Join(out, ", ")
	}
	cases := []struct {
		ip   string
		port int
		want string
	}{
		{"", 443, "Default Web Site@*:443:, shop@10.0.0.5:443:shop.example.com"},
		{"10.0.0.6", 443, "Default Web Site@*:443:"},
		{"10.0.0.5", 80, "Default Web Site@*:80:, shop@10.0.0.5:80:shop.example.com"},
		{"0.0.0.0", 8443, "docs@[::1]:8443:docs.example.com"},
		{"", 808, ""},
	}
	for _, tc := range cases {
		if got := names(c.BindingsOn(tc.ip, tc.port)); got != tc.want {
			t.Errorf("BindingsOn(%q, %d) = %q, want %q", tc.ip, tc.port, got, tc.want)
		}
	}
}

func TestParseBindingInformation(t *testing.T) {
	cases := []struct {
		in   string
		ip   string
		port int
		host string
	}{
		{"*:80:", "", 80, ""},
		{"*:443:WWW.Example.com", "", 443, "www.example.com"},
		{"192.168.1.10:8080:", "192.168.1.10", 8080, ""},
		{"[2001:db8::1]:443:a.example", "2001:db8::1", 443, "a.example"},
		{"garbage", "", 0, ""},
	}
	for _, tc := range cases {
		ip, port, host := ParseBindingInformation(tc.in)
		if ip != tc.ip || port != tc.port || host != tc.host {
			t.Errorf("%q = %q %d %q", tc.in, ip, port, host)
		}
	}
}

func TestExpandPath(t *testing.T) {
	env := map[string]string{"SystemDrive": "C:"}
	got := ExpandPath(`%SystemDrive%\inetpub\%Unknown%\x`, func(k string) string { return env[k] })
	if got != `C:\inetpub\%Unknown%\x` {
		t.Errorf("got %q", got)
	}
}

func TestParseSSLCertBindings(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "sslcert.txt"))
	if err != nil {
		t.Fatal(err)
	}
	bs := ParseSSLCertBindings(string(data))
	if len(bs) != 4 {
		t.Fatalf("bindings = %+v", bs)
	}
	if b := bs[0]; b.Kind != "ipport" || b.IP != "" || b.Port != 443 || b.CertificateHash != "3A5F0C1D2E3F4A5B6C7D8E9F0A1B2C3D4E5F6A7B" || b.StoreName != "My" {
		t.Errorf("first = %+v", b)
	}
	if b := bs[1]; b.Kind != "hostnameport" || b.Host != "shop.example.com" || b.Port != 443 || b.StoreName != "WebHosting" {
		t.Errorf("second = %+v", b)
	}
	if b := bs[2]; b.Kind != "ipport" || b.Port != 5986 || b.Address != "[::]:5986" {
		t.Errorf("third = %+v", b)
	}
	if b := bs[3]; b.Kind != "ccs" || b.Port != 8443 {
		t.Errorf("fourth = %+v", b)
	}
	var on443 []string
	for _, b := range bs {
		if b.Matches("10.0.0.7", 443) {
			on443 = append(on443, b.Address)
		}
	}
	if strings.Join(on443, ",") != "0.0.0.0:443,shop.example.com:443" {
		t.Errorf("on 443: %v", on443)
	}
	if ParseSSLCertBindings("\r\nSSL Certificate bindings:\r\n-------------------------\r\n\r\n") != nil {
		t.Error("empty output should have no bindings")
	}
}
