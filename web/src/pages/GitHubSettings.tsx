import { useRef, useState, type FormEvent, type ReactNode } from "react";
import { ArrowUpRight, Check, ChevronRight, Copy, Power, RotateCw } from "lucide-react";
import { Link } from "wouter";
import { api, ApiError, errorMessage } from "../api/client";
import { storeGitHub, useGitHub, useSites } from "../api/queries";
import type { GitHub, GitHubRepo } from "../api/types";
import { ActionMenu, type ActionMenuItem } from "../components/ActionMenu";
import { Button, ButtonLink, Card, Field, LoadError, Skeleton, StatusLabel } from "../components/ui";
import { Dialog, Disclosure } from "../components/overlay";
import { PasswordInput } from "../components/PasswordInput";
import { QrCode } from "../components/QrCode";
import { useNow } from "../lib/format";
import type { Tone } from "../lib/status";
import { useAction } from "../lib/useAction";

const TOKEN_PAGE = "https://github.com/settings/personal-access-tokens/new";

/** Settings → GitHub: unified card showing connection, linked sites, and deployable repos. */
export function GitHubSettings() {
  const gh = useGitHub();
  if (gh.error && !gh.data) {
    return (
      <Card className="p-5">
        <LoadError message={gh.error.message} onRetry={() => void gh.reload()} />
      </Card>
    );
  }
  if (!gh.data) {
    return (
      <Card className="p-5">
        <Skeleton className="h-12" />
      </Card>
    );
  }
  const g = gh.data;
  if (g.state === "connected") {
    return (
      <Card className="p-0">
        <Connected g={g} />
      </Card>
    );
  }
  return (
    <Card className="p-5">
      {g.state === "signing_in" && g.signIn ? (
        <SignIn g={g} />
      ) : g.state === "needs_signin" ? (
        <NeedsSignIn g={g} />
      ) : (
        <Off g={g} />
      )}
    </Card>
  );
}

function Status({ tone, label, detail }: { tone: Tone; label: string; detail?: ReactNode }) {
  return (
    <p className="flex flex-wrap items-center gap-x-2 gap-y-1 text-[14px]" role="status">
      <StatusLabel tone={tone}>{label}</StatusLabel>
      {detail && <span className="text-muted">· {detail}</span>}
    </p>
  );
}

function ActionError({ message }: { message: string | null | undefined }) {
  if (!message) return null;
  return (
    <p role="alert" className="text-[13.5px] text-bad ns-fade-in">
      {message}
    </p>
  );
}

const clock = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", hour12: false });

function RateLimit({ g }: { g: GitHub }) {
  if (!g.rateLimit.limited) return null;
  const at = g.rateLimit.resetAt ? clock.format(new Date(g.rateLimit.resetAt)) : null;
  return (
    <p className="text-[13px] text-muted" role="status">
      GitHub's request limit was reached{at ? `; checking resumes at ${at}.` : "."}
    </p>
  );
}

// ---- Not connected --------------------------------------------------------

const signInErrors = new Set(["code_expired", "declined", "app_misconfigured", "signin_failed"]);

function Off({ g }: { g: GitHub }) {
  const act = useAction();
  const failed = g.error && signInErrors.has(g.error.code) ? g.error : null;
  const connect = () => void act.run("connect", async () => storeGitHub(await api.connectGitHub()));
  return (
    <div className="flex flex-col gap-4">
      {failed ? (
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <Status tone="bad" label={failed.message} />
          <Button variant="primary" icon={<RotateCw aria-hidden className="size-4" />} busy={act.busy === "connect"} onClick={connect}>
            Start again
          </Button>
        </div>
      ) : (
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <div>
            <p className="text-[14.5px] font-medium text-text">Connect your GitHub account</p>
            <p className="mt-0.5 text-[13px] text-muted">Deploy directly from your repositories, including private repos.</p>
          </div>
          <Button variant="primary" className="shrink-0 self-start sm:self-center" busy={act.busy === "connect"} onClick={connect}>
            Connect GitHub
          </Button>
        </div>
      )}
      <ActionError message={act.error?.message} />
      <Disclosure label="Use a personal access token instead">
        <TokenForm />
      </Disclosure>
    </div>
  );
}

function TokenForm() {
  const [token, setToken] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (!token.trim()) return setError("Paste the token.");
    setBusy(true);
    setError(null);
    try {
      storeGitHub(await api.saveGitHubToken(token.trim()));
      setToken("");
    } catch (err) {
      setError(err instanceof ApiError && err.fields?.token ? err.fields.token : errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form onSubmit={submit} noValidate className="flex flex-col gap-4">
      <Field label="Personal access token" hint="A fine-grained token with Contents: read and Metadata: read." error={error}>
        {(f) => (
          <PasswordInput
            {...f}
            autoComplete="off"
            spellCheck={false}
            placeholder="github_pat_…"
            value={token}
            onChange={(e) => {
              setToken(e.target.value);
              setError(null);
            }}
          />
        )}
      </Field>
      <div className="flex flex-wrap items-center gap-2">
        <Button type="submit" variant="primary" busy={busy}>
          Connect with token
        </Button>
        <ButtonLink href={TOKEN_PAGE} external variant="ghost" icon={<ArrowUpRight aria-hidden className="size-4" />}>
          Create a token
        </ButtonLink>
      </div>
    </form>
  );
}

// ---- Sign-in --------------------------------------------------------------

const mmss = (ms: number) => {
  const s = Math.max(0, Math.ceil(ms / 1000));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
};

/** The code to type, the device page as a link and a QR code, and the time left. Also used inline (Import from Docker's review). */
export function SignIn({ g }: { g: GitHub }) {
  const now = useNow(1000);
  const act = useAction();
  const s = g.signIn!;
  const left = new Date(s.expiresAt).getTime() - now;
  const again = () => void act.run("again", async () => storeGitHub(await api.connectGitHub()));
  const cancel = () => void act.run("cancel", async () => storeGitHub(await api.cancelGitHubSignIn()));
  const page = s.verificationUri.replace(/^https:\/\//, "");

  return (
    <div className="flex flex-col gap-4">
      {left <= 0 ? (
        <Status tone="bad" label="The code expired" />
      ) : (
        <div className="flex flex-col gap-5 sm:flex-row sm:items-start">
          <QrCode text={s.verificationUri} label="QR code of GitHub's device page" className="size-40 shrink-0 self-center rounded-md border border-line sm:self-start" />
          <div className="flex min-w-0 flex-col gap-3">
            <p className="font-medium">Enter this code on GitHub</p>
            <UserCode code={s.userCode} />
            <a href={s.verificationUri} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 self-start text-[14.5px] font-medium text-accent-text hover:underline">
              {page}
              <ArrowUpRight aria-hidden className="size-3.5" />
            </a>
            <p className="text-[13.5px] text-muted tabular-nums">Expires in {mmss(left)}</p>
          </div>
        </div>
      )}
      <div className="flex flex-wrap items-center gap-2">
        <Button variant={left <= 0 ? "primary" : "secondary"} icon={<RotateCw aria-hidden className="size-4" />} busy={act.busy === "again"} onClick={again}>
          Start again
        </Button>
        <Button variant="ghost" busy={act.busy === "cancel"} onClick={cancel}>
          Cancel
        </Button>
      </div>
      <ActionError message={act.error?.message} />
    </div>
  );
}

function UserCode({ code }: { code: string }) {
  const [copied, setCopied] = useState(false);
  const timer = useRef<number | undefined>(undefined);
  async function copy() {
    try {
      await navigator.clipboard.writeText(code);
      setCopied(true);
      window.clearTimeout(timer.current);
      timer.current = window.setTimeout(() => setCopied(false), 2000);
    } catch {
      // Clipboard unavailable on plain http from another device.
    }
  }
  return (
    <div className="flex flex-wrap items-center gap-3">
      <code className="rounded-control border border-line-strong bg-subtle px-3 py-1.5 font-mono text-[26px] font-semibold tracking-[0.12em] text-text select-all">{code}</code>
      <Button size="sm" variant="ghost" onClick={() => void copy()} icon={copied ? <Check aria-hidden className="size-4" /> : <Copy aria-hidden className="size-4" />}>
        {copied ? "Copied" : "Copy"}
      </Button>
    </div>
  );
}

// ---- Connected ------------------------------------------------------------

function repoSlug(url: string | null | undefined): string | null {
  if (!url) return null;
  const m = /github\.com[:/]([^/]+\/[^/.]+?)(?:\.git)?\/?$/i.exec(url.trim());
  return m ? m[1]! : null;
}

function Connected({ g }: { g: GitHub }) {
  const sites = useSites();
  const act = useAction();
  const [disconnectOpen, setDisconnectOpen] = useState(false);
  const [repos, setRepos] = useState<GitHubRepo[] | null>(null);
  const [reposLoading, setReposLoading] = useState(false);
  const [reposError, setReposError] = useState<string | null>(null);
  const [filter, setFilter] = useState("");

  const refresh = () =>
    void act.run("refresh", async () => {
      storeGitHub(await api.refreshGitHub());
      if (repos !== null) {
        const list = await api.githubRepos();
        setRepos(list);
      }
    });

  const loadRepos = async () => {
    if (repos !== null || reposLoading) return;
    setReposLoading(true);
    setReposError(null);
    try {
      setRepos(await api.githubRepos());
    } catch (e) {
      setReposError(errorMessage(e));
    } finally {
      setReposLoading(false);
    }
  };

  const app = g.method === "app";
  const noRepos = g.repoCount === 0 && !g.reposLoading && app;
  const listError = g.error && (g.error.code === "list_failed" || g.error.code === "sso_required") ? g.error : null;

  const ghSites = (sites.data ?? [])
    .filter((s) => s.source.kind === "github")
    .map((s) => {
      const src = s.source as Extract<typeof s.source, { kind: "github" }>;
      return { site: s, slug: repoSlug(src.url) ?? src.url, branch: src.branch };
    });

  const usedSlugs = new Set(ghSites.map((x) => x.slug.toLowerCase()));
  const availableRepos = (repos ?? []).filter((r) => !usedSlugs.has(r.fullName.toLowerCase()));
  const filteredRepos = filter.trim()
    ? availableRepos.filter((r) => r.fullName.toLowerCase().includes(filter.trim().toLowerCase()))
    : availableRepos;
  const remainingCount = g.repoCount !== null ? Math.max(0, g.repoCount - ghSites.length) : null;

  const menuItems: ActionMenuItem[] = [];
  if (app && g.installations.length > 0) {
    for (const inst of g.installations) {
      menuItems.push({
        label: g.installations.length === 1 ? "Manage repo access" : `Manage ${inst.account}`,
        icon: <ArrowUpRight aria-hidden className="size-3.5 text-muted" />,
        href: inst.manageUrl,
        external: true,
      });
    }
  } else if (app && g.installUrl) {
    menuItems.push({
      label: "Choose repositories",
      icon: <ArrowUpRight aria-hidden className="size-3.5 text-muted" />,
      href: g.installUrl,
      external: true,
    });
  }
  if (menuItems.length > 0) menuItems.push({ kind: "divider" });
  menuItems.push({
    label: "Disconnect GitHub",
    icon: <Power aria-hidden className="size-3.5" />,
    tone: "danger",
    onClick: () => setDisconnectOpen(true),
  });

  const repoSummary =
    g.repoCount === null
      ? g.reposLoading
        ? "Reading repositories…"
        : "Connected"
      : `${g.repoCount} accessible ${g.repoCount === 1 ? "repository" : "repositories"}`;

  return (
    <div>
      {/* Header Bar */}
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-line px-5 py-3.5">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-[14.5px] font-semibold text-text">{g.account ? `@${g.account.login}` : "GitHub"}</span>
            <span className="inline-flex items-center gap-1.5 rounded-full border border-ok/30 bg-ok-soft px-2 py-0.5 text-[11.5px] font-medium text-ok">
              <span aria-hidden className="size-[6px] rounded-full bg-ok-dot" />
              Connected
            </span>
          </div>
          <p className="mt-0.5 text-[12.5px] text-muted">
            {app ? "GitHub sign-in" : "Personal access token"} · {repoSummary}
          </p>
        </div>

        <div className="flex items-center gap-1.5">
          {!noRepos && (
            <Button size="sm" variant="secondary" icon={<RotateCw aria-hidden className="size-3.5 text-muted" />} busy={act.busy === "refresh" || g.reposLoading} onClick={refresh}>
              Refresh
            </Button>
          )}
          <ActionMenu label="More GitHub actions" items={menuItems} />
        </div>
      </div>

      {/* Notices / Errors */}
      {(g.rateLimit.limited || noRepos || listError || act.error) && (
        <div className="flex flex-col gap-3 border-b border-line bg-subtle/30 px-5 py-3.5">
          <RateLimit g={g} />
          {noRepos && (
            <div className="flex flex-col gap-3 rounded-control border border-line bg-accent-soft px-3.5 py-2.5 sm:flex-row sm:items-center sm:justify-between">
              <p className="text-[13.5px] font-medium">NextServer can't read any repos yet.</p>
              <div className="flex shrink-0 flex-wrap gap-2">
                <ButtonLink href={g.installUrl} external size="sm" variant="primary" icon={<ArrowUpRight aria-hidden className="size-3.5" />}>
                  Choose your repos
                </ButtonLink>
                <Button size="sm" busy={act.busy === "refresh"} onClick={refresh}>
                  Refresh
                </Button>
              </div>
            </div>
          )}
          {listError && (
            <p role="alert" className="text-[13px] text-bad">
              {listError.message}
              {listError.url && (
                <>
                  {" "}
                  <a href={listError.url} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-0.5 font-medium text-accent-text hover:underline">
                    Authorise on GitHub
                    <ArrowUpRight aria-hidden className="size-3.5" />
                  </a>
                </>
              )}
            </p>
          )}
          <ActionError message={act.error?.message} />
        </div>
      )}

      {/* Connected Sites + Collapsible Available Repositories */}
      <div className="px-5 py-4 space-y-2.5">
        <div className="flex items-center justify-between gap-2">
          <h3 className="text-[12px] font-semibold tracking-wider text-muted uppercase">Connected sites</h3>
          <span className="text-[12.5px] text-muted">{ghSites.length === 0 ? "None yet" : `${ghSites.length} active`}</span>
        </div>

        {ghSites.length > 0 && (
          <div className="space-y-1">
            {ghSites.map(({ site, slug, branch }) => (
              <div
                key={site.name}
                className="-mx-2.5 flex flex-col gap-0.5 rounded-control px-2.5 py-1.5 text-[13px] transition-colors hover:bg-subtle/60 sm:flex-row sm:items-center sm:justify-between sm:gap-4"
              >
                <div className="flex min-w-0 items-center gap-2">
                  <span aria-hidden className="size-[7px] shrink-0 rounded-full bg-ok-dot" />
                  <span className="truncate font-mono text-text">{slug}</span>
                  {branch && (
                    <span className="shrink-0 rounded border border-line bg-subtle/70 px-1.5 py-0.5 font-mono text-[11px] text-muted">
                      {branch}
                    </span>
                  )}
                </div>
                <div className="flex shrink-0 items-center gap-1.5 pl-4 text-[12.5px] sm:pl-0">
                  <span className="text-faint">→</span>
                  <Link href={`~/sites/${encodeURIComponent(site.name)}`} className="font-medium text-accent-text hover:underline">
                    {site.name}
                  </Link>
                </div>
              </div>
            ))}
          </div>
        )}

        {!noRepos && (
          <details
            className="group pt-0.5"
            onToggle={(e) => {
              if ((e.currentTarget as HTMLDetailsElement).open) void loadRepos();
            }}
          >
            <summary className="flex cursor-pointer list-none items-center gap-1.5 py-1 text-[12.5px] text-muted select-none hover:text-text [&::-webkit-details-marker]:hidden">
              <ChevronRight aria-hidden className="size-3.5 transition-transform duration-150 group-open:rotate-90" />
              <span>
                {remainingCount !== null
                  ? `${remainingCount} other ${remainingCount === 1 ? "repository" : "repositories"} available to deploy`
                  : "Browse repositories available to deploy"}
              </span>
            </summary>
            <div className="mt-2 space-y-2 pl-5">
              {reposLoading && <Skeleton className="h-14" />}
              {reposError && <p className="text-[12.5px] text-bad">{reposError}</p>}
              {repos !== null && !reposLoading && (
                <>
                  {availableRepos.length > 4 && (
                    <input
                      type="text"
                      value={filter}
                      onChange={(e) => setFilter(e.target.value)}
                      placeholder="Filter repositories…"
                      className="h-8 w-full max-w-xs rounded-control border border-line-strong bg-surface px-2.5 text-[13px] text-text placeholder:text-faint focus-visible:border-accent focus-visible:outline-none"
                    />
                  )}
                  {filteredRepos.length === 0 ? (
                    <p className="text-[12.5px] text-muted">{filter ? "No matching repositories." : "All accessible repositories are already connected."}</p>
                  ) : (
                    <div className="max-h-56 divide-y divide-line overflow-y-auto text-[12.5px]">
                      {filteredRepos.map((repo) => (
                        <div key={repo.fullName} className="flex items-center justify-between gap-3 py-1.5">
                          <span className="truncate font-mono text-text">
                            {repo.fullName}
                            <span className="ml-1.5 font-sans text-[11.5px] text-muted">· {repo.private ? "private" : "public"}</span>
                          </span>
                          <Link href="~/sites/new" className="shrink-0 font-medium text-accent-text hover:underline">
                            Deploy →
                          </Link>
                        </div>
                      ))}
                    </div>
                  )}
                </>
              )}
            </div>
          </details>
        )}
      </div>

      <DisconnectDialog open={disconnectOpen} onClose={() => setDisconnectOpen(false)} />
    </div>
  );
}

// ---- Needs a new sign-in --------------------------------------------------

function NeedsSignIn({ g }: { g: GitHub }) {
  const act = useAction();
  const [disconnectOpen, setDisconnectOpen] = useState(false);
  return (
    <div className="flex flex-col gap-4">
      <Status tone="bad" label={g.error?.message ?? "GitHub stopped accepting the sign-in."} />
      <RateLimit g={g} />
      <div className="flex flex-wrap items-center gap-2">
        <Button variant="primary" busy={act.busy === "connect"} onClick={() => void act.run("connect", async () => storeGitHub(await api.connectGitHub()))}>
          Sign in again
        </Button>
        <Button variant="ghost" icon={<Power aria-hidden className="size-4" />} onClick={() => setDisconnectOpen(true)}>
          Disconnect
        </Button>
      </div>
      <ActionError message={act.error?.message} />
      <DisconnectDialog open={disconnectOpen} onClose={() => setDisconnectOpen(false)} />
    </div>
  );
}

function DisconnectDialog({ open, onClose }: { open: boolean; onClose: () => void }) {
  const act = useAction();
  return (
    <Dialog
      open={open}
      onClose={onClose}
      title="Disconnect GitHub?"
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button
            variant="danger"
            busy={act.busy === "disconnect"}
            onClick={() =>
              void act.run("disconnect", async () => {
                storeGitHub(await api.disconnectGitHub());
                onClose();
              })
            }
          >
            Disconnect
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3 text-[14.5px] text-muted">
        <p>Sites keep running; automatic deploys pause until you connect again.</p>
        <ActionError message={act.error?.message} />
      </div>
    </Dialog>
  );
}
