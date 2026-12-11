package tunnel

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
	"time"

	"nextserver/internal/proc"
	"nextserver/internal/tools"
)

// Files in the tunnel account's folder (Layout.TunnelRunDir).
const (
	runConfigFile = "config.yml"
	runCredFile   = "credentials.json" // browser sign-in: tunnel credentials
	runTokenFile  = "tunnel.token"     // token: the tunnel's run token
)

func (m *Manager) runFile(name string) string {
	return filepath.Join(m.o.Layout.TunnelRunDir(), name)
}

// run is one session: make sure cloudflared is installed (or updated),
// write the run files, then supervise the client until ctx ends.
func (m *Manager) run(ctx context.Context) {
	cf, err := m.ensureTool(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		m.log.Warn("install cloudflared", "err", err)
		m.fail(ProblemDownload, "The download did not finish. Check the internet connection and try again.")
		return
	}
	if err := m.writeRunFiles(ctx); err != nil {
		if ctx.Err() != nil {
			return
		}
		m.log.Warn("prepare the tunnel", "err", err)
		m.fail(ProblemStart, "NextServer couldn't prepare the tunnel. Try again.")
		return
	}
	m.supervise(ctx, cf)
}

func toolProgress(m *Manager) tools.ProgressFunc {
	return func(p tools.Progress) {
		step := map[string]string{tools.PhaseDownload: StepDownload, tools.PhaseVerify: StepVerify, tools.PhaseUnpack: StepExtract}[p.Phase]
		if step == "" {
			return
		}
		pr := &Progress{Step: step, Received: -1, Total: -1}
		if step == StepDownload {
			pr.Received, pr.Total = p.Done, p.Total
		}
		m.update(func(s *Status) { s.State, s.Progress = StateInstalling, pr })
	}
}

// ensureTool returns the cloudflared build to run: the one in use if it is
// installed, else (and after Update) the pinned one, downloaded and
// checked. After an update the old version is removed.
func (m *Manager) ensureTool(ctx context.Context) (tools.Cloudflared, error) {
	c := m.config()
	m.mu.Lock()
	update := m.updateRequested
	m.updateRequested = false
	m.mu.Unlock()
	if c.Version != "" && !update {
		if cf, ok := m.o.Tools.InstalledCloudflared(c.Version); ok {
			return cf, nil
		}
	}
	if cf, ok := m.o.Tools.InstalledCloudflared(m.o.PinnedVersion); ok && cf.Version == m.o.PinnedVersion {
		return cf, m.useVersion(ctx, c.Version, cf.Version)
	}
	m.setState(StateInstalling, &Progress{Step: StepDownload, Received: 0, Total: -1})
	cf, err := m.o.Tools.EnsureCloudflared(ctx, toolProgress(m))
	if err != nil {
		if old, ok := m.o.Tools.InstalledCloudflared(c.Version); ok && c.Version != "" && update {
			// The update failed: keep running the old one and say so.
			m.update(func(s *Status) {
				s.Error = &Problem{Code: ProblemUpdate, Message: "The update did not download. The tunnel keeps the version it had."}
			})
			return old, nil
		}
		return tools.Cloudflared{}, err
	}
	return cf, m.useVersion(ctx, c.Version, cf.Version)
}

// useVersion records the version in use and removes the old one.
func (m *Manager) useVersion(ctx context.Context, old, cur string) error {
	if old == cur {
		return nil
	}
	if err := m.editConfig(ctx, func(c *config) { c.Version = cur }); err != nil {
		return err
	}
	if old != "" {
		if err := m.o.Tools.RemoveCloudflared(old); err != nil {
			m.log.Warn("remove the old cloudflared", "version", old, "err", err)
		}
		m.log.Info("updated cloudflared", "from", old, "to", cur)
	}
	return nil
}

// writeRunFiles writes the client's config and credentials into its own
// folder and lets the Host grant it access. The credentials come out of
// the sealed store only here; the file is readable by SYSTEM,
// Administrators and the tunnel account only (service mode).
func (m *Manager) writeRunFiles(ctx context.Context) error {
	c := m.config()
	for _, d := range []string{m.o.Layout.TunnelRunDir(), m.o.Layout.TunnelHome(), m.o.Layout.TunnelTemp()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if m.o.Host.Prepare != nil {
		if err := m.o.Host.Prepare(); err != nil {
			return err
		}
	}
	creds, err := m.loadSecret(ctx, settingTunnel)
	if err != nil {
		return err
	}
	m.registerCreds(creds)
	port := m.o.ProxyPort()
	var cfgText string
	switch c.Method {
	case MethodSignIn:
		if err := writeSecretFile(m.runFile(runCredFile), creds); err != nil {
			return err
		}
		cfgText = signInConfig(c.TunnelID, m.runFile(runCredFile), port)
	case MethodToken:
		if err := writeSecretFile(m.runFile(runTokenFile), creds); err != nil {
			return err
		}
		cfgText = tokenConfig()
		if c.ProxyPort != port {
			if err := m.putIngress(ctx, c); err != nil {
				m.log.Warn("update the tunnel's target", "err", err)
			}
		}
	default:
		return errors.New("no tunnel is set up")
	}
	if err := os.WriteFile(m.runFile(runConfigFile), []byte(cfgText), 0o600); err != nil {
		return err
	}
	if c.Method == MethodSignIn && c.ProxyPort != port {
		return m.editConfig(ctx, func(c *config) { c.ProxyPort = port })
	}
	return nil
}

// registerCreds tells the redactor the secrets inside the run credentials.
func (m *Manager) registerCreds(creds []byte) {
	m.red.add(string(creds))
	var cj struct {
		TunnelSecret string `json:"TunnelSecret"`
	}
	if json.Unmarshal(creds, &cj) == nil {
		m.red.add(cj.TunnelSecret)
	}
}

// signInConfig is a locally-managed tunnel's config: the tunnel, its
// credentials file and one catch-all rule to the sites port (the shape
// spike S4 ran with browser sign-in). Paths are single-quoted YAML, which
// keeps backslashes as they are.
func signInConfig(tunnelID, credPath string, port int) string {
	return "# Written by NextServer and rewritten when the sites port changes.\n" +
		"tunnel: " + tunnelID + "\n" +
		"credentials-file: '" + strings.ReplaceAll(credPath, "'", "''") + "'\n" +
		"no-autoupdate: true\n" +
		"ingress:\n" +
		fmt.Sprintf("  - service: http://127.0.0.1:%d\n", port)
}

// tokenConfig is a remotely-managed tunnel's config: the catch-all rule is
// set through the API (PUT configurations); the file only keeps cloudflared
// away from any ~\.cloudflared\config.yml.
func tokenConfig() string {
	return "# Written by NextServer. The tunnel's rule is kept at Cloudflare.\nno-autoupdate: true\n"
}

// writeSecretFile replaces path with data, readable by its owner (the
// folder's permissions decide who else).
func writeSecretFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// removeRunFiles deletes the client's config and credentials.
func (m *Manager) removeRunFiles() {
	for _, f := range []string{runConfigFile, runCredFile, runTokenFile, runCredFile + ".tmp", runTokenFile + ".tmp"} {
		if err := os.Remove(m.runFile(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			m.log.Warn("remove a tunnel file", "file", f, "err", err)
		}
	}
	os.RemoveAll(m.o.Layout.TunnelHome())
	os.RemoveAll(m.o.Layout.TunnelTemp())
	os.RemoveAll(m.o.Layout.CloudflareDir())
}

// runArgs is the proven invocation (spike S4):
//
//	cloudflared tunnel --config <tunnel\config.yml> --no-autoupdate
//	  --metrics 127.0.0.1:<port> --loglevel info run (<id> | --token-file <file>)
func (m *Manager) runArgs(c config, metricsPort int) []string {
	args := []string{"tunnel", "--config", m.runFile(runConfigFile), "--no-autoupdate",
		"--metrics", fmt.Sprintf("127.0.0.1:%d", metricsPort), "--loglevel", "info", "run"}
	if c.Method == MethodToken {
		return append(args, "--token-file", m.runFile(runTokenFile))
	}
	return append(args, c.TunnelID)
}

// freePort returns a port on 127.0.0.1 that was free a moment ago.
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// supervise starts the client, follows its readiness and restarts it after
// a crash with backoff; five failures in two minutes mark it crashed.
func (m *Manager) supervise(ctx context.Context, cf tools.Cloudflared) {
	var failures []time.Time
	for {
		m.update(func(s *Status) { s.State, s.Progress, s.Connections = StateStarting, nil, -1 })
		code := -1
		port, err := freePort()
		var p proc.Process
		if err == nil {
			c := m.config()
			p, err = m.o.Host.Runner.Start(ctx, proc.Spec{Site: m.o.Host.Site, Path: cf.Exe, Args: m.runArgs(c, port),
				Dir: m.o.Layout.TunnelRunDir(), Env: cloudflaredEnv(cf.Exe, m.o.Layout.TunnelHome(), m.o.Layout.TunnelTemp()),
				Stdout: m.outW, Stderr: m.errW})
		}
		if err == nil {
			m.tlog.WriteLine("system", fmt.Sprintf("NextServer: started cloudflared %s (pid %d)", cf.Version, p.PID()))
			m.watch(ctx, p, port)
			if ctx.Err() != nil {
				p.Terminate()
				<-p.Done()
				m.tlog.WriteLine("system", "NextServer: stopped cloudflared")
				return
			}
			st, _ := p.Wait(context.Background())
			code = st.Code
			m.log.Warn("cloudflared exited", "code", code)
			m.tlog.WriteLine("system", fmt.Sprintf("NextServer: cloudflared exited with code %d", code))
		} else {
			if ctx.Err() != nil {
				return
			}
			m.log.Warn("start cloudflared", "err", err)
			m.tlog.WriteLine("system", "NextServer: start failed: "+err.Error())
		}
		now := time.Now()
		failures = append(failures, now)
		for len(failures) > 0 && now.Sub(failures[0]) > 2*time.Minute {
			failures = failures[1:]
		}
		if len(failures) >= 5 {
			m.update(func(s *Status) {
				s.State, s.Progress, s.Connections = StateCrashed, nil, -1
				s.Crash = &Crash{ExitCode: code, At: now, Count: len(failures)}
			})
			return
		}
		wait := m.o.Backoff(len(failures))
		m.update(func(s *Status) {
			s.State, s.Progress, s.Connections = StateStarting, nil, -1
			s.Restarts++
			s.Crash = &Crash{ExitCode: code, At: now, Count: len(failures), RetryAt: now.Add(wait)}
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// watch follows the client's readiness endpoint until it exits or ctx
// ends: 200 is connected (with the number of edge connections it
// reports), anything else after a connection is reconnecting.
func (m *Manager) watch(ctx context.Context, p proc.Process, metricsPort int) {
	hc := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	url := fmt.Sprintf("http://127.0.0.1:%d/ready", metricsPort)
	every := min(m.o.ReadyEvery, 500*time.Millisecond) // fast until the first connection
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.Done():
			return
		case <-time.After(every):
		}
		n, ok := readyConnections(ctx, hc, url)
		cur := m.Status()
		switch {
		case ok && cur.State == StateConnected && cur.Connections == n:
			continue // nothing changed: no event
		case !ok && cur.State != StateConnected && (cur.State != StateReconnecting || cur.Connections == 0):
			continue
		}
		m.update(func(s *Status) {
			switch {
			case ok:
				if s.State != StateConnected {
					s.ConnectedAt = time.Now()
					// A start problem is over; a sign-in or update
					// message stays until the user acts.
					if s.Error != nil && (s.Error.Code == ProblemStart || s.Error.Code == ProblemDownload) {
						s.Error = nil
					}
				}
				s.State, s.Connections, s.Crash = StateConnected, n, nil
			case s.State == StateConnected || s.State == StateReconnecting:
				s.State, s.Connections = StateReconnecting, 0
			}
		})
		if ok {
			every = m.o.ReadyEvery
		}
	}
}

// readyConnections asks cloudflared's /ready endpoint: 200 with
// {"readyConnections": n} when at least one edge connection is up.
func readyConnections(ctx context.Context, hc *http.Client, url string) (int, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, false
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	var r struct {
		ReadyConnections int `json:"readyConnections"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	json.Unmarshal(b, &r)
	if resp.StatusCode != http.StatusOK {
		return 0, false
	}
	return r.ReadyConnections, true
}
