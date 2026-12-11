import { useState, type FormEvent, type ReactNode } from "react";
import { Activity, ArrowUpRight, Check, Copy, Power, RotateCw } from "lucide-react";
import { api, ApiError, errorMessage } from "../api/client";
import { storeCloudflare, useCloudflare } from "../api/queries";
import { setData } from "../api/store";
import type { Cloudflare, CloudflareDiagnostics, CloudflareProblem } from "../api/types";
import { ActionMenu } from "../components/ActionMenu";
import { Button, ButtonLink, Field, LoadError, Skeleton, StatusLabel, cx } from "../components/ui";
import { Dialog, Disclosure } from "../components/overlay";
import { PasswordInput } from "../components/PasswordInput";
import { QrCode } from "../components/QrCode";
import { TunnelRoutes } from "../components/TunnelRoutes";
import { formatBytes, formatDuration, useNow } from "../lib/format";
import type { Tone } from "../lib/status";
import { useAction } from "../lib/useAction";

const TOKEN_PAGE = "https://dash.cloudflare.com/profile/api-tokens";

/** Settings → Internet → Cloudflare Tunnel tab. */
export function CloudflareSettings() {
  const cf = useCloudflare();
  if (cf.error && !cf.data) {
    return (
      <div className="p-5">
        <LoadError message={cf.error.message} onRetry={() => void cf.reload()} />
      </div>
    );
  }
  if (!cf.data) {
    return (
      <div className="p-5">
        <Skeleton className="h-12" />
      </div>
    );
  }
  const c = cf.data;
  const active = ["connected", "reconnecting", "crashed"].includes(c.state);
  if (active) {
    return <ConnectedPanel c={c} />;
  }
  return (
    <div className="flex flex-col gap-5 p-5">
      <NonActiveMain c={c} />
      {c.tunnel && c.method && c.state === "starting" && (
        <div className="-mx-5 border-t border-line">
          <TunnelRoutes c={c} />
        </div>
      )}
      {c.leftovers.length > 0 && <Leftovers c={c} />}
    </div>
  );
}

function NonActiveMain({ c }: { c: Cloudflare }) {
  switch (c.state) {
    case "off":
      return <Off c={c} />;
    case "installing":
    case "creating":
      return <Busy c={c} />;
    case "starting":
      return c.crash?.retryAt ? <Retrying c={c} /> : <Busy c={c} />;
    case "signing_in":
      return c.signIn ? <SignIn c={c} /> : <Busy c={c} />;
    case "failed":
      return <Failed c={c} />;
    default:
      return <Busy c={c} />;
  }
}

function Status({ tone, label, detail }: { tone: Tone; label: string; detail?: ReactNode }) {
  return (
    <p className="flex flex-wrap items-center gap-x-2 gap-y-1 text-[13.5px]" role="status">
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

// ---- Off ------------------------------------------------------------------

function Off({ c }: { c: Cloudflare }) {
  const act = useAction();
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <p className="text-[14.5px] font-medium text-text">Expose sites through Cloudflare without opening firewall ports</p>
          <p className="mt-0.5 text-[13px] text-muted">
            Cloudflare handles HTTPS at the edge and forwards traffic to <span className="font-mono text-text">{c.target}</span>.
          </p>
        </div>
        <Button
          variant="primary"
          className="shrink-0 self-start sm:self-center"
          busy={act.busy === "connect"}
          onClick={() => void act.run("connect", async () => storeCloudflare(await api.connectCloudflare()))}
        >
          Connect
        </Button>
      </div>
      <ActionError message={act.error?.message} />
      {c.error && <ProblemNote problem={c.error} inSettings />}
      <Disclosure label="Use an API token instead">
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
      storeCloudflare(await api.saveCloudflareToken(token.trim()));
      setToken("");
    } catch (err) {
      setError(err instanceof ApiError && err.fields?.token ? err.fields.token : errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form onSubmit={submit} noValidate className="flex flex-col gap-4">
      <Field label="API token" hint="Needs Cloudflare Tunnel: Edit, DNS: Edit, Zone: Read (and Cache Purge: Purge to clear a site's cache)." error={error}>
        {(f) => (
          <PasswordInput
            {...f}
            autoComplete="off"
            spellCheck={false}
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

// ---- Working ----------------------------------------------------------------

const busyWords: Partial<Record<Cloudflare["state"], string>> = {
  installing: "Downloading",
  signing_in: "Starting the sign-in",
  creating: "Setting up the tunnel",
  starting: "Connecting",
};

const stepWords = { download: "Downloading", verify: "Checking the download", extract: "Unpacking" };

function Busy({ c }: { c: Cloudflare }) {
  const step = c.state === "installing" ? c.progress?.step : undefined;
  const received = c.progress?.receivedBytes ?? 0;
  const total = c.progress?.totalBytes ?? null;
  const fraction = step === "download" && total ? Math.min(1, received / total) : null;
  const detail = step === "download" ? (total ? `${formatBytes(received)} of ${formatBytes(total)}` : formatBytes(received)) : null;
  const label = step ? stepWords[step] : (busyWords[c.state] ?? "Working");
  return (
    <div className="flex flex-col gap-3">
      <Status tone="busy" label={label} detail={detail} />
      <div
        className="h-1.5 overflow-hidden rounded-full bg-subtle"
        role="progressbar"
        aria-label={label}
        aria-valuenow={fraction !== null ? Math.round(fraction * 100) : undefined}
      >
        <div
          className={cx("h-full rounded-full bg-accent transition-[width] duration-500", fraction === null && "w-1/3 ns-pulse")}
          style={fraction !== null ? { width: `${fraction * 100}%` } : undefined}
        />
      </div>
    </div>
  );
}

function Retrying({ c }: { c: Cloudflare }) {
  const now = useNow(1000);
  const secs = Math.max(0, Math.round((new Date(c.crash!.retryAt!).getTime() - now) / 1000));
  return <Status tone="bad" label="Restarting" detail={`Stopped unexpectedly · trying again in ${secs} s`} />;
}

// ---- Sign-in ------------------------------------------------------------

const mmss = (ms: number) => {
  const s = Math.max(0, Math.ceil(ms / 1000));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
};

/** The sign-in link as text and a QR code, with the time left. Also shown on a site's page when the sign-in started there. */
export function SignIn({ c }: { c: Cloudflare }) {
  const now = useNow(1000);
  const act = useAction();
  const s = c.signIn!;
  const left = new Date(s.expiresAt).getTime() - now;
  const again = () =>
    void act.run("again", async () =>
      storeCloudflare(await api.connectCloudflare({ domain: s.domain ?? undefined, site: s.site ?? undefined, hostname: s.hostname ?? undefined })),
    );
  const cancel = () => void act.run("cancel", async () => storeCloudflare(await api.cancelCloudflareSignIn()));
  const buttons = (
    <div className="flex flex-wrap items-center gap-2">
      <Button variant={left <= 0 ? "primary" : "secondary"} icon={<RotateCw aria-hidden className="size-4" />} busy={act.busy === "again"} onClick={again}>
        Start again
      </Button>
      <Button variant="ghost" busy={act.busy === "cancel"} onClick={cancel}>
        Cancel
      </Button>
    </div>
  );

  let body: ReactNode;
  if (left <= 0) {
    body = <Status tone="bad" label="The link expired" />;
  } else if (!s.url) {
    body = <Status tone="busy" label="Waiting for the link…" />;
  } else {
    body = (
      <div className="flex flex-col gap-5 sm:flex-row sm:items-start">
        <QrCode text={s.url} label="QR code of the sign-in link" className="size-44 shrink-0 self-center rounded-md border border-line sm:self-start" />
        <div className="flex min-w-0 flex-col gap-3">
          <p className="font-medium">{s.domain ? `Sign in to connect ${s.domain} again` : s.adding ? "Sign in to add a domain" : "Sign in to Cloudflare"}</p>
          <p className="text-[13.5px] text-muted">
            Open the link here or scan it with your phone, then pick{" "}
            {s.domain ? (
              <span className="font-medium text-text">{s.domain}</span>
            ) : s.hostname ? (
              <>
                the domain <span className="font-medium break-all text-text">{s.hostname}</span> is under
              </>
            ) : (
              "your domain"
            )}
            .
          </p>
          <a href={s.url} target="_blank" rel="noopener noreferrer" className="font-mono text-[12.5px] break-all text-accent-text hover:underline">
            {s.url}
          </a>
          <p className="text-[13.5px] text-muted tabular-nums">Expires in {mmss(left)}</p>
        </div>
      </div>
    );
  }
  return (
    <div className="flex flex-col gap-4">
      {body}
      {buttons}
      <ActionError message={act.error?.message} />
    </div>
  );
}

// ---- Problems -----------------------------------------------------------

function Failed({ c }: { c: Cloudflare }) {
  const act = useAction();
  const check = useCheck();
  const retry = () => void act.run("retry", async () => storeCloudflare(c.tunnel ? await api.restartCloudflare() : await api.connectCloudflare()));
  return (
    <div className="flex flex-col gap-4">
      <Status tone="bad" label="Connecting to Cloudflare failed" />
      {c.error && <ProblemNote problem={c.error} inSettings />}
      <div className="flex flex-wrap items-center gap-2">
        <Button variant="primary" busy={act.busy === "retry"} onClick={retry}>
          Try again
        </Button>
        {c.method && <CheckButton check={check} />}
        {c.method && <DisconnectInlineButton c={c} />}
      </div>
      <ActionError message={act.error?.message} />
      <CheckResult check={check} />
      {!c.tunnel && (
        <Disclosure label="Use an API token instead">
          <TokenForm />
        </Disclosure>
      )}
    </div>
  );
}

// ---- Connected, reconnecting, crashed ------------------------------------

function ConnectedPanel({ c }: { c: Cloudflare }) {
  const now = useNow(30_000);
  const act = useAction();
  const check = useCheck();
  const [disconnectOpen, setDisconnectOpen] = useState(false);

  let status: ReactNode;
  if (c.state === "connected") {
    const n = c.connections;
    const upMs = c.connectedAt ? now - new Date(c.connectedAt).getTime() : 0;
    const up = upMs >= 60_000 ? `Up ${formatDuration(upMs)}` : null;
    status = (
      <Status
        tone="ok"
        label="Connected"
        detail={[n !== null ? `${n} connection${n === 1 ? "" : "s"}` : null, up].filter(Boolean).join(" · ") || null}
      />
    );
  } else if (c.state === "reconnecting") {
    status = <Status tone="busy" label="Reconnecting" detail="Sites can't be reached from the internet right now" />;
  } else {
    status = (
      <Status
        tone="bad"
        label="Stopped"
        detail={c.crash ? `Stopped after ${c.crash.count} tries${c.crash.exitCode !== null ? ` · exit code ${c.crash.exitCode}` : ""}` : null}
      />
    );
  }

  const adding = !!c.signIn?.adding;
  const canAddDomain = c.method === "signin" && !adding && c.state !== "crashed";
  const addDomain = () => void act.run("add", async () => storeCloudflare(await api.connectCloudflare()));

  return (
    <div>
      {/* Status & Actions Header Bar */}
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-line px-5 py-3.5">
        {status}
        <div className="flex items-center gap-1.5">
          <Button size="sm" variant="secondary" icon={<Activity aria-hidden className="size-3.5 text-muted" />} busy={check.busy} onClick={check.run}>
            Check
          </Button>
          <Button
            size="sm"
            variant={c.state === "crashed" ? "primary" : "secondary"}
            icon={<RotateCw aria-hidden className={cx("size-3.5", c.state !== "crashed" && "text-muted")} />}
            busy={act.busy === "restart"}
            onClick={() => void act.run("restart", async () => storeCloudflare(await api.restartCloudflare()))}
          >
            Restart
          </Button>
          <ActionMenu
            label="More tunnel actions"
            items={[
              {
                label: "Disconnect tunnel",
                icon: <Power aria-hidden className="size-3.5" />,
                tone: "danger",
                onClick: () => setDisconnectOpen(true),
              },
            ]}
          />
        </div>
      </div>

      {/* Transient banners: adding domain QR, errors, diagnostics */}
      {(adding || (!adding && c.error) || act.error || check.result || check.error) && (
        <div className="flex flex-col gap-4 border-b border-line bg-subtle/30 px-5 py-4">
          {adding && <SignIn c={c} />}
          {!adding && c.error && <ProblemNote problem={c.error} inSettings />}
          <ActionError message={act.error?.message} />
          <CheckResult check={check} />
        </div>
      )}

      {/* Domains & Nested Routes */}
      {c.tunnel && c.method && <TunnelRoutes c={c} onAddDomain={canAddDomain ? addDomain : undefined} addingDomain={act.busy === "add"} />}

      {/* Leftovers (if any) */}
      {c.leftovers.length > 0 && (
        <div className="px-5 pb-4">
          <Leftovers c={c} />
        </div>
      )}

      {/* Quiet Technical Footer */}
      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 border-t border-line bg-subtle/40 px-5 py-2.5 text-[12.5px] text-muted">
        <span>
          Forwards to <span className="font-mono text-text">{c.target}</span>
        </span>
        <span className="flex flex-wrap items-center gap-2">
          <span>
            cloudflared <span className="font-mono text-text">{c.version ?? "—"}</span>
          </span>
          {c.updateAvailable && (
            <Button
              size="sm"
              busy={act.busy === "update"}
              onClick={() => void act.run("update", async () => storeCloudflare(await api.updateCloudflare()))}
            >
              Update to {c.pinnedVersion}
            </Button>
          )}
        </span>
      </div>

      <DisconnectDialog c={c} open={disconnectOpen} onClose={() => setDisconnectOpen(false)} />
    </div>
  );
}

// ---- Problems with details and an action -----------------------------------

export function ProblemNote({ problem, inSettings = false, compact = false }: { problem: CloudflareProblem; inSettings?: boolean; compact?: boolean }) {
  const act = useAction();
  const reconnect = () => void act.run("reconnect", async () => storeCloudflare(await api.connectCloudflare({ domain: problem.domain ?? undefined })));
  return (
    <div className={cx("flex flex-col gap-2", compact ? "text-[13px]" : "text-[14px]")}>
      <p role="alert" className="text-bad">
        {problem.message}
      </p>
      {(problem.action === "reconnect" && problem.domain) || (problem.action === "settings" && !inSettings) ? (
        <div className="flex flex-wrap items-center gap-2">
          {problem.action === "reconnect" && problem.domain && (
            <Button size="sm" icon={<RotateCw aria-hidden className="size-4" />} busy={act.busy === "reconnect"} onClick={reconnect}>
              Connect {problem.domain} again
            </Button>
          )}
          {problem.action === "settings" && !inSettings && (
            <ButtonLink href="~/settings#internet" size="sm">
              Open Settings, Internet
            </ButtonLink>
          )}
        </div>
      ) : null}
      <ActionError message={act.error?.message} />
      {problem.details && (
        <Disclosure label="Details">
          <pre className="max-h-48 overflow-auto rounded-control border border-line bg-subtle/60 p-3 font-mono text-[12px] whitespace-pre-wrap break-all text-muted">
            {problem.details}
          </pre>
        </Disclosure>
      )}
    </div>
  );
}

// ---- Check connection --------------------------------------------------------

function useCheck() {
  const [result, setResult] = useState<CloudflareDiagnostics | null>(null);
  const act = useAction();
  const run = () => void act.run("check", async () => setResult(await api.cloudflareDiagnostics()));
  return { result, run, busy: act.busy === "check", error: act.error?.message ?? null, close: () => setResult(null) };
}

function CheckButton({ check }: { check: ReturnType<typeof useCheck> }) {
  return (
    <Button variant="ghost" icon={<Activity aria-hidden className="size-4" />} busy={check.busy} onClick={check.run}>
      Check connection
    </Button>
  );
}

function CheckResult({ check }: { check: ReturnType<typeof useCheck> }) {
  const [copied, setCopied] = useState(false);
  if (check.error) return <ActionError message={check.error} />;
  if (!check.result) return null;
  const text = check.result.text;
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      // Clipboard unavailable on plain http from another device; text stays selectable.
    }
  };
  return (
    <div className="flex flex-col gap-2 ns-fade-in">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-[13.5px] font-medium">Connection check</p>
        <div className="flex items-center gap-2">
          <Button size="sm" icon={copied ? <Check aria-hidden className="size-3.5" /> : <Copy aria-hidden className="size-3.5" />} onClick={() => void copy()}>
            {copied ? "Copied" : "Copy"}
          </Button>
          <Button size="sm" variant="ghost" onClick={check.close}>
            Close
          </Button>
        </div>
      </div>
      <p className="text-[12.5px] text-muted">No passwords, tokens or certificates are in it. Paste it when you ask for help.</p>
      <textarea
        readOnly
        aria-label="Connection check"
        value={text}
        rows={Math.min(18, text.split("\n").length)}
        onFocus={(e) => e.currentTarget.select()}
        className="w-full resize-y rounded-control border border-line bg-surface p-3 font-mono text-[12px] leading-relaxed text-text"
      />
    </div>
  );
}

function DisconnectInlineButton({ c }: { c: Cloudflare }) {
  const [open, setOpen] = useState(false);
  return (
    <>
      <Button variant="ghost" icon={<Power aria-hidden className="size-4" />} onClick={() => setOpen(true)}>
        Disconnect
      </Button>
      <DisconnectDialog c={c} open={open} onClose={() => setOpen(false)} />
    </>
  );
}

function DisconnectDialog({ c, open, onClose }: { c: Cloudflare; open: boolean; onClose: () => void }) {
  const act = useAction();
  return (
    <Dialog
      open={open}
      onClose={onClose}
      title="Disconnect Cloudflare?"
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button
            variant="danger"
            busy={act.busy === "disconnect"}
            onClick={() =>
              void act.run("disconnect", async () => {
                const r = await api.disconnectCloudflare();
                storeCloudflare(r.cloudflare);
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
        {c.records.length > 0 ? (
          <>
            <p>These addresses stop working:</p>
            <ul className="flex flex-col gap-1 font-mono text-[13.5px] text-text">
              {c.records.map((r) => (
                <li key={r.hostname} className="break-all">
                  {r.hostname}
                </li>
              ))}
            </ul>
          </>
        ) : (
          <p>Your sites stop being reachable through Cloudflare.</p>
        )}
        {c.method === "signin" && <p>The sign-in left an API token in your Cloudflare profile. Delete it there under My Profile → API Tokens.</p>}
        <ActionError message={act.error?.message} />
      </div>
    </Dialog>
  );
}

// ---- Leftovers ------------------------------------------------------------

function Leftovers({ c }: { c: Cloudflare }) {
  const act = useAction();
  const dismiss = (name: string) =>
    void act.run(name, async () => {
      await api.dismissLeftover(name);
      setData<Cloudflare>("cloudflare", (x) => (x ? { ...x, leftovers: x.leftovers.filter((l) => l.name !== name) } : x));
    });
  return (
    <div className="flex flex-col gap-3 rounded-card border border-bad-line bg-bad-soft p-4">
      <p className="text-[14px] font-medium text-bad">Remove these in Cloudflare yourself</p>
      <ul className="flex flex-col divide-y divide-bad-line">
        {c.leftovers.map((l) => (
          <li key={l.name} className="flex flex-col gap-2 py-2.5 first:pt-0 last:pb-0 sm:flex-row sm:items-center sm:justify-between">
            <p className="min-w-0">
              <span className="font-mono text-[13.5px] break-all text-text">{l.name}</span>
              <span className="text-[13px] text-muted"> · {l.kind === "tunnel" ? "Tunnel" : "DNS record"}</span>
            </p>
            <div className="flex shrink-0 items-center gap-2">
              <ButtonLink href={l.dashboardUrl} external size="sm" icon={<ArrowUpRight aria-hidden className="size-4" />}>
                Open in Cloudflare
              </ButtonLink>
              <Button size="sm" variant="ghost" icon={<Check aria-hidden className="size-4" />} busy={act.busy === l.name} onClick={() => dismiss(l.name)}>
                Done
              </Button>
            </div>
          </li>
        ))}
      </ul>
      <ActionError message={act.error?.message} />
    </div>
  );
}
