# Security Policy

## Security Model

NextServer runs its main control service as `LocalSystem` on Windows so it can manage Windows services, Job Objects, firewall/TLS bindings, and per-site ACLs. To minimize blast radius:

- **Per-site isolation:** Every hosted site runs its installs, builds, release commands, and app processes inside a dedicated worker service under a passwordless Windows virtual account (`NT SERVICE\NextServer-site-<site>`) with write access restricted to its own site folder.
- **Secrets at rest:** Site environment variables and API tokens are encrypted using Windows DPAPI (user-scoped to the service account) with ACL-restricted `data/` directories.
- **Admin UI:** The admin API and UI bind to loopback (`127.0.0.1`) by default and enforce session authentication and Host/Origin checks.

## Reporting a Vulnerability

**Please do not report security vulnerabilities through public GitHub issues.**

Instead, please report them privately using **GitHub Security Advisories** ("Report a vulnerability" under the **Security** tab of this repository).

Please include:
- A description of the vulnerability and its potential impact.
- Steps to reproduce or a proof of concept.
- Affected version(s) of NextServer and Windows.

You can expect an initial response within a few days, and we will coordinate disclosure and a fix before publishing details.
