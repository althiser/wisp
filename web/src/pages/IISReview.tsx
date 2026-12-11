import { useCallback, useEffect, useMemo, useState, type FormEvent, type ReactNode } from "react";
import { Link, useLocation, useSearch } from "wouter";
import { ArrowLeft, Lock, TriangleAlert } from "lucide-react";
import { api, ApiError, errorMessage } from "../api/client";
import { storeImport, useSites, useSystem } from "../api/queries";
import type { IISCertificate, IISPlan, IISSetting, IISSite, SiteType } from "../api/types";
import { Button, ButtonLink, Card, Field, Input, Problem, Skeleton, Spinner, cx } from "../components/ui";
import { Disclosure } from "../components/overlay";
import { DomainInput } from "../components/DomainInput";
import { andList, ImportStarting } from "../components/ImportParts";
import { localAddress, nameError, parseDomains, slugify, typeLabel } from "../lib/source";
import { CommandFrom, Part, Rows } from "./DockerReview";
import { WhatThisAppNeeds, blockingLines, blockingMessage, openLines, openWarning } from "../components/Requirements";

type Load = { status: "loading" } | { status: "error"; error: ApiError | null; message: string } | { status: "done"; data: IISSite };

type Errors = Partial<Record<"name" | "domains" | "form", string>>;

/** One screen with what NextServer would make of one IIS site, and the Import button. */
export function IISReview({ site }: { site: string }) {
  // An import started from here (/imports/<id> sends it back here until it made its site).
  const started = new URLSearchParams(useSearch()).get("import");
  const [load, setLoad] = useState<Load>({ status: "loading" });
  const [round, setRound] = useState(0);

  const plan = useCallback(() => {
    setLoad({ status: "loading" });
    api.iisPlan(site).then(
      (data) => {
        setLoad({ status: "done", data });
        setRound((r) => r + 1);
      },
      (e: unknown) => setLoad({ status: "error", error: e instanceof ApiError ? e : null, message: errorMessage(e) }),
    );
  }, [site]);
  useEffect(() => {
    if (!started) plan();
  }, [plan, started]);
  useEffect(() => {
    if (round > 1) window.scrollTo({ top: 0 });
  }, [round]);

  return (
    <div className="mx-auto max-w-2xl">
      <Link href="/sites/new/iis" className="mb-4 inline-flex items-center gap-1.5 rounded-control text-sm font-medium text-muted hover:text-text">
        <ArrowLeft aria-hidden className="size-4" />
        Sites in IIS
      </Link>
      <h1 className="mb-6 break-all text-2xl font-semibold">Import {site}</h1>

      {started && <ImportStarting id={started} />}
      {!started && load.status === "loading" && (
        <Card className="flex flex-col gap-5 px-5 py-6 sm:px-8">
          <p className="flex items-center gap-2 text-[14.5px] text-muted" role="status">
            <Spinner className="size-4" />
            Reading the IIS site…
          </p>
          <Skeleton className="h-4 w-48" />
          <Skeleton className="h-4 w-72" />
        </Card>
      )}
      {!started && load.status === "error" && (
        <Problem
          message={load.message}
          action={load.error?.code === "not_found" ? undefined : "Try again"}
          onAction={plan}
          secondary={
            <ButtonLink href="/sites/new/iis" size="sm" variant="ghost">
              Sites in IIS
            </ButtonLink>
          }
        />
      )}
      {!started && load.status === "done" &&
        (load.data.import ? (
          <ImportStarting id={load.data.import.id} />
        ) : (
          <ReviewForm key={round} data={load.data} onReviewAgain={plan} />
        ))}
    </div>
  );
}

function ReviewForm({ data, onReviewAgain }: { data: IISSite; onReviewAgain: () => void }) {
  const plan = data.plan;
  const [, navigate] = useLocation();
  const sites = useSites();
  const system = useSystem();
  const cannot = plan.kind === "unsupported";

  const [name, setName] = useState(plan.name);
  const [domainRaw, setDomainRaw] = useState(plan.domains.join(", "));
  const [envFiles, setEnvFiles] = useState(false);
  const [errors, setErrors] = useState<Errors>({});
  const [changed, setChanged] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  // What this app needs: Not needed marks, and the one warning while some are open.
  const [notNeeded, setNotNeeded] = useState<string[]>([]);
  const [warned, setWarned] = useState(false);
  const reqBlocked = blockingLines(plan.requirements, notNeeded);
  const reqOpen = openLines(plan.requirements, notNeeded).length;

  const taken = useMemo(() => (sites.data ?? []).map((s) => s.name), [sites.data]);
  const nameProblem = name === plan.name && data.nameTaken ? "Another site already has this name." : null;

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (busy || cannot) return;
    const next: Errors = {};
    const nErr = nameError(name, taken) ?? nameProblem;
    if (nErr) next.name = nErr;
    const { domains, error: dErr } = parseDomains(domainRaw);
    if (dErr) next.domains = dErr;
    if (reqBlocked.length) next.form = blockingMessage(reqBlocked)!;
    setErrors(next);
    if (Object.keys(next).length) return;
    if (reqOpen > 0 && !warned) {
      setWarned(true);
      return;
    }
    setBusy(true);
    setChanged(null);
    try {
      const imp = await api.startIISImport({ kind: "iis", site: plan.site, fingerprint: plan.fingerprint, name, domains, importEnvFiles: envFiles,
        ...(notNeeded.length ? { notNeeded } : {}) });
      storeImport(imp);
      navigate(`/imports/${encodeURIComponent(imp.id)}`);
    } catch (err) {
      setBusy(false);
      if (err instanceof ApiError && err.code === "iis_changed") {
        setChanged(err.message);
        return;
      }
      setErrors(mapError(err));
    }
  }

  if (cannot) {
    return (
      <div className="flex flex-col gap-4">
        <Problem message={plan.reason ?? "This IIS site can't be imported."} />
        <BindingsPart plan={plan} />
      </div>
    );
  }

  return (
    <form onSubmit={submit} noValidate className="flex flex-col gap-6">
      <Card className="flex flex-col gap-7 p-5 sm:p-8">
        <Field
          id="i-name"
          label="Name"
          error={errors.name ?? nameProblem}
          hint={
            <>
              Local address: <span className="font-medium text-text">{localAddress(name, system.data?.proxyPort)}</span>
            </>
          }
        >
          {(p) => (
            <Input
              {...p}
              autoComplete="off"
              spellCheck={false}
              value={name}
              maxLength={40}
              onChange={(e) => {
                setName(slugify(e.target.value));
                setErrors((x) => ({ ...x, name: undefined }));
              }}
            />
          )}
        </Field>

        <CodePart plan={plan} />

        <Field
          id="i-domains"
          label="Domains"
          optional
          error={errors.domains}
          hint={plan.anyName.length > 0 ? `${plan.anyName.join(" ")} Type the names it should answer.` : "Moved to the site when you Switch over."}
        >
          {(p) => (
            <DomainInput
              {...p}
              autoComplete="off"
              spellCheck={false}
              inputMode="url"
              placeholder="www.example.com"
              value={domainRaw}
              onChange={(e) => {
                setDomainRaw(e.target.value);
                setErrors((x) => ({ ...x, domains: undefined }));
              }}
              onBlur={() => setErrors((x) => ({ ...x, domains: parseDomains(domainRaw).error ?? undefined }))}
            />
          )}
        </Field>

        {plan.https && <HTTPSPart plan={plan} />}

        {plan.envFiles.length > 0 && (
          <label className="flex items-start gap-2.5 text-[14px]">
            <input type="checkbox" className="mt-0.5 size-4 shrink-0 accent-accent" checked={envFiles} onChange={(e) => setEnvFiles(e.target.checked)} />
            <span>
              Also use the settings in {andList(plan.envFiles.map((f) => (f.folder ? `${f.folder}/${f.file}` : f.file)))}
              <span className="block text-[13px] text-muted">The PM2 app's own settings win where both set a name.</span>
            </span>
          </label>
        )}

        <SettingsPart settings={plan.settings} />

        <Part title="Switch over stops">
          <ul className="flex flex-col gap-1 text-[14px]">
            {plan.pm2 && (
              <li>
                PM2 app <span className="font-mono text-[13.5px]">{plan.pm2.name}</span>
                <span className="text-[13px] text-muted"> · {plan.pm2.home.user ? `PM2 of ${plan.pm2.home.user}` : plan.pm2.home.path}</span>
              </li>
            )}
            <li>
              IIS site <span className="font-medium">{plan.site}</span>
            </li>
          </ul>
          <p className="text-[13px] text-muted">IIS and PM2 aren't changed until you Switch over.</p>
        </Part>

        {plan.conflicts.length > 0 && <ConflictsPart plan={plan} />}

        <WhatThisAppNeeds
          lines={plan.requirements}
          notNeeded={notNeeded}
          onNotNeeded={(ids) => {
            setNotNeeded(ids);
            setErrors((e) => ({ ...e, form: undefined }));
          }}
        />

        {plan.attention.length > 0 && (
          <Part title="Needs attention">
            <ul className="flex flex-col gap-2">
              {plan.attention.map((a, i) => (
                <li key={i} className="flex items-start gap-2 text-[14px]">
                  <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0 text-muted" />
                  <span>{a.message}</span>
                </li>
              ))}
            </ul>
          </Part>
        )}

        {errors.form && (
          <p role="alert" className="text-sm font-medium text-bad">
            {errors.form}
          </p>
        )}
        {changed && <Problem message={changed} action="Review again" onAction={onReviewAgain} />}

        {!changed && (
          <div className="flex flex-col gap-2 border-t border-line pt-5">
            {warned && reqOpen > 0 && <p role="status" className="text-sm font-medium text-text">{openWarning(reqOpen)}</p>}
            <Button type="submit" variant="primary" size="lg" busy={busy} disabled={reqBlocked.length > 0} className="w-full sm:w-auto sm:self-start">
              {warned && reqOpen > 0 ? "Import anyway" : "Import"}
            </Button>
            <p className="text-[13px] text-muted">
              {reqBlocked.length > 0 ? blockingMessage(reqBlocked) : "IIS keeps serving the site while NextServer imports it."}
            </p>
          </div>
        )}
      </Card>
    </form>
  );
}

/** The folder, what runs it, and how PM2 ran it. */
function CodePart({ plan }: { plan: IISPlan }) {
  const d = plan.detect;
  const kind = d?.type ? [typeLabel[d.type as SiteType] ?? d.type, d.packageManager, d.nodeVersion ? `Node ${d.nodeVersion}` : null].filter(Boolean).join(" · ") : null;
  const rows: [string, ReactNode][] = [];
  if (d?.startCommand) rows.push(["Start", <span className="font-mono text-[13.5px]">{d.startCommand}</span>]);
  if (plan.pm2) rows.push(["PM2 ran", <span className="font-mono text-[13px] text-muted">{plan.pm2.command}</span>]);
  const commands: [string, ReactNode][] = [];
  if (d?.installCommand) commands.push(["Install", <span className="font-mono text-[13.5px]">{d.installCommand}</span>]);
  if (d?.buildCommand) commands.push(["Build", <CommandFrom command={d.buildCommand} from={d.buildCommandFrom} detected={d.detectedBuildCommand} />]);
  if (d?.outputDir) commands.push(["Output folder", <span className="font-mono text-[13.5px]">{d.outputDir}</span>]);
  return (
    <Part title="Code">
      <p className="break-all font-mono text-[13.5px]">{plan.source?.path ?? plan.physicalPath}</p>
      {plan.source?.repo && (
        <p className="text-[13px] text-muted">
          A clone of github.com/{plan.source.repo}
          {plan.source.branch ? ` (${plan.source.branch})` : ""}: the site page offers to link it for automatic deploys.
        </p>
      )}
      {kind && <p className="text-[14.5px]">{kind}</p>}
      {rows.length > 0 && <Rows rows={rows} />}
      {commands.length > 0 && (
        <Disclosure label="Commands" summary={d?.buildCommand ?? undefined}>
          <Rows rows={commands} />
        </Disclosure>
      )}
      {(d?.problems ?? [])
        .filter((p) => p.message)
        .map((p) => (
          <p key={p.code} className={cx("flex items-start gap-2 text-[13.5px]", p.blocking ? "font-medium text-bad" : "text-muted")}>
            <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
            {p.message}
          </p>
        ))}
    </Part>
  );
}

const day = (iso?: string) => (iso ? new Date(iso).toLocaleDateString(undefined, { year: "numeric", month: "short", day: "numeric" }) : "");
const cn = (dn?: string) => /CN=([^,]+)/.exec(dn ?? "")?.[1] ?? dn ?? "";

function certLine(c: IISCertificate): string {
  if (!c.found) return c.problem ?? "Not found in the Windows certificate store.";
  return [`${cn(c.subject)}, issued by ${cn(c.issuer)}`, c.notAfter ? `expires ${day(c.notAfter)}` : null].filter(Boolean).join(" · ");
}

/** HTTPS on this server, with each domain's certificate from IIS. */
function HTTPSPart({ plan }: { plan: IISPlan }) {
  const h = plan.https!;
  return (
    <Part title="HTTPS">
      <p className="text-[14.5px]">
        On this server, port {h.port}
        {h.address ? ` at ${h.address}` : " on all addresses"}
      </p>
      <ul className="flex flex-col gap-1">
        {plan.certificates.map((c) => (
          <li key={`${c.hostname ?? "*"}-${c.thumbprint}`} className="flex flex-col text-[13.5px] sm:flex-row sm:gap-3">
            <span className="shrink-0 font-medium sm:w-56 sm:truncate">{c.hostname ?? "Names you type"}</span>
            <span className={c.found ? "text-muted" : "text-bad"}>{certLine(c)}</span>
          </li>
        ))}
      </ul>
      <p className="text-[13px] text-muted">From the Windows certificate store; renewals are followed.</p>
    </Part>
  );
}

const reasonWords: Record<string, string> = {
  port: "NextServer sets the port.",
  nextserver: "NextServer sets it.",
  pm2: "PM2's own.",
  windows: "Set by Windows for the PM2 user.",
  machine: "Same as this server's own.",
  invalid: "Not a valid setting name.",
};

/** The PM2 app's settings by name; values are never shown. */
function SettingsPart({ settings }: { settings: IISSetting[] }) {
  if (settings.length === 0) return null;
  const kept = settings.filter((s) => s.decision === "kept");
  const dropped = settings.filter((s) => s.decision !== "kept");
  return (
    <section className="flex flex-col gap-1.5">
      <h2 className="text-sm font-medium">Settings</h2>
      <Disclosure label={`${kept.length} ${kept.length === 1 ? "setting" : "settings"}`} summary={dropped.length ? `${dropped.length} left out` : undefined}>
        <div className="flex flex-col gap-4">
          {kept.length > 0 && (
            <p className="flex flex-wrap gap-1.5">
              {kept.map((s) => (
                <span key={s.name} className="inline-flex items-center gap-1 rounded-full border border-line-strong px-2.5 py-0.5 font-mono text-[12px]">
                  {s.secret && <Lock aria-label="secret" className="size-3 text-muted" />}
                  {s.name}
                </span>
              ))}
            </p>
          )}
          {dropped.length > 0 && (
            <div className="flex flex-col gap-1">
              <p className="text-[13px] font-medium text-muted">Left out</p>
              <ul className="flex flex-col gap-1">
                {dropped.map((s) => (
                  <li key={s.name} className="flex flex-col text-[13.5px] sm:flex-row sm:gap-3">
                    <span className="shrink-0 font-mono text-[12.5px] sm:w-56 sm:truncate">{s.name}</span>
                    <span className="text-muted">{reasonWords[s.reason ?? ""] ?? "Left out."}</span>
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>
      </Disclosure>
    </section>
  );
}

/** Other IIS sites on the same ports: Switch over can't free them. */
function ConflictsPart({ plan }: { plan: IISPlan }) {
  const blocking = plan.conflicts.filter((c) => !c.importing);
  return (
    <Part title="Shared ports">
      <ul className="flex flex-col gap-1.5">
        {plan.conflicts.map((c) => (
          <li key={`${c.site}-${c.port}-${c.address ?? ""}`} className="flex items-start gap-2 text-[14px]">
            <TriangleAlert aria-hidden className={cx("mt-0.5 size-4 shrink-0", c.importing ? "text-muted" : "text-bad")} />
            <span>
              <span className="font-medium">{c.site}</span> also uses port {c.port}
              {c.address ? ` at ${c.address}` : ""}
              <span className="text-muted"> · {c.bindings.join(", ")}</span>
              {c.importing && <span className="text-muted"> · being imported too</span>}
            </span>
          </li>
        ))}
      </ul>
      {blocking.length > 0 && (
        <p className="text-[13px] text-muted">Switch over can't free these ports while those sites run. Import them too, or give this site its own IP address.</p>
      )}
    </Part>
  );
}

/** The bindings of a site that can't be imported, so it's clear which one it is. */
function BindingsPart({ plan }: { plan: IISPlan }) {
  if (plan.bindings.length === 0) return null;
  return (
    <Card className="px-5 py-4 sm:px-6">
      <ul className="flex flex-col gap-0.5 text-[13.5px] text-muted">
        {plan.bindings.map((b, i) => (
          <li key={i} className="font-mono">
            {b.protocol}://{b.host || "*"}:{b.port}
            {b.ip ? ` (${b.ip})` : ""}
          </li>
        ))}
      </ul>
    </Card>
  );
}

function mapError(err: unknown): Errors {
  if (!(err instanceof ApiError)) return { form: errorMessage(err) };
  const out: Errors = {};
  for (const [path, msg] of Object.entries(err.fields ?? {})) {
    if (path === "name") out.name = msg;
    else if (path.startsWith("domains")) out.domains = msg;
    else out.form = msg;
  }
  if (err.code === "name_taken" && !out.name) out.name = err.message;
  if (!Object.keys(out).length) out.form = err.message;
  return out;
}
