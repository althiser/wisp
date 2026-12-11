// Mock of HTTPS on this server (docs/api.md section 11a), wired into
// server.ts by installHttpsMock.
//
// ?https=off|on|iis (default on): HTTPS off; on with shop.example.com from
// the Windows certificate store (expiring soon, so an alert shows),
// www.shop.example.com automatic and docs.example.com from a file; or off
// with port 443 held by IIS (turning it on shows the holder). Port 8443 is
// always held by IIS. A PFX password "wrong" is wrong.

import type { DomainHttps, Https, HttpsAlert, HttpsCertificate, ServerHttpsCertificate, Site } from "../api/types";
import { DAY, httpsSeedDomains } from "./seed";

type Route = (method: string, pattern: string, h: (m: RegExpMatchArray, body: any, url: URL) => unknown) => void;

export interface HttpsMockDeps {
  route: Route;
  emit: (type: string, data: unknown) => void;
  sites: () => Map<string, Site>;
  fail: (status: number, code: string, message: string, fields?: Record<string, string> | null) => never;
}

const scenario = new URLSearchParams(location.search).get("https") ?? "on";

const iso = (ms: number) => new Date(Date.now() + ms).toISOString();
const day = (s: string) => s.slice(0, 10);
const cn = (dn: string) => (/CN=([^,]+)/.exec(dn)?.[1] ?? dn);

/** A stable fake SHA-1 thumbprint: five FNV-1a hashes of the seed. */
function thumb(seed: string): string {
  let out = "";
  for (let k = 0; k < 5; k++) {
    let h = 0x811c9dc5 ^ k;
    for (const ch of `${k}:${seed}`) h = Math.imul(h ^ ch.charCodeAt(0), 0x01000193) >>> 0;
    out += h.toString(16).toUpperCase().padStart(8, "0");
  }
  return out;
}

/** The Windows store's certificates for a name: one of its own, a wildcard, and an expiring one. */
export function storeCertsFor(host: string): HttpsCertificate[] {
  const parent = host.split(".").slice(1).join(".") || host;
  return [
    { thumbprint: thumb(host + "2027"), subject: `CN=${host},O=Contoso Ltd`, issuer: "CN=Contoso Issuing CA 2,DC=contoso,DC=local",
      notBefore: iso(-20 * DAY), notAfter: iso(345 * DAY), names: [host], friendlyName: `${host} (auto-enrolled)` },
    { thumbprint: thumb("*." + parent), subject: `CN=*.${parent}`, issuer: "CN=Sectigo RSA Domain Validation Secure Server CA,O=Sectigo Limited,C=GB",
      notBefore: iso(-200 * DAY), notAfter: iso(165 * DAY), names: [`*.${parent}`, parent], friendlyName: null },
    { thumbprint: thumb(host + "2026"), subject: `CN=${host},O=Contoso Ltd`, issuer: "CN=Contoso Issuing CA 2,DC=contoso,DC=local",
      notBefore: iso(-345 * DAY), notAfter: iso(12 * DAY), names: [host], friendlyName: null },
  ];
}

function storeLine(c: HttpsCertificate, label = "Windows certificate store") {
  return `HTTPS: ${label} (CN=${cn(c.subject)}, issued by ${cn(c.issuer)}), expires ${day(c.notAfter)}`;
}

function certDomain(site: string, hostname: string, source: "store" | "file", c: HttpsCertificate, follow: boolean): DomainHttps {
  const d: DomainHttps = { site, hostname, source, followRenewals: follow, certificate: c, renewsAt: null, state: "ok",
    line: storeLine(c, source === "file" ? "certificate file" : undefined), problem: null };
  const left = new Date(c.notAfter).getTime() - Date.now();
  if (left <= 21 * DAY) {
    d.state = "expiring";
    d.problem = source === "file"
      ? `The certificate for ${hostname} expires on ${day(c.notAfter)}. Upload a new one.`
      : follow
        ? `The certificate for ${hostname} expires on ${day(c.notAfter)} and no newer one was found in the Windows certificate store.`
        : `The certificate for ${hostname} expires on ${day(c.notAfter)}. Choose a newer one.`;
  }
  return d;
}

export function installHttpsMock({ route, emit, sites, fail }: HttpsMockDeps): void {
  const state: Omit<Https, "certificates" | "domains" | "sites" | "alerts"> = {
    enabled: scenario === "on",
    port: 443,
    address: null,
    addresses: ["10.0.0.5", "10.0.0.6", "fd00::5"],
    listening: scenario === "on",
    problem: null,
    firewall: { state: scenario === "on" ? "added" : "off", message: null },
    acme: { ca: "Let's Encrypt", email: null, directoryUrl: null, staging: false, trustedRoot: null, eabKeyId: null, eabSet: false },
  };
  const serverCerts: ServerHttpsCertificate[] = [];
  const domains = new Map<string, DomainHttps>();
  const redirect = new Map<string, boolean>();

  if (scenario === "on") {
    for (const s of httpsSeedDomains) {
      if (s.source === "store") {
        const c = storeCertsFor(s.hostname)[2]!;
        domains.set(s.hostname, certDomain(s.site, s.hostname, "store", c, true));
      } else if (s.source === "file") {
        const c: HttpsCertificate = { thumbprint: thumb("file" + s.hostname), subject: `CN=${s.hostname}`, issuer: "CN=R11,O=Let's Encrypt,C=US",
          notBefore: iso(-10 * DAY), notAfter: iso(80 * DAY), names: [s.hostname], friendlyName: null };
        domains.set(s.hostname, certDomain(s.site, s.hostname, "file", c, false));
      } else {
        const c: HttpsCertificate = { thumbprint: thumb("acme" + s.hostname), subject: `CN=${s.hostname}`, issuer: "CN=R11,O=Let's Encrypt,C=US",
          notBefore: iso(-5 * DAY), notAfter: iso(85 * DAY), names: [s.hostname], friendlyName: null };
        domains.set(s.hostname, { site: s.site, hostname: s.hostname, source: "acme", followRenewals: false, certificate: c, renewsAt: iso(55 * DAY),
          state: "ok", line: `HTTPS: automatic (Let's Encrypt), renews around ${day(iso(55 * DAY))}`, problem: null });
      }
    }
  }

  const held = (port: number) => port === 8443 || (scenario === "iis" && port === 443 && state.address === null);

  function matchPattern(pattern: string, host: string): boolean {
    const p = pattern.toLowerCase();
    const h = host.toLowerCase();
    if (p === h) return true;
    if (p.startsWith("*.")) {
      const rest = p.slice(2);
      const dot = h.indexOf(".");
      return dot > 0 && h.slice(dot + 1) === rest;
    }
    return false;
  }

  function object(): Https {
    const out: Https = { ...structuredClone(state), certificates: [], domains: [], sites: [], alerts: [] };
    const coveredByCert = new Map<string, string[]>();
    const names = [...sites().keys()].sort();
    for (const n of names) {
      out.sites.push({ name: n, redirect: redirect.get(n) ?? true });
      for (const h of sites().get(n)!.domains) {
        const d = domains.get(h);
        let dd: DomainHttps;
        if (d && d.site === n) {
          dd = d;
        } else {
          const match = serverCerts.find((sc) => sc.certificate?.names.some((pat) => matchPattern(pat, h)));
          if (match && match.certificate) {
            dd = { ...certDomain(n, h, match.source, match.certificate, match.followRenewals), certId: match.id };
            coveredByCert.set(match.id, [...(coveredByCert.get(match.id) ?? []), h]);
          } else {
            dd = { site: n, hostname: h, source: "none" as const, followRenewals: false, certificate: null, renewsAt: null, state: "none" as const, line: "HTTPS: none", problem: null };
          }
        }
        out.domains.push(dd);
        if (["expiring", "expired", "missing", "failed"].includes(dd.state)) {
          const a: HttpsAlert = { site: n, hostname: h, code: dd.state, message: dd.problem ?? "", expiresAt: dd.certificate?.notAfter ?? null };
          out.alerts.push(a);
        }
      }
    }
    out.certificates = serverCerts.map((sc) => ({ ...structuredClone(sc), domains: coveredByCert.get(sc.id) ?? [] }));
    return out;
  }
  const changed = () => emit("https", object());
  const siteObject = (name: string) => {
    const h = object();
    return {
      site: name, redirect: redirect.get(name) ?? true, enabled: h.enabled, listening: h.listening, port: h.port,
      domains: h.domains.filter((d) => d.site === name), alerts: h.alerts.filter((a) => a.site === name),
    };
  };
  const siteOf = (name: string) => sites().get(name) ?? fail(404, "not_found", "There's no site with that name.");

  route("GET", "/api/https", () => object());
  route("PATCH", "/api/https", (_m, b) => {
    const port = typeof b.port === "number" ? b.port : state.port;
    if (port < 1 || port > 65535) fail(400, "invalid_input", "Use a port from 1 to 65535.", { port: "Use a port from 1 to 65535." });
    if (port === 80) fail(400, "invalid_input", "The HTTPS port must differ from the sites port.", { port: "The HTTPS port must differ from the sites port." });
    let address = state.address;
    if ("address" in b) {
      address = b.address || null;
      if (address && !state.addresses.includes(address)) {
        fail(400, "invalid_input", `${address} isn't an address of this server.`, { address: `${address} isn't an address of this server.` });
      }
    }
    const enabled = typeof b.enabled === "boolean" ? b.enabled : state.enabled;
    if (enabled && (port !== state.port || address !== state.address || !state.enabled)) {
      const prev = state.address;
      state.address = address;
      if (held(port)) {
        state.address = prev;
        const msg = `Port ${port} is used by IIS site Default Web Site. Remove its HTTPS binding in IIS Manager, or give NextServer its own IP address.`;
        fail(409, "port_in_use", msg, { port: msg });
      }
    }
    if (b.acme) {
      const a = b.acme as Record<string, unknown>;
      const str = (v: unknown) => (typeof v === "string" && v.trim() ? v.trim() : null);
      if ("email" in a) state.acme.email = str(a.email);
      if ("directoryUrl" in a) {
        const u = str(a.directoryUrl);
        if (u && !u.startsWith("https://")) {
          fail(400, "invalid_input", "Enter the CA's ACME directory address, starting with https://.", { "acme.directoryUrl": "Enter the CA's ACME directory address, starting with https://." });
        }
        state.acme.directoryUrl = u;
      }
      if ("staging" in a) state.acme.staging = !!a.staging;
      if ("trustedRoot" in a) state.acme.trustedRoot = str(a.trustedRoot) ? "CN=Contoso Root CA,DC=contoso,DC=local" : null;
      if ("eabKeyId" in a) state.acme.eabKeyId = str(a.eabKeyId);
      if ("eabHmac" in a) state.acme.eabSet = !!str(a.eabHmac);
      state.acme.ca = state.acme.directoryUrl ? new URL(state.acme.directoryUrl).hostname : state.acme.staging ? "Let's Encrypt staging" : "Let's Encrypt";
    }
    state.port = port;
    state.address = address;
    state.enabled = enabled;
    state.listening = enabled;
    state.problem = null;
    state.firewall = { state: enabled ? "added" : "off", message: null };
    changed();
    return object();
  });
  route("GET", "/api/https/store-certificates", (_m, _b, url) => {
    const host = (url.searchParams.get("hostname") ?? "").toLowerCase();
    const listHost = host || [...sites().values()].flatMap((s) => s.domains)[0] || "app.example.com";
    return { hostname: host, certificates: storeCertsFor(listHost).filter((c) => new Date(c.notAfter).getTime() > Date.now()) };
  });
  route("POST", "/api/https/certificates", (_m, b) => {
    const listHost = [...sites().values()].flatMap((s) => s.domains)[0] || "app.example.com";
    let cert: HttpsCertificate;
    if (b.source === "store") {
      cert = storeCertsFor(listHost).find((c) => c.thumbprint === b.thumbprint) ?? storeCertsFor(listHost)[1]!;
    } else if (b.source === "file") {
      if (b.pfx && b.password === "wrong") fail(400, "invalid_input", "The password is wrong.", { password: "The password is wrong." });
      cert = {
        thumbprint: thumb("serverfile" + Date.now()),
        subject: `CN=*.${listHost.split(".").slice(1).join(".") || listHost}`,
        issuer: "CN=Company Internal CA",
        notBefore: iso(-DAY),
        notAfter: iso(360 * DAY),
        names: [`*.${listHost.split(".").slice(1).join(".") || listHost}`],
        friendlyName: null,
      };
    } else {
      return fail(400, "invalid_input", "Choose store or file.", { source: "Choose store or file." });
    }
    serverCerts.push({
      id: `sc-${Date.now().toString(16)}`,
      source: b.source,
      followRenewals: b.source === "store" && b.followRenewals !== false,
      certificate: cert,
      state: "ok",
      problem: null,
      domains: [],
    });
    changed();
    return object();
  });
  route("DELETE", "/api/https/certificates/([^/]+)", (m) => {
    const id = decodeURIComponent(m[1]!);
    const idx = serverCerts.findIndex((c) => c.id === id);
    if (idx < 0) fail(404, "not_found", "That certificate isn't configured.");
    serverCerts.splice(idx, 1);
    changed();
    return object();
  });
  route("GET", "/api/sites/([^/]+)/https", (m) => {
    siteOf(m[1]!);
    return siteObject(m[1]!);
  });
  route("PATCH", "/api/sites/([^/]+)/https", (m, b) => {
    siteOf(m[1]!);
    redirect.set(m[1]!, !!b.redirect);
    changed();
    return siteObject(m[1]!);
  });
  route("PUT", "/api/sites/([^/]+)/https/([^/]+)", (m, b) => {
    const site = siteOf(m[1]!);
    const host = decodeURIComponent(m[2]!);
    if (!site.domains.includes(host)) fail(404, "not_found", `${host} isn't a domain of this site.`);
    let d: DomainHttps;
    switch (b.source) {
      case "none":
        domains.delete(host);
        changed();
        return object().domains.find((x) => x.hostname === host);
      case "store": {
        const c = storeCertsFor(host).find((x) => x.thumbprint === b.thumbprint);
        if (!c) fail(400, "invalid_input", "This certificate isn't in the Windows certificate store (Local Computer, Personal).", { thumbprint: "Choose a certificate." });
        d = certDomain(site.name, host, "store", c!, b.followRenewals !== false);
        break;
      }
      case "file": {
        if (b.pfx && b.password === "wrong") fail(400, "invalid_input", "The password is wrong.", { password: "The password is wrong." });
        if (!b.pfx && !(b.certificatePem && b.keyPem)) fail(400, "invalid_input", "Paste the private key too.", { keyPem: "Paste the private key too." });
        const c: HttpsCertificate = { thumbprint: thumb("file" + host + Date.now()), subject: `CN=${host}`, issuer: "CN=R11,O=Let's Encrypt,C=US",
          notBefore: iso(-DAY), notAfter: iso(89 * DAY), names: [host], friendlyName: null };
        d = certDomain(site.name, host, "file", c, false);
        break;
      }
      case "acme": {
        if (/^\d+\.\d+\.\d+\.\d+$/.test(host)) fail(400, "invalid_input", "Automatic certificates need a domain name, not an IP address.", { source: "Automatic certificates need a domain name, not an IP address." });
        d = { site: site.name, hostname: host, source: "acme", followRenewals: false, certificate: null, renewsAt: null, state: "pending",
          line: `HTTPS: automatic (${state.acme.ca}), getting a certificate…`, problem: null };
        window.setTimeout(() => {
          const cur = domains.get(host);
          if (!cur || cur.source !== "acme") return;
          if (host.includes("fail")) {
            cur.state = "failed";
            cur.problem = `NextServer couldn't get a certificate for ${host}: DNS problem: NXDOMAIN looking up A for ${host}.`;
            cur.line = "HTTPS: " + cur.problem;
          } else {
            cur.certificate = { thumbprint: thumb("acme" + host), subject: `CN=${host}`, issuer: "CN=R11,O=Let's Encrypt,C=US",
              notBefore: iso(0), notAfter: iso(90 * DAY), names: [host], friendlyName: null };
            cur.renewsAt = iso(60 * DAY);
            cur.state = "ok";
            cur.line = `HTTPS: automatic (${state.acme.ca}), renews around ${day(cur.renewsAt)}`;
          }
          changed();
        }, 4000);
        break;
      }
      default:
        fail(400, "invalid_input", "Choose none, store, file or acme.", { source: "Choose none, store, file or acme." });
    }
    domains.set(host, d!);
    changed();
    return d!;
  });
}
