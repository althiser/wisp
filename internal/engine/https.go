//go:build windows

package engine

import "nextserver/internal/proxy"

// RoutingProxy is the sites proxy. HTTPS on this server (SPEC section 17)
// serves the same routing over TLS and installs its pre-handler on it.
func (e *Engine) RoutingProxy() *proxy.Proxy { return e.proxy }
