// Command fakecloudflared stands in for cloudflared.exe in package tunnel's
// tests. The tests build it with "go build" and copy it into each test's
// folder. It reads fake.json next to itself on every run (so a test can
// change its behaviour), appends one JSON line per invocation to calls.log
// there, and talks to the test's fake Cloudflare API for anything that
// cloudflared would ask Cloudflare.
package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type control struct {
	API       string `json:"api"`
	LoginURL  string `json:"loginUrl"`
	ZoneID    string `json:"zoneId"`
	AccountID string `json:"accountId"`
	CertToken string `json:"certToken"`
	// NotReady makes /ready answer 503.
	NotReady bool `json:"notReady"`
	// RunExit, when RunExitAfterMs > 0, ends "run" with this code.
	RunExit        int `json:"runExit"`
	RunExitAfterMs int `json:"runExitAfterMs"`
}

var dir string

func main() {
	exe, _ := os.Executable()
	dir = filepath.Dir(exe)
	var c control
	if b, err := os.ReadFile(filepath.Join(dir, "fake.json")); err == nil {
		json.Unmarshal(b, &c)
	}
	logCall()
	args := os.Args[1:]
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("cloudflared version 2026.11.0 (fake)")
		return
	}
	if len(args) == 0 || args[0] != "tunnel" {
		fail("unknown command")
	}
	fs := flag.NewFlagSet("tunnel", flag.ContinueOnError)
	config := fs.String("config", "", "")
	origincert := fs.String("origincert", "", "")
	fs.Bool("no-autoupdate", false, "")
	metrics := fs.String("metrics", "", "")
	fs.String("loglevel", "", "")
	if err := fs.Parse(args[1:]); err != nil {
		fail(err.Error())
	}
	if *config == "" {
		fail("no --config")
	}
	if _, err := os.Stat(*config); err != nil {
		fail("config missing: " + err.Error())
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fail("no subcommand")
	}
	switch rest[0] {
	case "login":
		login(c)
	case "create":
		create(c, *origincert, rest[1:])
	case "route":
		route(c, *origincert, rest[1:])
	case "delete":
		del(c, *origincert, rest[1:])
	case "list":
		list(c, *origincert, rest[1:])
	case "run":
		run(c, *config, *metrics, rest[1:])
	default:
		fail("unknown subcommand " + rest[0])
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "ERR "+msg)
	os.Exit(1)
}

// logCall records the arguments and the names of the environment's
// variables (and whether any TUNNEL_* variable is set) for the tests.
func logCall() {
	var names []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		names = append(names, k)
	}
	line, _ := json.Marshal(map[string]any{"args": os.Args[1:], "env": names, "home": os.Getenv("HOME"), "path": os.Getenv("PATH")})
	f, err := os.OpenFile(filepath.Join(dir, "calls.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		f.Write(append(line, '\n'))
		f.Close()
	}
}

func login(c control) {
	home := os.Getenv("HOME")
	if home == "" {
		fail("no HOME")
	}
	cert := filepath.Join(home, ".cloudflared", "cert.pem")
	if _, err := os.Stat(cert); err == nil {
		fail("You have an existing certificate at " + cert + " which login would overwrite.")
	}
	fmt.Fprintf(os.Stderr, "Please open the following URL and log in with your Cloudflare account:\n\n%s\n\nLeave cloudflared running to download the cert automatically.\n", c.LoginURL)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "approve")); err == nil {
			body, _ := json.Marshal(map[string]string{"zoneID": c.ZoneID, "accountID": c.AccountID, "apiToken": c.CertToken})
			var b bytes.Buffer
			pem.Encode(&b, &pem.Block{Type: "ARGO TUNNEL TOKEN", Bytes: body})
			os.MkdirAll(filepath.Dir(cert), 0o700)
			if err := os.WriteFile(cert, b.Bytes(), 0o600); err != nil {
				fail(err.Error())
			}
			fmt.Fprintf(os.Stderr, "You have successfully logged in.\nIf you wish to copy your credentials to a server, they have been saved to:\n%s\n", cert)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	fail("Failed to write the certificate due to the following error: timed out")
}

// certFields reads a sign-in certificate: its token, zone and account
// (cloudflared uses the certificate's own account and zone, never
// anything else).
type certFields struct {
	APIToken  string `json:"apiToken"`
	ZoneID    string `json:"zoneID"`
	AccountID string `json:"accountID"`
}

func readCert(path string) certFields {
	b, err := os.ReadFile(path)
	if err != nil {
		fail("Cannot determine default origin certificate path. No file cert.pem")
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		fail("bad cert")
	}
	var v certFields
	json.Unmarshal(blk.Bytes, &v)
	return v
}

// apiErr is a refusal as cloudflared's cfapi prints it.
type apiErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func call(c control, token, method, path string, body any, out any) (int, []apiErr) {
	var rd *bytes.Reader
	b, _ := json.Marshal(body)
	rd = bytes.NewReader(b)
	req, _ := http.NewRequest(method, c.API+path, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fail("REST request failed: " + err.Error())
	}
	defer resp.Body.Close()
	var env struct {
		Result json.RawMessage `json:"result"`
		Errors []apiErr        `json:"errors"`
	}
	json.NewDecoder(resp.Body).Decode(&env)
	if out != nil {
		json.Unmarshal(env.Result, out)
	}
	return resp.StatusCode, env.Errors
}

func failAPI(op string, errs []apiErr, code int) {
	if len(errs) > 0 {
		fail(fmt.Sprintf("Failed to %s: code: %d, reason: %s", op, errs[0].Code, errs[0].Message))
	}
	fail(fmt.Sprintf("API call to %s failed with status %d", op, code))
}

func create(c control, cert string, args []string) {
	cf := readCert(cert)
	tok := cf.APIToken
	fs := flag.NewFlagSet("create", flag.ContinueOnError)
	cred := fs.String("credentials-file", "", "")
	fs.String("o", "", "")
	fs.Parse(args)
	if fs.NArg() != 1 || *cred == "" {
		fail("usage: create --credentials-file <f> NAME")
	}
	var r struct {
		ID     string `json:"id"`
		Secret string `json:"tunnel_secret"`
	}
	if code, errs := call(c, tok, "POST", "/accounts/"+cf.AccountID+"/cfd_tunnel", map[string]string{"name": fs.Arg(0), "config_src": "local"}, &r); code != 200 {
		failAPI("create tunnel", errs, code)
	}
	cj, _ := json.Marshal(map[string]string{"AccountTag": cf.AccountID, "TunnelSecret": r.Secret, "TunnelID": r.ID})
	if err := os.WriteFile(*cred, cj, 0o400); err != nil {
		fail(err.Error())
	}
	out, _ := json.Marshal(map[string]string{"id": r.ID, "name": fs.Arg(0)})
	fmt.Println(string(out))
}

func route(c control, cert string, args []string) {
	cf := readCert(cert)
	if len(args) == 0 || args[0] != "dns" {
		fail("only route dns")
	}
	fs := flag.NewFlagSet("dns", flag.ContinueOnError)
	overwrite := fs.Bool("overwrite-dns", false, "")
	fs.Parse(args[1:])
	if fs.NArg() != 2 {
		fail("usage: route dns ID HOST")
	}
	// cloudflared 2026.11.0: PUT <api>/zones/<certificate's zone>/tunnels/<id>/routes.
	code, errs := call(c, cf.APIToken, "PUT", "/zones/"+cf.ZoneID+"/tunnels/"+fs.Arg(0)+"/routes",
		map[string]any{"type": "dns", "user_hostname": fs.Arg(1), "overwrite_existing": *overwrite}, nil)
	if code != 200 {
		failAPI("add route", errs, code)
	}
	fmt.Fprintf(os.Stderr, "INF Added CNAME %s which will route to this tunnel tunnelID=%s\n", fs.Arg(1), fs.Arg(0))
}

func list(c control, cert string, args []string) {
	cf := readCert(cert)
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	id := fs.String("id", "", "")
	output := fs.String("o", "", "")
	fs.Parse(args)
	if *output != "json" {
		fail("the fake lists only as JSON")
	}
	var out []map[string]any
	if code, errs := call(c, cf.APIToken, "GET", "/accounts/"+cf.AccountID+"/cfd_tunnel?is_deleted=false&uuid="+*id, nil, &out); code != 200 {
		failAPI("list tunnels", errs, code)
	}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
}

func del(c control, cert string, args []string) {
	cf := readCert(cert)
	tok := cf.APIToken
	fs := flag.NewFlagSet("delete", flag.ContinueOnError)
	fs.Bool("f", false, "")
	fs.Parse(args)
	if fs.NArg() != 1 {
		fail("usage: delete -f ID")
	}
	if code, errs := call(c, tok, "DELETE", "/accounts/"+cf.AccountID+"/cfd_tunnel/"+fs.Arg(0), nil, nil); code != 200 {
		failAPI("delete tunnel", errs, code)
	}
}

func run(c control, config, metrics string, args []string) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	tokenFile := fs.String("token-file", "", "")
	fs.Parse(args)
	cfg, _ := os.ReadFile(config)
	switch {
	case *tokenFile != "":
		b, err := os.ReadFile(*tokenFile)
		if err != nil || len(bytes.TrimSpace(b)) == 0 {
			fail("token file unreadable")
		}
	case fs.NArg() == 1:
		var cred string
		for _, line := range strings.Split(string(cfg), "\n") {
			if v, ok := strings.CutPrefix(line, "credentials-file: "); ok {
				cred = strings.Trim(strings.TrimSpace(v), "'")
			}
		}
		b, err := os.ReadFile(cred)
		var cj struct{ TunnelSecret string }
		if err != nil || json.Unmarshal(b, &cj) != nil || cj.TunnelSecret == "" {
			fail("credentials file unreadable: " + cred)
		}
		if !strings.Contains(string(cfg), "tunnel: "+fs.Arg(0)) || !strings.Contains(string(cfg), "- service: http://127.0.0.1:") {
			fail("config does not name the tunnel and its catch-all rule")
		}
	default:
		fail("run needs a tunnel or a token file")
	}
	ln, err := net.Listen("tcp", metrics)
	if err != nil {
		fail(err.Error())
	}
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cur control
		if b, err := os.ReadFile(filepath.Join(dir, "fake.json")); err == nil {
			json.Unmarshal(b, &cur)
		}
		if r.URL.Path != "/ready" {
			http.NotFound(w, r)
			return
		}
		if cur.NotReady {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"status":503,"readyConnections":0}`)
			return
		}
		fmt.Fprint(w, `{"status":200,"readyConnections":4,"connectorId":"fake"}`)
	}))
	fmt.Fprintln(os.Stderr, "INF Starting tunnel")
	fmt.Fprintln(os.Stderr, "INF Registered tunnel connection connIndex=0 location=fake protocol=quic")
	if c.RunExitAfterMs > 0 {
		time.Sleep(time.Duration(c.RunExitAfterMs) * time.Millisecond)
		os.Exit(c.RunExit)
	}
	select {}
}
