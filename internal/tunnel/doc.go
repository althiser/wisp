// Package tunnel puts sites on the internet through one Cloudflare Tunnel
// (SPEC section 10, docs/api.md section 11).
//
// [Manager] owns the connection. There are two ways in:
//
//   - [Manager.Connect], browser sign-in: the pinned cloudflared (package
//     tools: download and SHA-256 check) runs "tunnel login" with HOME in
//     a fresh folder under data\cloudflare and a PATH without cmd.exe, so
//     it prints its link instead of opening a browser (spike S4, B2/B3).
//     The link is shown (Status.SignIn) and expires after about 10 minutes.
//     When cert.pem appears it is read, sealed into the store and the file
//     deleted. The first sign-in then runs "tunnel create" (a locally
//     managed tunnel; its credentials JSON is sealed too); later sign-ins
//     add their domain. The certificate's own API token reads the domain's
//     name and, undocumented by Cloudflare, lists and deletes DNS records.
//   - [Manager.ConnectToken], a pasted API token (Tunnel: Edit, DNS: Edit,
//     Zone: Read), checked before saving; the tunnel is remotely managed
//     (POST cfd_tunnel, its catch-all rule by PUT configurations).
//
// Either way the tunnel has one catch-all rule to http://127.0.0.1:<sites
// port>; the proxy routes by Host, which cloudflared passes through. The
// client runs supervised ([Host], like package postgres): the proven
// invocation "cloudflared tunnel --config <tunnel\config.yml>
// --no-autoupdate --metrics 127.0.0.1:<port> --loglevel info run
// (<id> | --token-file <tunnel\tunnel.token>)", an environment built from
// scratch (no TUNNEL_* variables), readiness from its /ready endpoint,
// backoff restarts and five failures in two minutes marking it crashed.
// In service mode it runs as NT SERVICE\NextServer-tunnel; sign-in and
// management commands run as the control service and the tunnel account
// never sees a certificate.
//
// Where secrets live: the API token, every sign-in certificate and the
// tunnel's run credentials are sealed with package secrets in the store
// (settings "cloudflare.token", "cloudflare.cert.<zone>",
// "cloudflare.tunnel"). Plain copies exist only where cloudflared must read
// a file: the run credentials in tunnel\ (SYSTEM, Administrators and the
// tunnel account in service mode) while a tunnel is set up, and a
// certificate in a per-command folder under data\cloudflare (SYSTEM and
// Administrators) for one command's duration. Secrets never go on a
// command line, in a log (a redactor cleans cloudflared's output), an
// event or an API answer.
//
// Per site, [Manager.MakePublic] creates one proxied CNAME to the tunnel
// without looking the name up first; an existing record is replaced only
// with the confirmation key of exactly the records shown. NextServer keeps
// each record it created (ID, hostname, zone, site) and removal touches
// only those ([Manager.RemovePublic], [Manager.SiteChanged],
// [Manager.SiteDeleted]); what cannot be removed becomes a leftover with a
// link to the zone's DNS page. After creation a [Checker] confirms the
// name answers, through Cloudflare's public resolver over HTTPS.
//
// [Manager.Disconnect] stops the client, removes the records, deletes the
// tunnel and every local credential. [Manager.Update] applies a newer
// pinned cloudflared with the client stopped; cloudflared never updates
// itself.
package tunnel
