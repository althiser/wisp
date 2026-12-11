package https

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nextserver/internal/certstore"
	"nextserver/internal/iis"
	"nextserver/internal/proc"
	"nextserver/internal/proc/proctest"
	"nextserver/internal/proxy"
	"nextserver/internal/secrets"
	"nextserver/internal/store"
)

// ---- certificates ----

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().AddDate(5, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &testCA{cert: c, key: key}
}

var serial int64 = 100

func (ca *testCA) issue(t *testing.T, names []string, from, to time.Time) (*tls.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial++
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: from, NotAfter: to, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	return &tls.Certificate{Certificate: [][]byte{der, ca.cert.Raw}, PrivateKey: key, Leaf: leaf}, key
}

type fakeStore struct {
	mu    sync.Mutex
	certs map[string]*tls.Certificate
}

func (f *fakeStore) add(c *tls.Certificate) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.certs == nil {
		f.certs = map[string]*tls.Certificate{}
	}
	t := certstore.Thumbprint(c.Leaf.Raw)
	f.certs[t] = c
	return t
}

func (f *fakeStore) List() ([]certstore.Cert, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []certstore.Cert
	for _, c := range f.certs {
		d := certstore.Describe(c.Leaf)
		d.HasKey = true
		out = append(out, d)
	}
	return out, nil
}

func (f *fakeStore) Load(t string) (*tls.Certificate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.certs[certstore.NormalizeThumbprint(t)]; ok {
		return c, nil
	}
	return nil, certstore.ErrNotFound
}

// ---- harness ----

type harness struct {
	m      *Manager
	st     *store.Store
	px     *proxy.Proxy
	cs     *fakeStore
	ca     *testCA
	netsh  *proctest.Runner
	holder string
	iisCfg *iis.Config
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := make([]byte, 32)
	rand.Read(key)
	box, _ := secrets.NewBox(key)
	h := &harness{st: st, px: proxy.New(proxy.Options{}), cs: &fakeStore{}, ca: newCA(t, "Contoso Issuing CA")}
	h.netsh = &proctest.Runner{Handle: func(spec proc.Spec) proctest.Result {
		if len(spec.Args) > 1 && spec.Args[0] == "http" {
			return proctest.Result{Stdout: "\n    IP:port                      : 0.0.0.0:" + strconv.Itoa(h.port()) + "\n    Certificate Hash             : ab\n\n"}
		}
		if len(spec.Args) > 2 && spec.Args[2] == "delete" {
			return proctest.Result{Stdout: "No rules match the specified criteria.\n", Code: 1}
		}
		return proctest.Result{Stdout: "Ok.\n"}
	}}
	// certmagic's background attempts may still write lock files for a
	// moment after Close, so this folder is removed on a best-effort basis
	// rather than through t.TempDir (whose cleanup fails the test).
	certs, err := os.MkdirTemp("", "nextserver-https-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		time.Sleep(100 * time.Millisecond)
		os.RemoveAll(certs)
	})
	m, err := New(Options{Store: st, Secrets: box, Proxy: h.px, CertsDir: certs, Commands: h.netsh, Program: `C:\NextServer\nextserver.exe`,
		Netsh: `C:\Windows\System32\netsh.exe`, SitesPort: func() int { return 8081 }, CertStore: h.cs,
		Addresses:  func() []string { return []string{"127.0.0.1"} },
		PortHolder: func(int) string { return h.holder },
		ReadIIS: func() (*iis.Config, error) {
			if h.iisCfg == nil {
				return nil, errors.New("no IIS")
			}
			return h.iisCfg, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	h.m = m
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close(context.Background()) })
	return h
}

var testPort int

func (h *harness) port() int { return testPort }

func (h *harness) site(t *testing.T, name string, domains ...string) {
	t.Helper()
	ctx := context.Background()
	s, err := h.st.CreateSite(ctx, store.Site{Name: name, Type: store.SiteNext, SourceKind: store.SourceLocal, SourceLocation: `C:\src\` + name, Enabled: true}, store.PortRange{})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range domains {
		if _, err := h.st.AddDomain(ctx, s.ID, d); err != nil {
			t.Fatal(err)
		}
	}
}

func (h *harness) enable(t *testing.T) int {
	t.Helper()
	port := freePort(t)
	testPort = port
	on, addr := true, "127.0.0.1"
	if _, err := h.m.Update(context.Background(), Patch{Enabled: &on, Port: &port, Address: &addr}); err != nil {
		t.Fatal(err)
	}
	return port
}

func handshake(t *testing.T, port int, name string) (*x509.Certificate, error) {
	t.Helper()
	conn, err := tls.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port), &tls.Config{ServerName: name, InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0], nil
}

func domainOf(t *testing.T, st Status, host string) Domain {
	t.Helper()
	for _, d := range st.Domains {
		if d.Hostname == host {
			return d
		}
	}
	t.Fatalf("no domain %s in %+v", host, st.Domains)
	return Domain{}
}

// ---- tests ----

func TestStoreSourceFollowsRenewals(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.site(t, "shop", "shop.example.com", "other.example.com")
	now := time.Now()
	old, _ := h.ca.issue(t, []string{"shop.example.com"}, now.AddDate(-1, 0, 0), now.AddDate(0, 0, 10))
	oldThumb := h.cs.add(old)
	wild, _ := h.ca.issue(t, []string{"*.example.com"}, now.AddDate(0, -1, 0), now.AddDate(1, 0, 0))
	h.cs.add(wild)

	list, err := h.m.StoreCertificates("shop.example.com")
	if err != nil || len(list) != 2 || list[0].Names[0] != "*.example.com" {
		t.Fatalf("store certificates = %+v %v", list, err)
	}
	if _, err := h.m.SetDomain(ctx, "shop", "nope.example.com", DomainInput{Source: SourceStore, Thumbprint: oldThumb}); err == nil {
		t.Fatal("a domain the site doesn't have should be refused")
	}
	other, _ := h.ca.issue(t, []string{"elsewhere.test"}, now.AddDate(0, -1, 0), now.AddDate(1, 0, 0))
	if _, err := h.m.SetDomain(ctx, "shop", "shop.example.com", DomainInput{Source: SourceStore, Thumbprint: h.cs.add(other)}); err == nil ||
		!strings.Contains(err.Error(), "This certificate is for elsewhere.test, not shop.example.com.") {
		t.Fatalf("wrong-name certificate: %v", err)
	}
	d, err := h.m.SetDomain(ctx, "shop", "shop.example.com", DomainInput{Source: SourceStore, Thumbprint: strings.ToLower(oldThumb), FollowRenewals: true})
	if err != nil {
		t.Fatal(err)
	}
	if d.State != StateExpiring || !strings.HasPrefix(d.Line, "HTTPS: Windows certificate store (CN=shop.example.com, issued by Contoso Issuing CA), expires ") {
		t.Fatalf("domain = %+v", d)
	}
	port := h.enable(t)
	leaf, err := handshake(t, port, "shop.example.com")
	if err != nil || certstore.Thumbprint(leaf.Raw) != oldThumb {
		t.Fatalf("handshake: %v", err)
	}
	if _, err := handshake(t, port, "other.example.com"); err == nil {
		t.Fatal("a name with no certificate must fail the handshake")
	}
	if _, err := handshake(t, port, ""); err == nil {
		t.Fatal("no SNI must fail the handshake")
	}
	st, _ := h.m.Status(ctx)
	if len(st.Alerts) != 1 || st.Alerts[0].Code != StateExpiring || st.Alerts[0].Site != "shop" {
		t.Fatalf("alerts = %+v", st.Alerts)
	}

	// The CA renews it: same subject and issuer, newer.
	renewed, _ := h.ca.issue(t, []string{"shop.example.com"}, now.Add(-time.Minute), now.AddDate(1, 0, 0))
	newThumb := h.cs.add(renewed)
	if err := h.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	leaf, err = handshake(t, port, "shop.example.com")
	if err != nil || certstore.Thumbprint(leaf.Raw) != newThumb {
		t.Fatalf("after renewal the handshake should use the new certificate: %v", err)
	}
	st, _ = h.m.Status(ctx)
	if d := domainOf(t, st, "shop.example.com"); d.State != StateOK || d.Certificate.Thumbprint != newThumb || !d.FollowRenewals {
		t.Fatalf("after renewal: %+v", d)
	}
	if len(st.Alerts) != 0 {
		t.Fatalf("alerts after renewal = %+v", st.Alerts)
	}

	// The certificate disappears from the store and NextServer restarts.
	h.cs.mu.Lock()
	delete(h.cs.certs, newThumb)
	delete(h.cs.certs, oldThumb)
	h.cs.mu.Unlock()
	h.m.entries.Store(&map[string]*entry{})
	h.m.Reconcile(ctx)
	st, _ = h.m.Status(ctx)
	if d := domainOf(t, st, "shop.example.com"); d.State != StateMissing || len(st.Alerts) != 1 || st.Alerts[0].Code != StateMissing {
		t.Fatalf("missing: %+v alerts %+v", d, st.Alerts)
	}
}

func TestFileSourceAndRedirect(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.site(t, "blog", "blog.example.com")
	now := time.Now()
	cert, key := h.ca.issue(t, []string{"blog.example.com"}, now.Add(-time.Hour), now.AddDate(0, 6, 0))
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})) +
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.ca.cert.Raw}))
	kd, _ := x509.MarshalECPrivateKey(key)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))
	if _, err := h.m.SetDomain(ctx, "blog", "blog.example.com", DomainInput{Source: SourceFile, CertificatePEM: certPEM}); err == nil {
		t.Fatal("a certificate without its key should be refused")
	}
	d, err := h.m.SetDomain(ctx, "blog", "blog.example.com", DomainInput{Source: SourceFile, CertificatePEM: certPEM, KeyPEM: keyPEM})
	if err != nil || d.State != StateOK || !strings.HasPrefix(d.Line, "HTTPS: certificate file (CN=blog.example.com") {
		t.Fatalf("file: %+v %v", d, err)
	}
	port := h.enable(t)
	if leaf, err := handshake(t, port, "blog.example.com"); err != nil || !leaf.Equal(cert.Leaf) {
		t.Fatalf("handshake: %v", err)
	}

	get := func(remote, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://blog.example.com"+path, nil)
		r.RemoteAddr = remote
		w := httptest.NewRecorder()
		h.px.ServeHTTP(w, r)
		return w
	}
	w := get("203.0.113.9:5000", "/a/b?x=1")
	if w.Code != http.StatusPermanentRedirect || w.Header().Get("Location") != "https://blog.example.com:"+strconv.Itoa(port)+"/a/b?x=1" {
		t.Fatalf("redirect = %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := get("127.0.0.1:5000", "/"); w.Code == http.StatusPermanentRedirect {
		t.Fatal("loopback must not be redirected")
	}
	if w := get("203.0.113.9:5000", "/.well-known/acme-challenge/abc"); w.Code == http.StatusPermanentRedirect {
		t.Fatal("ACME challenges must not be redirected")
	}
	if err := h.m.SetRedirect(ctx, "blog", false); err != nil {
		t.Fatal(err)
	}
	if w := get("203.0.113.9:5000", "/"); w.Code == http.StatusPermanentRedirect {
		t.Fatal("redirect off")
	}
	st, _ := h.m.Status(ctx)
	if len(st.Sites) != 1 || st.Sites[0].Redirect {
		t.Fatalf("sites = %+v", st.Sites)
	}

	// Export and import of the uploaded certificate.
	files, err := h.m.ExportFiles(ctx)
	if err != nil || len(files) != 1 || files[0].Hostname != "blog.example.com" {
		t.Fatalf("export = %+v %v", files, err)
	}
	if a, _ := h.m.FileState(ctx, files[0]); a != "unchanged" {
		t.Fatalf("file state = %s", a)
	}
	if a, reason := h.m.FileState(ctx, FileCert{Site: "nosite", Hostname: "blog.example.com", Bundle: files[0].Bundle}); a != "skip" || reason == "" {
		t.Fatalf("missing site: %s %s", a, reason)
	}

	// Removing the domain from the site forgets its HTTPS setting.
	ds, _ := h.st.ListAllDomains(ctx)
	h.st.RemoveDomain(ctx, ds[0].ID)
	h.m.Reconcile(ctx)
	if rows, _ := h.st.ListHTTPSDomains(ctx); len(rows) != 0 {
		t.Fatalf("rows left: %+v", rows)
	}
	if _, err := handshake(t, port, "blog.example.com"); err == nil {
		t.Fatal("a removed domain must not be served")
	}
}

func TestPortTakenNamesIIS(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	testPort = port
	h.holder = proxy.SystemHolder
	h.iisCfg = &iis.Config{Sites: []iis.Site{{Name: "Default Web Site", Bindings: []iis.Binding{{Protocol: "https", Port: port}}}}}
	on, addr := true, "127.0.0.1"
	_, err = h.m.Update(ctx, Patch{Enabled: &on, Port: &port, Address: &addr})
	var he *Error
	if !errors.As(err, &he) || he.Kind != KindPortInUse {
		t.Fatalf("err = %v", err)
	}
	want := "Port " + strconv.Itoa(port) + " is used by IIS site Default Web Site. Remove its HTTPS binding in IIS Manager, or give NextServer its own IP address."
	if he.Message != want || len(he.Problem.SSLBindings) != 1 {
		t.Fatalf("message = %q (want %q), problem %+v", he.Message, want, he.Problem)
	}
	st, _ := h.m.Status(ctx)
	if st.Enabled || st.Listening {
		t.Fatalf("nothing should change: %+v", st)
	}
	if calls := h.netsh.Calls(); len(calls) != 1 || calls[0] != "netsh http show sslcert" {
		t.Fatalf("calls = %q", calls)
	}

	h.holder, h.iisCfg = "nginx.exe", nil
	_, err = h.m.Update(ctx, Patch{Enabled: &on, Port: &port, Address: &addr})
	if !errors.As(err, &he) || he.Message != "Port "+strconv.Itoa(port)+" is used by nginx.exe. Stop it, or choose another port or IP address." {
		t.Fatalf("err = %v", err)
	}
	bad := "10.9.9.9"
	if _, err := h.m.Update(ctx, Patch{Address: &bad}); err == nil {
		t.Fatal("an address of another server should be refused")
	}
}

func TestEnableDisableFirewall(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	port := h.enable(t)
	calls := strings.Join(h.netsh.Calls(), "\n")
	for _, want := range []string{"name=NextServer HTTPS dir=in action=allow protocol=TCP localport=" + strconv.Itoa(port),
		"name=NextServer HTTP dir=in action=allow protocol=TCP localport=8081"} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	st, _ := h.m.Status(ctx)
	if !st.Enabled || !st.Listening || st.Firewall.State != FirewallAdded || st.Port != port || st.Address != "127.0.0.1" {
		t.Fatalf("status = %+v", st)
	}
	h.netsh.Reset()
	off := false
	if st, err := h.m.Update(ctx, Patch{Enabled: &off}); err != nil || st.Enabled || st.Listening || st.Firewall.State != FirewallOff {
		t.Fatalf("off: %+v %v", st, err)
	}
	if calls := h.netsh.Calls(); len(calls) != 2 || !strings.Contains(calls[0], "delete rule name=NextServer HTTPS") {
		t.Fatalf("calls = %q", calls)
	}
	if _, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second); err == nil {
		t.Fatal("the HTTPS port should be closed")
	}
	// Saved: a new manager on the same store starts off.
	if v, _ := h.st.GetSetting(ctx, SettingEnabled); v != "false" {
		t.Fatalf("saved enabled = %q", v)
	}
}

func TestACMESettings(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.site(t, "shop", "shop.example.com")
	dir, kid, hmac := "https://ca.internal/acme/directory", "kid-1", "c2VjcmV0LWhtYWMta2V5"
	if _, err := h.m.Update(ctx, Patch{ACME: &ACMEPatch{EABKeyID: &kid}}); err == nil {
		t.Fatal("a key ID without its HMAC should be refused")
	}
	root := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.ca.cert.Raw}))
	st, err := h.m.Update(ctx, Patch{ACME: &ACMEPatch{DirectoryURL: &dir, EABKeyID: &kid, EABHMAC: &hmac, TrustedRoot: &root}})
	if err != nil {
		t.Fatal(err)
	}
	if st.ACME.CA != "ca.internal" || !st.ACME.EABSet || st.ACME.EABKeyID != "kid-1" || st.ACME.TrustedRoot != "CN=Contoso Issuing CA" {
		t.Fatalf("acme = %+v", st.ACME)
	}
	if v, _ := h.st.GetSetting(ctx, SettingACME); strings.Contains(v, hmac) {
		t.Fatal("the HMAC key must be stored sealed")
	}
	if _, err := h.m.SetDomain(ctx, "shop", "shop.example.com", DomainInput{Source: SourceACME}); err != nil {
		t.Fatal(err)
	}
	st, _ = h.m.Status(ctx)
	d := domainOf(t, st, "shop.example.com")
	if d.Source != SourceACME || (d.State != StatePending && d.State != StateFailed) {
		t.Fatalf("acme domain = %+v", d)
	}
	if a := h.m.acme.Load(); a == nil || !a.names["shop.example.com"] || a.issuer.CA != dir || a.issuer.ExternalAccount == nil {
		t.Fatalf("certmagic not set up: %+v", a)
	}
	if _, err := h.m.SetDomain(ctx, "shop", "shop.example.com", DomainInput{Source: SourceNone}); err != nil {
		t.Fatal(err)
	}
	if h.m.acme.Load() != nil {
		t.Fatal("certmagic should stop with no automatic names")
	}
}

func TestServerWildcardCertificateAutoAttach(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.site(t, "portal", "app.company.internal", "api.company.internal")
	h.site(t, "other", "blog.other.com")

	wc, _ := h.ca.issue(t, []string{"*.company.internal", "company.internal"}, time.Now().Add(-time.Hour), time.Now().AddDate(1, 0, 0))
	thumb := h.cs.add(wc)

	st, err := h.m.AddServerCertificate(ctx, DomainInput{Source: SourceStore, Thumbprint: thumb, FollowRenewals: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Certificates) != 1 || len(st.Certificates[0].Domains) != 2 {
		t.Fatalf("server certs = %+v", st.Certificates)
	}
	certID := st.Certificates[0].ID

	// Existing matching subdomains are automatically covered; non-matching stays none.
	for _, host := range []string{"app.company.internal", "api.company.internal"} {
		d := domainOf(t, st, host)
		if d.Source != SourceStore || d.State != StateOK || d.CertID != certID {
			t.Fatalf("%s = %+v", host, d)
		}
		if _, err := h.m.GetCertificate(&tls.ClientHelloInfo{ServerName: host}); err != nil {
			t.Fatalf("GetCertificate(%s): %v", host, err)
		}
	}
	if d := domainOf(t, st, "blog.other.com"); d.Source != SourceNone {
		t.Fatalf("blog.other.com should not match wildcard: %+v", d)
	}

	// Newly added matching site domain auto-attaches on Reconcile.
	h.site(t, "docs", "docs.company.internal")
	if err := h.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	st, _ = h.m.Status(ctx)
	if d := domainOf(t, st, "docs.company.internal"); d.Source != SourceStore || d.State != StateOK || d.CertID != certID {
		t.Fatalf("new docs.company.internal did not auto-attach: %+v", d)
	}

	// Removing the server certificate detaches all auto-attached domains.
	st, err = h.m.RemoveServerCertificate(ctx, certID)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Certificates) != 0 {
		t.Fatalf("expected 0 server certs, got %+v", st.Certificates)
	}
	if d := domainOf(t, st, "app.company.internal"); d.Source != SourceNone {
		t.Fatalf("app.company.internal should be detached: %+v", d)
	}
}
