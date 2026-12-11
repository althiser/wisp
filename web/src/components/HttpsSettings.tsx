import { useEffect, useState, type FormEvent, type ReactNode } from "react";
import { ChevronRight, Plus, ShieldAlert, ShieldCheck, Trash2 } from "lucide-react";
import { Link } from "wouter";
import { api, ApiError, errorMessage } from "../api/client";
import { keys, useHttps, useSystem } from "../api/queries";
import { setData } from "../api/store";
import type { DomainHttps, Https, HttpsCertificate, ServerCertBody, ServerHttpsCertificate } from "../api/types";
import { Button, Field, Input, LoadError, Problem, Skeleton, StatusLabel, Textarea, cx } from "./ui";
import { Dialog } from "./overlay";
import { PasswordInput } from "./PasswordInput";
import { formatDate } from "../lib/format";
import { useAction } from "../lib/useAction";

const store = (h: Https) => setData(keys.https, h);
const cnOf = (dn: string) => /CN=([^,]+)/.exec(dn)?.[1] ?? dn;

function matchPattern(pattern: string, host: string): boolean {
  const p = pattern.trim().toLowerCase().replace(/\.$/, "");
  const h = host.trim().toLowerCase().replace(/\.$/, "");
  if (!p || !h) return false;
  if (p === h) return true;
  if (p.startsWith("*.")) {
    const rest = p.slice(2);
    const dot = h.indexOf(".");
    return dot > 0 && h.slice(dot + 1) === rest;
  }
  return false;
}

function certMatchesHost(cert: HttpsCertificate, host: string): boolean {
  return cert.names.some((n) => matchPattern(n, host));
}

function primaryCertName(cert: HttpsCertificate | null): string {
  if (!cert) return "Certificate";
  const wildcard = cert.names.find((n) => n.startsWith("*."));
  return wildcard ?? cert.names[0] ?? cert.friendlyName ?? cnOf(cert.subject);
}

function splitHost(hostname: string, certName: string): { prefix: string; suffix: string } {
  const base = certName.startsWith("*.") ? certName.slice(2) : certName;
  const h = hostname.toLowerCase();
  const b = base.toLowerCase();
  if (h !== b && h.endsWith("." + b)) {
    return { prefix: hostname.slice(0, hostname.length - b.length - 1), suffix: "." + base };
  }
  return { prefix: hostname, suffix: "" };
}

/** Settings → Internet → Direct HTTPS tab. */
export function HttpsSettings() {
  const h = useHttps();
  if (h.error && !h.data) {
    return (
      <div className="p-5">
        <LoadError message={h.error.message} onRetry={() => void h.reload()} />
      </div>
    );
  }
  if (!h.data) {
    return (
      <div className="p-5">
        <Skeleton className="h-12" />
      </div>
    );
  }
  return <Body h={h.data} />;
}

function Body({ h }: { h: Https }) {
  const [editing, setEditing] = useState(false);
  const [addOpen, setAddOpen] = useState(false);

  if (!h.enabled) {
    return (
      <div className="p-5">
        <ListenerForm h={h} onDone={() => setEditing(false)} />
      </div>
    );
  }

  return (
    <div>
      <ListenerBar h={h} editing={editing} onToggleEdit={() => setEditing((v) => !v)} />
      {editing && (
        <div className="border-b border-line bg-subtle/30 px-5 py-4">
          <ListenerForm h={h} onDone={() => setEditing(false)} cancel={() => setEditing(false)} />
        </div>
      )}
      <CertificatesSection h={h} onAdd={() => setAddOpen(true)} />
      <AcmeFooter h={h} />
      {addOpen && <AddCertificateDialog h={h} onClose={() => setAddOpen(false)} />}
    </div>
  );
}

function where(h: Pick<Https, "port" | "address">) {
  return `${h.address ?? "All addresses"}, port ${h.port}`;
}

function ListenerBar({ h, editing, onToggleEdit }: { h: Https; editing: boolean; onToggleEdit: () => void }) {
  const act = useAction();
  const turnOff = () => void act.run("off", async () => store(await api.updateHttps({ enabled: false })));
  const retry = () => void act.run("retry", async () => store(await api.updateHttps({ enabled: true, port: h.port, address: h.address })));

  return (
    <div className="border-b border-line px-5 py-3.5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="flex flex-wrap items-center gap-x-2 gap-y-1 text-[13.5px]" role="status">
          {h.listening ? <StatusLabel tone="ok">Listening</StatusLabel> : <StatusLabel tone="bad">Not listening</StatusLabel>}
          <span className="text-muted">· {where(h)}</span>
        </p>
        <div className="flex shrink-0 items-center gap-1.5">
          <Button size="sm" variant={editing ? "primary" : "secondary"} onClick={onToggleEdit}>
            Listener
          </Button>
          <Button
            size="sm"
            variant="secondary"
            className="text-bad hover:bg-bad-soft"
            busy={act.busy === "off"}
            onClick={turnOff}
          >
            Turn off
          </Button>
        </div>
      </div>

      {!h.listening && h.problem && (
        <div className="mt-3">
          <Problem message={h.problem.message} action="Try again" busy={act.busy === "retry"} onAction={retry} />
        </div>
      )}
      {act.error && (
        <div className="mt-3">
          <Problem message={act.error.message} />
        </div>
      )}
      {h.firewall.state === "failed" && h.firewall.message && (
        <p className="mt-2 text-[13px] text-muted">{h.firewall.message}</p>
      )}
    </div>
  );
}

function ListenerForm({ h, onDone, cancel }: { h: Https; onDone: () => void; cancel?: () => void }) {
  const sitesPort = useSystem().data?.proxyPort;
  const [port, setPort] = useState(String(h.port));
  const [address, setAddress] = useState(h.address ?? "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<{ field: "port" | "address" | null; message: string } | null>(null);

  async function submit(e: FormEvent) {
    e.preventDefault();
    const p = Number(port);
    if (!Number.isInteger(p) || p < 1 || p > 65535) {
      setError({ field: "port", message: "Use a port from 1 to 65535." });
      return;
    }
    setBusy(true);
    setError(null);
    try {
      store(await api.updateHttps({ enabled: true, port: p, address: address || null }));
      onDone();
    } catch (err) {
      const field =
        err instanceof ApiError && err.fields?.address
          ? "address"
          : err instanceof ApiError && err.fields?.port && err.code !== "port_in_use"
            ? "port"
            : null;
      setError({ field, message: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  return (
    <form onSubmit={submit} className="flex flex-col gap-4">
      {!h.enabled && (
        <div>
          <p className="text-[14.5px] font-medium text-text">Serve sites directly over HTTPS from this machine</p>
          <p className="mt-0.5 text-[13px] text-muted">
            Use wildcard or single-domain certificates from the Windows Certificate Store, PFX/PEM files, or Let's Encrypt.
          </p>
        </div>
      )}
      <div className="grid gap-4 sm:grid-cols-[8rem_1fr]">
        <Field label="Port" error={error?.field === "port" ? error.message : null}>
          {(p) => <Input {...p} inputMode="numeric" value={port} onChange={(e) => setPort(e.target.value.replace(/\D/g, ""))} />}
        </Field>
        <Field
          label="IP Address"
          error={error?.field === "address" ? error.message : null}
          hint="Bind to one address to leave the others to IIS while migrating sites."
        >
          {({ invalid, ...p }) => (
            <select
              {...p}
              value={address}
              onChange={(e) => setAddress(e.target.value)}
              className={cx(
                "h-10 w-full rounded-control border bg-surface px-2.5 text-[15px] text-text focus-visible:border-accent focus-visible:outline-2 focus-visible:outline-accent focus-visible:outline-solid",
                invalid ? "border-bad" : "border-line-strong",
              )}
            >
              <option value="">All addresses</option>
              {h.addresses.map((a) => (
                <option key={a} value={a}>
                  {a}
                </option>
              ))}
            </select>
          )}
        </Field>
      </div>
      {error && error.field === null && <Problem message={error.message} />}
      {!h.enabled && (
        <p className="text-[12.5px] text-faint">
          NextServer adds Windows Firewall rules for this port{sitesPort ? ` and port ${sitesPort}` : ""}, and removes them if you turn HTTPS off.
        </p>
      )}
      <div className="flex flex-wrap items-center gap-2">
        <Button type="submit" variant="primary" busy={busy}>
          {h.enabled ? "Save listener" : "Turn on HTTPS"}
        </Button>
        {cancel && (
          <Button variant="ghost" onClick={cancel}>
            Cancel
          </Button>
        )}
      </div>
    </form>
  );
}

// ---- Certificates list (Certificate-first!) --------------------------------

function CertificatesSection({ h, onAdd }: { h: Https; onAdd: () => void }) {
  const act = useAction();
  const serverCerts = h.certificates ?? [];

  // Map hostname -> DomainHttps for quick lookup
  const domainByHost = new Map<string, DomainHttps>();
  for (const d of h.domains) domainByHost.set(d.hostname, d);

  // Per-domain certificates (explicitly configured on a site, not auto-attached from a server cert)
  const explicitDomains = h.domains.filter((d) => d.source !== "none" && !d.certId);

  // Group explicit domains that share the exact same certificate thumbprint (e.g. a wildcard assigned per-site before)
  type ExplicitGroup = {
    key: string;
    source: DomainHttps["source"];
    cert: HttpsCertificate | null;
    followRenewals: boolean;
    domains: DomainHttps[];
  };
  const explicitGroups: ExplicitGroup[] = [];
  const byThumb = new Map<string, ExplicitGroup>();
  for (const d of explicitDomains) {
    const thumb = d.certificate?.thumbprint;
    if (thumb && byThumb.has(thumb)) {
      byThumb.get(thumb)!.domains.push(d);
    } else {
      const g: ExplicitGroup = {
        key: thumb ?? `${d.source}:${d.hostname}`,
        source: d.source,
        cert: d.certificate,
        followRenewals: d.followRenewals,
        domains: [d],
      };
      if (thumb) byThumb.set(thumb, g);
      explicitGroups.push(g);
    }
  }

  const removeServerCert = (id: string) =>
    void act.run(id, async () => {
      store(await api.removeServerCertificate(id));
    });

  const hasAny = serverCerts.length > 0 || explicitGroups.length > 0;

  return (
    <section aria-labelledby="https-certs-heading" className="px-5 py-4">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <h3 id="https-certs-heading" className="text-[12px] font-semibold tracking-wider text-muted uppercase">
          Certificates
        </h3>
        <Button size="sm" variant="secondary" icon={<Plus aria-hidden className="size-3.5" />} onClick={onAdd}>
          Add certificate
        </Button>
      </div>

      {act.error && (
        <div className="mb-3">
          <Problem message={act.error.message} />
        </div>
      )}

      {!hasAny ? (
        <p className="text-[13.5px] text-muted">
          No certificates added yet. Add a wildcard or domain certificate from the Windows store, a file, or Let's Encrypt.
        </p>
      ) : (
        <div className="divide-y divide-line">
          {serverCerts.map((sc) => (
            <ServerCertBlock
              key={sc.id}
              sc={sc}
              domainByHost={domainByHost}
              removing={act.busy === sc.id}
              onRemove={() => removeServerCert(sc.id)}
            />
          ))}

          {explicitGroups.map((g) => (
            <ExplicitCertBlock key={g.key} group={g} caName={h.acme.ca} />
          ))}
        </div>
      )}
    </section>
  );
}

function ServerCertBlock({
  sc,
  domainByHost,
  removing,
  onRemove,
}: {
  sc: ServerHttpsCertificate;
  domainByHost: Map<string, DomainHttps>;
  removing: boolean;
  onRemove: () => void;
}) {
  const name = primaryCertName(sc.certificate);
  const bad = ["expiring", "expired", "missing", "failed"].includes(sc.state);
  const isWildcard = sc.certificate?.names.some((n) => n.startsWith("*.")) ?? false;
  const sourceBadge = sc.source === "store" ? "Windows store" : "PFX / PEM file";

  const metaParts: string[] = [];
  if (sc.certificate) {
    metaParts.push(cnOf(sc.certificate.issuer));
    metaParts.push(`Expires ${formatDate(sc.certificate.notAfter)}`);
  }
  if (sc.source === "store" && sc.followRenewals) metaParts.push("Following renewals");
  if (isWildcard) metaParts.push("Auto-applies to matching domains");

  return (
    <div className="py-3.5 first:pt-1 last:pb-1">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            {bad ? (
              <ShieldAlert aria-hidden className="size-4 shrink-0 text-bad" />
            ) : (
              <ShieldCheck aria-hidden className="size-4 shrink-0 text-ok" />
            )}
            <span className="truncate font-mono text-[14px] font-semibold text-text">{name}</span>
            <span className="rounded-control border border-line bg-subtle/70 px-1.5 py-0.5 text-[11.5px] font-medium text-muted">
              {sourceBadge}
            </span>
          </div>
          {sc.problem ? (
            <p className="mt-0.5 pl-6 text-[12.5px] font-medium text-bad">{sc.problem}</p>
          ) : (
            metaParts.length > 0 && <p className="mt-0.5 pl-6 text-[12.5px] text-muted">{metaParts.join(" · ")}</p>
          )}
        </div>
        <Button
          size="sm"
          variant="ghost"
          className="text-muted hover:text-bad"
          icon={<Trash2 aria-hidden className="size-3.5" />}
          busy={removing}
          onClick={onRemove}
        >
          Remove
        </Button>
      </div>

      {/* Indented covered hostnames */}
      <div className="mt-2 space-y-1 pl-6">
        {sc.domains.length === 0 ? (
          <p className="text-[12.5px] text-faint">
            {isWildcard ? "No matching site domains yet — new matching domains will attach automatically." : "No site has this domain yet."}
          </p>
        ) : (
          sc.domains.map((host) => {
            const d = domainByHost.get(host);
            const parts = splitHost(host, name);
            return (
              <div
                key={host}
                className="-mx-2.5 flex flex-col gap-0.5 rounded-control px-2.5 py-1 transition-colors hover:bg-subtle/60 sm:flex-row sm:items-center sm:justify-between sm:gap-4"
              >
                <div className="flex min-w-0 items-center gap-2">
                  <span aria-hidden className={cx("size-[7px] shrink-0 rounded-full", bad ? "bg-bad" : "bg-ok-dot")} />
                  <span className="truncate font-mono text-[13px]">
                    <span className="font-semibold text-text">{parts.prefix}</span>
                    {parts.suffix && <span className="text-muted">{parts.suffix}</span>}
                  </span>
                </div>
                {d && (
                  <div className="flex shrink-0 items-center gap-1.5 pl-4 text-[12.5px] sm:pl-0">
                    <span className="text-faint">→</span>
                    <Link href={`~/sites/${encodeURIComponent(d.site)}/settings`} className="font-medium text-accent-text hover:underline">
                      {d.site}
                    </Link>
                  </div>
                )}
              </div>
            );
          })
        )}
      </div>
    </div>
  );
}

function ExplicitCertBlock({
  group,
  caName,
}: {
  group: {
    key: string;
    source: DomainHttps["source"];
    cert: HttpsCertificate | null;
    followRenewals: boolean;
    domains: DomainHttps[];
  };
  caName: string;
}) {
  const first = group.domains[0]!;
  const name = group.cert ? primaryCertName(group.cert) : first.hostname;
  const bad = group.domains.some((d) => ["expiring", "expired", "missing", "failed"].includes(d.state));
  const pending = group.domains.some((d) => d.state === "pending");
  const sourceBadge =
    group.source === "acme" ? caName : group.source === "store" ? "Windows store" : "PFX / PEM file";

  const metaParts: string[] = [];
  if (group.source === "acme") {
    if (pending) metaParts.push("Requesting certificate…");
    else if (first.renewsAt) metaParts.push(`Auto-renews ${formatDate(first.renewsAt)}`);
    if (group.cert) metaParts.push(`Expires ${formatDate(group.cert.notAfter)}`);
  } else if (group.cert) {
    metaParts.push(cnOf(group.cert.issuer));
    metaParts.push(`Expires ${formatDate(group.cert.notAfter)}`);
    if (group.source === "store" && group.followRenewals) metaParts.push("Following renewals");
  }

  return (
    <div className="py-3.5 first:pt-1 last:pb-1">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            {bad ? (
              <ShieldAlert aria-hidden className="size-4 shrink-0 text-bad" />
            ) : (
              <ShieldCheck aria-hidden className={cx("size-4 shrink-0", pending ? "text-accent" : "text-ok")} />
            )}
            <span className="truncate font-mono text-[14px] font-semibold text-text">{name}</span>
            <span className="rounded-control border border-line bg-subtle/70 px-1.5 py-0.5 text-[11.5px] font-medium text-muted">
              {sourceBadge}
            </span>
          </div>
          {bad && first.problem ? (
            <p className="mt-0.5 pl-6 text-[12.5px] font-medium text-bad">{first.problem}</p>
          ) : (
            metaParts.length > 0 && <p className="mt-0.5 pl-6 text-[12.5px] text-muted">{metaParts.join(" · ")}</p>
          )}
        </div>
      </div>

      <div className="mt-2 space-y-1 pl-6">
        {group.domains.map((d) => {
          const parts = splitHost(d.hostname, name);
          const dBad = ["expiring", "expired", "missing", "failed"].includes(d.state);
          return (
            <div
              key={d.hostname}
              className="-mx-2.5 flex flex-col gap-0.5 rounded-control px-2.5 py-1 transition-colors hover:bg-subtle/60 sm:flex-row sm:items-center sm:justify-between sm:gap-4"
            >
              <div className="flex min-w-0 items-center gap-2">
                <span
                  aria-hidden
                  className={cx("size-[7px] shrink-0 rounded-full", dBad ? "bg-bad" : d.state === "pending" ? "bg-accent ns-pulse" : "bg-ok-dot")}
                />
                <span className="truncate font-mono text-[13px]">
                  <span className="font-semibold text-text">{parts.prefix}</span>
                  {parts.suffix && <span className="text-muted">{parts.suffix}</span>}
                </span>
              </div>
              <div className="flex shrink-0 items-center gap-1.5 pl-4 text-[12.5px] sm:pl-0">
                <span className="text-faint">→</span>
                <Link href={`~/sites/${encodeURIComponent(d.site)}/settings`} className="font-medium text-accent-text hover:underline">
                  {d.site}
                </Link>
              </div>
            </div>
          );
        })}
      </div>
    </div>
  );
}

// ---- Add Certificate Dialog ------------------------------------------------

type AddTab = "store" | "file" | "acme";

function AddCertificateDialog({ h, onClose }: { h: Https; onClose: () => void }) {
  const [tab, setTab] = useState<AddTab>("store");
  const [certs, setCerts] = useState<HttpsCertificate[] | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [thumb, setThumb] = useState("");
  const [follow, setFollow] = useState(true);
  const [fileKind, setFileKind] = useState<"pfx" | "pem">("pfx");
  const [pfx, setPfx] = useState<{ name: string; data: string } | null>(null);
  const [password, setPassword] = useState("");
  const [certPem, setCertPem] = useState("");
  const [keyPem, setKeyPem] = useState("");
  const [acmeHosts, setAcmeHosts] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [errors, setErrors] = useState<Record<string, string>>({});

  useEffect(() => {
    let live = true;
    api.storeCertificates().then(
      (list) => {
        if (!live) return;
        setCerts(list);
        if (list.length > 0) setThumb(list[0]!.thumbprint);
      },
      (e) => live && setLoadError(errorMessage(e)),
    );
    return () => {
      live = false;
    };
  }, []);

  const selectedCert = certs?.find((c) => c.thumbprint === thumb) ?? null;
  const matchedDomains = selectedCert ? h.domains.filter((d) => certMatchesHost(selectedCert, d.hostname)) : [];
  const selectedIsWildcard = selectedCert?.names.some((n) => n.startsWith("*.")) ?? false;

  const acmeCandidates = h.domains.filter((d) => d.source !== "acme");

  async function save() {
    setBusy(true);
    setErrors({});
    try {
      if (tab === "store") {
        if (!thumb) {
          setErrors({ thumbprint: "Choose a certificate." });
          return;
        }
        const body: ServerCertBody = { source: "store", thumbprint: thumb, followRenewals: follow };
        store(await api.addServerCertificate(body));
      } else if (tab === "file") {
        let body: ServerCertBody;
        if (fileKind === "pfx") {
          if (!pfx) {
            setErrors({ pfx: "Choose a PFX file." });
            return;
          }
          body = { source: "file", pfx: pfx.data, password };
        } else {
          body = { source: "file", certificatePem: certPem, keyPem };
        }
        store(await api.addServerCertificate(body));
      } else {
        if (acmeHosts.length === 0) {
          setErrors({ _: "Select at least one domain." });
          return;
        }
        for (const host of acmeHosts) {
          const dom = h.domains.find((d) => d.hostname === host);
          if (dom) await api.setDomainHttps(dom.site, dom.hostname, { source: "acme" });
        }
        store(await api.https());
      }
      onClose();
    } catch (e) {
      if (e instanceof ApiError && e.fields) setErrors(e.fields);
      else setErrors({ _: errorMessage(e) });
    } finally {
      setBusy(false);
    }
  }

  let storeList: ReactNode;
  if (loadError) storeList = <Problem message={loadError} />;
  else if (!certs) storeList = <Skeleton className="h-20" />;
  else if (certs.length === 0) {
    storeList = <p className="text-[13.5px] text-muted">No valid certificates with private keys found in Local Computer, Personal.</p>;
  } else {
    storeList = (
      <div role="radiogroup" aria-label="Windows store certificates" className="flex max-h-56 flex-col divide-y divide-line overflow-y-auto rounded-card border border-line">
        {certs.map((c) => {
          const primary = primaryCertName(c);
          const extraNames = c.names.filter((n) => n !== primary);
          return (
            <label key={c.thumbprint} className={cx("flex cursor-pointer items-start gap-2.5 px-3 py-2.5", thumb === c.thumbprint && "bg-accent-soft")}>
              <input
                type="radio"
                name="server-win-cert"
                className="mt-1 size-4 shrink-0 accent-accent"
                checked={thumb === c.thumbprint}
                onChange={() => setThumb(c.thumbprint)}
              />
              <span className="min-w-0 text-[13px]">
                <span className="block truncate font-mono font-semibold text-text">
                  {primary}
                  {extraNames.length > 0 && <span className="ml-1.5 font-sans font-normal text-muted">· {extraNames.join(", ")}</span>}
                </span>
                <span className="block truncate text-muted">
                  {cnOf(c.issuer)} · Expires {formatDate(c.notAfter)}
                </span>
              </span>
            </label>
          );
        })}
      </div>
    );
  }

  return (
    <Dialog
      open
      wide
      onClose={onClose}
      title="Add certificate"
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" busy={busy} onClick={() => void save()}>
            {tab === "acme" ? "Enable automatic HTTPS" : "Add certificate"}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <p className="text-[13px] text-muted">
          Wildcard certificates automatically cover all matching subdomains, including new ones added later.
        </p>

        {/* Segmented Source Picker */}
        <div role="tablist" aria-label="Certificate source" className="grid grid-cols-3 gap-1 rounded-control border border-line-strong bg-subtle p-0.5 text-[13px]">
          {(
            [
              ["store", "Windows store"],
              ["file", "PFX / PEM file"],
              ["acme", "Automatic"],
            ] as const
          ).map(([id, label]) => (
            <button
              key={id}
              type="button"
              role="tab"
              aria-selected={tab === id}
              onClick={() => {
                setTab(id);
                setErrors({});
              }}
              className={cx(
                "rounded-[6px] px-2.5 py-1.5 font-medium transition-colors",
                tab === id ? "bg-surface text-text shadow-card" : "text-muted hover:text-text",
              )}
            >
              {label}
            </button>
          ))}
        </div>

        {tab === "store" && (
          <div className="flex flex-col gap-3.5">
            <div className="flex flex-col gap-1.5">
              <span className="text-[13px] font-medium text-text">
                Certificate in <span className="font-mono font-normal text-muted">Local Computer \ Personal</span>
              </span>
              {storeList}
              {errors.thumbprint && (
                <p className="text-[13px] text-bad" role="alert">
                  {errors.thumbprint}
                </p>
              )}
            </div>

            {selectedCert && (
              <div className="rounded-control border border-line bg-subtle/50 px-3.5 py-2.5 text-[12.5px]">
                <p className="font-medium text-text">
                  {matchedDomains.length > 0
                    ? `Automatically covers ${matchedDomains.length} matching ${matchedDomains.length === 1 ? "domain" : "domains"}`
                    : "No existing site domains match this certificate yet"}
                </p>
                {matchedDomains.length > 0 && (
                  <div className="mt-1.5 flex flex-wrap gap-1.5 font-mono text-[11.5px] text-muted">
                    {matchedDomains.map((d) => (
                      <span key={d.hostname} className="rounded border border-line bg-surface px-1.5 py-0.5 text-text">
                        {d.hostname}
                      </span>
                    ))}
                  </div>
                )}
                {selectedIsWildcard && (
                  <p className="mt-1.5 text-muted">
                    New <span className="font-mono text-text">{primaryCertName(selectedCert)}</span> sites will attach to this certificate automatically.
                  </p>
                )}
              </div>
            )}

            <label className="flex cursor-pointer items-start gap-2.5 text-[13.5px]">
              <input type="checkbox" className="mt-1 size-4 shrink-0 accent-accent" checked={follow} onChange={(e) => setFollow(e.target.checked)} />
              <span>
                <span className="font-medium text-text">Follow renewals automatically</span>
                <span className="block text-[12.5px] text-muted">Switch to newer certificates from the same issuer when they appear in the Windows store.</span>
              </span>
            </label>
          </div>
        )}

        {tab === "file" && (
          <div className="flex flex-col gap-4">
            <div role="radiogroup" aria-label="File type" className="inline-flex self-start rounded-control border border-line-strong bg-subtle p-0.5">
              {(["pfx", "pem"] as const).map((k) => (
                <button
                  key={k}
                  type="button"
                  role="radio"
                  aria-checked={fileKind === k}
                  onClick={() => setFileKind(k)}
                  className={cx("h-8 rounded-[6px] px-3.5 text-sm font-medium", fileKind === k ? "bg-surface text-text shadow-card" : "text-muted hover:text-text")}
                >
                  {k === "pfx" ? "PFX file" : "PEM text"}
                </button>
              ))}
            </div>
            {fileKind === "pfx" ? (
              <>
                <Field label="PFX file" error={errors.pfx}>
                  {({ invalid, ...p }) => (
                    <input
                      {...p}
                      aria-invalid={invalid || undefined}
                      type="file"
                      accept=".pfx,.p12,application/x-pkcs12"
                      className="text-[14px] file:mr-3 file:h-9 file:rounded-control file:border file:border-line-strong file:bg-surface file:px-3 file:text-sm file:font-medium file:text-text"
                      onChange={(e) => {
                        const f = e.target.files?.[0];
                        if (!f) return setPfx(null);
                        void readBase64(f).then((data) => setPfx({ name: f.name, data }));
                      }}
                    />
                  )}
                </Field>
                <Field label="Password" optional error={errors.password}>
                  {(p) => <PasswordInput {...p} autoComplete="off" value={password} onChange={(e) => setPassword(e.target.value)} />}
                </Field>
              </>
            ) : (
              <>
                <Field label="Certificate" error={errors.certificatePem} hint="The certificate first, then its chain.">
                  {(p) => <Textarea {...p} mono rows={4} spellCheck={false} placeholder="-----BEGIN CERTIFICATE-----" value={certPem} onChange={(e) => setCertPem(e.target.value)} />}
                </Field>
                <Field label="Private key" error={errors.keyPem}>
                  {(p) => <Textarea {...p} mono rows={4} spellCheck={false} placeholder="-----BEGIN PRIVATE KEY-----" value={keyPem} onChange={(e) => setKeyPem(e.target.value)} />}
                </Field>
              </>
            )}
          </div>
        )}

        {tab === "acme" && (
          <div className="flex flex-col gap-3">
            <p className="text-[13px] text-muted">
              Request and auto-renew individual certificates from <span className="font-medium text-text">{h.acme.ca}</span> (requires port 80 or 443 reachable from the internet):
            </p>
            {acmeCandidates.length === 0 ? (
              <p className="text-[13px] text-muted">All site domains are already using automatic certificates.</p>
            ) : (
              <div className="max-h-52 divide-y divide-line overflow-y-auto rounded-card border border-line">
                {acmeCandidates.map((d) => {
                  const checked = acmeHosts.includes(d.hostname);
                  return (
                    <label key={d.hostname} className="flex cursor-pointer items-center justify-between gap-2 px-3 py-2 text-[13px] hover:bg-subtle/50">
                      <span className="flex min-w-0 items-center gap-2 font-mono text-text">
                        <input
                          type="checkbox"
                          className="size-4 shrink-0 accent-accent"
                          checked={checked}
                          onChange={(e) =>
                            setAcmeHosts((prev) => (e.target.checked ? [...prev, d.hostname] : prev.filter((x) => x !== d.hostname)))
                          }
                        />
                        <span className="truncate">{d.hostname}</span>
                      </span>
                      <span className="shrink-0 text-[12.5px] text-muted">{d.site}</span>
                    </label>
                  );
                })}
              </div>
            )}
          </div>
        )}

        {errors._ && <Problem message={errors._} />}
      </div>
    </Dialog>
  );
}

function readBase64(f: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const r = new FileReader();
    r.onload = () => resolve(String(r.result).replace(/^data:[^,]*,/, ""));
    r.onerror = () => reject(r.error);
    r.readAsDataURL(f);
  });
}

// ---- Automatic certificate authority (ACME) footer -------------------------

function AcmeFooter({ h }: { h: Https }) {
  const a = h.acme;
  const [form, setForm] = useState(() => initialAcme(h));
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState(false);

  useEffect(() => setForm(initialAcme(h)), [a.email, a.directoryUrl, a.staging, a.eabKeyId]); // eslint-disable-line react-hooks/exhaustive-deps

  async function save(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setErrors({});
    setSaved(false);
    try {
      const acme: NonNullable<Parameters<typeof api.updateHttps>[0]["acme"]> = {
        email: form.email.trim(),
        directoryUrl: form.custom ? form.directoryUrl.trim() : "",
        staging: !form.custom && form.staging,
        eabKeyId: form.custom ? form.eabKeyId.trim() : "",
      };
      if (form.trustedRoot.trim() || !form.custom) acme.trustedRoot = form.custom ? form.trustedRoot.trim() : "";
      if (form.eabHmac.trim() || !form.custom || !form.eabKeyId.trim()) acme.eabHmac = form.custom ? form.eabHmac.trim() : "";
      store(await api.updateHttps({ acme }));
      setForm((f) => ({ ...f, trustedRoot: "", eabHmac: "" }));
      setSaved(true);
    } catch (err) {
      if (err instanceof ApiError && err.fields) {
        const out: Record<string, string> = {};
        for (const [k, v] of Object.entries(err.fields)) out[k.replace(/^acme\./, "")] = v;
        setErrors(out);
      } else setErrors({ _: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  const set = (p: Partial<typeof form>) => {
    setSaved(false);
    setForm((f) => ({ ...f, ...p }));
  };

  return (
    <div className="border-t border-line bg-subtle/40 px-5 py-3.5">
      <details className="group">
        <summary className="flex cursor-pointer list-none items-center justify-between gap-2 text-[13px] font-medium text-muted select-none hover:text-text [&::-webkit-details-marker]:hidden">
          <span className="flex items-center gap-1.5">
            <ChevronRight aria-hidden className="size-3.5 transition-transform duration-150 group-open:rotate-90" />
            Automatic certificate authority (ACME)
          </span>
          <span className="truncate font-normal text-muted">{a.ca + (a.email ? ` · ${a.email}` : "")}</span>
        </summary>

        <form onSubmit={save} className="mt-4 flex flex-col gap-4 pl-5">
          <p className="text-[13px] text-muted">
            Used only for certificates requested automatically. Each hostname must be reachable from the certificate authority on port 80 or 443.
          </p>
          <Field label="Contact email" optional error={errors.email}>
            {(p) => <Input {...p} type="email" autoComplete="off" value={form.email} onChange={(e) => set({ email: e.target.value })} />}
          </Field>
          <fieldset className="flex flex-col gap-2">
            <legend className="mb-1.5 text-sm font-medium">Certificate authority</legend>
            <label className="flex items-center gap-2.5 text-[14px]">
              <input type="radio" name="https-ca" className="size-4 accent-accent" checked={!form.custom} onChange={() => set({ custom: false })} />
              Let's Encrypt
            </label>
            <label className="flex items-center gap-2.5 text-[14px]">
              <input type="radio" name="https-ca" className="size-4 accent-accent" checked={form.custom} onChange={() => set({ custom: true })} />
              Another ACME certificate authority
            </label>
          </fieldset>
          {!form.custom ? (
            <label className="flex items-center gap-2.5 text-[14px]">
              <input type="checkbox" className="size-4 accent-accent" checked={form.staging} onChange={(e) => set({ staging: e.target.checked })} />
              Use Let's Encrypt staging (test certificates)
            </label>
          ) : (
            <div className="flex flex-col gap-4">
              <Field label="Directory address" error={errors.directoryUrl}>
                {(p) => (
                  <Input
                    {...p}
                    mono
                    spellCheck={false}
                    placeholder="https://ca.example.local/acme/acme/directory"
                    value={form.directoryUrl}
                    onChange={(e) => set({ directoryUrl: e.target.value })}
                  />
                )}
              </Field>
              <Field
                label="Root certificate to trust"
                optional
                error={errors.trustedRoot}
                hint={a.trustedRoot ? `Saved: ${a.trustedRoot}. Paste another to replace it.` : "PEM, when the CA's own root isn't trusted by Windows."}
              >
                {(p) => (
                  <Textarea
                    {...p}
                    mono
                    rows={3}
                    spellCheck={false}
                    placeholder="-----BEGIN CERTIFICATE-----"
                    value={form.trustedRoot}
                    onChange={(e) => set({ trustedRoot: e.target.value })}
                  />
                )}
              </Field>
              <div className="grid gap-4 sm:grid-cols-2">
                <Field label="Account key ID" optional error={errors.eabKeyId}>
                  {(p) => <Input {...p} mono spellCheck={false} autoComplete="off" value={form.eabKeyId} onChange={(e) => set({ eabKeyId: e.target.value })} />}
                </Field>
                <Field label="Account HMAC key" optional error={errors.eabHmac} hint={a.eabSet ? "Saved. Type a new one to replace it." : undefined}>
                  {(p) => <PasswordInput {...p} autoComplete="off" value={form.eabHmac} onChange={(e) => set({ eabHmac: e.target.value })} />}
                </Field>
              </div>
            </div>
          )}
          {errors._ && <Problem message={errors._} />}
          <div className="flex items-center gap-3">
            <Button type="submit" size="sm" busy={busy}>
              Save CA settings
            </Button>
            {saved && (
              <span className="text-[13.5px] text-ok" role="status">
                Saved
              </span>
            )}
          </div>
        </form>
      </details>
    </div>
  );
}

function initialAcme(h: Https) {
  const a = h.acme;
  return {
    email: a.email ?? "",
    custom: !!a.directoryUrl,
    directoryUrl: a.directoryUrl ?? "",
    staging: a.staging,
    trustedRoot: "",
    eabKeyId: a.eabKeyId ?? "",
    eabHmac: "",
  };
}
