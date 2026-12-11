import { useEffect, useState, type ReactNode } from "react";
import { Lock, LockOpen, TriangleAlert } from "lucide-react";
import { Link } from "wouter";
import { api, ApiError, errorMessage } from "../api/client";
import { keys, useHttps } from "../api/queries";
import { getData, setData } from "../api/store";
import type { DomainHttps, DomainHttpsBody, Https, HttpsCertificate, HttpsSource } from "../api/types";
import { Button, Field, Input, Problem, Skeleton, Spinner, Textarea, cx } from "./ui";
import { Dialog } from "./overlay";
import { PasswordInput } from "./PasswordInput";
import { formatDate } from "../lib/format";

/** Put one domain's new HTTPS state into the cached HTTPS object (the event follows). */
function storeDomain(d: DomainHttps) {
  const h = getData<Https>(keys.https);
  if (h) setData(keys.https, { ...h, domains: h.domains.map((x) => (x.hostname === d.hostname ? d : x)) });
}

/**
 * Under a site's domains: each domain's HTTPS line and certificate, and
 * the site's "Redirect HTTP to HTTPS" (SPEC section 17).
 */
export function SiteHttps({ site }: { site: string }) {
  const h = useHttps();
  if (!h.data) return null;
  const domains = h.data.domains.filter((d) => d.site === site);
  if (domains.length === 0) return null;
  const redirect = h.data.sites.find((s) => s.name === site)?.redirect ?? true;
  const any = domains.some((d) => d.source !== "none");
  return (
    <div className="mt-4 flex flex-col gap-3 border-t border-line pt-4">
      <ul className="flex flex-col gap-3" aria-label="HTTPS">
        {domains.map((d) => (
          <DomainRow key={d.hostname} site={site} d={d} />
        ))}
      </ul>
      {!h.data.enabled && any && (
        <p className="text-[13px] text-muted">
          HTTPS on this server is off. Turn it on in <Link href="~/settings#internet" className="text-accent-text hover:underline">Settings, Internet</Link>.
        </p>
      )}
      {h.data.enabled && any && <RedirectSwitch site={site} on={redirect} />}
    </div>
  );
}

const sourceLabel: Record<HttpsSource, string> = {
  none: "None",
  store: "Windows certificate store",
  file: "Certificate file",
  acme: "Automatic",
};

function DomainRow({ site, d }: { site: string; d: DomainHttps }) {
  const [open, setOpen] = useState(false);
  const bad = ["expiring", "expired", "missing", "failed"].includes(d.state);
  return (
    <li className="flex flex-col gap-1 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
      <div className="min-w-0">
        <p className="truncate text-[14px] font-medium">{d.hostname}</p>
        <p className={cx("flex items-center gap-1.5 text-[13px]", bad ? "font-medium text-bad" : "text-muted")}>
          {bad ? (
            <TriangleAlert aria-hidden className="size-3.5 shrink-0" />
          ) : d.state === "pending" ? (
            <Spinner className="size-3.5" />
          ) : d.source === "none" ? (
            <LockOpen aria-hidden className="size-3.5 shrink-0" />
          ) : (
            <Lock aria-hidden className="size-3.5 shrink-0 text-ok" />
          )}
          <span className="min-w-0 break-words">{bad && d.problem ? d.problem : d.line}</span>
        </p>
      </div>
      <Button size="sm" variant="ghost" className="self-start sm:self-auto" onClick={() => setOpen(true)}>
        {d.source === "none" ? "Add HTTPS" : "Change"}
      </Button>
      {open && <CertificateDialog site={site} d={d} onClose={() => setOpen(false)} />}
    </li>
  );
}

function RedirectSwitch({ site, on }: { site: string; on: boolean }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  async function toggle() {
    setBusy(true);
    setError(null);
    try {
      await api.setSiteRedirect(site, !on);
      const h = getData<Https>(keys.https);
      if (h) setData(keys.https, { ...h, sites: h.sites.map((s) => (s.name === site ? { ...s, redirect: !on } : s)) });
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }
  return (
    <div className="flex flex-col gap-1">
      <label className="flex cursor-pointer items-center justify-between gap-4">
        <span className="text-sm font-medium">Redirect HTTP to HTTPS</span>
        <span className="flex shrink-0 items-center gap-2">
          {busy && <Spinner className="size-4 text-faint" />}
          <button
            type="button"
            role="switch"
            aria-checked={on}
            disabled={busy}
            onClick={() => void toggle()}
            className={cx("relative inline-flex h-6 w-10 shrink-0 items-center rounded-full transition-colors disabled:opacity-60", on ? "bg-accent" : "bg-line-strong")}
          >
            <span aria-hidden className={cx("inline-block size-5 rounded-full bg-surface shadow-card transition-transform", on ? "translate-x-[18px]" : "translate-x-0.5")} />
          </button>
        </span>
      </label>
      {error && (
        <p className="text-[13px] text-bad" role="alert">
          {error}
        </p>
      )}
    </div>
  );
}

// ---- the certificate dialog ----------------------------------------------

type FileKind = "pfx" | "pem";

function CertificateDialog({ site, d, onClose }: { site: string; d: DomainHttps; onClose: () => void }) {
  const [source, setSource] = useState<HttpsSource>(d.source === "none" ? "store" : d.source);
  const [thumb, setThumb] = useState(d.source === "store" ? d.certificate?.thumbprint ?? "" : "");
  const [follow, setFollow] = useState(d.source === "store" ? d.followRenewals : true);
  const [fileKind, setFileKind] = useState<FileKind>("pfx");
  const [pfx, setPfx] = useState<{ name: string; data: string } | null>(null);
  const [password, setPassword] = useState("");
  const [certPem, setCertPem] = useState("");
  const [keyPem, setKeyPem] = useState("");
  const [busy, setBusy] = useState(false);
  const [errors, setErrors] = useState<Record<string, string>>({});

  async function save() {
    let body: DomainHttpsBody;
    switch (source) {
      case "store":
        if (!thumb) return setErrors({ thumbprint: "Choose a certificate." });
        body = { source, thumbprint: thumb, followRenewals: follow };
        break;
      case "file":
        if (fileKind === "pfx") {
          if (!pfx) return setErrors({ pfx: "Choose a PFX file." });
          body = { source, pfx: pfx.data, password };
        } else {
          body = { source, certificatePem: certPem, keyPem };
        }
        break;
      default:
        body = { source } as DomainHttpsBody;
    }
    setBusy(true);
    setErrors({});
    try {
      storeDomain(await api.setDomainHttps(site, d.hostname, body));
      onClose();
    } catch (e) {
      if (e instanceof ApiError && e.fields) setErrors(e.fields);
      else setErrors({ _: errorMessage(e) });
    } finally {
      setBusy(false);
    }
  }

  const choices: { value: HttpsSource; label: string; hint: string }[] = [
    { value: "store", label: sourceLabel.store, hint: "A certificate in Local Computer, Personal, as IIS uses." },
    { value: "file", label: sourceLabel.file, hint: "A PFX file, or a PEM certificate and key." },
    { value: "acme", label: sourceLabel.acme, hint: "From Let's Encrypt or your own ACME certificate authority." },
    { value: "none", label: "No HTTPS", hint: "" },
  ];
  const fieldError = errors.source ?? errors._;
  return (
    <Dialog
      open
      wide
      onClose={onClose}
      title={`HTTPS for ${d.hostname}`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" busy={busy} onClick={() => void save()}>
            Save
          </Button>
        </>
      }
    >
      <fieldset className="flex flex-col gap-2">
        <legend className="sr-only">Certificate</legend>
        {choices.map((c) => (
          <label key={c.value} className="flex items-start gap-2.5 text-[14.5px]">
            <input type="radio" name="https-source" className="mt-1 size-4 shrink-0 accent-accent" checked={source === c.value} onChange={() => setSource(c.value)} />
            <span>
              {c.label}
              {c.hint && source === c.value && <span className="block text-[13px] text-muted">{c.hint}</span>}
            </span>
          </label>
        ))}
      </fieldset>
      {source === "store" && <StorePicker host={d.hostname} value={thumb} onChange={setThumb} follow={follow} onFollow={setFollow} error={errors.thumbprint} />}
      {source === "file" && (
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
              <Field label="Password" error={errors.password}>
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
      {source === "acme" && (
        <p className="text-[13.5px] text-muted">{d.hostname} must reach this server from the internet on port 80 or 443.</p>
      )}
      {fieldError && <Problem message={fieldError} />}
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

function StorePicker({
  host,
  value,
  onChange,
  follow,
  onFollow,
  error,
}: {
  host: string;
  value: string;
  onChange: (t: string) => void;
  follow: boolean;
  onFollow: (on: boolean) => void;
  error?: string;
}) {
  const [certs, setCerts] = useState<HttpsCertificate[] | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [manual, setManual] = useState(false);
  useEffect(() => {
    let live = true;
    api.storeCertificates(host).then(
      (c) => {
        if (!live) return;
        setCerts(c);
        if (!value && c.length > 0) onChange(c[0]!.thumbprint);
      },
      (e) => live && setLoadError(errorMessage(e)),
    );
    return () => {
      live = false;
    };
  }, [host]); // eslint-disable-line react-hooks/exhaustive-deps

  let list: ReactNode;
  if (loadError) list = <Problem message={loadError} />;
  else if (!certs) list = <Skeleton className="h-16" />;
  else if (certs.length === 0)
    list = <p className="text-[13.5px] text-muted">No valid certificate with a private key for {host} in Local Computer, Personal.</p>;
  else
    list = (
      <div role="radiogroup" aria-label="Certificates" className="flex max-h-64 flex-col divide-y divide-line overflow-y-auto rounded-card border border-line">
        {certs.map((c) => (
          <label key={c.thumbprint} className={cx("flex cursor-pointer items-start gap-2.5 px-3 py-2.5", value === c.thumbprint && "bg-accent-soft")}>
            <input type="radio" name="https-cert" className="mt-1 size-4 shrink-0 accent-accent" checked={value === c.thumbprint} onChange={() => onChange(c.thumbprint)} />
            <span className="min-w-0 text-[13.5px]">
              <span className="block truncate font-medium">{c.friendlyName ?? cnOf(c.subject)}</span>
              <span className="block truncate text-muted">
                {c.names.join(", ")} · issued by {cnOf(c.issuer)}
              </span>
              <span className="block text-muted">
                Expires {formatDate(c.notAfter)} · <span className="font-mono text-[12px]">{c.thumbprint}</span>
              </span>
            </span>
          </label>
        ))}
      </div>
    );
  return (
    <div className="flex flex-col gap-3">
      {list}
      {error && (
        <p className="text-[13px] text-bad" role="alert">
          {error}
        </p>
      )}
      <label className="flex items-start gap-2.5 text-[14.5px]">
        <input type="checkbox" className="mt-1 size-4 shrink-0 accent-accent" checked={follow} onChange={(e) => onFollow(e.target.checked)} />
        <span>
          Follow renewals
          <span className="block text-[13px] text-muted">Switch to a newer certificate from the same issuer when one appears.</span>
        </span>
      </label>
      {!manual ? (
        <button type="button" className="self-start text-[13px] text-muted hover:text-text hover:underline" onClick={() => setManual(true)}>
          Enter a thumbprint
        </button>
      ) : (
        <Field label="Thumbprint">
          {(p) => <Input {...p} mono spellCheck={false} autoComplete="off" value={value} onChange={(e) => onChange(e.target.value.replace(/[^0-9a-fA-F]/g, "").toUpperCase())} />}
        </Field>
      )}
    </div>
  );
}

const cnOf = (dn: string) => /CN=([^,]+)/.exec(dn)?.[1] ?? dn;
