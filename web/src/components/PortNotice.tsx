import { useEffect, useState, type FormEvent } from "react";
import { api, ApiError, errorMessage } from "../api/client";
import { keys } from "../api/queries";
import { setData } from "../api/store";
import type { ProxyState } from "../api/types";
import { Button, Input, cx } from "./ui";

/** One sentence on why sites can't be reached. */
export function portProblem(p: ProxyState): string {
  const start =
    p.reason === "not_allowed"
      ? `Windows doesn't allow port ${p.port}.`
      : p.reason === "failed"
        ? `Port ${p.port} can't be used.`
        : `Port ${p.port} is in use by ${p.heldBy ?? "another program"}.`;
  return `${start} Sites can't be reached until you choose another port.`;
}

/**
 * Shown while the sites port isn't bound: the reason, a port field
 * prefilled with a free port the server checked, and one button.
 */
export function PortNotice({ proxy, className }: { proxy: ProxyState; className?: string }) {
  const suggested = proxy.suggestedPort ? String(proxy.suggestedPort) : "";
  const [port, setPort] = useState(suggested);
  const [touched, setTouched] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  // Follow the server's suggestion until the person types their own.
  useEffect(() => {
    if (!touched) setPort(suggested);
  }, [suggested, touched]);

  async function submit(e: FormEvent) {
    e.preventDefault();
    const n = Number(port);
    if (!Number.isInteger(n) || n < 1 || n > 65535) {
      setError("Use a number from 1 to 65535.");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const s = await api.updateSettings({ proxyPort: n });
      setData(keys.settings, s);
      setData(keys.system, await api.system());
    } catch (err) {
      setError(err instanceof ApiError && err.fields ? (err.fields.proxyPort ?? err.fields.adminPort ?? err.message) : errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div role="status" className={cx("border-b border-line bg-accent-soft", className)}>
      <form
        onSubmit={submit}
        noValidate
        className="mx-auto flex max-w-[1040px] flex-col gap-3 px-4 py-3 sm:flex-row sm:items-center sm:justify-between sm:gap-6 sm:px-6"
      >
        <p className="text-[14.5px] text-text">{portProblem(proxy)}</p>
        <div className="flex shrink-0 flex-col gap-1.5">
          <div className="flex items-center gap-2">
            <Input
              aria-label="Sites port"
              aria-describedby={error ? "port-notice-err" : undefined}
              inputMode="numeric"
              invalid={!!error}
              value={port}
              onChange={(e) => {
                setPort(e.target.value);
                setTouched(true);
                setError(null);
              }}
              className="h-9 sm:w-28"
            />
            <Button type="submit" variant="primary" busy={busy} disabled={!port}>
              Use this port
            </Button>
          </div>
          {error && (
            <p id="port-notice-err" role="alert" className="text-[13px] text-bad ns-fade-in sm:max-w-[16rem]">
              {error}
            </p>
          )}
        </div>
      </form>
    </div>
  );
}
