// Package proxy is NextServer's public HTTP listener (SPEC section 6): one
// server that routes each request by its Host header to a site's current
// upstream (a release process on a local port) or static folder.
//
// Routing: "<name>.localhost" always reaches site <name>; custom domains
// are registered per site with [Proxy.SetSite]; anything else gets a small
// plain 404. A known site with no target gets a plain 503 "not running"
// page.
//
// Upstreams are proxied with httputil.ReverseProxy using Rewrite (never
// Director): the original Host is preserved, X-Forwarded-For/Host/Proto are
// set (client-supplied ones are dropped), websocket upgrades and streamed
// responses pass through, and there is no write timeout. Only the request
// header read is time-limited.
//
// Swaps: [Proxy.SetTarget] replaces a site's target atomically, so every
// new request sees either the old or the new target. Each [Upstream] counts
// its in-flight requests; [Upstream.Drain] retires it (requests that raced
// the swap retry on the new target instead) and waits until the count
// reaches zero or the context ends. That is what makes a swap lose no
// requests (SPEC section 7, "Drain and stop").
//
// Static targets ([NewStaticTarget]) serve a folder through os.Root, so
// nothing outside the folder can be read whatever the path, including via
// links. Dot files (other than .well-known), Windows device names and
// alternate data streams are refused, there is no directory listing,
// extension-less paths that match nothing fall back to /index.html for
// single-page apps, and hashed assets get a one-year immutable cache header
// while HTML is no-cache.
package proxy
