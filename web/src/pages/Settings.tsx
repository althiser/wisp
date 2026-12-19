import { useEffect, useRef, useState, type FormEvent, type ReactNode } from "react";
import { ArrowUpRight, CircleCheck, Download as DownloadIcon, LogOut, Monitor, Moon, RefreshCw, Sun } from "lucide-react";
import { api, ApiError, errorMessage } from "../api/client";
import { keys, useSettings, useSystem, useUpdateStatus } from "../api/queries";
import { setData } from "../api/store";
import type { Download, Settings } from "../api/types";
import { Button, ButtonLink, Card, Field, Input, LoadError, Skeleton, StatusLabel, cx } from "../components/ui";
import { PasswordInput } from "../components/PasswordInput";
import { formatBytes, timeAgo, useNow } from "../lib/format";
import { useTheme, type ThemeChoice } from "../lib/theme";
import { signOut } from "../lib/session";
import { useAction } from "../lib/useAction";
import { BackupsAndRecoveryCard } from "./BackupsAndRecoveryCard";
import { DatabaseSettingsCard } from "./DatabaseSettingsCard";
import { GitHubSettings } from "./GitHubSettings";
import { InternetSettings } from "./InternetSettings";
import { SecretsSettings } from "./SecretsSettings";

export function SettingsPage() {
  const system = useSystem();
  const logout = useAction();
  const totalToolBytes = (system.data?.tools ?? []).reduce((acc, t) => acc + t.sizeBytes, 0);

  return (
    <div className="mx-auto flex max-w-2xl flex-col gap-8">
      <div>
        <h1 className="text-2xl font-semibold">Settings</h1>
        <p className="mt-1 text-[13.5px] text-muted">Server-wide preferences, integrations, storage, and security.</p>
      </div>

      {/* 1. General: Appearance + Ports + Site logs */}
      <SectionGroup title="General">
        <Card className="divide-y divide-line p-0">
          <div className="flex flex-col gap-3 px-5 py-4 sm:flex-row sm:items-center sm:justify-between">
            <div>
              <div className="text-[13.5px] font-semibold text-text">Appearance</div>
              <p className="mt-0.5 text-[12.5px] text-muted">Theme for the admin interface.</p>
            </div>
            <ThemePicker />
          </div>
          <PortsRow />
          <LogsRow />
        </Card>
      </SectionGroup>

      {/* 1b. Updates */}
      <SectionGroup title="Updates" id="updates" subtitle="Check for new WISP releases and install them in place.">
        <UpdatesCard />
      </SectionGroup>

      {/* 2. GitHub */}
      <SectionGroup title="GitHub" subtitle="Deploy directly from your repositories, including private ones.">
        <GitHubSettings />
      </SectionGroup>

      {/* 3. Internet (Unified tabbed Cloudflare Tunnel | Direct HTTPS) */}
      <SectionGroup title="Internet" id="internet" subtitle="Control how your sites are reached from outside this server.">
        <InternetSettings />
      </SectionGroup>

      {/* 4. Database */}
      <SectionGroup title="Database" id="database" subtitle="Built-in PostgreSQL servers, extension packs, and databases.">
        <DatabaseSettingsCard />
      </SectionGroup>

      {/* 5. Backups & recovery */}
      <SectionGroup title="Backups & recovery" subtitle="Default schedule, encryption password, and site restoration.">
        <BackupsAndRecoveryCard />
      </SectionGroup>

      {/* 6. Security & portability */}
      <SectionGroup title="Security & portability">
        <Card className="divide-y divide-line p-0">
          <PasswordRow />
          <div className="px-5 py-4">
            <SecretsSettings />
          </div>
        </Card>
      </SectionGroup>

      {/* 7. Installed tools */}
      <SectionGroup
        title="Installed tools"
        right={totalToolBytes > 0 ? <span className="text-[12.5px] text-muted">{formatBytes(totalToolBytes)} total</span> : undefined}
      >
        <Card className="p-0">
          <Tools />
        </Card>
      </SectionGroup>

      {/* System Footer */}
      <div className="flex flex-col items-start gap-4 border-t border-line pt-6 sm:flex-row sm:items-center sm:justify-between">
        <p className="text-[13.5px] text-muted">
          {system.data ? (
            <>
              WISP <span className="font-mono text-text">{system.data.version}</span>
            </>
          ) : (
            "\u00a0"
          )}
        </p>
        {logout.error && <p role="alert" className="text-sm text-bad">Sign out failed. {logout.error.message}</p>}
        <Button icon={<LogOut aria-hidden className="size-4" />} busy={!!logout.busy} onClick={() => void logout.run("logout", signOut)}>
          Sign out
        </Button>
      </div>
    </div>
  );
}

function SectionGroup({
  title,
  subtitle,
  right,
  id,
  children,
}: {
  title: string;
  subtitle?: string;
  right?: ReactNode;
  id?: string;
  children: ReactNode;
}) {
  return (
    <section id={id} className="scroll-mt-20">
      <div className="mb-2.5 flex items-baseline justify-between gap-3">
        <div>
          <h2 className="text-[15px] font-semibold text-text">{title}</h2>
          {subtitle && <p className="mt-0.5 text-[13px] text-muted">{subtitle}</p>}
        </div>
        {right}
      </div>
      {children}
    </section>
  );
}

function Saved({ show, children = "Saved" }: { show: boolean; children?: ReactNode }) {
  if (!show) return null;
  return (
    <p className="flex items-center gap-1.5 text-[13.5px] text-ok ns-fade-in" role="status">
      <CircleCheck aria-hidden className="size-4" />
      {children}
    </p>
  );
}

function ThemePicker() {
  const [theme, setTheme] = useTheme();
  const options: { value: ThemeChoice; label: string; icon: ReactNode }[] = [
    { value: "system", label: "System", icon: <Monitor aria-hidden className="size-3.5" /> },
    { value: "light", label: "Light", icon: <Sun aria-hidden className="size-3.5" /> },
    { value: "dark", label: "Dark", icon: <Moon aria-hidden className="size-3.5" /> },
  ];
  return (
    <div role="radiogroup" aria-label="Theme" className="inline-flex self-start rounded-control border border-line-strong bg-subtle p-0.5 sm:self-center">
      {options.map((o) => (
        <button
          key={o.value}
          type="button"
          role="radio"
          aria-checked={theme === o.value}
          tabIndex={theme === o.value ? 0 : -1}
          onClick={() => setTheme(o.value)}
          onKeyDown={(e) => {
            const i = options.findIndex((x) => x.value === theme);
            const d = e.key === "ArrowRight" || e.key === "ArrowDown" ? 1 : e.key === "ArrowLeft" || e.key === "ArrowUp" ? -1 : 0;
            if (!d) return;
            e.preventDefault();
            const next = options[(i + d + options.length) % options.length]!;
            setTheme(next.value);
            (e.currentTarget.parentElement?.querySelectorAll("button")[options.indexOf(next)] as HTMLButtonElement | undefined)?.focus();
          }}
          className={cx(
            "inline-flex h-8 items-center gap-1.5 rounded-[6px] px-3 text-[13px] font-medium transition-colors",
            theme === o.value ? "bg-surface text-text shadow-card" : "text-muted hover:text-text",
          )}
        >
          {o.icon}
          {o.label}
        </button>
      ))}
    </div>
  );
}

function PasswordRow() {
  const [editing, setEditing] = useState(false);
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [confirm, setConfirm] = useState("");
  const [errors, setErrors] = useState<{ current?: string; next?: string; confirm?: string; form?: string }>({});
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    const er: typeof errors = {};
    if (!current) er.current = "Enter your current password.";
    if (next.length < 8) er.next = "Use at least 8 characters.";
    else if (confirm !== next) er.confirm = "The passwords don't match.";
    setErrors(er);
    if (Object.keys(er).length) return;
    setBusy(true);
    try {
      await api.changePassword(current, next);
      setCurrent("");
      setNext("");
      setConfirm("");
      setDone(true);
      setEditing(false);
    } catch (err) {
      if (err instanceof ApiError && err.code === "wrong_password") setErrors({ current: "That password isn't right." });
      else if (err instanceof ApiError && err.fields?.new) setErrors({ next: err.fields.new });
      else setErrors({ form: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="px-5 py-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <div className="flex items-center gap-2">
            <span className="text-[13.5px] font-semibold text-text">Admin password</span>
            <Saved show={done && !editing}>Password changed</Saved>
          </div>
          <p className="mt-0.5 text-[12.5px] text-muted">Used to sign in to this WISP dashboard.</p>
        </div>
        <Button
          size="sm"
          variant={editing ? "primary" : "secondary"}
          onClick={() => {
            setEditing((v) => !v);
            setDone(false);
          }}
        >
          {editing ? "Close" : "Change password"}
        </Button>
      </div>

      {editing && (
        <form onSubmit={submit} noValidate className="mt-4 flex flex-col gap-4 border-t border-line pt-4 ns-fade-in">
          <input type="text" autoComplete="username" value="admin" readOnly hidden />
          <Field label="Current password" error={errors.current}>
            {(p) => (
              <PasswordInput
                {...p}
                autoComplete="current-password"
                value={current}
                onChange={(e) => {
                  setCurrent(e.target.value);
                  setDone(false);
                }}
              />
            )}
          </Field>
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="New password" hint="At least 8 characters." error={errors.next}>
              {(p) => <PasswordInput {...p} autoComplete="new-password" value={next} onChange={(e) => setNext(e.target.value)} />}
            </Field>
            <Field label="Confirm new password" error={errors.confirm}>
              {(p) => <PasswordInput {...p} autoComplete="new-password" value={confirm} onChange={(e) => setConfirm(e.target.value)} />}
            </Field>
          </div>
          {errors.form && (
            <p role="alert" className="text-sm text-bad">
              {errors.form}
            </p>
          )}
          <div className="flex items-center gap-2">
            <Button type="submit" size="sm" variant="primary" busy={busy}>
              Update password
            </Button>
            <Button size="sm" variant="ghost" onClick={() => setEditing(false)}>
              Cancel
            </Button>
          </div>
        </form>
      )}
    </div>
  );
}

function useSettingsForm<T>(pick: (s: Settings) => T) {
  const settings = useSettings();
  const [form, setForm] = useState<T | null>(null);
  const picked = useRef<string | null>(null);
  useEffect(() => {
    if (!settings.data) return;
    const next = pick(settings.data);
    if (form === null || JSON.stringify(form) === picked.current) setForm(next);
    picked.current = JSON.stringify(next);
  }, [settings.data]);
  return { settings, form, setForm };
}

function PortsRow() {
  const { settings, form, setForm } = useSettingsForm((s) => ({ proxyPort: String(s.proxyPort), adminPort: String(s.adminPort) }));
  const [editing, setEditing] = useState(false);
  const [errors, setErrors] = useState<{ proxyPort?: string; adminPort?: string; form?: string }>({});
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);
  const [moving, setMoving] = useState(false);

  if (settings.error && !settings.data) {
    return (
      <div className="px-5 py-4">
        <LoadError message={settings.error.message} onRetry={() => void settings.reload()} />
      </div>
    );
  }
  if (!form || !settings.data) {
    return (
      <div className="px-5 py-4">
        <Skeleton className="h-10" />
      </div>
    );
  }
  const current = settings.data;

  async function submit(e: FormEvent) {
    e.preventDefault();
    const er: typeof errors = {};
    const proxy = Number(form!.proxyPort);
    const admin = Number(form!.adminPort);
    const bad = (n: number) => !Number.isInteger(n) || n < 1 || n > 65535;
    if (bad(proxy)) er.proxyPort = "Use a number from 1 to 65535.";
    if (bad(admin)) er.adminPort = "Use a number from 1 to 65535.";
    if (!er.proxyPort && !er.adminPort && proxy === admin) er.adminPort = "Use a different port from the sites port.";
    setErrors(er);
    if (Object.keys(er).length) return;
    setBusy(true);
    setDone(false);
    try {
      const s = await api.updateSettings({ proxyPort: proxy, adminPort: admin });
      setData(keys.settings, s);
      void api.system().then((x) => setData(keys.system, x));
      setDone(true);
      setEditing(false);
      if (s.adminPort !== current.adminPort && pagePort() === current.adminPort) {
        setMoving(true);
        window.setTimeout(() => {
          window.location.href = `${window.location.protocol}//${window.location.hostname}:${s.adminPort}/settings`;
        }, 1500);
      }
    } catch (err) {
      if (err instanceof ApiError && err.fields) setErrors({ proxyPort: err.fields.proxyPort, adminPort: err.fields.adminPort });
      else setErrors({ form: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  const changed = form.proxyPort !== String(current.proxyPort) || form.adminPort !== String(current.adminPort);

  return (
    <div className="px-5 py-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <div className="flex items-center gap-2">
            <span className="text-[13.5px] font-semibold text-text">Ports</span>
            <Saved show={done && !changed}>{moving ? "Saved · moving to the new port…" : "Saved"}</Saved>
          </div>
          <p className="mt-0.5 text-[12.5px] text-muted">
            Sites on <span className="font-mono text-text">{current.proxyPort}</span> · Admin page on{" "}
            <span className="font-mono text-text">{current.adminPort}</span>
          </p>
        </div>
        <Button size="sm" variant={editing ? "primary" : "secondary"} onClick={() => setEditing((v) => !v)}>
          {editing ? "Close" : "Edit"}
        </Button>
      </div>

      {editing && (
        <form onSubmit={submit} noValidate className="mt-4 flex flex-col gap-4 border-t border-line pt-4 ns-fade-in">
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="Sites port" hint="Visitors use this. 80 is the normal web port." error={errors.proxyPort}>
              {(p) => (
                <Input
                  {...p}
                  inputMode="numeric"
                  value={form.proxyPort}
                  onChange={(e) => {
                    setForm({ ...form, proxyPort: e.target.value });
                    setDone(false);
                  }}
                />
              )}
            </Field>
            <Field label="Admin port" hint="The port of this page." error={errors.adminPort}>
              {(p) => (
                <Input
                  {...p}
                  inputMode="numeric"
                  value={form.adminPort}
                  onChange={(e) => {
                    setForm({ ...form, adminPort: e.target.value });
                    setDone(false);
                  }}
                />
              )}
            </Field>
          </div>
          {errors.form && (
            <p role="alert" className="text-sm text-bad">
              {errors.form}
            </p>
          )}
          <div className="flex items-center gap-2">
            <Button type="submit" size="sm" variant="primary" busy={busy} disabled={!changed}>
              Save ports
            </Button>
            <Button
              size="sm"
              variant="ghost"
              onClick={() => {
                setForm({ proxyPort: String(current.proxyPort), adminPort: String(current.adminPort) });
                setErrors({});
                setEditing(false);
              }}
            >
              Cancel
            </Button>
          </div>
        </form>
      )}
    </div>
  );
}

const pagePort = () => Number(window.location.port || (window.location.protocol === "https:" ? 443 : 80));

function UpdatesCard() {
  const upd = useUpdateStatus();
  const now = useNow(30_000);
  const [busy, setBusy] = useState<"check" | "install" | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [restarting, setRestarting] = useState(false);

  const st = upd.data;
  const isInstalling = st?.state === "installing" || restarting;
  const isWorking = st?.state === "downloading" || st?.state === "verifying" || isInstalling;

  // Once the installer starts, poll /api/system until the service restarts
  // with the new version, then reload the UI so the new embedded frontend loads.
  useEffect(() => {
    if (!isInstalling || !st) return;
    const prevVersion = st.currentVersion;
    let sawDrop = false;
    const t = window.setInterval(async () => {
      try {
        const sys = await api.system();
        if (sawDrop || sys.version !== prevVersion) {
          window.clearInterval(t);
          window.location.reload();
        }
      } catch {
        sawDrop = true;
      }
    }, 2000);
    return () => window.clearInterval(t);
  }, [isInstalling, st?.currentVersion]);

  async function check() {
    setBusy("check");
    setErr(null);
    try {
      setData(keys.update, await api.checkUpdate());
    } catch (e) {
      setErr(errorMessage(e));
    } finally {
      setBusy(null);
    }
  }

  async function install() {
    setBusy("install");
    setErr(null);
    try {
      const next = await api.installUpdate();
      setData(keys.update, next);
      if (next.state === "installing") setRestarting(true);
    } catch (e) {
      setErr(errorMessage(e));
    } finally {
      setBusy(null);
    }
  }

  if (upd.error && !st) {
    return (
      <Card className="p-5">
        <LoadError message={upd.error.message} onRetry={() => void upd.reload()} />
      </Card>
    );
  }
  if (!st) {
    return (
      <Card className="p-5">
        <Skeleton className="h-12" />
      </Card>
    );
  }

  const latest = st.latest;
  const hasUpdate = st.state === "available" && !!latest;
  const dl = st.progress;
  const fraction =
    dl?.step === "download" && dl.totalBytes && dl.receivedBytes !== null
      ? Math.min(1, dl.receivedBytes / dl.totalBytes)
      : null;

  return (
    <Card className="flex flex-col gap-4 px-5 py-4">
      <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-[13.5px] font-semibold text-text">WISP</span>
            <span className="rounded border border-line bg-subtle/70 px-1.5 py-0.5 font-mono text-[12px] text-text">
              v{st.currentVersion}
            </span>
            {st.state === "up_to_date" && (
              <StatusLabel tone="ok" className="text-[12.5px]">
                Up to date
              </StatusLabel>
            )}
            {hasUpdate && (
              <StatusLabel tone="busy" className="text-[12.5px]">
                v{latest.version} available
              </StatusLabel>
            )}
          </div>
          <p className="mt-0.5 text-[12.5px] text-muted">
            {!st.repo
              ? "Automatic updates are enabled on official GitHub release builds."
              : st.checkedAt
                ? `Last checked ${timeAgo(st.checkedAt, now)}`
                : "Click Check for updates to look for a newer release."}
          </p>
        </div>

        <div className="flex shrink-0 flex-wrap items-center gap-2">
          {hasUpdate && latest.hasBinary && st.canInstall && (
            <Button
              size="sm"
              variant="primary"
              icon={<DownloadIcon aria-hidden className="size-3.5" />}
              busy={busy === "install"}
              disabled={isWorking}
              onClick={() => void install()}
            >
              Install v{latest.version}
            </Button>
          )}
          <Button
            size="sm"
            variant={hasUpdate ? "secondary" : "secondary"}
            icon={<RefreshCw aria-hidden className="size-3.5" />}
            busy={busy === "check" || st.state === "checking"}
            disabled={!st.repo || isWorking}
            onClick={() => void check()}
          >
            Check for updates
          </Button>
        </div>
      </div>

      {isWorking && (
        <div className="flex flex-col gap-2 border-t border-line pt-3">
          <div className="flex items-center justify-between gap-3 text-[13px]">
            <span className="font-medium text-text">
              {isInstalling
                ? "Installing update and restarting WISP…"
                : st.state === "verifying"
                  ? "Verifying SHA-256 checksum…"
                  : "Downloading update…"}
            </span>
            {dl?.step === "download" && dl.receivedBytes !== null && (
              <span className="tabular-nums text-muted">
                {dl.totalBytes ? `${formatBytes(dl.receivedBytes)} of ${formatBytes(dl.totalBytes)}` : formatBytes(dl.receivedBytes)}
              </span>
            )}
          </div>
          <div
            className="h-1.5 overflow-hidden rounded-full bg-subtle"
            role="progressbar"
            aria-label="Update progress"
            aria-valuenow={fraction !== null ? Math.round(fraction * 100) : undefined}
          >
            <div
              className={cx("h-full rounded-full bg-accent transition-[width] duration-300", fraction === null && "w-1/3 ns-pulse")}
              style={fraction !== null ? { width: `${fraction * 100}%` } : undefined}
            />
          </div>
          {isInstalling && (
            <p className="text-[12.5px] text-muted">
              This page will reload automatically once the new version is back online.
            </p>
          )}
        </div>
      )}

      {hasUpdate && !isWorking && (
        <div className="flex flex-col gap-2.5 border-t border-line pt-3">
          {!st.canInstall && (
            <p className="text-[13px] text-muted">
              In-place install is available when running as the Windows service. Download the new release manually from GitHub.
            </p>
          )}
          {latest.notes && (
            <details className="text-[13px]">
              <summary className="cursor-pointer select-none font-medium text-muted hover:text-text">
                Release notes for v{latest.version}
              </summary>
              <pre className="mt-2 max-h-48 overflow-auto whitespace-pre-wrap rounded-control border border-line bg-subtle/50 p-3 font-sans text-[12.5px] leading-relaxed text-text">
                {latest.notes}
              </pre>
            </details>
          )}
          {latest.releaseUrl && (
            <div>
              <ButtonLink href={latest.releaseUrl} external size="sm" variant="ghost" icon={<ArrowUpRight aria-hidden className="size-3.5" />}>
                View release on GitHub
              </ButtonLink>
            </div>
          )}
        </div>
      )}

      {(err || st.error) && (
        <p role="alert" className="text-[13px] text-bad">
          {err ?? st.error}
        </p>
      )}
    </Card>
  );
}

function LogsRow() {
  const { settings, form, setForm } = useSettingsForm((s) => ({ maxFileMB: String(s.logs.maxFileMB), keepFiles: String(s.logs.keepFiles) }));
  const [editing, setEditing] = useState(false);
  const [errors, setErrors] = useState<{ maxFileMB?: string; keepFiles?: string; form?: string }>({});
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);

  if (settings.error && !settings.data) {
    return (
      <div className="px-5 py-4">
        <LoadError message={settings.error.message} onRetry={() => void settings.reload()} />
      </div>
    );
  }
  if (!form || !settings.data) {
    return (
      <div className="px-5 py-4">
        <Skeleton className="h-10" />
      </div>
    );
  }
  const current = settings.data;

  async function submit(e: FormEvent) {
    e.preventDefault();
    const size = Number(form!.maxFileMB);
    const keep = Number(form!.keepFiles);
    const er: typeof errors = {};
    if (!Number.isInteger(size) || size < 1 || size > 1000) er.maxFileMB = "Use a number from 1 to 1000.";
    if (!Number.isInteger(keep) || keep < 1 || keep > 50) er.keepFiles = "Use a number from 1 to 50.";
    setErrors(er);
    if (Object.keys(er).length) return;
    setBusy(true);
    try {
      setData(keys.settings, await api.updateSettings({ logs: { maxFileMB: size, keepFiles: keep } }));
      setDone(true);
      setEditing(false);
    } catch (err) {
      setErrors({ form: errorMessage(err) });
    } finally {
      setBusy(false);
    }
  }

  const changed = form.maxFileMB !== String(current.logs.maxFileMB) || form.keepFiles !== String(current.logs.keepFiles);
  const totalCurrent = current.logs.maxFileMB * current.logs.keepFiles;
  const totalForm = Number(form.maxFileMB) * Number(form.keepFiles);

  return (
    <div className="px-5 py-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <div className="flex items-center gap-2">
            <span className="text-[13.5px] font-semibold text-text">Site logs</span>
            <Saved show={done && !changed} />
          </div>
          <p className="mt-0.5 text-[12.5px] text-muted">
            Rotate at <span className="font-mono text-text">{current.logs.maxFileMB} MB</span> · Keep{" "}
            <span className="font-mono text-text">{current.logs.keepFiles}</span> files · Up to {formatBytes(totalCurrent * 1024 * 1024)} per site
          </p>
        </div>
        <Button size="sm" variant={editing ? "primary" : "secondary"} onClick={() => setEditing((v) => !v)}>
          {editing ? "Close" : "Edit"}
        </Button>
      </div>

      {editing && (
        <form onSubmit={submit} noValidate className="mt-4 flex flex-col gap-4 border-t border-line pt-4 ns-fade-in">
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="Start a new file after (MB)" error={errors.maxFileMB}>
              {(p) => (
                <Input
                  {...p}
                  inputMode="numeric"
                  value={form.maxFileMB}
                  onChange={(e) => {
                    setForm({ ...form, maxFileMB: e.target.value });
                    setDone(false);
                  }}
                />
              )}
            </Field>
            <Field
              label="Files to keep per site"
              error={errors.keepFiles}
              hint={Number.isFinite(totalForm) && totalForm > 0 ? `Up to ${formatBytes(totalForm * 1024 * 1024)} per site.` : undefined}
            >
              {(p) => (
                <Input
                  {...p}
                  inputMode="numeric"
                  value={form.keepFiles}
                  onChange={(e) => {
                    setForm({ ...form, keepFiles: e.target.value });
                    setDone(false);
                  }}
                />
              )}
            </Field>
          </div>
          {errors.form && (
            <p role="alert" className="text-sm text-bad">
              {errors.form}
            </p>
          )}
          <div className="flex items-center gap-2">
            <Button type="submit" size="sm" variant="primary" busy={busy} disabled={!changed}>
              Save log settings
            </Button>
            <Button
              size="sm"
              variant="ghost"
              onClick={() => {
                setForm({ maxFileMB: String(current.logs.maxFileMB), keepFiles: String(current.logs.keepFiles) });
                setErrors({});
                setEditing(false);
              }}
            >
              Cancel
            </Button>
          </div>
        </form>
      )}
    </div>
  );
}

const toolName: Record<string, string> = { node: "Node.js", pnpm: "pnpm", postgres: "PostgreSQL", cloudflared: "Cloudflare Tunnel client", redis: "Redis" };
const toolPurpose: Record<string, string> = { postgres: "Built-in database server", cloudflared: "Puts sites on the internet", redis: "Sites' own Redis servers" };

function Tools() {
  const system = useSystem();
  if (system.error && !system.data) {
    return (
      <div className="p-5">
        <LoadError message={system.error.message} onRetry={() => void system.reload()} />
      </div>
    );
  }
  if (!system.data) {
    return (
      <div className="p-5">
        <Skeleton className="h-16" />
      </div>
    );
  }
  const { tools, downloads } = system.data;
  if (!tools.length && !downloads.length) {
    return <p className="px-5 py-4 text-[13.5px] text-muted">Nothing installed yet. Node.js is downloaded when your first site needs it.</p>;
  }
  return (
    <ul className="divide-y divide-line">
      {downloads.map((d) => (
        <DownloadRow key={`${d.name}-${d.version}`} d={d} />
      ))}
      {tools.map((t) => (
        <li key={`${t.name}-${t.version}`} className="flex flex-wrap items-center justify-between gap-2 px-5 py-3 text-[13px]">
          <div className="flex items-center gap-2">
            <span className="font-medium text-text">{toolName[t.name] ?? t.name}</span>
            <span className="rounded border border-line bg-subtle/70 px-1.5 py-0.5 font-mono text-[11.5px] text-muted">{t.version}</span>
          </div>
          <span className="text-[12.5px] text-muted">
            {formatBytes(t.sizeBytes)} · {toolPurpose[t.name] ?? (t.usedBy.length ? `Used by ${t.usedBy.join(", ")}` : "Not in use")}
          </span>
        </li>
      ))}
    </ul>
  );
}

function DownloadRow({ d }: { d: Download }) {
  const f = d.totalBytes ? d.receivedBytes / d.totalBytes : null;
  const label =
    d.state === "failed"
      ? (d.error ?? "Download failed.")
      : d.state === "verifying"
        ? "Checking the download…"
        : d.state === "extracting"
          ? "Unpacking…"
          : d.totalBytes
            ? `Downloading · ${formatBytes(d.receivedBytes)} of ${formatBytes(d.totalBytes)}`
            : `Downloading · ${formatBytes(d.receivedBytes)}`;
  return (
    <li className="flex flex-col gap-2 px-5 py-3">
      <div className="flex items-center justify-between gap-4 text-[13px]">
        <div className="flex items-center gap-2">
          <span className="font-medium text-text">{toolName[d.name] ?? d.name}</span>
          <span className="rounded border border-line bg-subtle/70 px-1.5 py-0.5 font-mono text-[11.5px] text-muted">{d.version}</span>
        </div>
        <p className={cx("text-[12.5px]", d.state === "failed" ? "text-bad" : "text-muted")}>{label}</p>
      </div>
      {d.state !== "failed" && (
        <div
          className="h-1.5 overflow-hidden rounded-full bg-subtle"
          role="progressbar"
          aria-label={`Downloading ${d.name}`}
          aria-valuenow={f !== null ? Math.round(f * 100) : undefined}
        >
          <div
            className={cx("h-full rounded-full bg-accent transition-[width] duration-500", f === null && "w-1/3 ns-pulse")}
            style={f !== null ? { width: `${f * 100}%` } : undefined}
          />
        </div>
      )}
    </li>
  );
}
