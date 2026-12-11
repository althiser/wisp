package https

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"nextserver/internal/iis"
	"nextserver/internal/proc"
	"nextserver/internal/proxy"
)

// describe names what holds address:port after a failed bind, and says
// what to do (SPEC section 17): the process from the TCP table, or for the
// System process (the Windows HTTP service) the IIS sites bound to the port
// and the HTTP.sys certificate bindings on it.
func (m *Manager) describe(ctx context.Context, address string, port int, err error) *Problem {
	p := &Problem{Code: proxy.BindReason(err)}
	ps := fmt.Sprintf("Port %d", port)
	where := ""
	if address != "" {
		where = " on " + address
	}
	switch p.Code {
	case proxy.ReasonNotAllowed:
		p.Message = fmt.Sprintf("Windows doesn't allow NextServer to use port %d%s. Choose another port.", port, where)
		return p
	case proxy.ReasonFailed:
		if address != "" {
			p.Message = fmt.Sprintf("NextServer couldn't use port %d on %s. Check that %s is an address of this server, or choose all addresses.", port, address, address)
		} else {
			p.Message = fmt.Sprintf("NextServer couldn't use port %d. Choose another port.", port)
		}
		return p
	}
	p.HeldBy = m.o.PortHolder(port)
	if p.HeldBy == proxy.SystemHolder {
		if cfg, err := m.o.ReadIIS(); err == nil {
			protos := map[string]bool{}
			for _, sb := range cfg.BindingsOn(address, port) {
				if !containsFold(p.IISSites, sb.Site) {
					p.IISSites = append(p.IISSites, sb.Site)
				}
				protos[sb.Binding.Protocol] = true
			}
			if len(p.IISSites) > 0 {
				kind := "HTTPS binding"
				if !protos["https"] {
					kind = "HTTP binding"
				}
				if len(p.IISSites) == 1 {
					p.Message = fmt.Sprintf("%s is used by IIS site %s. Remove its %s in IIS Manager, or give NextServer its own IP address.", ps, p.IISSites[0], kind)
				} else {
					p.Message = fmt.Sprintf("%s is used by IIS sites %s. Remove their %ss in IIS Manager, or give NextServer its own IP address.", ps, joinAnd(p.IISSites), kind)
				}
			}
		}
		for _, b := range m.sslBindings(ctx) {
			if b.Matches(address, port) {
				p.SSLBindings = append(p.SSLBindings, b.Address)
			}
		}
		if p.Message == "" && len(p.SSLBindings) > 0 {
			p.Message = fmt.Sprintf("%s is used by the Windows HTTP service (certificate binding %s). Remove that binding, or give NextServer its own IP address.", ps, joinAnd(p.SSLBindings))
		}
		if p.Message == "" {
			p.Message = fmt.Sprintf("%s is used by Windows (IIS or another system service). Stop that service, or give NextServer its own IP address.", ps)
		}
		return p
	}
	if p.HeldBy != "" {
		p.Message = fmt.Sprintf("%s is used by %s. Stop it, or choose another port or IP address.", ps, p.HeldBy)
	} else {
		p.Message = fmt.Sprintf("%s is used by another program. Stop it, or choose another port or IP address.", ps)
	}
	return p
}

// sslBindings runs "netsh http show sslcert" (empty on failure).
func (m *Manager) sslBindings(ctx context.Context) []iis.SSLCertBinding {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	exe := m.o.Netsh
	if exe == "" {
		exe = filepath.Join(root, "System32", "netsh.exe")
	}
	env := proc.NewEnv()
	env.Set("SystemRoot", root)
	env.Set("windir", root)
	env.Set("PATH", filepath.Join(root, "System32")+";"+root)
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out := &syncBuffer{}
	st, err := proc.Run(cctx, m.o.Commands, proc.Spec{Path: exe, Args: []string{"http", "show", "sslcert"}, Dir: root, Env: env.Slice(), Stdout: out})
	if err != nil || st.Code != 0 {
		m.log.Debug("netsh http show sslcert", "err", err, "code", st.Code)
		return nil
	}
	return iis.ParseSSLCertBindings(out.String())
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

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// joinAnd joins "a", "a and b", "a, b and c".
func joinAnd(xs []string) string {
	switch len(xs) {
	case 0:
		return ""
	case 1:
		return xs[0]
	}
	return strings.Join(xs[:len(xs)-1], ", ") + " and " + xs[len(xs)-1]
}
