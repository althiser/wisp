# Networking, Domains & HTTPS

NextServer includes a built-in hostname-based reverse proxy (with WebSocket and streaming/SSE support) and two ways to serve sites over HTTPS: **Cloudflare Tunnel** or **native HTTPS on this server**. Both can be used independently or together.

## Local Access & Reverse Proxy

- Every site is reachable locally at `http://<site-name>.localhost` (plus `:<port>` if the proxy port is not `80`).
- Adding custom domains routes requests to the matching site by `Host` header.
- Static sites support `_redirects` and `_headers` files, and any site can configure domain-level redirects from its settings.

## Option 1: Cloudflare Tunnel (No Open Ports Required)

Cloudflare Tunnel exposes your sites on the public internet without port forwarding or a static IP.

### Setup

1. Ensure your domain is managed in a Cloudflare account.
2. Go to **Settings → Internet** and click **Connect Cloudflare**.
3. NextServer downloads a verified `cloudflared` binary and displays a sign-in link (and QR code) to authorize your domain in Cloudflare—or you can paste a Cloudflare API token (`Cloudflare Tunnel: Edit`, `DNS: Edit`, `Zone: Read`).
4. NextServer creates one tunnel with a catch-all route to its local proxy and supervises `cloudflared` under a dedicated virtual account (`NT SERVICE\NextServer-tunnel`).

### Making a site public

- Add a hostname under your connected domain on the site page and click **Make public**.
- NextServer creates a proxied CNAME record pointing to your tunnel (existing records are never overwritten without confirmation) and verifies reachability via `1.1.1.1`.
- Removing a domain or deleting the site cleans up DNS records that NextServer created.
- Use **Check connection** in **Settings → Internet** for read-only diagnostics if routing doesn't behave as expected.

## Option 2: Native HTTPS on This Server

For intranet servers, direct public IPs, or IIS replacements where clients connect directly to the Windows host:

1. Go to **Settings → Internet** and enable **HTTPS on this server**.
2. Choose the HTTPS port (default `443`) and bind address (**All addresses** or a specific IP—useful when running side by side with IIS during a migration).
3. NextServer verifies the port is free (identifying the holding process or IIS site if taken) and adds scoped Windows Firewall rules (`NextServer HTTP` and `NextServer HTTPS`), which are removed automatically if you disable HTTPS or uninstall.

### Certificate sources

Each domain on a site can choose one of four HTTPS modes:

| Mode | Best for |
|---|---|
| **Windows certificate store** | Intranet / enterprise CA certificates in `LocalMachine\My` (same store IIS uses). Uses Windows CNG so non-exportable private keys work, and **Follow renewals** checks hourly for auto-enrolled renewals. |
| **Certificate file** | Uploading a `.pfx` (with password) or PEM certificate + private key. Stored encrypted with your secrets. |
| **Automatic (ACME)** | Public servers (Let's Encrypt) or internal ACME CAs (e.g., `step-ca`) via HTTP-01 or TLS-ALPN-01. Requires the CA to reach this server on port 80 or 443. |
| **None** | HTTP only (default). |

### Redirects & Expiry Alerts

- **Redirect HTTP to HTTPS:** Enabled per site by default once a domain has a certificate (`308 Permanent Redirect`). Loopback requests and `/.well-known/acme-challenge/` are never redirected.
- **Expiry warnings:** NextServer alerts you on the dashboard and site page 21 days before an active certificate expires if no renewal is found.
