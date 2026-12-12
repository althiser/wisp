import { useEffect, useId, useMemo, useRef, useState, type FormEvent } from "react";
import { Link, useLocation } from "wouter";
import { ArrowLeft, CircleCheck, ClipboardPaste, HardDriveDownload, Lock, Plus, TriangleAlert, X } from "lucide-react";
import { api, ApiError, errorMessage } from "../api/client";
import { FollowChoice, type Follow } from "../components/TagFollow";
import { storeDeploy, storeSite, useGitHub, useGitHubBranches, useGitHubRepos, useSites, useSystem } from "../api/queries";
import type { BackgroundCandidate, GitHubRepo, Inspection, WorkspaceApp } from "../api/types";
import { Button, Card, Field, Input, Spinner, cx } from "../components/ui";
import { Disclosure } from "../components/overlay";
import { EnvPaste } from "../components/EnvPaste";
import { DomainInput } from "../components/DomainInput";
import { ConfigFields, configToValues, emptyConfig, type ConfigKey, type ConfigValues } from "../components/ConfigFields";
import { canServeLive, describeInspection, localAddress, nameError, nameFromSource, parseDomains, parseSource, slugify, typeLabel } from "../lib/source";
import { timeAgo } from "../lib/format";
import { useInspection } from "../lib/useInspection";
import { WhatThisAppNeeds, blockingLines, blockingMessage, openLines, openWarning } from "../components/Requirements";

interface EnvRow {
  id: number;
  key: string;
  value: string;
}

type Errors = Partial<Record<"name" | "source" | "domain" | "env" | "background" | "form", string>> & { config?: Partial<Record<ConfigKey, string>> };

let rowId = 0;

export function AddSite() {
  const [, navigate] = useLocation();
  const sites = useSites();
  const system = useSystem();

  const [name, setName] = useState("");
  const nameTouched = useRef(false);
  const [sourceRaw, setSourceRaw] = useState("");
  const [branch, setBranch] = useState("");
  const [follow, setFollow] = useState<Follow>("branch");
  const [tagPattern, setTagPattern] = useState("v*");
  const [domainRaw, setDomainRaw] = useState("");
  const [rows, setRows] = useState<EnvRow[]>([]);
  const [useEnvFiles, setUseEnvFiles] = useState(true);
  const [useRedis, setUseRedis] = useState(true);
  // "Serve live from this folder" (static sites from a folder with no build command): on by default.
  const [liveFolder, setLiveFolder] = useState(true);
  // "Deploy automatically when files in this folder change" (local folder sites): off by default.
  const [autoDeployFolder, setAutoDeployFolder] = useState(false);
  const [pasting, setPasting] = useState(false);
  const [config, setConfig] = useState<ConfigValues>(emptyConfig);
  const edited = useRef(new Set<ConfigKey>());
  // The app folder the user picked or typed; "" lets the server pick (in a
  // workspace, its best guess).
  const [appDir, setAppDir] = useState("");
  const [errors, setErrors] = useState<Errors>({});
  const [showSourceError, setShowSourceError] = useState(false);
  const [busy, setBusy] = useState(false);
  // What this app needs: lines marked Not needed here, and the one warning
  // before the first deploy while some are open (SPEC section 21).
  const [notNeeded, setNotNeeded] = useState<string[]>([]);
  const [warned, setWarned] = useState(false);

  const { state: inspect, now: inspectNow } = useInspection(sourceRaw, branch, appDir);

  // With GitHub connected the source field searches the user's repos; a
  // GitHub source then offers its branches (the default preselected).
  const gh = useGitHub();
  const github = gh.data?.state === "connected";
  const repos = useGitHubRepos(github);
  // The source being checked (so branches are asked for once typing pauses, like inspection).
  const checked = "source" in inspect ? inspect.source : null;
  const parsedNow = parseSource(sourceRaw);
  const sameSource = parsedNow && "source" in parsedNow && checked && parsedNow.source.kind === "github" && checked.kind === "github" && parsedNow.source.url === checked.url;
  const repoName = github && sameSource && checked.kind === "github" ? checked.url.replace(/^https:\/\/github\.com\//, "") : null;
  const branches = useGitHubBranches(repoName);

  function changeSource(v: string) {
    if (v !== sourceRaw) setBranch("");
    setSourceRaw(v);
    if (!edited.current.has("rootDir")) setAppDir("");
    setShowSourceError(false);
    setErrors((x) => ({ ...x, source: undefined }));
  }
  const inspection = inspect.status === "done" ? inspect.inspection : null;
  const blocking = inspection?.problems.find((p) => p.blocking) ?? null;
  const warning = inspection?.problems.find((p) => !p.blocking) ?? null;
  // Another source: its requirements are warned about afresh.
  useEffect(() => setWarned(false), [inspection]);

  // Fill detected settings in, keeping anything the user changed.
  useEffect(() => {
    if (!inspection) return;
    const detected = configToValues({
      rootDir: inspection.rootDir,
      installCommand: inspection.installCommand,
      buildCommand: inspection.buildCommand,
      startCommand: inspection.startCommand,
      outputDir: inspection.outputDir,
      nodeVersion: inspection.nodeVersion,
      healthPath: inspection.healthPath,
      releaseCommand: null,
    });
    setConfig((prev) => {
      const next = { ...prev };
      for (const k of Object.keys(detected) as ConfigKey[]) if (!edited.current.has(k)) next[k] = detected[k];
      return next;
    });
    if (!nameTouched.current) setName(nameFromSource(inspect.status === "done" ? inspect.source : inspection.source));
  }, [inspection]);

  // The apps of a workspace source, kept while a new choice is checked so
  // the question does not flicker.
  const [apps, setApps] = useState<WorkspaceApp[] | null>(null);
  // Background candidates seen for this source (each inspection leaves out
  // the app it describes), and which boxes are ticked.
  const [background, setBackground] = useState<BackgroundCandidate[]>([]);
  const [picked, setPicked] = useState<Record<string, boolean>>({});
  const bgSource = useRef("");
  useEffect(() => {
    if (inspect.status === "done") {
      const ws = blocking ? null : (inspection?.workspace ?? null);
      setApps(ws?.apps ?? null);
      const key = JSON.stringify(inspect.source);
      const fresh = key !== bgSource.current;
      bgSource.current = key;
      const found = ws?.background ?? [];
      setBackground((prev) => {
        const base = fresh ? [] : prev;
        return [...base, ...found.filter((c) => !base.some((b) => b.folder === c.folder))];
      });
      setPicked((prev) => {
        const next = fresh ? {} : { ...prev };
        for (const c of found) if (!(c.folder in next)) next[c.folder] = c.suggested;
        return next;
      });
    } else if (inspect.status !== "checking") {
      setApps(null);
      setBackground([]);
      setPicked({});
      bgSource.current = "";
    }
  }, [inspect]);

  // Only web-framework apps can be the website, when there are any.
  const websites = apps ? (apps.some((a) => a.website) ? apps.filter((a) => a.website) : apps) : [];
  const websiteDir = appDir || config.rootDir;
  const bgShown = apps ? background.filter((c) => c.folder !== websiteDir) : [];

  const takenNames = useMemo(() => (sites.data ?? []).map((s) => s.name), [sites.data]);

  const sourceError = (() => {
    if (errors.source) return errors.source;
    if (inspect.status === "invalid" && showSourceError) return inspect.error;
    if (inspect.status === "failed") return inspect.error;
    if (blocking) return blocking.message;
    return null;
  })();

  // The project uses Redis: offer one for the site (ticked); REDIS_URL is then NextServer's to set.
  const redisOffered = !blocking && !!inspection?.needsRedis;
  const redisOn = redisOffered && useRedis;
  const liveOffered = !blocking && !!inspection && canServeLive(inspection.type, inspection.source, config.buildCommand);
  const folderWatchOffered = !blocking && !!inspection && inspection.source.kind === "folder" && !(liveOffered && liveFolder);
  const envKeysToOffer = (blocking ? [] : (inspection?.envKeys ?? [])).filter((k) => !rows.some((r) => r.key === k) && !(redisOn && k === "REDIS_URL"));
  const envHints = new Map((inspection?.envHints ?? []).map((h) => [h.name, h]));
  const envFiles = blocking || inspection?.source.kind !== "folder" ? [] : (inspection?.envFiles ?? []);

  function addRows(vars: { key: string; value: string }[]) {
    setRows((prev) => {
      const next = prev.slice();
      for (const v of vars) {
        const i = next.findIndex((r) => r.key === v.key);
        if (i >= 0) next[i] = { ...next[i]!, value: v.value };
        else next.push({ id: ++rowId, key: v.key, value: v.value });
      }
      return next;
    });
    setPasting(false);
    setErrors((e) => ({ ...e, env: undefined }));
  }

  function addRow(key = "") {
    const id = ++rowId;
    setRows((r) => [...r, { id, key, value: "" }]);
    window.setTimeout(() => document.getElementById(`env-${id}-${key ? "value" : "key"}`)?.focus(), 0);
  }

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (busy) return;
    setShowSourceError(true);
    setBusy(true);
    const next: Errors = {};
    // Detection may still be running; wait for it so the name it suggests
    // counts, instead of reporting an empty name that is about to fill in.
    const s = await inspectNow();
    let finalName = name;
    if (!finalName && !nameTouched.current && s.status === "done") {
      finalName = nameFromSource(s.source);
      setName(finalName);
    }
    const nErr = nameError(finalName, takenNames);
    if (nErr) next.name = nErr;
    const { domains, error: dErr } = parseDomains(domainRaw);
    if (dErr) next.domain = dErr;
    const env: Record<string, string> = {};
    for (const r of rows) {
      const key = r.key.trim();
      if (!key && !r.value) continue;
      if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(key)) {
        next.env = key ? `“${key}” can only use letters, numbers and _, and can't start with a number.` : "Every value needs a name.";
        break;
      }
      env[key] = r.value;
    }

    if (s.status === "empty") next.source = "Enter a folder or a GitHub link.";
    else if (s.status === "invalid" || s.status === "failed") next.source = s.error;
    else if (s.status === "done" && s.inspection.problems.some((p) => p.blocking)) next.source = s.inspection.problems.find((p) => p.blocking)!.message;

    setErrors(next);
    if (Object.keys(next).length || s.status !== "done") {
      setBusy(false);
      focusFirstError(next);
      return;
    }

    const reqLines = s.inspection.requirements ?? [];
    const blocked = blockingLines(reqLines, notNeeded);
    if (blocked.length) {
      setErrors({ form: blockingMessage(blocked)! });
      setBusy(false);
      return;
    }
    if (openLines(reqLines, notNeeded).length > 0 && !warned) {
      setWarned(true);
      setBusy(false);
      return;
    }

    // Only send settings the user changed; the server re-detects the rest.
    const overrides: Record<string, string | null> = {};
    for (const k of edited.current) overrides[k] = config[k].trim() || null;
    if (appDir.trim() && !("rootDir" in overrides)) overrides.rootDir = appDir.trim();
    let source = s.source;
    if (source.kind === "github")
      source = { ...source, branch: branch.trim() || null, tagPattern: follow === "tags" && tagPattern.trim() ? tagPattern.trim() : null };

    setBusy(true);
    const backgroundProcesses = bgShown.filter((c) => picked[c.folder]).map((c) => ({ folder: c.folder }));

    try {
      const r = await api.createSite({
        name: finalName,
        source,
        domains,
        env,
        importEnvFiles: useEnvFiles && envFiles.length > 0,
        ...(redisOn ? { redis: true } : {}),
        ...(notNeeded.length ? { notNeeded } : {}),
        config: {
          ...overrides,
          ...(backgroundProcesses.length ? { backgroundProcesses } : {}),
          ...(liveOffered ? { liveFolder } : {}),
          ...(folderWatchOffered && autoDeployFolder ? { autoDeploy: true } : {}),
        },
      });
      storeSite(r.site);
      storeDeploy(r.deploy);
      navigate(`/sites/${r.site.name}/deploys/${r.deploy.id}`);
    } catch (err) {
      setBusy(false);
      setErrors(mapServerError(err));
    }
  }


  return (
    <div className="mx-auto max-w-2xl">
      <Link href="/" className="mb-4 inline-flex items-center gap-1.5 rounded-control text-sm font-medium text-muted hover:text-text">
        <ArrowLeft aria-hidden className="size-4" />
        Sites
      </Link>
      <h1 className="mb-4 text-2xl font-semibold">Add a site</h1>
      <AddSiteChoice current="new" />

      <Card className="p-5 sm:p-8">
        <form onSubmit={submit} noValidate className="flex flex-col gap-7">
          <Field id="f-name" label="Name" error={errors.name} hint={<>Local address: <span className="font-medium text-text">{localAddress(name, system.data?.proxyPort)}</span></>}>
            {(p) => (
              <Input
                {...p}
                autoFocus
                autoComplete="off"
                spellCheck={false}
                placeholder="my-site"
                value={name}
                maxLength={40}
                onChange={(e) => {
                  nameTouched.current = true;
                  setName(slugify(e.target.value));
                  setErrors((x) => ({ ...x, name: undefined }));
                }}
              />
            )}
          </Field>

          <div className="flex flex-col gap-2">
            <Field
              id="f-source"
              label="Source"
              error={sourceError}
              hint={gh.data && gh.data.state !== "connected" && gh.data.state !== "signing_in" ? "Connect GitHub in Settings for private repos." : undefined}
            >
              {(p) =>
                github ? (
                  <RepoSearch
                    fieldProps={p}
                    value={sourceRaw}
                    repos={repos.data ?? null}
                    loading={repos.loading}
                    error={repos.error?.message ?? null}
                    onType={changeSource}
                    onPick={(r) => {
                      changeSource(r.url);
                      setBranch(r.defaultBranch);
                    }}
                    onBlur={() => {
                      setShowSourceError(true);
                      void inspectNow();
                    }}
                  />
                ) : (
                  <Input
                    {...p}
                    mono
                    autoComplete="off"
                    spellCheck={false}
                    placeholder="C:\Sites\my-site,  https://github.com/you/my-site,  or  127.0.0.1:5173"
                    value={sourceRaw}
                    onChange={(e) => changeSource(e.target.value)}
                    onBlur={() => {
                      setShowSourceError(true);
                      void inspectNow();
                    }}
                  />
                )
              }
            </Field>
            <div className="flex flex-wrap items-center gap-2 text-[12.5px] text-muted">
              <span>Running a local dev server (like Vite or Next dev)?</span>
              <button
                type="button"
                onClick={() => {
                  changeSource("127.0.0.1:5173");
                  window.setTimeout(() => void inspectNow(), 0);
                }}
                className="font-medium text-accent-text hover:underline"
              >
                Forward to a local port (e.g. 127.0.0.1:5173)
              </button>
            </div>
            {repoName && branches.data && (
              <FollowChoice
                repo={repoName}
                follow={follow}
                branch={branch || branches.data.defaultBranch}
                pattern={tagPattern}
                onChange={(p) => {
                  if (p.follow) setFollow(p.follow);
                  if (p.pattern !== undefined) setTagPattern(p.pattern);
                }}
                branchField={
                  <BranchPicker
                    branches={branches.data.branches}
                    value={branch || branches.data.defaultBranch}
                    defaultBranch={branches.data.defaultBranch}
                    onChange={(b) => setBranch(b)}
                  />
                }
              />
            )}
            <InspectLine checking={inspect.status === "checking"} inspection={sourceError ? null : inspection} warning={warning?.message ?? null} />
          </div>

          {apps && (websites.length > 1 || bgShown.length > 0) && (
            <WorkspaceChoice
              websites={websites}
              website={websiteDir}
              onWebsite={(folder) => {
                edited.current.delete("rootDir");
                setAppDir(folder);
                setConfig((c) => ({ ...c, rootDir: folder }));
              }}
              background={bgShown}
              picked={picked}
              onPick={(folder, on) => {
                setPicked((p) => ({ ...p, [folder]: on }));
                setErrors((x) => ({ ...x, background: undefined }));
              }}
              error={errors.background}
            />
          )}

          {redisOffered && (
            <label className="flex items-start gap-3 ns-fade-in">
              <input type="checkbox" className="mt-0.5 size-4 shrink-0 accent-accent" checked={useRedis} onChange={(e) => setUseRedis(e.target.checked)} />
              <span className="flex flex-col gap-0.5">
                <span className="text-[14px] font-medium">This project uses Redis. Set one up for this site.</span>
                <span className="text-[13px] text-muted">Redis is a small, fast database apps use for queues, caching and sign-in sessions. NextServer runs one just for this site.</span>
              </span>
            </label>
          )}

          {liveOffered && (
            <label className="flex items-start gap-3 ns-fade-in">
              <input type="checkbox" className="mt-0.5 size-4 shrink-0 accent-accent" checked={liveFolder} onChange={(e) => setLiveFolder(e.target.checked)} />
              <span className="flex flex-col gap-0.5">
                <span className="text-[14px] font-medium">Serve live from this folder</span>
                <span className="text-[13px] text-muted">Files you add or change in the folder go live right away, without deploying.</span>
              </span>
            </label>
          )}

          {folderWatchOffered && (
            <label className="flex items-start gap-3 ns-fade-in">
              <input type="checkbox" className="mt-0.5 size-4 shrink-0 accent-accent" checked={autoDeployFolder} onChange={(e) => setAutoDeployFolder(e.target.checked)} />
              <span className="flex flex-col gap-0.5">
                <span className="text-[14px] font-medium">Deploy automatically when files in this folder change</span>
                <span className="text-[13px] text-muted">Watches the folder and runs a zero-downtime deploy after edits settle.</span>
              </span>
            </label>
          )}

          <Field id="f-domain" label="Domain" optional error={errors.domain}>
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
                  setErrors((x) => ({ ...x, domain: undefined }));
                }}
                onBlur={() => setErrors((x) => ({ ...x, domain: parseDomains(domainRaw).error ?? undefined }))}
              />
            )}
          </Field>

          <fieldset className="flex flex-col gap-3">
            <legend className="mb-1.5 text-sm font-medium">
              Environment <span className="font-normal text-faint">(optional)</span>
            </legend>
            {rows.length > 0 && (
              <ul className="flex flex-col gap-2" aria-label="Variables">
                {rows.map((r) => (
                  <li key={r.id} className="grid grid-cols-[minmax(0,1fr)_2.25rem] gap-2 border-b border-line pb-2 last:border-0 sm:grid-cols-[minmax(0,2fr)_minmax(0,3fr)_2.25rem] sm:border-0 sm:pb-0 ns-fade-in">
                    <Input
                      id={`env-${r.id}-key`}
                      mono
                      aria-label="Name"
                      placeholder="NAME"
                      spellCheck={false}
                      autoComplete="off"
                      value={r.key}
                      onChange={(e) => {
                        const key = e.target.value.replace(/\s/g, "_");
                        setRows((rs) => rs.map((x) => (x.id === r.id ? { ...x, key } : x)));
                      }}
                    />
                    <Input
                      id={`env-${r.id}-value`}
                      mono
                      className="row-start-2 sm:row-start-auto"
                      aria-label={`Value of ${r.key || "variable"}`}
                      placeholder={envHints.get(r.key)?.example || "value"}
                      title={envHints.get(r.key)?.description || undefined}
                      spellCheck={false}
                      autoComplete="off"
                      value={r.value}
                      onChange={(e) => setRows((rs) => rs.map((x) => (x.id === r.id ? { ...x, value: e.target.value } : x)))}
                    />
                    <Button
                      variant="ghost"
                      className="col-start-2 row-start-1 self-center sm:col-start-3"
                      aria-label={`Remove ${r.key || "variable"}`}
                      onClick={() => setRows((rs) => rs.filter((x) => x.id !== r.id))}
                      icon={<X aria-hidden className="size-4" />}
                    />
                  </li>
                ))}
              </ul>
            )}
            {errors.env && (
              <p role="alert" className="text-[13px] text-bad">
                {errors.env}
              </p>
            )}
            {pasting ? (
              <EnvPaste onParsed={addRows} onCancel={() => setPasting(false)} />
            ) : (
              <div className="flex flex-wrap gap-2">
                <Button size="sm" onClick={() => setPasting(true)} icon={<ClipboardPaste aria-hidden className="size-4" />}>
                  Paste .env
                </Button>
                <Button size="sm" onClick={() => addRow()} icon={<Plus aria-hidden className="size-4" />}>
                  Add variable
                </Button>
              </div>
            )}
            {envKeysToOffer.length > 0 && !pasting && (
              <div className="flex flex-wrap items-center gap-1.5 text-[13px] text-muted ns-fade-in">
                <span className="mr-1">Expected by this site:</span>
                {envKeysToOffer.map((k) => (
                  <button
                    key={k}
                    type="button"
                    onClick={() => addRow(k)}
                    title={envHints.get(k)?.description || undefined}
                    className="inline-flex items-center gap-1 rounded-full border border-line-strong px-2.5 py-0.5 font-mono text-[12px] text-text hover:border-accent hover:text-accent-text"
                  >
                    <Plus aria-hidden className="size-3" />
                    {k}
                  </button>
                ))}
              </div>
            )}
            {envFiles.length > 0 && (
              <label className="flex items-start gap-2 text-[13.5px] ns-fade-in">
                <input type="checkbox" className="mt-0.5" checked={useEnvFiles} onChange={(e) => setUseEnvFiles(e.target.checked)} />
                <span>
                  Use the settings in{" "}
                  {envFiles.map((f, i) => (
                    <span key={`${f.folder}/${f.file}`}>
                      {i > 0 && ", "}
                      <span className="font-mono text-[12.5px]">{f.folder ? `${f.folder}/${f.file}` : f.file}</span> ({f.names})
                    </span>
                  ))}
                  <span className="block text-muted">Values you enter above win.</span>
                </span>
              </label>
            )}
          </fieldset>

          {!blocking && (
            <WhatThisAppNeeds
              lines={inspection?.requirements}
              notNeeded={notNeeded}
              onNotNeeded={(ids) => {
                setNotNeeded(ids);
                setErrors((e) => ({ ...e, form: undefined }));
              }}
            />
          )}

          <div className="border-t border-line pt-5">
            <Disclosure label="Advanced" forceOpen={!!errors.config && Object.keys(errors.config).length > 0}>
              {inspection && !blocking ? (
                <div className="flex flex-col gap-5">
                  {inspection.source.kind === "github" && !(repoName && branches.data) && (
                    <Field label="Branch">
                      {(p) => (
                        <Input
                          {...p}
                          mono
                          spellCheck={false}
                          autoComplete="off"
                          value={branch || (inspection.source.kind === "github" ? inspection.source.branch : "")}
                          onChange={(e) => setBranch(e.target.value)}
                        />
                      )}
                    </Field>
                  )}
                  {inspection.buildCommandFrom === "package.json" && inspection.packageBuildCommand && !edited.current.has("buildCommand") && (
                    <p className="text-[13px] text-muted">
                      The build command is the project's own build script (package.json).{" "}
                      <button
                        type="button"
                        className="font-medium text-accent-text hover:underline"
                        onClick={() => {
                          edited.current.add("buildCommand");
                          setConfig((c) => ({ ...c, buildCommand: inspection.packageBuildCommand! }));
                        }}
                      >
                        Build only this app instead
                      </button>
                      <code className="mt-1 block break-all font-mono text-[12.5px]">{inspection.packageBuildCommand}</code>
                    </p>
                  )}
                  <ConfigFields
                    type={inspection.type}
                    values={config}
                    errors={errors.config ?? {}}
                    workspace={(inspection.workspace?.apps.length ?? 0) > 0}
                    onChange={(k, v) => {
                      edited.current.add(k);
                      if (k === "rootDir") setAppDir(v);
                      setConfig((c) => ({ ...c, [k]: v }));
                    }}
                  />
                </div>
              ) : (
                <p className="text-sm text-muted">{inspect.status === "checking" ? "Checking the source…" : "Enter a source first."}</p>
              )}
            </Disclosure>
          </div>

          {errors.form && (
            <p role="alert" className="text-sm font-medium text-bad">
              {errors.form}
            </p>
          )}

          {warned && !blocking && openLines(inspection?.requirements, notNeeded).length > 0 && (
            <p role="status" className="text-sm font-medium text-text">
              {openWarning(openLines(inspection?.requirements, notNeeded).length)}
            </p>
          )}

          <Button type="submit" variant="primary" size="lg" busy={busy} className="w-full sm:w-auto sm:self-start">
            {warned && openLines(inspection?.requirements, notNeeded).length > 0 ? "Add site anyway" : "Add site"}
          </Button>
        </form>
      </Card>
    </div>
  );
}

/** The ways to add a site: from its code, or by importing it from Docker or IIS on this PC. */
export function AddSiteChoice({ current }: { current: "new" | "docker" | "iis" }) {
  const item = (href: string, label: string, active: boolean) => (
    <Link
      href={href}
      aria-current={active ? "page" : undefined}
      className={cx(
        "flex-1 rounded-[6px] px-3 py-1.5 text-center text-sm font-medium transition-colors sm:flex-none",
        active ? "bg-surface text-text shadow-card" : "text-muted hover:text-text",
      )}
    >
      {label}
    </Link>
  );
  return (
    <nav aria-label="How to add the site" className="mb-6 flex rounded-control border border-line bg-subtle p-0.5 sm:inline-flex">
      {item("/sites/new", "Folder or GitHub", current === "new")}
      {item("/sites/new/docker", "Import from Docker", current === "docker")}
      {item("/sites/new/iis", "Import from IIS", current === "iis")}
    </nav>
  );
}

/** Looks like a folder path or a link rather than a search. */
const looksTyped = (q: string) => /^([a-z]:|\\\\|https?:|git@|(www\.)?github\.com\/)/i.test(q.trim());

/**
 * The source field while GitHub is connected: typing searches the repos
 * NextServer may read (a suggestion list), and a folder path or link can
 * still be typed as before.
 */
export function RepoSearch({
  fieldProps,
  value,
  repos,
  loading,
  error,
  onType,
  onPick,
  onBlur,
  placeholder = "Search your repos, or C:\Sites\my-site",
  noMatch = "No repo matches. A folder path or GitHub link works too.",
}: {
  placeholder?: string;
  /** Said when nothing matches what was typed. */
  noMatch?: string;
  fieldProps: { id: string; "aria-describedby"?: string; invalid: boolean };
  value: string;
  repos: GitHubRepo[] | null;
  loading: boolean;
  error: string | null;
  onType: (v: string) => void;
  onPick: (r: GitHubRepo) => void;
  onBlur: () => void;
}) {
  const [open, setOpen] = useState(false);
  const [active, setActive] = useState(0);
  const listId = useId();
  const q = value.trim().toLowerCase();
  const typed = looksTyped(value);
  const matches = useMemo(() => {
    if (!repos) return [];
    const list = q
      ? repos.filter((r) => r.fullName.toLowerCase().includes(q))
      : [...repos].sort((a, b) => (b.pushedAt ?? "").localeCompare(a.pushedAt ?? ""));
    return list.slice(0, 8);
  }, [repos, q]);
  const show = open && !typed;
  const pick = (r: GitHubRepo) => {
    onPick(r);
    setOpen(false);
  };

  return (
    <div className="relative">
      <Input
        {...fieldProps}
        mono
        role="combobox"
        aria-expanded={show}
        aria-controls={listId}
        aria-autocomplete="list"
        aria-activedescendant={show && matches[active] ? `${listId}-${active}` : undefined}
        autoComplete="off"
        spellCheck={false}
        placeholder={placeholder}
        value={value}
        onFocus={() => {
          if (!value) setOpen(true);
        }}
        onChange={(e) => {
          onType(e.target.value);
          setActive(0);
          setOpen(true);
        }}
        onKeyDown={(e) => {
          if (!show) {
            if (e.key === "ArrowDown") setOpen(true);
            return;
          }
          if (e.key === "ArrowDown" || e.key === "ArrowUp") {
            e.preventDefault();
            const d = e.key === "ArrowDown" ? 1 : -1;
            setActive((i) => (matches.length ? (i + d + matches.length) % matches.length : 0));
          } else if (e.key === "Enter" && matches[active]) {
            e.preventDefault();
            pick(matches[active]!);
          } else if (e.key === "Escape") {
            e.preventDefault();
            setOpen(false);
          }
        }}
        onBlur={() => {
          setOpen(false);
          onBlur();
        }}
      />
      {show && (
        <ul
          id={listId}
          role="listbox"
          aria-label="Your repos"
          className="absolute inset-x-0 top-full z-30 mt-1 max-h-80 overflow-y-auto rounded-card border border-line bg-surface py-1 shadow-pop ns-fade-in"
        >
          {matches.map((r, i) => (
            <li
              key={r.fullName}
              id={`${listId}-${i}`}
              role="option"
              aria-selected={i === active}
              onMouseDown={(e) => e.preventDefault()}
              onMouseEnter={() => setActive(i)}
              onClick={() => pick(r)}
              className={cx("flex cursor-pointer items-center gap-2.5 px-3 py-2 text-[14px]", i === active && "bg-subtle")}
            >
              {r.private ? <Lock aria-label="Private" className="size-3.5 shrink-0 text-muted" /> : <span aria-hidden className="size-3.5 shrink-0" />}
              <span className="min-w-0 flex-1 truncate">
                <span className="text-muted">{r.owner}/</span>
                <span className="font-medium">{r.name}</span>
              </span>
              {r.pushedAt && <span className="shrink-0 text-[12.5px] text-faint">{timeAgo(r.pushedAt)}</span>}
            </li>
          ))}
          {!matches.length && (
            <li className="px-3 py-2 text-[13.5px] text-muted">
              {error ?? (loading || !repos ? "Loading your repos…" : q ? noMatch : "No repos yet. Choose them in Settings.")}
            </li>
          )}
        </ul>
      )}
    </div>
  );
}

export function BranchPicker({ branches, value, defaultBranch, onChange }: { branches: string[]; value: string; defaultBranch: string; onChange: (b: string) => void }) {
  const id = useId();
  const list = branches.includes(value) ? branches : [value, ...branches];
  return (
    <div className="flex items-center gap-3 ns-fade-in">
      <label htmlFor={id} className="shrink-0 text-[13.5px] text-muted">
        Branch
      </label>
      <select
        id={id}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        className="h-9 min-w-0 max-w-full rounded-control border border-line-strong bg-surface px-2.5 font-mono text-[13.5px] text-text focus-visible:border-accent focus-visible:outline-2 focus-visible:outline-accent focus-visible:outline-solid"
      >
        {list.map((b) => (
          <option key={b} value={b}>
            {b === defaultBranch ? `${b} (default)` : b}
          </option>
        ))}
      </select>
    </div>
  );
}

function InspectLine({ checking, inspection, warning }: { checking: boolean; inspection: Inspection | null; warning: string | null }) {
  if (checking) {
    return (
      <p className="flex items-center gap-2 text-[13px] text-muted" role="status">
        <Spinner className="size-3.5" />
        Checking…
      </p>
    );
  }
  if (!inspection) return null;
  return (
    <div className="flex flex-col gap-1 ns-fade-in" role="status">
      <p className="flex items-center gap-2 text-[13px] font-medium text-ok">
        <CircleCheck aria-hidden className="size-4" />
        {describeInspection(inspection)}
      </p>
      {warning && (
        <p className={cx("flex items-center gap-2 text-[13px] text-muted")}>
          <TriangleAlert aria-hidden className="size-4 shrink-0" />
          {warning}
        </p>
      )}
      {inspection.repoSize?.warning && <RepoSizeNote text={inspection.repoSize.warning} />}
    </div>
  );
}

/** A large repo's size note: information, not a problem. */
export function RepoSizeNote({ text }: { text: string }) {
  return (
    <p className="flex items-start gap-2 text-[13px] text-muted">
      <HardDriveDownload aria-hidden className="mt-0.5 size-4 shrink-0" />
      <span>{text}</span>
    </p>
  );
}

/**
 * What was found in a workspace: the website (a choice when there are
 * several; the best guess is preselected) and what else can run in the
 * background (suggested ones ticked).
 */
function WorkspaceChoice({
  websites,
  website,
  onWebsite,
  background,
  picked,
  onPick,
  error,
}: {
  websites: WorkspaceApp[];
  website: string;
  onWebsite: (folder: string) => void;
  background: BackgroundCandidate[];
  picked: Record<string, boolean>;
  onPick: (folder: string, on: boolean) => void;
  error?: string;
}) {
  const only = websites.length === 1 ? websites[0]! : null;
  return (
    <div className="flex flex-col gap-5 ns-fade-in">
      {only ? (
        <div className="flex flex-col">
          <p className="mb-1.5 text-sm font-medium">Website</p>
          <p className="truncate text-[14px]">
            {only.name || only.folder} <span className="text-[13px] text-muted">· <span className="font-mono">{only.folder}</span></span>
          </p>
        </div>
      ) : (
        <AppChoice apps={websites} value={website} onChange={onWebsite} />
      )}
      {background.length > 0 && (
        <fieldset className="flex flex-col">
          <legend className="mb-1.5 text-sm font-medium">Also run in the background</legend>
          <div className="flex flex-col gap-1">
            {background.map((c) => (
              <label key={c.folder} className="flex min-w-0 cursor-pointer items-center gap-3 py-1">
                <input
                  type="checkbox"
                  checked={!!picked[c.folder]}
                  onChange={(e) => onPick(c.folder, e.target.checked)}
                  className="size-4 shrink-0 accent-accent"
                />
                <span className="min-w-0 truncate text-[14px]">
                  {c.process} <span className="text-[13px] text-muted">· <span className="font-mono">{c.folder}</span></span>
                </span>
              </label>
            ))}
          </div>
          {error && (
            <p role="alert" className="mt-1 text-[13px] text-bad">
              {error}
            </p>
          )}
        </fieldset>
      )}
    </div>
  );
}

/** The website of a workspace with several web apps; the best guess comes first and is preselected. */
function AppChoice({ apps, value, onChange }: { apps: WorkspaceApp[]; value: string; onChange: (folder: string) => void }) {
  return (
    <fieldset className="flex flex-col">
      <legend className="mb-1.5 text-sm font-medium">Website</legend>
      <div className="grid gap-2 sm:grid-cols-2">
        {apps.map((a) => {
          const checked = a.folder === value;
          return (
            <label
              key={a.folder}
              className={cx(
                "flex cursor-pointer items-start gap-3 rounded-control border px-3.5 py-3 transition-colors",
                checked ? "border-accent bg-accent-soft" : "border-line-strong hover:border-accent",
              )}
            >
              <input
                type="radio"
                name="app"
                value={a.folder}
                checked={checked}
                onChange={() => onChange(a.folder)}
                className="mt-0.5 size-4 shrink-0 accent-accent"
              />
              <span className="flex min-w-0 flex-col">
                <span className="truncate text-[14px] font-medium">{a.name || a.folder}</span>
                <span className="truncate text-[13px] text-muted">
                  <span className="font-mono">{a.folder}</span> · {typeLabel[a.type]}
                </span>
              </span>
            </label>
          );
        })}
      </div>
    </fieldset>
  );
}

function mapServerError(err: unknown): Errors {
  if (!(err instanceof ApiError)) return { form: errorMessage(err) };
  const out: Errors = {};
  const config: Partial<Record<ConfigKey, string>> = {};
  for (const [path, msg] of Object.entries(err.fields ?? {})) {
    if (path === "name") out.name = msg;
    else if (path.startsWith("source")) out.source = msg;
    else if (path.startsWith("domains")) out.domain = msg;
    else if (path.startsWith("env")) out.env = msg;
    else if (path.startsWith("config.backgroundProcesses")) out.background = msg;
    else if (path === "redis" || path === "config.liveFolder") out.form = msg;
    else if (path.startsWith("config.")) config[path.slice(7) as ConfigKey] = msg;
  }
  if (Object.keys(config).length) out.config = config;
  if (err.code === "source_problem" && !out.source) out.source = err.message;
  if (!Object.keys(out).length) out.form = err.message;
  return out;
}

function focusFirstError(e: Errors) {
  const id = e.name ? "f-name" : e.source ? "f-source" : e.domain ? "f-domain" : null;
  if (id) document.getElementById(id)?.focus();
}
