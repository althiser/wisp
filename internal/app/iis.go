//go:build windows

package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"

	"nextserver/internal/api"
	"nextserver/internal/engine"
	"nextserver/internal/exeproc"
	"nextserver/internal/https"
	"nextserver/internal/iisimport"
	"nextserver/internal/proc"
	"nextserver/internal/proxy"
)

// Import from IIS (SPEC section 18, docs/api.md 15a): the engine's view of
// this server (the machine environment, the processes on a port, the
// certificate store), appcmd and pm2 through the direct runner, and HTTPS
// on this server through its manager.

func systemRoot() string {
	if r := os.Getenv("SystemRoot"); r != "" {
		return r
	}
	return `C:\Windows`
}

// machineEnv is this server's own environment: the service's (LocalSystem)
// with the machine variables from the registry (expanded) over it.
func machineEnv() map[string]string {
	out := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			out[strings.ToUpper(k)] = v
		}
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`, registry.QUERY_VALUE)
	if err != nil {
		return out
	}
	defer k.Close()
	names, err := k.ReadValueNames(0)
	if err != nil {
		return out
	}
	for _, n := range names {
		v, typ, err := k.GetStringValue(n)
		if err != nil {
			continue
		}
		if typ == registry.EXPAND_SZ {
			if x, err := registry.ExpandString(v); err == nil {
				v = x
			}
		}
		out[strings.ToUpper(n)] = v
	}
	return out
}

// portListeners are the processes listening on port, with their command
// lines.
func portListeners(port int) []iisimport.Listener {
	var out []iisimport.Listener
	for _, pid := range proxy.PortListenerPIDs(port) {
		l := iisimport.Listener{PID: int(pid)}
		if path, cmd, err := exeproc.Query(pid); err == nil {
			l.Name, l.CommandLine = filepath.Base(path), cmd
		} else if pid == 4 {
			l.Name = "System"
		}
		out = append(out, l)
	}
	return out
}

func (a *App) iisDeps() *engine.IISDeps {
	opts := iisimport.Options{
		MachineEnv: machineEnv,
		Listeners:  portListeners,
		Certificate: func(tp string) (iisimport.Cert, bool, error) {
			if a.hm == nil {
				return iisimport.Cert{}, false, errors.New("HTTPS on this server isn't ready yet")
			}
			info, usable, problem, found, err := a.hm.StoreCertificate(tp)
			if err != nil || !found {
				return iisimport.Cert{}, false, err
			}
			return iisimport.Cert{Subject: info.Subject, Issuer: info.Issuer, NotAfter: info.NotAfter, Names: info.Names, Usable: usable, Problem: problem}, true, nil
		},
	}
	return &engine.IISDeps{Options: opts, Runner: proc.NewDirect(a.log.With("component", "iis-import")), SystemRoot: systemRoot(),
		MachinePath: func() string { return machineEnv()["PATH"] }, HTTPS: importHTTPS{a}}
}

// importHTTPS is HTTPS on this server as Import from IIS uses it.
type importHTTPS struct{ a *App }

func (h importHTTPS) Settings(ctx context.Context) engine.HTTPSSettings {
	if h.a.hm == nil {
		return engine.HTTPSSettings{}
	}
	en, li, port, addr := h.a.hm.Settings()
	return engine.HTTPSSettings{Enabled: en, Listening: li, Port: port, Address: addr}
}

func (h importHTTPS) update(ctx context.Context, p https.Patch) error {
	if h.a.hm == nil {
		return &engine.Error{Code: engine.CodeInvalidState, Message: "HTTPS on this server isn't ready yet. Try again in a moment."}
	}
	if _, err := h.a.hm.Update(ctx, p); err != nil {
		var he *https.Error
		if errors.As(err, &he) {
			return &engine.Error{Code: engine.CodeInvalidState, Message: he.Message, Err: err}
		}
		return err
	}
	return nil
}

func (h importHTTPS) Enable(ctx context.Context, port int, address string) error {
	on := true
	return h.update(ctx, https.Patch{Enabled: &on, Port: &port, Address: &address})
}

func (h importHTTPS) Restore(ctx context.Context, s engine.HTTPSSettings) error {
	p := https.Patch{Enabled: &s.Enabled, Address: &s.Address}
	if s.Port > 0 {
		p.Port = &s.Port
	}
	return h.update(ctx, p)
}

func (h importHTTPS) SetStoreCertificate(ctx context.Context, site, hostname, thumbprint string) error {
	if h.a.hm == nil {
		return &engine.Error{Code: engine.CodeInvalidState, Message: "HTTPS on this server isn't ready yet. Try again in a moment."}
	}
	_, err := h.a.hm.SetDomain(ctx, site, hostname, https.DomainInput{Source: https.SourceStore, Thumbprint: thumbprint, FollowRenewals: true})
	var he *https.Error
	if errors.As(err, &he) {
		return &engine.Error{Code: engine.CodeInvalidState, Message: he.Message, Err: err}
	}
	return err
}

func (h importHTTPS) Covers(thumbprint, hostname string) bool {
	return h.a.hm != nil && h.a.hm.StoreCertificateCovers(thumbprint, hostname)
}

func (h importHTTPS) Holder(ctx context.Context, address string, port int) string {
	if h.a.hm == nil {
		return ""
	}
	return h.a.hm.Holder(ctx, address, port)
}

// ---- api.ImportsBackend ----

func iisSiteOut(s engine.IISSite) api.IISSite {
	return api.IISSite{Plan: s.Plan, NameTaken: s.NameTaken, Import: importSummaryOut(s.Import)}
}

func (b *backend) IIS(ctx context.Context) (api.IISStatus, error) {
	s, err := b.e.IISStatus(ctx)
	if err != nil {
		return api.IISStatus{}, importAPIErr(err)
	}
	out := api.IISStatus{State: s.State, Message: s.Message, Sites: []api.IISSite{}, PM2: s.PM2, Problems: s.Problems}
	for _, x := range s.Sites {
		out.Sites = append(out.Sites, iisSiteOut(x))
	}
	return out, nil
}

func (b *backend) IISPlan(ctx context.Context, site string) (api.IISSite, error) {
	s, err := b.e.PlanIISImport(ctx, site)
	if err != nil {
		return api.IISSite{}, importAPIErr(err)
	}
	return iisSiteOut(s), nil
}

func (b *backend) StartIISImport(ctx context.Context, req api.IISImportRequest) (api.Import, error) {
	ch := engine.ImportChoices{Name: req.Name, ImportEnvFiles: req.ImportEnvFiles, NotNeeded: req.NotNeeded}
	if req.Domains != nil {
		ch.Domains = append([]string{}, *req.Domains...)
	}
	i, err := b.e.StartIISImport(ctx, engine.StartIISImportRequest{Site: req.Site, Fingerprint: req.Fingerprint, Choices: ch})
	if err != nil {
		return api.Import{}, importAPIErr(err)
	}
	return importOut(i), nil
}

func iisSwitchOut(s *engine.IISSwitch) *api.IISSwitch {
	if s == nil {
		return nil
	}
	out := &api.IISSwitch{Certificates: append([]string{}, s.Certificates...)}
	if p := s.PM2; p != nil {
		out.PM2 = &api.IISSwitchPM2{Name: p.Name, Home: p.Home, WasOnline: p.WasOnline, Stopped: p.Stopped}
	}
	if x := s.Site; x != nil {
		out.Site = &api.IISSwitchSite{Name: x.Name, ServerAutoStart: x.ServerAutoStart, State: x.State, AutoStartChanged: x.AutoStartChanged, Stopped: x.Stopped}
	}
	if h := s.HTTPS; h != nil {
		out.HTTPS = &api.IISSwitchHTTPS{WasEnabled: h.WasEnabled, Port: h.Port, Address: h.Address, Changed: h.Changed}
	}
	return out
}
