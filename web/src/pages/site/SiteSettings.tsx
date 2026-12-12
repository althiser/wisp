import { useEffect, useMemo, useState, type ReactNode } from "react";
import { Link, useLocation, useSearch } from "wouter";
import { CircleCheck, Plus, TriangleAlert, X } from "lucide-react";
import { api, ApiError, errorMessage } from "../../api/client";
import { keys, storeSite, useCloudflare, useDatabase, useStorage } from "../../api/queries";
import { forget, invalidate } from "../../api/store";
import type { BackgroundProcessConfig, CommandCheck, Site, SourceInput, UpdateSiteBody } from "../../api/types";
import { Button, Card, Field, Input, Problem, SectionTitle, Spinner, cx } from "../../components/ui";
import { formatBytes, shortSha, timeAgo, useNow } from "../../lib/format";
import { TypedConfirm } from "../../components/overlay";
import { ConfigFields, configDiff, configToValues, type ConfigKey, type ConfigValues } from "../../components/ConfigFields";
import { canServeLive, parseDomains, parseSource, sourceText } from "../../lib/source";
import { DomainInput } from "../../components/DomainInput";
import { PublicHosts } from "../../components/PublicHosts";
import { DomainChangeDialog, planDomainChange, routeNames, type DomainPlan } from "../../components/DomainChange";
import { SiteHttps } from "../../components/SiteHttps";
import { SiteRedirectsCard } from "../../components/SiteRedirectsCard";
import { CommandCheckLine, useCommandChecks } from "../../components/CommandChecks";
import { FollowChoice, repoOf, type Follow } from "../../components/TagFollow";

interface BgRow {
  id: number;
  name: string;
  folder: string;
  command: string;
}

interface Form {
  source: string;
  branch: string;
  follow: Follow;
  tagPattern: string;
  /** "" automatic, "." the top folder, else a folder. */
  releaseFolder: string;
  domains: string;
  config: ConfigValues;
  background: BgRow[];
}

type BgField = "name" | "folder" | "command";
type BgErrors = Record<number, Partial<Record<BgField, string>>>;

// Saved rows use their position as id (stable while the site updates);
// added rows count up from here.
let bgId = 10_000;

const toForm = (s: Site): Form => ({
  source: sourceText(s.source),
  branch: s.source.kind === "github" ? s.source.branch : "",
  follow: s.source.kind === "github" && s.source.tagPattern ? "tags" : "branch",
  tagPattern: (s.source.kind === "github" && s.source.tagPattern) || "",
  releaseFolder: s.config.releaseFolder ?? "",
  domains: s.domains.join(", "),
  config: configToValues(s.config),
  background: (s.config.backgroundProcesses ?? []).map((p, i) => ({ id: i, name: p.name, folder: p.folder ?? "", command: p.command })),
});

const bgList = (rows: BgRow[]): BackgroundProcessConfig[] =>
  rows.map((r) => ({ name: r.name.trim(), folder: r.folder.trim() || null, command: r.command.trim() }));

export function SiteSettings({ site }: { site: Site }) {
  const initial = useMemo(() => toForm(site), [site]);
  const [form, setForm] = useState<Form>(initial);
  const [dirty, setDirty] = useState(false);
  const [errors, setErrors] = useState<{
    source?: string;
    domains?: string;
    config?: Partial<Record<ConfigKey, string>>;
    background?: BgErrors;
    form?: string;
    tagPattern?: string;
    /** The commands' check refused the save: offer "Save anyway". */
    commands?: boolean;
  }>({});
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const cf = useCloudflare();
  // A domain save that changes names at Cloudflare waits for this
  // confirmation (DomainChange.tsx).
  const [domainPlan, setDomainPlan] = useState<{ plan: DomainPlan; anyway: boolean } | null>(null);

  // Follow server changes until the user starts editing.
  useEffect(() => {
    if (!dirty) setForm(initial);
  }, [initial, dirty]);

  // ?link: the site page's "Link owner/repo for automatic deploys" opens
  // this with the suggested repo filled in; saving changes the source.
  const search = useSearch();
  const [, navigate] = useLocation();
  const suggestion = site.source.kind === "folder" ? site.suggestedRepo : null;
  const wantsLink = new URLSearchParams(search).has("link") && !!suggestion;
  const linkRepo = suggestion?.repo;
  const linkBranch = suggestion?.branch ?? "";
  useEffect(() => {
    if (!wantsLink || !linkRepo) return;
    setForm((f) => ({ ...f, source: `https://github.com/${linkRepo}`, branch: linkBranch }));
    setDirty(true);
    setSaved(false);
  }, [wantsLink, linkRepo, linkBranch]);
  const linking = wantsLink && !!linkRepo && form.source === `https://github.com/${linkRepo}`;

  const edit = (patch: Partial<Form>) => {
    setForm((f) => ({ ...f, ...patch }));
    setDirty(true);
    setSaved(false);
  };

  const parsedSource = parseSource(form.source);
  const isGithub = parsedSource && "source" in parsedSource && parsedSource.source.kind === "github";

  // Where the release command and background processes run, checked again
  // as they are edited.
  const commandsEdited =
    form.config.releaseCommand !== initial.config.releaseCommand ||
    form.releaseFolder !== initial.releaseFolder ||
    JSON.stringify(bgList(form.background)) !== JSON.stringify(bgList(initial.background));
  const checks = useCommandChecks(
    site.name,
    site.commandChecks,
    commandsEdited ? { releaseCommand: form.config.releaseCommand, releaseFolder: form.releaseFolder, background: form.background } : null,
  );
  const releaseCheck = checks.find((c) => c.command === "release");

  /** route: the names to route through Cloudflare after the save; null until the domain change was confirmed. */
  async function save(anyway = false, route: string[] | null = null) {
    const body: UpdateSiteBody = {};
    const next: typeof errors = {};

    if (form.source !== initial.source || form.branch !== initial.branch || form.follow !== initial.follow || form.tagPattern !== initial.tagPattern) {
      const p = parseSource(form.source);
      if (!p) next.source = "Enter a folder or a GitHub link.";
      else if ("error" in p) next.source = p.error;
      else {
        let src: SourceInput = p.source;
        if (src.kind === "github") {
          src = { ...src, branch: form.branch.trim() || src.branch, tagPattern: form.follow === "tags" ? form.tagPattern.trim() || null : null };
          if (form.follow === "tags" && !form.tagPattern.trim()) next.tagPattern = "Enter a tag pattern such as v*.";
        }
        body.source = src;
      }
    }
    if (form.domains !== initial.domains) {
      const d = parseDomains(form.domains);
      if (d.error) next.domains = d.error;
      else body.domains = d.domains;
    }
    const cfg = configDiff(form.config, initial.config);
    const bg = bgList(form.background);
    if (JSON.stringify(bg) !== JSON.stringify(bgList(initial.background))) cfg.backgroundProcesses = bg;
    if (form.releaseFolder.trim() !== initial.releaseFolder.trim()) cfg.releaseFolder = form.releaseFolder.trim() || null;
    if (Object.keys(cfg).length) body.config = anyway ? { ...cfg, checkCommands: false } as typeof cfg : cfg;

    setErrors(next);
    if (Object.keys(next).length) return;
    if (!Object.keys(body).length) {
      setDirty(false);
      return;
    }
    if (body.domains && route === null) {
      const plan = planDomainChange(site.name, site.domains, body.domains, cf.data);
      if (plan) {
        setDomainPlan({ plan, anyway });
        return;
      }
    }

    setSaving(true);
    try {
      const updated = await api.updateSite(site.name, body);
      storeSite(updated);
      setDirty(false);
      setSaved(true);
      setDomainPlan(null);
      if (body.domains) {
        const failed = await routeNames(site.name, route ?? []);
        if (failed.length) setErrors({ form: failed.join(" ") });
      }
      if (wantsLink) navigate("/settings", { replace: true });
    } catch (e) {
      if (e instanceof ApiError && e.fields) {
        const config: Partial<Record<ConfigKey, string>> = {};
        const background: BgErrors = {};
        const out: typeof errors = {};
        for (const [k, v] of Object.entries(e.fields)) {
          const bg = /^config\.backgroundProcesses\.(\d+)\.(name|folder|command)$/.exec(k);
          if (bg) {
            const i = Number(bg[1]);
            background[i] = { ...background[i], [bg[2] as BgField]: v };
          } else if (k.startsWith("config.backgroundProcesses")) out.form = v;
          else if (k === "source.tagPattern") out.tagPattern = v;
          else if (k.startsWith("source")) out.source = v;
          else if (k.startsWith("domains")) out.domains = v;
          else if (k.startsWith("config.")) config[k.slice(7) as ConfigKey] = v;
        }
        out.config = config;
        out.background = background;
        // A command that can't find its scripts in the current code: the
        // next deploy's code may have them.
        out.commands = !!(config.releaseCommand || Object.values(background).some((b) => b.command));
        if (!out.form && !out.source && !out.domains && !Object.keys(config).length && !Object.keys(background).length) out.form = e.message;
        setErrors(out);
      } else if (e instanceof ApiError && e.code === "source_problem") {
        setErrors({ source: e.message });
      } else {
        setErrors({ form: errorMessage(e) });
      }
    } finally {
      setSaving(false);
      setDomainPlan(null);
    }
  }

  return (
    <div className="flex flex-col gap-10">
      <form
        noValidate
        className="flex flex-col gap-10"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <section>
          <SectionTitle>Source</SectionTitle>
          <Card className="flex flex-col gap-5 p-5 sm:p-6">
            <Field label="Folder or GitHub link" error={errors.source}>
              {(p) => <Input {...p} mono spellCheck={false} autoComplete="off" value={form.source} onChange={(e) => edit({ source: e.target.value })} />}
            </Field>
            {isGithub && (
              <FollowChoice
                repo={repoOf(form.source)}
                follow={form.follow}
                branch={form.branch}
                pattern={form.tagPattern}
                error={errors.tagPattern}
                onChange={(p) => edit({ ...(p.follow ? { follow: p.follow } : {}), ...(p.pattern !== undefined ? { tagPattern: p.pattern } : {}) })}
                branchField={
                  <Field label="Branch">
                    {(p) => <Input {...p} mono spellCheck={false} autoComplete="off" value={form.branch} onChange={(e) => edit({ branch: e.target.value })} />}
                  </Field>
                }
              />
            )}
            {linking && (
              <p className="text-[13.5px] text-text" role="status">
                Save to deploy this site from GitHub. The next deploy fetches {linkRepo}
                {form.branch.trim() ? ` (${form.branch.trim()})` : ""} instead of copying the folder, and NextServer deploys each push automatically. Settings, data and
                domains stay.
              </p>
            )}
            {(site.source.kind === "github" || (site.source.kind === "folder" && !site.config.liveFolder)) && <AutoDeployToggle site={site} />}
            {(site.config.liveFolder || canServeLive(site.type, site.source, site.config.buildCommand)) && <LiveFolderToggle site={site} />}
            {site.source.kind === "folder" && !site.config.liveFolder && <CopyAllFilesToggle site={site} />}
            {site.config.legacyOpenSSL && <LegacyOpenSSLToggle site={site} />}
            {showStandalone(site) && <StandaloneToggle site={site} />}
          </Card>
        </section>

        <section>
          <SectionTitle>Domains</SectionTitle>
          <Card className="p-5 sm:p-6">
            <Field
              label={<span className="sr-only">Domains</span>}
              hint={`Separate several with commas. ${site.localUrl.replace("http://", "")} always works.`}
              error={errors.domains}
            >
              {(p) => (
                <DomainInput {...p} spellCheck={false} autoComplete="off" placeholder="www.example.com" value={form.domains} onChange={(e) => edit({ domains: e.target.value })} />
              )}
            </Field>
            <PublicHosts site={site.name} />
            <DomainChangeDialog
              plan={domainPlan?.plan ?? null}
              busy={saving}
              onCancel={() => setDomainPlan(null)}
              onSave={(route) => void save(domainPlan?.anyway ?? false, route)}
            />
            <SiteHttps site={site.name} />
          </Card>
        </section>

        <section>
          <SectionTitle>Redirects & forwarding</SectionTitle>
          <SiteRedirectsCard site={site} />
        </section>

        <section>
          <SectionTitle>Build and run</SectionTitle>
          <Card className="p-5 sm:p-6">
            <ConfigFields
              type={site.type}
              workspace={site.workspace}
              values={form.config}
              errors={errors.config ?? {}}
              onChange={(k, v) => edit({ config: { ...form.config, [k]: v } })}
            />
            {site.type !== "static" && form.config.releaseCommand.trim() && (
              <div className="mt-5 flex flex-col gap-2">
                <Field label="Release command runs in" optional hint="Leave empty to run it where its scripts are: the app folder, else the top folder, else the one package that has them. Use . for the top folder.">
                  {(p) => (
                    <Input
                      {...p}
                      mono
                      spellCheck={false}
                      autoComplete="off"
                      placeholder="Automatic"
                      value={form.releaseFolder}
                      onChange={(e) => edit({ releaseFolder: e.target.value })}
                    />
                  )}
                </Field>
                <CommandCheckLine check={releaseCheck} onFix={(f) => edit({ releaseFolder: f === "" ? "." : f })} />
              </div>
            )}
          </Card>
        </section>

        {site.type !== "static" && (
          <BackgroundSection
            site={site}
            checks={checks.filter((c) => c.command === "background")}
            rows={form.background}
            errors={errors.background ?? {}}
            onChange={(background) => {
              edit({ background });
              setErrors((x) => ({ ...x, background: undefined }));
            }}
          />
        )}

        {errors.form && <Problem message={errors.form} action="Try again" onAction={() => void save()} busy={saving} />}
        {errors.commands && (
          <Problem
            message="The current code doesn't have what this command needs where it runs. Save anyway if the next deploy's code has it."
            action="Save anyway"
            onAction={() => void save(true)}
            busy={saving}
          />
        )}

        <div className="flex items-center gap-4">
          <Button type="submit" variant="primary" busy={saving} disabled={!dirty}>
            Save changes
          </Button>
          {dirty && (
            <Button
              variant="ghost"
              onClick={() => {
                setForm(initial);
                setDirty(false);
                setErrors({});
              }}
            >
              Discard
            </Button>
          )}
          {saved && !dirty && (
            <p className="flex items-center gap-1.5 text-[14px] text-ok ns-fade-in" role="status">
              <CircleCheck aria-hidden className="size-4" />
              Saved{site.pending?.action === "rebuild" ? " · rebuild to apply" : site.pending?.action === "restart" ? " · restart to apply" : ""}
            </p>
          )}
        </div>
      </form>

      <BuildCache site={site} />
      <DeleteSite site={site} />
    </div>
  );
}

/** Deploy automatically on GitHub pushes/tags or local folder changes. Saved at once, separately from the form. */
function AutoDeployToggle({ site }: { site: Site }) {
  const isFolder = site.source.kind === "folder";
  const tags = site.source.kind === "github" && !!site.source.tagPattern;
  const now = useNow(30_000);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const on = site.config.autoDeploy;
  const a = site.autoDeploy;

  async function toggle() {
    setBusy(true);
    setError(null);
    try {
      storeSite(await api.updateSite(site.name, { config: { autoDeploy: !on } }));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  let line: ReactNode = null;
  let warn: "paused" | "failing" | null = null;
  if (on && a) {
    if (a.state === "paused" || a.message) {
      warn = a.state === "paused" ? "paused" : "failing";
      line = (
        <>
          {a.message ?? "Paused."}
          {!isFolder && a.state === "paused" && (
            <>
              {" "}
              <Link href="~/settings" className="font-medium text-accent-text hover:underline">
                GitHub settings
              </Link>
            </>
          )}
        </>
      );
    } else if (a.checkedAt) {
      line = isFolder
        ? `Watching folder · checked ${timeAgo(a.checkedAt, now)}`
        : `Checked ${timeAgo(a.checkedAt, now)}${a.tag ? ` · newest tag ${a.tag}` : a.head ? ` · at ${shortSha(a.head)}` : ""}`;
    } else {
      line = isFolder
        ? "Watches the folder and deploys after changes settle."
        : tags
        ? "Checks the tags every minute."
        : "Checks the branch every minute.";
    }
  }

  return (
    <div className="flex flex-col gap-1.5 border-t border-line pt-5">
      <SwitchRow
        label={
          isFolder
            ? "Deploy automatically when files in this folder change"
            : tags
            ? "Deploy automatically when a new matching tag appears"
            : "Deploy automatically when the branch changes"
        }
        on={on}
        busy={busy}
        onToggle={() => void toggle()}
      />
      {line && (
        <p className={cx("flex items-start gap-1.5 text-[13px]", warn === "failing" ? "text-bad" : warn === "paused" ? "text-text" : "text-muted")} role="status">
          {warn && <TriangleAlert aria-hidden className="mt-0.5 size-3.5 shrink-0" />}
          <span>{line}</span>
        </p>
      )}
      {error && (
        <p role="alert" className="text-[13px] text-bad">
          {error}
        </p>
      )}
    </div>
  );
}

/** A labelled on/off switch row. */
function SwitchRow({ label, on, busy, onToggle }: { label: string; on: boolean; busy: boolean; onToggle: () => void }) {
  return (
    <label className="flex cursor-pointer items-center justify-between gap-4">
      <span className="text-sm font-medium">{label}</span>
      <span className="flex shrink-0 items-center gap-2">
        {busy && <Spinner className="size-4 text-faint" />}
        <button
          type="button"
          role="switch"
          aria-checked={on}
          disabled={busy}
          onClick={onToggle}
          className={cx(
            "relative inline-flex h-6 w-10 shrink-0 items-center rounded-full transition-colors disabled:opacity-60",
            on ? "bg-accent" : "bg-line-strong",
          )}
        >
          <span aria-hidden className={cx("inline-block size-5 rounded-full bg-surface shadow-card transition-transform", on ? "translate-x-[18px]" : "translate-x-0.5")} />
        </button>
      </span>
    </label>
  );
}

/**
 * Static sites from a folder with no build command: serve the folder itself
 * instead of a copy. Saved at once; NextServer then deploys by itself (on:
 * points the site at the folder; off: copies it again).
 */
function LiveFolderToggle({ site }: { site: Site }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const on = site.config.liveFolder;

  async function toggle() {
    setBusy(true);
    setError(null);
    try {
      storeSite(await api.updateSite(site.name, { config: { liveFolder: !on } }));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="flex flex-col gap-1.5 border-t border-line pt-5">
      <SwitchRow label="Serve live from this folder" on={on} busy={busy} onToggle={() => void toggle()} />
      <p className="text-[13px] text-muted">
        Files you add or change in the folder go live right away, without deploying.{" "}
        {on
          ? "Turn off to serve a copy instead; changes then go live when you deploy. To add a build command, turn this off first."
          : "Turning this on takes effect at once."}
      </p>
      {error && (
        <p role="alert" className="text-[13px] text-bad">
          {error}
        </p>
      )}
    </div>
  );
}

/** Folder sites: copy every file on each deploy instead of sharing unchanged assets. Saved at once. */
function CopyAllFilesToggle({ site }: { site: Site }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const on = site.config.copyAllFiles;

  async function toggle() {
    setBusy(true);
    setError(null);
    try {
      storeSite(await api.updateSite(site.name, { config: { copyAllFiles: !on } }));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="flex flex-col gap-1.5 border-t border-line pt-5">
      <SwitchRow label="Copy every file on each deploy" on={on} busy={busy} onToggle={() => void toggle()} />
      <p className="text-[13px] text-muted">Turn on if the build changes image, font or other media files. Deploys then take longer.</p>
      {error && (
        <p role="alert" className="text-[13px] text-bad">
          {error}
        </p>
      )}
    </div>
  );
}

/** Shown once NextServer turned it on for an older build tool, so it can be turned off again. */
function LegacyOpenSSLToggle({ site }: { site: Site }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const on = site.config.legacyOpenSSL;

  async function toggle() {
    setBusy(true);
    setError(null);
    try {
      storeSite(await api.updateSite(site.name, { config: { legacyOpenSSL: !on } }));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="flex flex-col gap-1.5 border-t border-line pt-5">
      <SwitchRow label="Older build tools" on={on} busy={busy} onToggle={() => void toggle()} />
      <p className="text-[13px] text-muted">Lets builds made with older tools (such as webpack 4) run on new Node versions. NextServer turned this on after a build needed it.</p>
      {error && (
        <p role="alert" className="text-[13px] text-bad">
          {error}
        </p>
      )}
    </div>
  );
}

/** Next.js sites whose last build made a standalone server (or with the setting on) and that use the detected start command. */
function showStandalone(site: Site): boolean {
  if (site.type !== "nextjs") return false;
  if (site.config.standalone) return true;
  const start = (site.config.startCommand ?? "").trim().split(/\s+/).join(" ");
  return !!site.release?.standaloneBuilt && (start === "" || start === "next start");
}

/** "Start from the standalone build". Saved at once; a restart applies it. */
function StandaloneToggle({ site }: { site: Site }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const on = site.config.standalone;

  async function toggle() {
    setBusy(true);
    setError(null);
    try {
      storeSite(await api.updateSite(site.name, { config: { standalone: !on } }));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="flex flex-col gap-1.5 border-t border-line pt-5">
      <SwitchRow label="Start from the standalone build" on={on} busy={busy} onToggle={() => void toggle()} />
      <p className="text-[13px] text-muted">Starts a little faster and uses less memory, but some apps can't find their files that way.</p>
      {error && (
        <p role="alert" className="text-[13px] text-bad">
          {error}
        </p>
      )}
    </div>
  );
}

/** Processes that run next to the website from the same release (a queue worker, a scheduler). */
function BackgroundSection({
  site,
  rows,
  errors,
  onChange,
  checks,
}: {
  site: Site;
  rows: BgRow[];
  errors: BgErrors;
  onChange: (rows: BgRow[]) => void;
  checks: CommandCheck[];
}) {
  const pm = site.config.installCommand.trim().startsWith("npm") ? "npm" : "pnpm";
  const set = (id: number, patch: Partial<BgRow>) => onChange(rows.map((r) => (r.id === id ? { ...r, ...patch } : r)));

  function add() {
    const id = ++bgId;
    onChange([...rows, { id, name: "", folder: site.workspace ? "" : (site.config.rootDir ?? ""), command: `${pm} start` }]);
    window.setTimeout(() => document.getElementById(`bg-${id}-name`)?.focus(), 0);
  }

  const cell = (r: BgRow, i: number, key: BgField, label: string, placeholder: string) => {
    const id = `bg-${r.id}-${key}`;
    const error = errors[i]?.[key];
    return (
      <div className="flex min-w-0 flex-col gap-1">
        <label htmlFor={id} className="text-[13px] text-muted sm:sr-only">
          {label}
        </label>
        <Input
          id={id}
          mono
          spellCheck={false}
          autoComplete="off"
          placeholder={placeholder}
          invalid={!!error}
          aria-describedby={error ? `${id}-err` : undefined}
          value={r[key]}
          onChange={(e) => set(r.id, { [key]: key === "name" ? e.target.value.toLowerCase().replace(/\s/g, "-") : e.target.value })}
        />
        {error && (
          <p id={`${id}-err`} role="alert" className="text-[13px] text-bad ns-fade-in">
            {error}
          </p>
        )}
      </div>
    );
  };

  return (
    <section>
      <SectionTitle>Background processes</SectionTitle>
      <Card className="flex flex-col gap-4 p-5 sm:p-6">
        {rows.length > 0 && (
          <div className="flex flex-col gap-3">
            <div aria-hidden className="hidden grid-cols-[minmax(0,1fr)_minmax(0,1.3fr)_minmax(0,2fr)_2.25rem] gap-2 text-[13px] font-medium text-muted sm:grid">
              <span>Name</span>
              <span>Folder</span>
              <span>Command</span>
            </div>
            <ul className="flex flex-col gap-4 sm:gap-2" aria-label="Background processes">
              {rows.map((r, i) => (
                <li
                  key={r.id}
                  className="grid grid-cols-[minmax(0,1fr)_2.25rem] items-start gap-2 border-b border-line pb-4 last:border-0 last:pb-0 sm:grid-cols-[minmax(0,1fr)_minmax(0,1.3fr)_minmax(0,2fr)_2.25rem] sm:border-0 sm:pb-0 ns-fade-in"
                >
                  {cell(r, i, "name", "Name", "worker")}
                  <div className="col-start-1 sm:col-start-auto">{cell(r, i, "folder", "Folder", site.workspace ? "apps/worker" : "top folder")}</div>
                  <div className="col-start-1 sm:col-start-auto">{cell(r, i, "command", "Command", `${pm} start`)}</div>
                  <Button
                    variant="ghost"
                    className="col-start-2 row-start-1 mt-5 sm:col-start-4 sm:mt-0"
                    aria-label={`Remove ${r.name || "process"}`}
                    onClick={() => onChange(rows.filter((x) => x.id !== r.id))}
                    icon={<X aria-hidden className="size-4" />}
                  />
                  <div className="col-span-2 sm:col-span-4 empty:hidden">
                    <CommandCheckLine
                      check={checks.find((c) => c.process === r.name.trim())}
                      onFix={(f) => onChange(rows.map((x) => (x.id === r.id ? { ...x, folder: f } : x)))}
                    />
                  </div>
                </li>
              ))}
            </ul>
          </div>
        )}
        <div className="flex flex-wrap items-center gap-3">
          <Button size="sm" onClick={add} disabled={rows.length >= 8} icon={<Plus aria-hidden className="size-4" />}>
            Add background process
          </Button>
          {rows.length === 0 && <p className="text-[13.5px] text-muted">Runs next to the website, e.g. a queue worker.</p>}
        </div>
      </Card>
    </section>
  );
}

function BuildCache({ site }: { site: Site }) {
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const deploying = site.state === "deploying";

  async function clear() {
    setBusy(true);
    setError(null);
    setDone(false);
    try {
      storeSite(await api.clearBuildCache(site.name));
      setDone(true);
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="border-t border-line pt-8">
      <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h2 className="text-[15px] font-semibold">Build cache</h2>
          <p className="text-[14px] text-muted">
            {deploying ? "Can't be cleared during a deploy." : "Saved work that makes the next build faster."}
          </p>
        </div>
        <div className="flex items-center gap-3">
          {done && (
            <p className="flex items-center gap-1.5 text-[14px] text-ok ns-fade-in" role="status">
              <CircleCheck aria-hidden className="size-4" />
              Cleared
            </p>
          )}
          <Button onClick={() => void clear()} busy={busy} disabled={deploying}>
            Clear build cache
          </Button>
        </div>
      </div>
      {error && (
        <p role="alert" className="mt-3 text-[14px] text-bad">
          {error}
        </p>
      )}
    </section>
  );
}

function DeleteSite({ site }: { site: Site }) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [dropDb, setDropDb] = useState(false);
  const database = useDatabase(site.name).data?.database ?? null;
  const storage = useStorage(open ? site.name : null).data ?? null;
  const [, navigate] = useLocation();

  async function confirm() {
    setBusy(true);
    setError(null);
    try {
      await api.deleteSite(site.name, !!database && dropDb);
      setOpen(false);
      navigate("~/", { replace: true });
      forget(`site:${site.name}`);
      forget(`deploys:${site.name}`);
      forget(`env:${site.name}`);
      forget(`releases:${site.name}`);
      forget(`database:${site.name}`);
      forget(keys.storage(site.name));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="border-t border-line pt-8">
      <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h2 className="text-[15px] font-semibold">Delete site</h2>
          <p className="text-[14px] text-muted">Removes its files, logs and variables.</p>
        </div>
        <Button
          variant="danger"
          onClick={() => {
            setDropDb(false);
            invalidate(keys.storage(site.name)); // its size now
            setOpen(true);
          }}
        >
          Delete site
        </Button>
      </div>
      <TypedConfirm
        open={open}
        onClose={() => setOpen(false)}
        title={`Delete ${site.name}?`}
        body={
          <div className="flex flex-col gap-4">
            <p>The site stops and its files, logs and variables are removed. This can't be undone.</p>
            {storage && storage.bytes > 0 && (
              <p className="text-text">
                Its storage folder holds {storage.complete ? "" : "at least "}
                {formatBytes(storage.bytes)} of files the site kept between deploys, such as uploads. They're deleted too.
              </p>
            )}
            {database && (
              <label className="flex items-start gap-2.5 text-text">
                <input
                  type="checkbox"
                  checked={dropDb}
                  onChange={(e) => setDropDb(e.target.checked)}
                  className="mt-0.5 size-4 shrink-0 accent-(--ns-bad)"
                />
                <span>
                  Also delete the database <span className="font-mono font-semibold">{database.name}</span>
                </span>
              </label>
            )}
          </div>
        }
        word={site.name}
        action="Delete site"
        onConfirm={() => void confirm()}
        busy={busy}
        error={error}
      />
    </section>
  );
}
