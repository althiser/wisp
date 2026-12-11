package tunnel

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"nextserver/internal/proc"
)

// emptyConfig is the --config file of every management command. cloudflared
// reads ~\.cloudflared\config.yml without an explicit --config, and an
// empty file logs an error (spike S4), so it gets one harmless setting.
const emptyConfig = "no-autoupdate: true\n"

// cmdTimeout bounds a management command (create, route dns, delete).
const cmdTimeout = 2 * time.Minute

// cloudflaredEnv is the environment of every cloudflared process, built
// from scratch: no TUNNEL_* variable (TUNNEL_TOKEN would override
// --token-file, TUNNEL_ORIGIN_CERT the certificate), HOME and USERPROFILE
// at NextServer's own folder (cloudflared looks for ~\.cloudflared), and a
// PATH holding only cloudflared's own folder, so "cmd /c start" cannot be
// found and the sign-in never opens a browser (spike S4, B3).
func cloudflaredEnv(exe, home, temp string) []string {
	sys := windowsDir()
	e := proc.NewEnv()
	e.Set("SystemRoot", sys)
	e.Set("windir", sys)
	e.Set("PATH", filepath.Dir(exe))
	e.Set("HOME", home)
	e.Set("USERPROFILE", home)
	e.Set("TEMP", temp)
	e.Set("TMP", temp)
	return e.Slice()
}

func windowsDir() string {
	if d := os.Getenv("SystemRoot"); d != "" {
		return d
	}
	return `C:\Windows`
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// cmdResult is a finished management command.
type cmdResult struct {
	Code   int
	Stdout string
	Stderr string
}

// workDir makes a fresh folder under data\cloudflare for one command (its
// HOME, --config file and any certificate copy). The caller removes it.
func (m *Manager) workDir(prefix string) (string, error) {
	dir := filepath.Join(m.o.Layout.CloudflareDir(), prefix+"-"+randHex(6))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), []byte(emptyConfig), 0o600); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// runCLI runs one cloudflared management command as this process's
// account (Options.Commands) in dir, with the certificate of zoneID copied
// into dir for the command's duration when zoneID is not "". Arguments
// never hold a secret: the certificate goes by file path. Standard error
// goes to the tunnel log (with the redactor); standard output is returned
// only.
func (m *Manager) runCLI(ctx context.Context, exe, zoneID string, args ...string) (cmdResult, error) {
	dir, err := m.workDir("cmd")
	if err != nil {
		return cmdResult{}, err
	}
	defer os.RemoveAll(dir)
	full := []string{"tunnel", "--config", filepath.Join(dir, "config.yml")}
	if zoneID != "" {
		cert, err := m.loadSecret(ctx, certKey(zoneID))
		if err != nil {
			return cmdResult{}, err
		}
		certPath := filepath.Join(dir, "cert.pem")
		if err := os.WriteFile(certPath, cert, 0o600); err != nil {
			return cmdResult{}, err
		}
		full = append(full, "--origincert", certPath)
	}
	full = append(full, args...)
	// The command line holds no secret (the certificate goes by path); it
	// goes to the tunnel log so cloudflared's answer below it can be read
	// in context.
	m.tlog.WriteLine("system", "NextServer: "+m.describeCmd(zoneID, args))
	cctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	errLog := m.toolW
	st, err := proc.Run(cctx, m.o.Commands, proc.Spec{Path: exe, Args: full, Dir: dir,
		Env: cloudflaredEnv(exe, dir, dir), Stdout: &stdout, Stderr: teeWriter{&stderr, errLog}})
	res := cmdResult{Code: st.Code, Stdout: stdout.String(), Stderr: stderr.String()}
	if err != nil {
		return res, err
	}
	return res, nil
}

// teeWriter writes to both writers.
type teeWriter struct {
	a, b interface{ Write([]byte) (int, error) }
}

func (t teeWriter) Write(p []byte) (int, error) {
	t.a.Write(p)
	return t.b.Write(p)
}

// cliCreateTunnel runs "tunnel create" with the sign-in certificate of
// zoneID and returns the new tunnel's ID and its credentials file (JSON
// with the tunnel secret).
func (m *Manager) cliCreateTunnel(ctx context.Context, exe, zoneID, name string) (string, []byte, error) {
	dir, err := m.workDir("create")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(dir)
	credPath := filepath.Join(dir, "credentials.json")
	res, err := m.runCLI(ctx, exe, zoneID, "create", "--credentials-file", credPath, "-o", "json", name)
	if err != nil {
		return "", nil, err
	}
	if res.Code != 0 {
		return "", nil, &cliError{Cmd: "create", Code: res.Code, Stderr: res.Stderr}
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &out); err != nil || out.ID == "" {
		return "", nil, fmt.Errorf("cloudflared tunnel create printed no tunnel ID")
	}
	cred, err := os.ReadFile(credPath)
	if err != nil {
		return "", nil, fmt.Errorf("cloudflared tunnel create wrote no credentials: %w", err)
	}
	return out.ID, cred, nil
}

// describeCmd is a management command as the log shows it: the
// arguments and which domain's certificate it runs with.
func (m *Manager) describeCmd(zoneID string, args []string) string {
	s := "cloudflared tunnel " + strings.Join(args, " ")
	if zoneID == "" {
		return s
	}
	name := zoneID
	for _, z := range m.config().Zones {
		if z.ID == zoneID {
			name = z.Name
		}
	}
	return s + " (with the sign-in certificate of " + name + ")"
}

// cliError is a management command that exited with an error. Stderr is
// cloudflared's output (it never holds a token; it is redacted anyway
// before it is shown).
type cliError struct {
	Cmd    string
	Code   int
	Stderr string
}

func (e *cliError) Error() string {
	return fmt.Sprintf("cloudflared tunnel %s exited with code %d: %s", e.Cmd, e.Code, lastLine(e.Stderr))
}

// errRecordExists is "tunnel route dns" refusing because a record exists.
var errRecordExists = fmt.Errorf("a DNS record already exists for this name")

// cliRouteDNS runs "tunnel route dns": one proxied CNAME to the tunnel in
// the certificate's zone. Without overwrite it never replaces a record;
// an existing one is errRecordExists.
func (m *Manager) cliRouteDNS(ctx context.Context, exe, zoneID, tunnelID, host string, overwrite bool) error {
	args := []string{"route", "dns"}
	if overwrite {
		args = append(args, "--overwrite-dns")
	}
	args = append(args, tunnelID, host)
	res, err := m.runCLI(ctx, exe, zoneID, args...)
	if err != nil {
		return err
	}
	if res.Code == 0 {
		return nil
	}
	if s := strings.ToLower(res.Stderr + res.Stdout); strings.Contains(s, "already exists") || strings.Contains(s, "code: 1003") {
		return errRecordExists
	}
	return &cliError{Cmd: "route dns", Code: res.Code, Stderr: res.Stderr + res.Stdout}
}

// cliSeesTunnel runs "tunnel list --id <tunnelID> -o json" with zoneID's
// certificate: whether that certificate's account has the tunnel (not
// deleted). A failed command is an error (a *cliError).
func (m *Manager) cliSeesTunnel(ctx context.Context, exe, zoneID, tunnelID string) (bool, error) {
	res, err := m.runCLI(ctx, exe, zoneID, "list", "--id", tunnelID, "-o", "json")
	if err != nil {
		return false, err
	}
	if res.Code != 0 {
		return false, &cliError{Cmd: "list", Code: res.Code, Stderr: res.Stderr}
	}
	out := strings.TrimSpace(res.Stdout)
	if out == "" || out == "null" {
		return false, nil
	}
	var ts []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(out), &ts); err != nil {
		return false, fmt.Errorf("cloudflared tunnel list printed something unreadable")
	}
	for _, t := range ts {
		if strings.EqualFold(t.ID, tunnelID) {
			return true, nil
		}
	}
	return false, nil
}

// cliDeleteTunnel runs "tunnel delete -f" (which also removes the
// tunnel's stale connections).
func (m *Manager) cliDeleteTunnel(ctx context.Context, exe, zoneID, tunnelID string) error {
	res, err := m.runCLI(ctx, exe, zoneID, "delete", "-f", tunnelID)
	if err != nil {
		return err
	}
	if res.Code != 0 {
		return &cliError{Cmd: "delete", Code: res.Code, Stderr: res.Stderr}
	}
	return nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}

// signInURL finds the sign-in link cloudflared prints. Only a link to
// Cloudflare's own dashboard is accepted.
var signInURL = regexp.MustCompile(`https://dash\.cloudflare\.com/argotunnel\?\S+`)

// lineWriter calls fn for each complete line written to it.
type lineWriter struct {
	mu  sync.Mutex
	buf []byte
	fn  func(line string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.fn(strings.TrimRight(string(w.buf[:i]), "\r"))
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 64<<10 {
		w.fn(string(w.buf))
		w.buf = nil
	}
	return len(p), nil
}
