import { useCallback, useEffect, useMemo, useState, type FormEvent, type ReactNode } from "react";
import { Link, useLocation, useSearch } from "wouter";
import { ArrowLeft, ArrowUpRight, CircleCheck, RotateCw, TriangleAlert } from "lucide-react";
import { api, ApiError, errorMessage } from "../api/client";
import { storeGitHub, storeImport, storePostgres, useGitHub, useGitHubBranches, useGitHubRepos, usePostgres, useSites, useSystem } from "../api/queries";
import type { DockerPlanResponse, GitHub, GitHubAccess, ImportSource, Plan, PlanSetting, Postgres } from "../api/types";
import { Button, ButtonLink, Card, Field, Input, Problem, Skeleton, Spinner, cx } from "../components/ui";
import { Disclosure } from "../components/overlay";
import { DomainInput } from "../components/DomainInput";
import { ImportStarting, roleLabel, sizeText } from "../components/ImportParts";
import { localAddress, nameError, parseDomains, slugify, typeLabel } from "../lib/source";
import { formatBytes, shortSha } from "../lib/format";
import { BranchPicker, RepoSearch, RepoSizeNote } from "./AddSite";
import { FollowChoice, type Follow } from "../components/TagFollow";
import { SignIn } from "./GitHubSettings";
import { WhatThisAppNeeds, blockingLines, blockingMessage, openLines, openWarning } from "../components/Requirements";
import { RestoreFromFileDialog } from "../components/DatabaseElsewhere";

type Load = { status: "loading" } | { status: "error"; error: ApiError | null; message: string } | { status: "done"; data: DockerPlanResponse };

type Errors = Partial<Record<"name" | "source" | "repo" | "branch" | "domains" | "withoutDatabase" | "form", string>>;

/** One screen with everything the scan found for one compose project, and the Import button. */
export function DockerReview({ project }: { project: string }) {
  // An import started from here (/imports/<id> sends it back here until it made its site).
  const started = new URLSearchParams(useSearch()).get("import");
  const [load, setLoad] = useState<Load>({ status: "loading" });
  // Bumped by "Review again": the form starts over from the new plan.
  const [round, setRound] = useState(0);

  const scan = useCallback(() => {
    setLoad({ status: "loading" });
    api.dockerPlan(project).then(
      (data) => {
        setLoad({ status: "done", data });
        setRound((r) => r + 1);
      },
      (e: unknown) => setLoad({ status: "error", error: e instanceof ApiError ? e : null, message: errorMessage(e) }),
    );
  }, [project]);

  useEffect(() => {
    if (!started) scan();
  }, [scan, started]);
  // A new scan starts at the top of the page.
  useEffect(() => {
    if (round > 1) window.scrollTo({ top: 0 });
  }, [round]);

  return (
    <div className="mx-auto max-w-2xl">
      <Link href="/sites/new/docker" className="mb-4 inline-flex items-center gap-1.5 rounded-control text-sm font-medium text-muted hover:text-text">
        <ArrowLeft aria-hidden className="size-4" />
        Sites in Docker
      </Link>
      <h1 className="mb-6 break-all text-2xl font-semibold">Import {project}</h1>

      {started && <ImportStarting id={started} />}
      {!started && load.status === "loading" && <Reading />}
      {!started && load.status === "error" &&
        (load.error?.code === "not_found" ? (
          <Problem
            message={load.message}
            secondary={
              <ButtonLink href="/sites/new/docker" size="sm" variant="ghost">
                Sites in Docker
              </ButtonLink>
            }
          />
        ) : (
          <Problem message={load.message} action="Try again" onAction={scan} />
        ))}
      {!started && load.status === "done" &&
        (load.data.import ? (
          <ImportStarting id={load.data.import.id} />
        ) : (
          <ReviewForm key={round} data={load.data} onReviewAgain={scan} />
        ))}
    </div>
  );
}

function Reading() {
  return (
    <Card className="flex flex-col gap-5 px-5 py-6 sm:px-8">
      <p className="flex items-center gap-2 text-[14.5px] text-muted" role="status">
        <Spinner className="size-4" />
        Reading the Docker site…
      </p>
      <Skeleton className="h-4 w-48" />
      <Skeleton className="h-4 w-72" />
      <Skeleton className="h-4 w-60" />
    </Card>
  );
}

/** Settings in the order the review lists them. */
const decisionOrder = ["replaced", "kept", "dropped"] as const;

const replaceWords: Record<string, string> = {
  database: "The site's own database",
  redis: "The site's built-in Redis",
  storage_path: "A path in the site's storage folder",
  database_user: "The site's database user",
  database_password: "The site's database password",
  database_name: "The site's database name",
  database_port: "The site's database port",
};

/** "owner/repo" from what was typed or picked; null when it isn't one. */
function repoName(raw: string): string | null {
  const t = raw.trim().replace(/^https?:\/\/(www\.)?github\.com\//i, "").replace(/\.git$/i, "").replace(/\/+$/, "");
  return /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(t) ? t : null;
}

/**
 * The review form's edits, kept for this browser tab per project so a reload,
 * a new scan or a trip to Settings doesn't lose them. Cleared once the
 * import starts.
 */
type SavedReview = {
  name?: string;
  repoRaw?: string;
  branch?: string;
  domainRaw?: string;
  volumes?: Record<string, boolean>;
  withoutDb?: boolean;
  emptyDb?: boolean;
  source?: ImportSource | null;
};
const savedKey = (project: string) => `nextserver.dockerReview.${project}`;
function readSaved(project: string): SavedReview {
  try {
    const raw = window.sessionStorage.getItem(savedKey(project));
    const v: unknown = raw ? JSON.parse(raw) : null;
    return v && typeof v === "object" ? (v as SavedReview) : {};
  } catch {
    return {};
  }
}
function writeSaved(project: string, v: SavedReview) {
  try {
    window.sessionStorage.setItem(savedKey(project), JSON.stringify(v));
  } catch {
    // Storage blocked or full: the form still works, it just isn't kept.
  }
}
function clearSaved(project: string) {
  try {
    window.sessionStorage.removeItem(savedKey(project));
  } catch {
    // Nothing to clear.
  }
}
const str = (v: unknown): string | undefined => (typeof v === "string" ? v : undefined);

/** The project prefix compose puts on a volume's name ("shop_uploads" → "uploads"). */
const shortVolume = (name: string, project: string) => (name.startsWith(project + "_") ? name.slice(project.length + 1) : name);

function ReviewForm({ data, onReviewAgain }: { data: DockerPlanResponse; onReviewAgain: () => void }) {
  const plan = data.plan;
  const [, navigate] = useLocation();
  const sites = useSites();
  const system = useSystem();
  const pg = usePostgres();
  const gh = useGitHub();
  const github = gh.data?.state === "connected";
  const repos = useGitHubRepos(github);

  const missing = plan.missing ?? [];
  const needRepo = missing.includes("repo");
  const needBranch = missing.includes("branch");
  const cannot = plan.verdict === "cannot_import";

  // Edits made before a reload, a new scan or a trip to Settings.
  const [saved] = useState(() => readSaved(plan.project));
  const [name, setName] = useState(str(saved.name) ?? plan.name);
  const [repoRaw, setRepoRaw] = useState(str(saved.repoRaw) ?? "");
  const [branch, setBranch] = useState(str(saved.branch) ?? "");
  const [domainRaw, setDomainRaw] = useState(str(saved.domainRaw) ?? (plan.domains ?? []).map((d) => d.host).join(", "));
  const [volumes, setVolumes] = useState<Record<string, boolean>>(() =>
    Object.fromEntries((plan.volumes ?? []).map((v) => [v.name, typeof saved.volumes?.[v.name] === "boolean" ? saved.volumes[v.name]! : v.copy])),
  );
  const [withoutDb, setWithoutDb] = useState(saved.withoutDb === true && plan.database?.verdict === "check_failed");
  // A database setting names an address no container publishes: keep it
  // (the default) or set up an empty database instead.
  const [emptyDb, setEmptyDb] = useState(saved.emptyDb === true && !plan.database && !!plan.databaseAddress);
  const [restoreFileOpen, setRestoreFileOpen] = useState(false);
  const [errors, setErrors] = useState<Errors>({});
  const [changed, setChanged] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  // What this app needs: Not needed marks, and the one warning while some are open.
  const [notNeeded, setNotNeeded] = useState<string[]>([]);
  const [warned, setWarned] = useState(false);
  const reqBlocked = blockingLines(plan.requirements, notNeeded);
  const reqOpen = openLines(plan.requirements, notNeeded).length;

  // A GitHub source: whether NextServer can read the repo, and where the
  // code comes from (GitHub, or the build folder for now).
  const fromGitHub = plan.source.kind === "github";
  const hasFolder = !!plan.source.path && (plan.source.kind === "folder" || plan.source.from === "git_clone");
  const [access, setAccess] = useState<GitHubAccess | null>(data.github);
  const [checking, setChecking] = useState(false);
  // The clone's branch is gone from GitHub: the review asks for another one.
  const [branchGone, setBranchGone] = useState(fromGitHub && data.github?.state === "branch_missing");
  const [knownDefault, setKnownDefault] = useState<string | null>(data.github?.defaultBranch ?? null);

  // The repo whose branches the picker lists: the plan's, or the one chosen here.
  const chosenRepo = needRepo ? repoName(repoRaw) : (plan.source.repo ?? null);
  const branches = useGitHubBranches(github && chosenRepo && (needRepo || needBranch || branchGone) ? chosenRepo : null);
  const askBranch = needBranch || (needRepo && !!chosenRepo) || branchGone;
  const repoDefault = branches.data?.defaultBranch ?? (needRepo ? null : knownDefault);

  // Tags: the branch by default; the review offers to follow tags instead
  // when the repo has any.
  const [follow, setFollow] = useState<Follow>("branch");
  const [tagPattern, setTagPattern] = useState("v*");
  const [hasTags, setHasTags] = useState(false);
  useEffect(() => {
    setHasTags(false);
    if (!chosenRepo) return;
    const [o = "", r = ""] = chosenRepo.split("/");
    let live = true;
    api
      .githubTags(o, r, "*")
      .then((t) => live && setHasTags(t.tags.length > 0))
      .catch(() => undefined);
    return () => {
      live = false;
    };
  }, [chosenRepo]);

  const [source, setSource] = useState<ImportSource | null>(() => {
    if (!fromGitHub) return null;
    if (saved.source === "folder" && hasFolder) return "folder";
    return !data.github || data.github.canDeploy ? "github" : null;
  });
  // The branch the review checks and deploys: the one chosen here (or the
  // repo's default) when the plan has none or its branch is gone.
  const checkBranch = needBranch || branchGone ? branch.trim() || repoDefault || null : (plan.source.branch ?? null);
  const recheck = useCallback(async () => {
    if (!fromGitHub || !plan.source.repo) return;
    setChecking(true);
    try {
      const a = await api.dockerGitHub(plan.source.repo, checkBranch, plan.source.commit ?? null);
      setAccess(a);
      if (a.state === "branch_missing") setBranchGone(true);
      if (a.defaultBranch) setKnownDefault(a.defaultBranch);
      setSource((s) => (s === null && a.canDeploy ? "github" : s));
      setErrors((x) => ({ ...x, source: undefined, branch: undefined }));
    } catch (e) {
      // Recorded as an answer for this branch, so it isn't asked again by itself.
      setAccess((a) => (a ? { ...a, branch: checkBranch, state: "error", canDeploy: false, message: errorMessage(e) } : a));
    } finally {
      setChecking(false);
    }
  }, [fromGitHub, plan.source.repo, plan.source.commit, checkBranch]);
  // After "Connect GitHub" completes (here or elsewhere), check again by itself.
  const ghState = gh.data?.state;
  const [lastGhState, setLastGhState] = useState(ghState);
  useEffect(() => {
    if (ghState === lastGhState) return;
    setLastGhState(ghState);
    // Only a change to connected (not the first load of the connection).
    if (lastGhState && ghState === "connected" && access && !access.canDeploy) void recheck();
  }, [ghState, lastGhState, access, recheck]);
  // A detached HEAD, or a branch gone from GitHub: once a branch is chosen
  // (the repo's default at first), check it and compare it with Docker's commit.
  useEffect(() => {
    if (!(needBranch || branchGone) || !checkBranch || !access || access.branch === checkBranch) return;
    if (!branchGone && !access.canDeploy) return;
    const t = window.setTimeout(() => void recheck(), 500);
    return () => window.clearTimeout(t);
  }, [needBranch, branchGone, checkBranch, access, recheck]);

  // Keep the edits for this tab (see SavedReview).
  useEffect(() => {
    writeSaved(plan.project, { name, repoRaw, branch, domainRaw, volumes, withoutDb, emptyDb, source });
  }, [plan.project, name, repoRaw, branch, domainRaw, volumes, withoutDb, emptyDb, source]);

  const taken = useMemo(() => (sites.data ?? []).map((s) => s.name), [sites.data]);
  const nameProblem = name === plan.name && data.nameTaken ? "Another site already has this name." : null;

  const db = plan.database;
  const dbCopied = !!db && db.verdict === "ok";
  const dbAddress = db ? undefined : plan.databaseAddress;
  const pgOff = (dbCopied || (!!dbAddress && emptyDb)) && pg.data && pg.data.state !== "running";
  // "Turn on the database server" was pressed: once it runs, the plan is
  // checked again quietly (the form stays as it is).
  const [pgTurningOn, setPgTurningOn] = useState(false);
  useEffect(() => {
    if (!pgTurningOn || pg.data?.state !== "running") return;
    setPgTurningOn(false);
    api.dockerPlan(plan.project).then(
      (fresh) => {
        if (fresh.plan.fingerprint !== plan.fingerprint) setChanged("The Docker site changed while the database server started. Review it again.");
      },
      () => {
        // The Import button checks again anyway.
      },
    );
  }, [pgTurningOn, pg.data?.state, plan.project, plan.fingerprint]);

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (busy || cannot) return;
    const next: Errors = {};
    const nErr = nameError(name, taken) ?? nameProblem;
    if (nErr) next.name = nErr;
    const repo = needRepo ? repoName(repoRaw) : null;
    if (needRepo && !repo) next.repo = repoRaw.trim() ? "Use the repo's name, like you/site, or its GitHub link." : "Choose the GitHub repo this site is built from.";
    const branchValue = askBranch ? branch.trim() || (repoDefault ?? "") : "";
    const chosen: ImportSource | undefined = fromGitHub ? (source ?? (hasFolder ? undefined : "github")) : undefined;
    if (fromGitHub && !chosen)
      next.source = branchGone ? "Choose a branch that exists on GitHub, or import from the folder." : "Connect GitHub so NextServer can read the repo, or import from the folder for now.";
    if ((needBranch || branchGone) && !branchValue && chosen !== "folder") next.branch = "Choose the branch to deploy.";
    const { domains, error: dErr } = parseDomains(domainRaw);
    if (dErr) next.domains = dErr;
    if (db?.verdict === "check_failed" && !withoutDb) next.withoutDatabase = "Tick this to import the site without its database.";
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
      const imp = await api.startImport({
        project: plan.project,
        fingerprint: plan.fingerprint,
        name,
        ...(chosen ? { source: chosen } : {}),
        repo,
        branch: askBranch && branchValue ? branchValue : null,
        tagPattern: chosen !== "folder" && follow === "tags" && tagPattern.trim() ? tagPattern.trim() : null,
        volumes,
        withoutDatabase: db?.verdict === "check_failed" ? withoutDb : false,
        emptyDatabase: !!dbAddress && emptyDb,
        domains,
        ...(notNeeded.length ? { notNeeded } : {}),
      });
      storeImport(imp);
      clearSaved(plan.project);
      navigate(`/imports/${encodeURIComponent(imp.id)}`);
    } catch (err) {
      setBusy(false);
      if (err instanceof ApiError && err.code === "docker_changed") {
        setChanged(err.message);
        return;
      }
      setErrors(mapImportError(err));
    }
  }

  const branchPicker = branches.data ? (
    <BranchPicker
      branches={branches.data.branches}
      value={branch || branches.data.defaultBranch}
      defaultBranch={branches.data.defaultBranch}
      onChange={(b) => {
        setBranch(b);
        setErrors((x) => ({ ...x, branch: undefined, source: undefined }));
      }}
    />
  ) : (
    <Field id="r-branch" label="Branch" error={errors.branch}>
      {(p) => (
        <Input
          {...p}
          mono
          autoComplete="off"
          spellCheck={false}
          placeholder={repoDefault ?? "main"}
          value={branch}
          onChange={(e) => {
            setBranch(e.target.value);
            setErrors((x) => ({ ...x, branch: undefined, source: undefined }));
          }}
        />
      )}
    </Field>
  );
  const branchError =
    branches.data && errors.branch ? (
      <p role="alert" className="text-[13px] text-bad">
        {errors.branch}
      </p>
    ) : null;

  const sourceRow = (() => {
    const s = plan.source;
    if (s.kind === "github")
      return (
        <>
          <span className="font-mono text-[13.5px]">github.com/{s.repo}</span>
          {s.branch && <span className="text-muted"> · {s.branch} branch</span>}
          {s.commit && <span className="font-mono text-[13px] text-muted"> · {shortSha(s.commit)}</span>}
        </>
      );
    if (s.kind === "folder") return <span className="break-all font-mono text-[13.5px]">{s.path}</span>;
    return null;
  })();

  return (
    <form onSubmit={submit} noValidate className="flex flex-col gap-6">
      {cannot && <Problem message={plan.reason} />}

      <Card className="flex flex-col gap-7 p-5 sm:p-8">
        <Field
          id="r-name"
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
              disabled={cannot}
              onChange={(e) => {
                setName(slugify(e.target.value));
                setErrors((x) => ({ ...x, name: undefined }));
              }}
            />
          )}
        </Field>

        <div className="flex flex-col gap-2">
          {needRepo ? (
            <Field id="r-repo" label="GitHub repo" error={errors.repo} hint={plan.source.reason}>
              {(p) =>
                github ? (
                  <RepoSearch
                    fieldProps={p}
                    value={repoRaw}
                    repos={repos.data ?? null}
                    loading={repos.loading}
                    error={repos.error?.message ?? null}
                    onType={(v) => {
                      setRepoRaw(v);
                      setBranch("");
                      setErrors((x) => ({ ...x, repo: undefined }));
                    }}
                    onPick={(r) => {
                      setRepoRaw(r.fullName);
                      setBranch(r.defaultBranch);
                      setErrors((x) => ({ ...x, repo: undefined }));
                    }}
                    onBlur={() => {}}
                    placeholder="Search your repos, or paste a GitHub link"
                    noMatch="No repo matches. A GitHub link works too."
                  />
                ) : (
                  <Input
                    {...p}
                    mono
                    autoComplete="off"
                    spellCheck={false}
                    placeholder="https://github.com/you/site"
                    value={repoRaw}
                    onChange={(e) => {
                      setRepoRaw(e.target.value);
                      setErrors((x) => ({ ...x, repo: undefined }));
                    }}
                  />
                )
              }
            </Field>
          ) : fromGitHub && access ? (
            <GitHubSourcePart
              plan={plan}
              access={access}
              branch={checkBranch}
              gh={gh.data ?? null}
              hasFolder={hasFolder}
              source={source}
              checking={checking}
              error={errors.source}
              gone={branchGone ? (plan.source.branch ?? access.branch ?? "") : null}
              picker={
                branchGone ? (
                  <>
                    {branchPicker}
                    {branchError}
                  </>
                ) : null
              }
              onCheck={() => void recheck()}
              onSource={(s) => {
                setSource(s);
                setErrors((x) => ({ ...x, source: undefined, branch: undefined }));
              }}
            />
          ) : (
            <div className="flex flex-col gap-1">
              <p className="text-sm font-medium">Source</p>
              <p className="text-[14.5px]">{sourceRow}</p>
              {plan.source.reason && <p className="text-[13px] text-muted">{plan.source.reason}</p>}
            </div>
          )}
          {hasTags && source !== "folder" && chosenRepo ? (
            <FollowChoice
              repo={chosenRepo}
              follow={follow}
              branch={branch || repoDefault || plan.source.branch || ""}
              pattern={tagPattern}
              onChange={(p) => {
                if (p.follow) setFollow(p.follow);
                if (p.pattern !== undefined) setTagPattern(p.pattern);
              }}
              branchField={
                askBranch && !branchGone ? (
                  <>
                    {branchPicker}
                    {branchError}
                  </>
                ) : null
              }
            />
          ) : (
            askBranch &&
            !branchGone &&
            source !== "folder" && (
              <>
                {branchPicker}
                {branchError}
              </>
            )
          )}
        </div>

        <WhatRuns plan={plan} />

        <Field id="r-domains" label="Domains" optional error={errors.domains} hint="Moved to the site when you Switch over.">
          {(p) => (
            <DomainInput
              {...p}
              autoComplete="off"
              spellCheck={false}
              inputMode="url"
              placeholder="www.example.com"
              value={domainRaw}
              disabled={cannot}
              onChange={(e) => {
                setDomainRaw(e.target.value);
                setErrors((x) => ({ ...x, domains: undefined }));
              }}
              onBlur={() => setErrors((x) => ({ ...x, domains: parseDomains(domainRaw).error ?? undefined }))}
            />
          )}
        </Field>

        {db && (
          <Part title="Database">
            <p className="text-[14.5px]">
              PostgreSQL{db.serverVersion ? ` ${db.serverVersion}` : ""} · <span className="font-mono text-[13.5px]">{db.name}</span>
              {db.sizeBytes >= 0 && <span className="text-muted"> · {formatBytes(db.sizeBytes)}</span>}
            </p>
            <p className="text-[13px] text-muted">
              In the container <span className="font-mono">{db.container}</span>
              {(db.extensions ?? []).filter((x) => x !== "plpgsql").length > 0 && <> · uses {(db.extensions ?? []).filter((x) => x !== "plpgsql").join(", ")}</>}
            </p>
            {db.publishedPort ? (
              <p className="text-[13px] text-muted">
                {db.setting} reaches it at <span className="font-mono">{db.host}</span>, the port it publishes on this PC.
              </p>
            ) : null}
            {db.verdict === "ok" && <p className="text-[13.5px] text-text">Copied into a new database on this PC.</p>}
            {db.verdict === "cannot_import" && (
              <p className="flex items-start gap-2 text-[13.5px] font-medium text-bad">
                <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
                <span>
                  {db.reason ?? "This database can't be copied."}
                  {db.serverMajor && db.managedMajor && db.serverMajor > db.managedMajor ? ` (PostgreSQL ${db.serverMajor} here, ${db.managedMajor} in NextServer)` : ""}
                  {(db.missingExtensions ?? []).length > 0 ? ` Missing: ${(db.missingExtensions ?? []).join(", ")}.` : ""}
                </span>
              </p>
            )}
            {db.verdict === "check_failed" && (
              <div className="flex flex-col gap-2">
                <p className="flex items-start gap-2 text-[13.5px] font-medium text-bad">
                  <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
                  {db.reason ?? "NextServer couldn't check this database."}
                </p>
                <label className="flex items-start gap-2.5 text-[14px]">
                  <input
                    type="checkbox"
                    className="mt-0.5 size-4 shrink-0 accent-accent"
                    checked={withoutDb}
                    onChange={(e) => {
                      setWithoutDb(e.target.checked);
                      setErrors((x) => ({ ...x, withoutDatabase: undefined }));
                    }}
                  />
                  <span>Import without the database</span>
                </label>
                {errors.withoutDatabase && (
                  <p role="alert" className="text-[13px] text-bad">
                    {errors.withoutDatabase}
                  </p>
                )}
              </div>
            )}
            {db.verdict !== "ok" && db.verdict !== "cannot_import" && db.verdict !== "check_failed" && db.reason && <p className="text-[13.5px] text-muted">{db.reason}</p>}
            {db.shared && <p className="text-[13px] text-muted">Another Docker project uses this container, so it keeps running after Switch over.</p>}
            {pgOff && pg.data && <TurnOnDatabase pg={pg.data} onStarted={() => setPgTurningOn(true)} />}
            {!pgOff && (
              <div>
                <Button size="sm" variant="ghost" onClick={() => setRestoreFileOpen(true)}>
                  Use a backup file instead
                </Button>
              </div>
            )}
          </Part>
        )}

        {dbAddress && (
          <Part title="Database">
            <p className="flex items-start gap-2 text-[13.5px] text-text">
              <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0 text-muted" />
              <span>{dbAddress.message}</span>
            </p>
            <div role="radiogroup" aria-label="The database" className="flex flex-col gap-2">
              <label className="flex items-start gap-2.5 text-[14px]">
                <input type="radio" name="db-address" className="mt-0.5 size-4 shrink-0 accent-accent" checked={!emptyDb} disabled={cannot} onChange={() => setEmptyDb(false)} />
                <span>
                  Keep the address
                  <span className="block text-[13px] text-muted">The site keeps using the server at {dbAddress.address}.</span>
                </span>
              </label>
              <label className="flex items-start gap-2.5 text-[14px]">
                <input type="radio" name="db-address" className="mt-0.5 size-4 shrink-0 accent-accent" checked={emptyDb} disabled={cannot} onChange={() => setEmptyDb(true)} />
                <span>
                  Set up an empty database
                  <span className="block text-[13px] text-muted">NextServer runs a new, empty database for the site. The old data isn't copied.</span>
                </span>
              </label>
            </div>
            {pgOff && pg.data && <TurnOnDatabase pg={pg.data} onStarted={() => setPgTurningOn(true)} />}
            {!pgOff && (
              <div>
                <Button size="sm" variant="ghost" onClick={() => setRestoreFileOpen(true)}>
                  Use a backup file instead
                </Button>
              </div>
            )}
          </Part>
        )}
        {restoreFileOpen && <RestoreFromFileDialog onClose={() => setRestoreFileOpen(false)} />}

        {plan.redis && (
          <Part title="Redis">
            <p className="text-[14.5px]">Turned on for this site.</p>
            <p className="text-[13px] text-muted">Its data isn't copied: Redis holds caches and queues, which fill again.</p>
          </Part>
        )}

        {(plan.volumes ?? []).length > 0 && (
          <fieldset className="flex flex-col">
            <legend className="mb-1.5 text-sm font-medium">Files</legend>
            <div className="flex flex-col gap-1">
              {(plan.volumes ?? []).map((v) => (
                <label key={v.name} className="flex min-w-0 cursor-pointer items-start gap-3 py-1">
                  <input
                    type="checkbox"
                    checked={!!volumes[v.name]}
                    disabled={cannot}
                    onChange={(e) => setVolumes((x) => ({ ...x, [v.name]: e.target.checked }))}
                    className="mt-1 size-4 shrink-0 accent-accent"
                  />
                  <span className="flex min-w-0 flex-col">
                    <span className="text-[14px]">
                      Copy <span className="font-medium">{shortVolume(v.name, plan.project)}</span>{" "}
                      <span className="text-[13px] text-muted">· {sizeText(v.sizeBytes)}</span>
                    </span>
                    <span className="truncate font-mono text-[12.5px] text-muted">{v.destination}</span>
                  </span>
                </label>
              ))}
            </div>
            <p className="mt-1 text-[13px] text-muted">Copied into the site's storage folder.</p>
          </fieldset>
        )}

        <SettingsList settings={plan.settings ?? []} />

        {(plan.stop ?? []).length > 0 && (
          <Part title="Switch over stops">
            <ul className="flex flex-col gap-1">
              {(plan.stop ?? []).map((c) => (
                <li key={c.containerId || c.container} className="flex flex-wrap items-baseline gap-x-2 text-[14px]">
                  <span className="font-mono text-[13.5px]">{c.container}</span>
                  <span className="text-[13px] text-muted">{roleLabel[c.role] ?? c.role}</span>
                </li>
              ))}
            </ul>
            <p className="text-[13px] text-muted">Docker isn't changed until you Switch over.</p>
          </Part>
        )}

        <WhatThisAppNeeds
          lines={plan.requirements}
          notNeeded={notNeeded}
          onNotNeeded={(ids) => {
            setNotNeeded(ids);
            setErrors((e) => ({ ...e, form: undefined }));
          }}
        />

        {(plan.attention ?? []).length > 0 && (
          <Part title="Needs attention">
            <ul className="flex flex-col gap-2">
              {(plan.attention ?? []).map((a, i) => (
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

        {!cannot && !changed && (
          <div className="flex flex-col gap-2 border-t border-line pt-5">
            {warned && reqOpen > 0 && <p role="status" className="text-sm font-medium text-text">{openWarning(reqOpen)}</p>}
            <Button type="submit" variant="primary" size="lg" busy={busy} disabled={reqBlocked.length > 0} className="w-full sm:w-auto sm:self-start">
              {warned && reqOpen > 0 ? "Import anyway" : "Import"}
            </Button>
            <p className="text-[13px] text-muted">
              {reqBlocked.length > 0 ? blockingMessage(reqBlocked) : "The Docker site keeps running while NextServer imports it."}
            </p>
          </div>
        )}
      </Card>
    </form>
  );
}

const short = (sha: string | null | undefined) => (sha ? shortSha(sha) : "");

/**
 * The code source when the build folder is a clone of a GitHub repo: whether
 * NextServer can read the repo, with one primary action per state (Connect
 * GitHub, Choose your repos, choose another branch, Check again, or the
 * folder when the repo is gone), how Docker's commit relates to the branch
 * head, and the folder fallback in one sentence.
 */
function GitHubSourcePart({
  plan,
  access,
  branch,
  gh,
  hasFolder,
  source,
  checking,
  error,
  gone,
  picker,
  onCheck,
  onSource,
}: {
  plan: Plan;
  access: GitHubAccess;
  branch: string | null;
  gh: GitHub | null;
  hasFolder: boolean;
  source: ImportSource | null;
  checking: boolean;
  error: string | undefined;
  /** The plan's branch when it no longer exists on GitHub, else null. */
  gone: string | null;
  /** The branch picker, shown as the primary action when the branch is gone. */
  picker: ReactNode;
  onCheck: () => void;
  onSource: (s: ImportSource | null) => void;
}) {
  const repo = plan.source.repo ?? access.repo;
  const ok = access.state === "ok";
  const folder = source === "folder";
  const [connectError, setConnectError] = useState<string | null>(null);
  const [connecting, setConnecting] = useState(false);
  const signingIn = gh?.state === "signing_in" && !!gh.signIn;
  // Never a branch known to be gone: the chosen one, or the repo's default.
  const where = branch ? `${repo} (${branch})` : repo;
  // The answer is about the branch shown (not one checked before).
  const current = !gone || access.branch === branch;

  async function connect() {
    setConnecting(true);
    setConnectError(null);
    try {
      storeGitHub(await api.connectGitHub());
    } catch (e) {
      setConnectError(errorMessage(e));
    } finally {
      setConnecting(false);
    }
  }

  const checkAgain = (primary: boolean) => (
    <Button size="sm" variant={primary ? "primary" : undefined} icon={<RotateCw aria-hidden className="size-4" />} busy={checking} onClick={onCheck}>
      Check again
    </Button>
  );

  // Docker's commit against the branch head (what an import from GitHub deploys).
  const differs = !folder && current && !!access.branchHead && !!access.localCommit && access.relation !== "same" && !!branch;
  const relationLine = differs ? (
    <p className="text-[13.5px] text-text">
      Docker runs commit <span className="font-mono">{short(access.localCommit)}</span>; {branch} on GitHub is at{" "}
      <span className="font-mono">{short(access.branchHead)}</span>. The import deploys <span className="font-mono">{short(access.branchHead)}</span>.
      {access.relation === "local_ahead_or_different" && " Changes in the build folder that aren't pushed to GitHub won't be deployed."}
    </p>
  ) : null;

  const warn = (text: ReactNode, strong = false) => (
    <p className={cx("flex items-start gap-2 text-[14px]", strong && "font-medium")}>
      <TriangleAlert aria-hidden className={cx("mt-0.5 size-4 shrink-0", strong ? "text-bad" : "text-muted")} />
      <span>{text}</span>
    </p>
  );

  // What GitHub said about the branch shown, with that state's one primary action.
  let status: ReactNode = null;
  if (checking && gone && !current) {
    status = (
      <p className="flex items-center gap-2 text-[14px] text-muted" role="status">
        <Spinner className="size-4" />
        Checking {branch} on GitHub…
      </p>
    );
  } else if (ok && current) {
    status = (
      <p className="flex items-start gap-2 text-[14px]">
        <CircleCheck aria-hidden className="mt-0.5 size-4 shrink-0 text-ok" />
        <span>Deploys from {where}; NextServer will watch it and deploy on push.</span>
      </p>
    );
  } else if (access.state === "branch_missing") {
    // The plan's own branch is said above; another one that is gone too is said here.
    status = gone && access.branch === gone ? null : warn(access.message ?? `The branch ${access.branch ?? ""} no longer exists on GitHub.`, true);
  } else if (access.state === "not_signed_in") {
    status = (
      <div className="flex flex-col gap-3">
        {warn(access.message ?? "NextServer isn't signed in to GitHub.")}
        {signingIn && gh ? (
          <div className="rounded-card border border-line px-4 py-4">
            <SignIn g={gh} />
          </div>
        ) : (
          <div className="flex flex-wrap items-center gap-2">
            <Button size="sm" variant="primary" busy={connecting} onClick={() => void connect()}>
              {gh?.state === "needs_signin" ? "Sign in to GitHub again" : "Connect GitHub"}
            </Button>
            {gh?.state === "connected" && checkAgain(false)}
          </div>
        )}
        {connectError && (
          <p role="alert" className="text-[13px] text-bad">
            {connectError}
          </p>
        )}
      </div>
    );
  } else if (access.state === "no_access") {
    status = (
      <div className="flex flex-col gap-3">
        {warn(access.message ?? "NextServer can't see this repo yet. Choose it in NextServer's GitHub app on GitHub, then check again.", true)}
        <div className="flex flex-wrap items-center gap-2">
          {access.installUrl && (
            <ButtonLink href={access.installUrl} external size="sm" variant="primary" icon={<ArrowUpRight aria-hidden className="size-4" />}>
              Choose your repos
            </ButtonLink>
          )}
          {checkAgain(!access.installUrl)}
        </div>
      </div>
    );
  } else if (access.state === "not_found") {
    // The repo is gone: the folder is the way on (offered below), Check again the fallback.
    status = (
      <div className="flex flex-col gap-3">
        {warn(access.message ?? `${repo} doesn't exist on GitHub any more.`, true)}
        {!hasFolder && <div className="flex flex-wrap items-center gap-2">{checkAgain(true)}</div>}
      </div>
    );
  } else if (!ok) {
    status = (
      <div className="flex flex-col gap-3">
        {warn(access.message ?? "NextServer couldn't check the repo on GitHub.", true)}
        <div className="flex flex-wrap items-center gap-2">{checkAgain(true)}</div>
      </div>
    );
  }

  // The folder fallback, in one sentence. It is the primary action only when the repo is gone.
  const offerFolder = !folder && hasFolder && (!(ok && current) || !!gone);
  const folderPrimary = access.state === "not_found";
  // With access, the folder stays a quiet second choice.
  const quietFolder = !folder && hasFolder && ok && current && !gone;

  return (
    <section className="flex flex-col gap-2" aria-label="Source">
      <h2 className="text-sm font-medium">Source</h2>
      <p className="text-[14.5px]">
        <span className="font-mono text-[13.5px]">github.com/{repo}</span>
        {branch && <span className="text-muted"> · {branch} branch</span>}
        {plan.source.commit && <span className="font-mono text-[13px] text-muted"> · {shortSha(plan.source.commit)}</span>}
      </p>
      {plan.source.reason && <p className="text-[13px] text-muted">{plan.source.reason}</p>}

      {folder ? (
        <div className="flex flex-col gap-2 rounded-card border border-line px-4 py-3">
          <p className="text-[14px]">
            Imports from the folder <span className="break-all font-mono text-[13px]">{plan.source.path}</span> as it is today
            {access.state === "not_found" ? "." : <>; the site page offers to link it to {where} later for automatic deploys.</>}
          </p>
          <Button size="sm" className="self-start" onClick={() => onSource(access.canDeploy && current ? "github" : null)}>
            {access.canDeploy && current ? "Deploy from GitHub instead" : "Back to GitHub"}
          </Button>
        </div>
      ) : (
        <>
          {gone !== null && (
            <div className="flex flex-col gap-2">
              {warn(`The branch ${gone} no longer exists on GitHub.`, true)}
              <p className="text-[13.5px] text-muted">Choose the branch to deploy instead.</p>
              {picker}
            </div>
          )}
          {status}
        </>
      )}

      {relationLine}

      {current && access.canDeploy && access.repoSize?.warning && !folder && <RepoSizeNote text={access.repoSize.warning} />}

      {quietFolder && (
        <div className="flex flex-col items-start gap-0.5 pt-1">
          <button type="button" className="text-[13px] font-medium text-accent-text hover:underline" onClick={() => onSource("folder")}>
            Build from the folder on this PC instead
          </button>
          <p className="text-[13px] text-muted">
            Uses <span className="break-all font-mono">{plan.source.path}</span> as it is today; the site can be linked to {where} later for automatic deploys.
          </p>
        </div>
      )}

      {offerFolder && (
        <div className="flex flex-col items-start gap-1.5 border-t border-line pt-3">
          <p className="text-[13px] text-muted">
            {folderPrimary ? "Build" : "Or build"} from <span className="break-all font-mono">{plan.source.path}</span> as it is today
            {folderPrimary ? " instead." : <>, and link it to {where} later.</>}
          </p>
          <Button size="sm" variant={folderPrimary ? "primary" : undefined} onClick={() => onSource("folder")}>
            Import from the folder
          </Button>
        </div>
      )}

      {error && (
        <p role="alert" className="text-[13px] text-bad">
          {error}
        </p>
      )}
    </section>
  );
}

const pgStepWords: Record<string, string> = {
  download: "Downloading the database server",
  verify: "Checking the download",
  extract: "Unpacking the database server",
  init: "Setting up the database server",
  start: "Starting the database server",
  move: "Moving the database files",
};

/**
 * The built-in database server is off: turn it on here with Settings'
 * defaults (the form stays as it is), with its progress until it runs. When
 * turning it on needs a choice the review can't make (a folder or port, the
 * Visual C++ runtime), Settings opens in a new tab.
 */
function TurnOnDatabase({ pg, onStarted }: { pg: Postgres; onStarted: () => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // Enabling refused a choice (folder, port): Settings is where to make it.
  const [needsSettings, setNeedsSettings] = useState(false);
  const working = ["installing", "initializing", "starting", "moving", "stopping"].includes(pg.state) && !pg.crash?.retryAt;

  async function enable() {
    setBusy(true);
    setError(null);
    setNeedsSettings(false);
    try {
      storePostgres(await api.enablePostgres());
      onStarted();
    } catch (e) {
      setError(errorMessage(e));
      if (e instanceof ApiError && (e.code === "invalid_input" || e.code === "port_in_use")) setNeedsSettings(true);
    } finally {
      setBusy(false);
    }
  }

  const openSettings = (
    <ButtonLink href="/settings#database" external size="sm" variant={needsSettings || pg.state === "runtime_missing" ? "primary" : undefined} icon={<ArrowUpRight aria-hidden className="size-4" />}>
      Open Settings
    </ButtonLink>
  );

  if (working) {
    const pr = pg.progress;
    const bytes =
      pr?.step === "download" && pr.receivedBytes !== null
        ? pr.totalBytes
          ? ` (${formatBytes(pr.receivedBytes)} of ${formatBytes(pr.totalBytes)})`
          : ` (${formatBytes(pr.receivedBytes)})`
        : "";
    const what = pr ? pgStepWords[pr.step] : pg.state === "initializing" ? "Setting up the database server" : "Starting the database server";
    return (
      <p className="flex items-center gap-2 text-[13.5px] text-text" role="status">
        <Spinner className="size-4" />
        {what}
        {bytes}…
      </p>
    );
  }
  if (pg.state === "runtime_missing") {
    return (
      <div className="flex flex-col gap-2">
        <p className="text-[13.5px] text-text">The database server needs the Microsoft Visual C++ runtime, which Settings helps you install.</p>
        <div className="flex flex-wrap items-center gap-2">{openSettings}</div>
      </div>
    );
  }
  const failedBefore = pg.state === "failed" && pg.error ? pg.error.message : null;
  return (
    <div className="flex flex-col gap-2">
      <p className="text-[13.5px] text-text">NextServer's built-in database server is off; the copy needs it.</p>
      {(error ?? failedBefore) && (
        <p role="alert" className="text-[13.5px] text-bad">
          {error ?? failedBefore}
        </p>
      )}
      <div className="flex flex-wrap items-center gap-2">
        {needsSettings ? (
          openSettings
        ) : (
          <>
            <Button size="sm" variant="primary" busy={busy} onClick={() => void enable()}>
              {pg.state === "failed" || pg.state === "crashed" ? "Try again" : "Turn on the database server"}
            </Button>
            {openSettings}
          </>
        )}
      </div>
      <p className="text-[13px] text-muted">Uses the default folder and port; Settings opens in a new tab, and this form stays as it is.</p>
    </div>
  );
}

export function Part({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="flex flex-col gap-1.5">
      <h2 className="text-sm font-medium">{title}</h2>
      {children}
    </section>
  );
}

/** Site type, commands and the services that become the website, background processes and release command. */
function WhatRuns({ plan }: { plan: Plan }) {
  const d = plan.detect;
  const rows: [string, ReactNode][] = [];
  if (plan.web)
    rows.push([
      "Website",
      <>
        <span className="font-mono text-[13.5px]">{plan.web.service}</span>
        {(plan.web.ports ?? []).length > 0 && <span className="text-muted"> · {(plan.web.ports ?? []).join(", ")}</span>}
      </>,
    ]);
  // Where each command runs (folderNote: "Runs in packages/db, where these scripts are defined.").
  const runsIn = (s: { folderNote?: string }) => s.folderNote && <span className="block text-[13px] text-muted">{s.folderNote}</span>;
  for (const b of plan.background ?? [])
    rows.push([
      "Background",
      <>
        <span className="font-mono text-[13.5px]">{b.service}</span>
        {b.command && <span className="font-mono text-[13px] text-muted"> · {b.command}</span>}
        {runsIn(b)}
      </>,
    ]);
  if (plan.release)
    rows.push([
      "Release command",
      <>
        <span className="font-mono text-[13.5px]">{plan.release.command || plan.release.service}</span>
        {runsIn(plan.release)}
      </>,
    ]);
  const commands: [string, ReactNode][] = [];
  if (d?.installCommand) commands.push(["Install", <CommandFrom command={d.installCommand} from={d.installCommandFrom} detected={d.detectedInstallCommand} />]);
  if (d?.buildCommand) commands.push(["Build", <CommandFrom command={d.buildCommand} from={d.buildCommandFrom} detected={d.detectedBuildCommand} />]);
  if (d?.startCommand) commands.push(["Start", <span className="font-mono text-[13.5px]">{d.startCommand}</span>]);
  if (d?.outputDir) commands.push(["Output folder", <span className="font-mono text-[13.5px]">{d.outputDir}</span>]);
  const problems = (d?.problems ?? []).filter((p) => p.message);
  const node = d?.nodeVersion ? `Node ${d.nodeVersion}${d.nodeVersionFrom === "dockerfile" ? ", from the Dockerfile" : ""}` : null;
  const kind = d?.type ? [typeLabel[d.type], d.packageManager, node].filter(Boolean).join(" · ") : null;

  if (!kind && rows.length === 0 && commands.length === 0) return null;
  return (
    <Part title="Site">
      {kind && <p className="text-[14.5px]">{kind}</p>}
      {rows.length > 0 && <Rows rows={rows} />}
      {commands.length > 0 && (
        <Disclosure
          label="Commands"
          summary={d?.buildCommandFrom === "dockerfile" ? `Build ${d.buildCommand}, from the Dockerfile` : (d?.startCommand ?? undefined)}
        >
          <Rows rows={commands} />
        </Disclosure>
      )}
      {problems.map((p) => (
        <p key={p.code} className={cx("flex items-start gap-2 text-[13.5px]", p.blocking ? "font-medium text-bad" : "text-muted")}>
          <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
          {p.message}
        </p>
      ))}
    </Part>
  );
}

/** A command with where it came from ("from the Dockerfile") and what detection chose instead. */
export function CommandFrom({ command, from, detected }: { command: string; from?: string; detected?: string }) {
  const where = from === "dockerfile" ? "From the Dockerfile" : from === "package.json" ? "The project's own build script (package.json)" : null;
  return (
    <>
      <span className="font-mono text-[13.5px]">{command}</span>
      {where && <span className="block text-[13px] text-muted">{where}</span>}
      {detected && detected !== command && (
        <span className="block text-[13px] text-muted">
          NextServer would otherwise run <span className="font-mono text-[12.5px]">{detected}</span>; change it in the site's settings after import.
        </span>
      )}
    </>
  );
}

export function Rows({ rows }: { rows: [string, ReactNode][] }) {
  return (
    <dl className="flex flex-col gap-1 text-[14px]">
      {rows.map(([label, value], i) => (
        <div key={i} className="flex flex-col sm:flex-row sm:gap-4">
          <dt className="w-36 shrink-0 text-muted">{label}</dt>
          <dd className="min-w-0 break-all">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

/** Setting names with what happens to each; values are never shown. */
function SettingsList({ settings }: { settings: PlanSetting[] }) {
  const shown = settings.filter((s) => s.decision !== "attention");
  if (shown.length === 0) return null;
  const count = (d: string) => shown.filter((s) => s.decision === d).length;
  const summary = [
    count("kept") ? `${count("kept")} kept` : null,
    count("replaced") ? `${count("replaced")} use NextServer's` : null,
    count("dropped") ? `${count("dropped")} left out` : null,
  ]
    .filter(Boolean)
    .join(" · ");
  const groups: Record<string, string> = { replaced: "NextServer's value", kept: "Kept", dropped: "Left out" };
  return (
    <section className="flex flex-col gap-1.5">
      <h2 className="text-sm font-medium">Settings</h2>
      <Disclosure label={`${shown.length} ${shown.length === 1 ? "setting" : "settings"}`} summary={summary}>
        <div className="flex flex-col gap-4">
          {decisionOrder.map((d) => {
            const list = shown.filter((s) => s.decision === d);
            if (!list.length) return null;
            return (
              <div key={d} className="flex flex-col gap-1">
                <p className="text-[13px] font-medium text-muted">{groups[d]}</p>
                {d === "kept" ? (
                  <p className="flex flex-wrap gap-1.5">
                    {list.map((s) => (
                      <span key={s.name} className="rounded-full border border-line-strong px-2.5 py-0.5 font-mono text-[12px]">
                        {s.name}
                      </span>
                    ))}
                  </p>
                ) : (
                  <ul className="flex flex-col gap-1">
                    {list.map((s) => (
                      <li key={s.name} className="flex flex-col text-[13.5px] sm:flex-row sm:gap-3">
                        <span className="shrink-0 font-mono text-[12.5px] sm:w-56 sm:truncate">{s.name}</span>
                        <span className="text-muted">{d === "replaced" ? (replaceWords[s.replace ?? ""] ?? s.message ?? "NextServer's value") : (s.message ?? "Left out.")}</span>
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            );
          })}
        </div>
      </Disclosure>
    </section>
  );
}

function mapImportError(err: unknown): Errors {
  if (!(err instanceof ApiError)) return { form: errorMessage(err) };
  const out: Errors = {};
  for (const [path, msg] of Object.entries(err.fields ?? {})) {
    if (path === "name") out.name = msg;
    else if (path === "source") out.source = msg;
    else if (path === "repo") out.repo = msg;
    else if (path === "branch") out.branch = msg;
    else if (path.startsWith("domains")) out.domains = msg;
    else if (path === "withoutDatabase") out.withoutDatabase = msg;
    else if (path.startsWith("volumes")) out.form = msg;
    else out.form = msg;
  }
  if (err.code === "name_taken" && !out.name) out.name = err.message;
  if (!Object.keys(out).length) out.form = err.message;
  return out;
}
