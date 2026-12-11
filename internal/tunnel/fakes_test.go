package tunnel

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nextserver/internal/paths"
	"nextserver/internal/proc"
	"nextserver/internal/secrets"
	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// fakeExe is the fake cloudflared built once by TestMain.
var fakeExe string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "nextserver-fakecfd-")
	if err != nil {
		panic(err)
	}
	fakeExe = filepath.Join(dir, "cloudflared.exe")
	goExe, err := exec.LookPath("go")
	if err != nil {
		goExe = filepath.Join(runtime.GOROOT(), "bin", "go.exe")
	}
	cmd := exec.Command(goExe, "build", "-o", fakeExe, "./testdata/fakecloudflared")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building the fake cloudflared failed: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// ---- fake Cloudflare API ---------------------------------------------------

type fzone struct{ id, name, account, status string }

type ftoken struct {
	user, cert                    bool
	zoneRead, dnsEdit, tunnelEdit bool
	certZone                      string
	// account limits a certificate's token to one account's tunnels
	// (Cloudflare: the certificate manages all tunnels of its account).
	account string
}

type frec struct {
	id, zone, typ, name, content string
	proxied                      bool
	comment                      string
}

type ftun struct {
	id, name, account, token, secret string
	ingress                          string
	deleted                          bool
	connections                      bool
	// remote: Cloudflare holds the configuration (rules); configFail
	// makes reading it fail.
	remote     bool
	rules      []IngressRule
	configFail bool
}

type fakeCF struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	zones      map[string]fzone
	tokens     map[string]ftoken
	records    map[string]*frec
	tunnels    map[string]*ftun
	certCanDNS bool // the sign-in certificate's token may list and delete records
	// certCanCreate: it may also create records through the API.
	certCanCreate bool
	// routeDeny makes "route dns" answer 10000 Authentication error.
	routeDeny bool
	// zoneFail makes reading a zone answer 500.
	zoneFail bool
	// tunnelReadFail makes reading a tunnel (GET .../cfd_tunnel/{id})
	// answer 500.
	tunnelReadFail bool
	nextID         int
	calls          []string
}

func newFakeCF(t *testing.T) *fakeCF {
	f := &fakeCF{t: t, zones: map[string]fzone{}, tokens: map[string]ftoken{}, records: map[string]*frec{}, tunnels: map[string]*ftun{}, certCanDNS: true, certCanCreate: true}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCF) id() string {
	f.nextID++
	b := make([]byte, 8)
	rand.Read(b)
	return fmt.Sprintf("%02d%s", f.nextID, hex.EncodeToString(b))
}

func (f *fakeCF) addZone(id, name, account string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.zones[id] = fzone{id, name, account, "active"}
}

func (f *fakeCF) addRecord(zone, typ, name, content string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.id()
	f.records[id] = &frec{id: id, zone: zone, typ: typ, name: name, content: content}
	return id
}

func (f *fakeCF) recordsNamed(name string) []frec {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []frec
	for _, r := range f.records {
		if r.name == name {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

func (f *fakeCF) liveTunnels() []ftun {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ftun
	for _, t := range f.tunnels {
		if !t.deleted {
			out = append(out, *t)
		}
	}
	return out
}

func writeEnv(w http.ResponseWriter, status int, result any, errs ...any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := map[string]any{"success": status < 300, "errors": []any{}, "result": result}
	if len(errs) == 2 {
		body["errors"] = []any{map[string]any{"code": errs[0], "message": errs[1]}}
	}
	json.NewEncoder(w).Encode(body)
}

func (f *fakeCF) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	tok, ok := f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if !ok {
		writeEnv(w, 401, nil, 1000, "Invalid API Token")
		return
	}
	deny := func() { writeEnv(w, 403, nil, 10000, "Authentication error") }
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	str := func(k string) string { s, _ := body[k].(string); return s }
	dnsOK := func(zone string) bool {
		if tok.cert {
			return f.certCanDNS && zone == tok.certZone
		}
		return tok.dnsEdit
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/user/tokens/verify":
		if !tok.user {
			writeEnv(w, 401, nil, 1000, "Invalid API Token")
			return
		}
		writeEnv(w, 200, map[string]string{"id": "tok", "status": "active"})
	case r.Method == "GET" && r.URL.Path == "/zones":
		if !tok.zoneRead {
			writeEnv(w, 403, nil, 9109, "Unauthorized to access requested resource")
			return
		}
		var zs []any
		ids := make([]string, 0, len(f.zones))
		for id := range f.zones {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			z := f.zones[id]
			if tok.cert && z.id != tok.certZone {
				continue
			}
			zs = append(zs, map[string]any{"id": z.id, "name": z.name, "status": z.status, "account": map[string]string{"id": z.account}})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"success": true, "errors": []any{}, "result": zs, "result_info": map[string]int{"page": 1, "total_pages": 1}})
	case r.Method == "GET" && len(parts) == 2 && parts[0] == "zones":
		if f.zoneFail {
			writeEnv(w, 500, nil, 1, "internal error")
			return
		}
		z, ok := f.zones[parts[1]]
		if !ok || (tok.cert && z.id != tok.certZone) || !tok.zoneRead {
			writeEnv(w, 404, nil, 1001, "Invalid zone identifier")
			return
		}
		writeEnv(w, 200, map[string]any{"id": z.id, "name": z.name, "status": z.status, "account": map[string]string{"id": z.account}})
	case len(parts) >= 3 && parts[0] == "zones" && parts[2] == "dns_records":
		zone := parts[1]
		if !dnsOK(zone) {
			deny()
			return
		}
		switch {
		case r.Method == "GET":
			var out []any
			name, all := r.URL.Query().Get("name"), !r.URL.Query().Has("name")
			for _, rec := range f.records {
				if rec.zone == zone && (all || rec.name == name) {
					out = append(out, map[string]any{"id": rec.id, "type": rec.typ, "name": rec.name, "content": rec.content, "proxied": rec.proxied})
				}
			}
			writeEnv(w, 200, out)
		case r.Method == "POST":
			typ := str("type")
			if tok.cert && !f.certCanCreate {
				deny()
				return
			}
			if typ != "CNAME" && typ != "A" && typ != "AAAA" && typ != "TXT" {
				writeEnv(w, 400, nil, 9005, "Content for "+typ+" record is invalid")
				return
			}
			for _, rec := range f.records {
				if rec.name == str("name") && (typ == "CNAME" || rec.typ == "CNAME") {
					writeEnv(w, 400, nil, 81053, "An A, AAAA, or CNAME record with that host already exists.")
					return
				}
			}
			id := f.id()
			p, _ := body["proxied"].(bool)
			f.records[id] = &frec{id: id, zone: zone, typ: typ, name: str("name"), content: str("content"), proxied: p, comment: str("comment")}
			writeEnv(w, 200, map[string]any{"id": id, "type": typ, "name": str("name"), "content": str("content"), "proxied": p})
		case r.Method == "DELETE" && len(parts) == 4:
			rec, ok := f.records[parts[3]]
			if !ok || rec.zone != zone {
				writeEnv(w, 404, nil, 81044, "Record does not exist.")
				return
			}
			delete(f.records, parts[3])
			writeEnv(w, 200, map[string]string{"id": parts[3]})
		default:
			writeEnv(w, 405, nil, 0, "method")
		}
	case len(parts) >= 3 && parts[0] == "accounts" && parts[2] == "cfd_tunnel":
		if !tok.tunnelEdit || (tok.account != "" && tok.account != parts[1]) {
			deny()
			return
		}
		switch {
		case r.Method == "GET" && len(parts) == 3:
			// "cloudflared tunnel list --id": the account's tunnels.
			var out []any
			for _, t := range f.tunnels {
				if t.account == parts[1] && !t.deleted && (r.URL.Query().Get("uuid") == "" || r.URL.Query().Get("uuid") == t.id) {
					out = append(out, map[string]any{"id": t.id, "name": t.name})
				}
			}
			writeEnv(w, 200, out)
		case r.Method == "GET" && len(parts) == 4:
			t, ok := f.tunnels[parts[3]]
			if !ok || t.deleted || t.account != parts[1] {
				writeEnv(w, 404, nil, 1003, "Tunnel not found")
				return
			}
			if f.tunnelReadFail {
				writeEnv(w, 500, nil, 1, "internal error")
				return
			}
			src := "local"
			if t.remote {
				src = "cloudflare"
			}
			writeEnv(w, 200, map[string]any{"id": t.id, "name": t.name, "deleted_at": nil, "remote_config": t.remote, "config_src": src})
		case r.Method == "GET" && len(parts) == 5 && parts[4] == "configurations":
			t, ok := f.tunnels[parts[3]]
			if !ok || t.deleted || t.account != parts[1] || t.configFail {
				writeEnv(w, 404, nil, 1003, "Tunnel not found")
				return
			}
			var ing []any
			for _, x := range t.rules {
				rule := map[string]any{"service": x.Service}
				if x.Hostname != "" {
					rule["hostname"] = x.Hostname
				}
				if x.Path != "" {
					rule["path"] = x.Path
				}
				ing = append(ing, rule)
			}
			writeEnv(w, 200, map[string]any{"tunnel_id": t.id, "config": map[string]any{"ingress": ing}})
		case r.Method == "POST" && len(parts) == 3:
			id := "6f1c" + f.id()
			secret := base64.StdEncoding.EncodeToString([]byte("secret-" + id))
			runTok := base64.StdEncoding.EncodeToString([]byte(`{"a":"` + parts[1] + `","t":"` + id + `","s":"` + secret + `"}`))
			f.tunnels[id] = &ftun{id: id, name: str("name"), account: parts[1], token: runTok, secret: secret, connections: true}
			writeEnv(w, 200, map[string]any{"id": id, "name": str("name"), "token": runTok, "tunnel_secret": secret})
		case r.Method == "PUT" && len(parts) == 5 && parts[4] == "configurations":
			t, ok := f.tunnels[parts[3]]
			if !ok {
				writeEnv(w, 404, nil, 1003, "no tunnel")
				return
			}
			cfg, _ := body["config"].(map[string]any)
			ing, _ := cfg["ingress"].([]any)
			if len(ing) != 1 {
				writeEnv(w, 400, nil, 1, "want one rule")
				return
			}
			rule, _ := ing[0].(map[string]any)
			if _, hasHost := rule["hostname"]; hasHost {
				writeEnv(w, 400, nil, 1, "want a catch-all rule")
				return
			}
			t.ingress, _ = rule["service"].(string)
			writeEnv(w, 200, map[string]any{})
		case r.Method == "DELETE" && len(parts) == 5 && parts[4] == "connections":
			if t, ok := f.tunnels[parts[3]]; ok {
				t.connections = false
			}
			writeEnv(w, 200, nil)
		case r.Method == "DELETE" && len(parts) == 4:
			t, ok := f.tunnels[parts[3]]
			if !ok || t.deleted {
				writeEnv(w, 404, nil, 1003, "no tunnel")
				return
			}
			t.deleted = true
			writeEnv(w, 200, map[string]any{"id": t.id})
		default:
			writeEnv(w, 405, nil, 0, "method")
		}
	case r.Method == "PUT" && len(parts) == 5 && parts[0] == "zones" && parts[2] == "tunnels" && parts[4] == "routes":
		// What "cloudflared tunnel route dns" asks Cloudflare, with the
		// certificate: one proxied CNAME in the certificate's zone. The
		// tunnel must be in the zone's account (assumed to be refused like
		// any other credential problem: 10000).
		zone, tid := parts[1], parts[3]
		t, ok := f.tunnels[tid]
		if !tok.cert || tok.certZone != zone || f.routeDeny || !ok || t.deleted || t.account != f.zones[zone].account {
			deny()
			return
		}
		host := str("user_hostname")
		overwrite, _ := body["overwrite_existing"].(bool)
		for id, rec := range f.records {
			if rec.name == host {
				if !overwrite {
					writeEnv(w, 400, nil, 1003, "Failed to create record "+host+" with err An A, AAAA, or CNAME record with that host already exists.")
					return
				}
				delete(f.records, id)
			}
		}
		id := f.id()
		f.records[id] = &frec{id: id, zone: zone, typ: "CNAME", name: host, content: tid + ".cfargotunnel.com", proxied: true}
		writeEnv(w, 200, map[string]any{"cname": "new", "name": host})
	default:
		writeEnv(w, 404, nil, 7003, "No route for that URI")
	}
}

// ---- other fakes -----------------------------------------------------------

type fakeTools struct {
	mu       sync.Mutex
	exe      string
	pinned   string
	versions map[string]bool
	fail     bool
	removed  []string
}

func (f *fakeTools) cf(v string) tools.Cloudflared {
	return tools.Cloudflared{Version: v, Dir: filepath.Dir(f.exe), Exe: f.exe}
}

func (f *fakeTools) InstalledCloudflared(v string) (tools.Cloudflared, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v == "" {
		v = f.pinned
	}
	return f.cf(v), f.versions[v]
}

func (f *fakeTools) EnsureCloudflared(_ context.Context, report tools.ProgressFunc) (tools.Cloudflared, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return tools.Cloudflared{}, errors.New("network down")
	}
	if report != nil {
		report(tools.Progress{Phase: tools.PhaseDownload, Done: 10, Total: 100})
		report(tools.Progress{Phase: tools.PhaseVerify})
		report(tools.Progress{Phase: tools.PhaseUnpack})
	}
	f.versions[f.pinned] = true
	return f.cf(f.pinned), nil
}

func (f *fakeTools) RemoveCloudflared(v string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.versions, v)
	f.removed = append(f.removed, v)
	return nil
}

type fakeSites struct {
	mu    sync.Mutex
	sites map[string][]string
}

func (f *fakeSites) SiteDomains(_ context.Context, site string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.sites[site]
	if !ok {
		return nil, ErrNoSite
	}
	return append([]string{}, d...), nil
}

func (f *fakeSites) AllDomains(context.Context) (map[string][]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string][]string{}
	for k, v := range f.sites {
		out[k] = append([]string{}, v...)
	}
	return out, nil
}

func (f *fakeSites) set(site string, domains ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if domains == nil {
		delete(f.sites, site)
		return
	}
	f.sites[site] = domains
}

type fakeChecker struct {
	mu      sync.Mutex
	fail    map[string]bool
	checked []string
}

func (f *fakeChecker) Check(_ context.Context, host string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checked = append(f.checked, host)
	if f.fail[host] {
		return errors.New("no answer")
	}
	return nil
}

// ---- the world -------------------------------------------------------------

const (
	zoneID    = "zone0example0com"
	zone2ID   = "zone0example0org"
	zone3ID   = "zone0other0account"
	accountID = "acct0001"
	certTok1  = "certtok-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	certTok2  = "certtok-BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	certTok3  = "certtok-CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
	goodToken = "apitok-GOODGOODGOODGOODGOODGOODGOODGOODGOOD"
	loginURL  = "https://dash.cloudflare.com/argotunnel?aud=&callback=https%3A%2F%2Flogin.cloudflareaccess.org%2Ffake-key"
)

type world struct {
	t       *testing.T
	dir     string // the fake cloudflared's folder
	exe     string
	cf      *fakeCF
	layout  paths.Layout
	st      *store.Store
	m       *Manager
	tools   *fakeTools
	sites   *fakeSites
	checker *fakeChecker
	port    atomic.Int64
	logBuf  *syncBuffer

	evMu   sync.Mutex
	events []string // JSON of every event
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type worldOpt func(*Options)

func newWorld(t *testing.T, opts ...worldOpt) *world {
	t.Helper()
	w := &world{t: t, dir: t.TempDir(), cf: newFakeCF(t), sites: &fakeSites{sites: map[string][]string{}},
		checker: &fakeChecker{fail: map[string]bool{}}, logBuf: &syncBuffer{}}
	w.port.Store(8081)
	w.exe = filepath.Join(w.dir, "cloudflared.exe")
	b, err := os.ReadFile(fakeExe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(w.exe, b, 0o755); err != nil {
		t.Fatal(err)
	}
	w.cf.addZone(zoneID, "example.com", accountID)
	w.cf.addZone(zone2ID, "example.org", accountID)
	w.cf.addZone(zone3ID, "elsewhere.net", "acct0002")
	w.cf.tokens[certTok1] = ftoken{cert: true, zoneRead: true, tunnelEdit: true, certZone: zoneID, account: accountID}
	w.cf.tokens[certTok2] = ftoken{cert: true, zoneRead: true, tunnelEdit: true, certZone: zone2ID, account: accountID}
	w.cf.tokens[certTok3] = ftoken{cert: true, zoneRead: true, tunnelEdit: true, certZone: zone3ID, account: "acct0002"}
	w.cf.tokens[goodToken] = ftoken{user: true, zoneRead: true, dnsEdit: true, tunnelEdit: true}
	w.control(control{CertToken: certTok1, ZoneID: zoneID, AccountID: accountID})

	root := t.TempDir()
	w.layout, _ = paths.New(root)
	if err := w.layout.EnsureBase(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), w.layout.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	w.st = st
	key := make([]byte, 32)
	rand.Read(key)
	box, _ := secrets.NewBox(key)
	w.tools = &fakeTools{exe: w.exe, pinned: tools.CloudflaredVersion, versions: map[string]bool{}}
	o := Options{Layout: w.layout, Store: st, Secrets: box, Tools: w.tools,
		Host:  Host{Runner: proc.NewDirect(nil), Site: "tunnel"},
		Sites: w.sites, ProxyPort: func() int { return int(w.port.Load()) }, Commands: proc.NewDirect(nil),
		Logger:  slog.New(slog.NewTextHandler(w.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Checker: w.checker, APIBase: w.cf.srv.URL, MachineName: "Test PC",
		SignInTimeout: 20 * time.Second, ReadyEvery: 50 * time.Millisecond, CheckDelay: 10 * time.Millisecond,
		CheckEvery: 20 * time.Millisecond, CheckFor: 300 * time.Millisecond,
		Backoff: func(int) time.Duration { return 50 * time.Millisecond }}
	for _, f := range opts {
		f(&o)
	}
	m, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	w.m = m
	evs, cancel := m.Subscribe(4096)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for e := range evs {
			b, _ := json.Marshal(e)
			w.evMu.Lock()
			w.events = append(w.events, string(b))
			w.evMu.Unlock()
		}
	}()
	t.Cleanup(func() {
		m.Close()
		cancel()
		<-done
	})
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return w
}

// control is the fake cloudflared's behaviour (fake.json).
type control struct {
	API            string `json:"api"`
	LoginURL       string `json:"loginUrl"`
	ZoneID         string `json:"zoneId"`
	AccountID      string `json:"accountId"`
	CertToken      string `json:"certToken"`
	NotReady       bool   `json:"notReady"`
	RunExit        int    `json:"runExit"`
	RunExitAfterMs int    `json:"runExitAfterMs"`
}

func (w *world) control(c control) {
	c.API, c.LoginURL = w.cf.srv.URL, loginURL
	b, _ := json.Marshal(c)
	if err := os.WriteFile(filepath.Join(w.dir, "fake.json"), b, 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) approve() {
	if err := os.WriteFile(filepath.Join(w.dir, "approve"), []byte("ok"), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) unapprove() { os.Remove(filepath.Join(w.dir, "approve")) }

type call struct {
	Args []string `json:"args"`
	Env  []string `json:"env"`
	Home string   `json:"home"`
	Path string   `json:"path"`
}

// calls returns the fake cloudflared's invocations so far.
func (w *world) calls() []call {
	b, _ := os.ReadFile(filepath.Join(w.dir, "calls.log"))
	var out []call
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var c call
		json.Unmarshal([]byte(line), &c)
		out = append(out, c)
	}
	return out
}

func (w *world) callsWith(sub string) []call {
	var out []call
	for _, c := range w.calls() {
		for _, a := range c.Args {
			if a == sub {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// waitFor polls cond until it holds or the time is up.
func (w *world) waitFor(what string, d time.Duration, cond func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			w.t.Fatalf("timed out waiting for %s; status %+v", what, w.m.Status())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (w *world) waitState(state string) {
	w.t.Helper()
	w.waitFor("state "+state, 15*time.Second, func() bool { return w.m.Status().State == state })
}

func (w *world) host(site, h string) PublicHost {
	w.t.Helper()
	hs, err := w.m.PublicHosts(context.Background(), site)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, x := range hs {
		if x.Hostname == h {
			return x
		}
	}
	w.t.Fatalf("no hostname %s in %+v", h, hs)
	return PublicHost{}
}

func (w *world) waitHost(site, h, state string) {
	w.t.Helper()
	w.waitFor(h+" "+state, 10*time.Second, func() bool { return w.host(site, h).State == state })
}

// signIn connects through the browser sign-in and waits until connected.
func (w *world) signIn() {
	w.t.Helper()
	if _, err := w.m.Connect(context.Background(), ConnectRequest{}); err != nil {
		w.t.Fatal(err)
	}
	w.waitFor("sign-in link", 10*time.Second, func() bool {
		s := w.m.Status()
		return s.SignIn != nil && s.SignIn.URL != ""
	})
	w.approve()
	w.waitState(StateConnected)
	w.unapprove()
}

func (w *world) connectToken() {
	w.t.Helper()
	if _, err := w.m.ConnectToken(context.Background(), goodToken); err != nil {
		w.t.Fatal(err)
	}
	w.waitState(StateConnected)
}

// allText is everything the manager wrote or published: its logs, the
// tunnel log, every event and the current status and hostnames as JSON.
func (w *world) allText() string {
	var sb strings.Builder
	sb.WriteString(w.logBuf.String())
	if b, err := os.ReadFile(w.layout.TunnelLog()); err == nil {
		sb.Write(b)
	}
	w.evMu.Lock()
	for _, e := range w.events {
		sb.WriteString(e)
	}
	w.evMu.Unlock()
	b, _ := json.Marshal(w.m.Status())
	sb.Write(b)
	all, _ := w.sites.AllDomains(context.Background())
	for site := range all {
		hs, _ := w.m.PublicHosts(context.Background(), site)
		b, _ := json.Marshal(hs)
		sb.Write(b)
	}
	return sb.String()
}
